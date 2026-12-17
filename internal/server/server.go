// Package server exposes the harness over an authenticated HTTP API with
// Server-Sent Events for live agent progress.
package server

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"log/slog"
	"net"
	"net/http"
	"runtime/debug"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/pcmerc/llm-open-harness/internal/agent"
	"github.com/pcmerc/llm-open-harness/internal/auth"
	"github.com/pcmerc/llm-open-harness/internal/backup"
	"github.com/pcmerc/llm-open-harness/internal/chat"
	"github.com/pcmerc/llm-open-harness/internal/config"
	"github.com/pcmerc/llm-open-harness/internal/docs"
	"github.com/pcmerc/llm-open-harness/internal/llm/registry"
	"github.com/pcmerc/llm-open-harness/internal/mail"
	"github.com/pcmerc/llm-open-harness/internal/metrics"
	"github.com/pcmerc/llm-open-harness/internal/office"
	"github.com/pcmerc/llm-open-harness/internal/ratelimit"
	"github.com/pcmerc/llm-open-harness/internal/sandbox"
	"github.com/pcmerc/llm-open-harness/internal/schedule"
	"github.com/pcmerc/llm-open-harness/internal/semantic"
	"github.com/pcmerc/llm-open-harness/internal/skills"
	"github.com/pcmerc/llm-open-harness/internal/store"
)

type Server struct {
	Cfg     *config.Config
	Store   *store.Store
	Tokens  *auth.Tokens
	OIDC    *auth.OIDC // nil when SSO is not configured
	Runner  *agent.Runner
	Models  *registry.Registry
	Limiter ratelimit.Limiter
	// Mailer sends the admin test email; nil when email is off. Queued
	// notifications are sent by mail.Dispatcher, not by the server.
	Mailer mail.Sender
	// Chat writes Chat answers; built from Cfg when nil.
	Chat *chat.Runner
	// CodeExec is the sandbox code runs in Chat use (chat.code): the
	// configured sandbox with the code image and no network. nil: off.
	CodeExec sandbox.Executor
	// Semantic ranks by meaning (embeddings); built from Models when nil.
	Semantic *semantic.Service
	// PDFFont is embedded in PDF downloads for text the built-in fonts
	// can't show (chat.artifacts.pdf_font); loaded from Cfg when nil.
	PDFFont *office.Font
	// converters bounds the Office files and PDFs being made at once.
	converters chan struct{}
	// exports limits how often each user exports their data.
	exports exportGate
	// clock, when set, replaces time.Now in the janitor (tests).
	clock func() time.Time
	// office converts Office 97-2003 uploads with LibreOffice
	// (chat.attachments.libreoffice); nil when off or not installed.
	office *docs.Office
	// skillScripts runs skill scripts (skills.scripts); nil when off.
	skillScripts *skills.Scripts
	// githubClient downloads skills from GitHub; tests point it elsewhere.
	githubClient *skills.GitHub
	// gitTransport carries Git host API calls (nil: the default); tests
	// replace it.
	gitTransport http.RoundTripper

	cop *http.CrossOriginProtection
	// passkeys runs passkey ceremonies; nil when passkeys are off.
	passkeys *auth.Passkeys

	mu      sync.Mutex
	cancels map[string]context.CancelFunc
	runs    sync.WaitGroup
	closing atomic.Bool // set by Shutdown; stops queued messages starting

	budgets budgetCache
	voice   voiceClients

	// Backups takes backups; nil when backup.key_env is unset.
	Backups    *backup.Service
	backupCtx  context.Context
	backupCron *schedule.Cron
}

type ctxKey int

const principalKey ctxKey = 1

func principal(r *http.Request) *auth.Principal {
	p, _ := r.Context().Value(principalKey).(*auth.Principal)
	return p
}

// Handler builds the full route table with middleware.
func (s *Server) Handler() http.Handler {
	s.cancels = map[string]context.CancelFunc{}
	s.cop = s.newCrossOrigin()
	if s.Cfg.Chat.Attachments.LibreOffice {
		if s.office = docs.NewOffice(45 * time.Second); s.office == nil {
			slog.Warn("chat.attachments.libreoffice is on but LibreOffice (soffice) isn't installed; using the built-in readers")
		}
	}
	if s.Semantic == nil {
		s.Semantic = s.newSemantic()
	}
	s.converters = make(chan struct{}, max(s.Cfg.Chat.Artifacts.Converters, 1))
	if p := s.Cfg.Chat.Artifacts.PDFFont; p != "" && s.PDFFont == nil {
		f, err := office.LoadFont(p)
		if err != nil {
			slog.Error("chat.artifacts.pdf_font can't be used; PDFs use the built-in fonts only", "err", err)
		}
		s.PDFFont = f
	}
	if s.Chat == nil {
		s.Chat = s.newChatRunner()
	}
	if s.Cfg.Agent.WebSearch && s.Chat.Search != nil && s.Runner.Search == nil {
		// Coding sessions search through the service configured for Chat.
		s.Runner.Search, s.Runner.SearchResults = s.Chat.Search, s.Cfg.Chat.WebSearch.MaxResults
	}
	s.setupSkills()
	s.setupGuard()
	s.setupBudgets()
	s.setupVoice()
	s.setupImages()
	s.setupCode()
	s.setupMFA()
	if s.Cfg.Git.Enabled && s.Runner.Repo == nil {
		s.Runner.Repo = s.prepareRepo
	}
	mux := http.NewServeMux()

	// Web UI (static, no credentials needed to load it).
	mux.Handle("GET /ui/", s.uiHandler())
	mux.HandleFunc("GET /{$}", func(w http.ResponseWriter, r *http.Request) { http.Redirect(w, r, "/ui/", http.StatusFound) })
	for _, rt := range s.routes() {
		h := rt.h
		switch {
		case rt.ipLimited:
			h = s.ipLimited(h)
		case !rt.public:
			if rt.recent == "" && rt.method != "GET" && (rt.perm == auth.PermUsersManage || rt.perm == auth.PermAuditRead) {
				rt.recent = recentAdmin // administration needs a recent MFA check
			}
			h = s.authed(rt.perm, rt.recent, h)
		}
		mux.HandleFunc(rt.method+" "+rt.pattern, h)
	}

	return s.recoverer(s.securityHeaders(s.logRequests(s.bodyLimit(mux))))
}

// route is one API endpoint. Every route must be described in the admin
// help (internal/server/ui/help.json); a test enforces it.
type route struct {
	method, pattern string
	perm            auth.Permission // "" = any signed-in user
	public          bool            // no authentication
	ipLimited       bool            // public, rate limited per IP
	// recent: the route needs an MFA check within auth.mfa.recent
	// (recentAdmin or recentSession). Administration (non-GET routes
	// needing users:manage or audit:read) gets recentAdmin.
	recent string
	h      http.HandlerFunc
}

func (s *Server) routes() []route {
	pub := func(m, p string, h http.HandlerFunc) route { return route{method: m, pattern: p, public: true, h: h} }
	ipl := func(m, p string, h http.HandlerFunc) route {
		return route{method: m, pattern: p, public: true, ipLimited: true, h: h}
	}
	a := func(m, p string, perm auth.Permission, h http.HandlerFunc) route {
		return route{method: m, pattern: p, perm: perm, h: h}
	}
	return append([]route{
		ipl("POST", "/auth/web/login", s.webLogin),
		pub("GET", "/healthz", func(w http.ResponseWriter, r *http.Request) { writeJSON(w, 200, map[string]string{"status": "ok"}) }),
		pub("GET", "/readyz", s.ready),
		pub("GET", "/auth/providers", s.authProviders),
		ipl("GET", "/auth/oidc/{provider}/login", s.oidcLogin),
		ipl("GET", "/auth/oidc/callback", s.oidcCallback),
		ipl("POST", "/auth/exchange", s.exchange),

		a("POST", "/auth/logout", "", s.logout),
		a("GET", "/v1/me", "", s.me),
		a("GET", "/v1/me/prefs", "", s.getPrefs),
		a("GET", "/v1/me/export", "", s.exportMe),
		a("PUT", "/v1/me/prefs", "", s.putPrefs),
		a("GET", "/v1/me/notifications", "", s.getNotifications),
		a("PUT", "/v1/me/notifications", "", s.putNotifications),
		a("GET", "/v1/models", auth.PermModelsList, s.listModels),
		a("GET", "/v1/apikeys", auth.PermAPIKeysOwn, s.listAPIKeys),
		{method: "POST", pattern: "/v1/apikeys", perm: auth.PermAPIKeysOwn, recent: recentSession, h: s.createAPIKey},
		a("DELETE", "/v1/apikeys/{id}", auth.PermAPIKeysOwn, s.deleteAPIKey),
		a("GET", "/v1/search", auth.PermSessionReadOwn, s.search),
		a("GET", "/v1/plugins", auth.PermModelsList, s.plugins),
		a("GET", "/v1/explore", auth.PermModelsList, s.explore),

		a("GET", "/v1/sessions", auth.PermSessionReadOwn, s.listSessions),
		a("POST", "/v1/sessions", auth.PermSessionCreate, s.createSession),
		a("GET", "/v1/sessions/{id}", auth.PermSessionReadOwn, s.getSession),
		a("PATCH", "/v1/sessions/{id}", auth.PermSessionRunOwn, s.updateSession),
		a("DELETE", "/v1/sessions/{id}", auth.PermSessionDelete, s.deleteSession),
		a("POST", "/v1/sessions/{id}/messages", auth.PermSessionRunOwn, s.postMessage),
		a("POST", "/v1/sessions/{id}/cancel", auth.PermSessionRunOwn, s.cancelRun),
		a("GET", "/v1/sessions/{id}/messages", auth.PermSessionReadOwn, s.listMessages),
		a("GET", "/v1/sessions/{id}/events", auth.PermSessionReadOwn, s.events),
		a("GET", "/v1/sessions/{id}/approvals", auth.PermSessionReadOwn, s.listApprovals),
		a("GET", "/v1/sessions/{id}/environment", auth.PermSessionReadOwn, s.environment),
		a("GET", "/v1/sessions/{id}/context", auth.PermSessionReadOwn, s.contextUsage),
		a("POST", "/v1/sessions/{id}/compact", auth.PermSessionRunOwn, s.compactSession),
		a("GET", "/v1/sessions/{id}/changes", auth.PermSessionReadOwn, s.listChanges),
		a("GET", "/v1/sessions/{id}/changes/diff", auth.PermSessionReadOwn, s.changeDiff),
		a("POST", "/v1/sessions/{id}/changes/reset", auth.PermSessionRunOwn, s.resetChanges),
		a("GET", "/v1/sessions/{id}/files", auth.PermSessionReadOwn, s.listFiles),
		a("GET", "/v1/sessions/{id}/files/content", auth.PermSessionReadOwn, s.downloadFile),
		a("PUT", "/v1/sessions/{id}/files/content", auth.PermSessionRunOwn, s.uploadFile),
		a("GET", "/v1/sessions/{id}/archive", auth.PermSessionReadOwn, s.downloadArchive),
		a("POST", "/v1/sessions/{id}/archive", auth.PermSessionRunOwn, s.uploadArchive),
		a("GET", "/v1/sessions/{id}/plan", auth.PermSessionReadOwn, s.getPlan),
		a("GET", "/v1/sessions/{id}/queue", auth.PermSessionReadOwn, s.listQueue),
		a("POST", "/v1/sessions/{id}/queue", auth.PermSessionRunOwn, s.enqueueMessage),
		a("POST", "/v1/sessions/{id}/queue/next", auth.PermSessionRunOwn, s.runNextQueued),
		a("DELETE", "/v1/sessions/{id}/queue/{qid}", auth.PermSessionRunOwn, s.deleteQueued),
		a("GET", "/v1/sessions/{id}/shares", auth.PermSessionReadOwn, s.listShares),
		a("POST", "/v1/sessions/{id}/shares", auth.PermSessionRunOwn, s.addShare),
		a("DELETE", "/v1/sessions/{id}/shares/{user_id}", auth.PermSessionReadOwn, s.removeShare),
		a("POST", "/v1/approvals/{id}", auth.PermApprovalOwn, s.decideApproval),

		a("GET", "/v1/projects", auth.PermSessionReadOwn, s.listProjects),
		a("POST", "/v1/projects", auth.PermSessionCreate, s.createProject),
		a("GET", "/v1/projects/{id}", auth.PermSessionReadOwn, s.getProject),
		a("PATCH", "/v1/projects/{id}", auth.PermSessionCreate, s.updateProject),
		a("DELETE", "/v1/projects/{id}", auth.PermSessionCreate, s.deleteProject),

		a("GET", "/v1/library", auth.PermSessionReadOwn, s.listLibrary),
		a("POST", "/v1/library/prompts", auth.PermSessionCreate, s.createPrompt),
		a("PUT", "/v1/library/files", auth.PermSessionCreate, s.uploadLibraryFile),
		a("POST", "/v1/library/files/from-session", auth.PermSessionCreate, s.saveToLibrary),
		a("PATCH", "/v1/library/{id}", auth.PermSessionCreate, s.updateLibraryItem),
		a("DELETE", "/v1/library/{id}", auth.PermSessionCreate, s.deleteLibraryItem),
		a("GET", "/v1/library/{id}/content", auth.PermSessionReadOwn, s.downloadLibraryFile),
		a("POST", "/v1/library/{id}/copy-to-session", auth.PermSessionRunOwn, s.copyToSession),

		a("GET", "/v1/schedules", auth.PermSessionReadOwn, s.listSchedules),
		a("POST", "/v1/schedules", auth.PermSessionCreate, s.createSchedule),
		a("PATCH", "/v1/schedules/{id}", auth.PermSessionCreate, s.updateSchedule),
		a("DELETE", "/v1/schedules/{id}", auth.PermSessionCreate, s.deleteSchedule),
		a("POST", "/v1/schedules/{id}/run", auth.PermSessionRunOwn, s.runScheduleNow),

		a("GET", "/v1/admin/users", auth.PermUsersManage, s.adminListUsers),
		a("POST", "/v1/admin/users", auth.PermUsersManage, s.adminCreateUser),
		a("PATCH", "/v1/admin/users/{id}", auth.PermUsersManage, s.adminUpdateUser),
		a("DELETE", "/v1/admin/users/{id}", auth.PermUsersManage, s.adminDeleteUser),
		a("POST", "/v1/admin/users/{id}/restore", auth.PermUsersManage, s.adminRestoreUser),
		a("GET", "/v1/admin/audit", auth.PermAuditRead, s.adminAudit),
		a("GET", "/v1/admin/usage", auth.PermUsersManage, s.adminUsage),
		a("GET", "/v1/admin/providers", auth.PermUsersManage, s.adminProviders),
		a("GET", "/v1/admin/embeddings", auth.PermUsersManage, s.adminEmbeddings),
		a("GET", "/v1/admin/providers/{name}/models", auth.PermUsersManage, s.adminProviderModels),
		a("GET", "/v1/admin/mail", auth.PermUsersManage, s.adminMailStatus),
		a("POST", "/v1/admin/mail/test", auth.PermUsersManage, s.adminMailTest),
	}, append(append(append(append(append(s.chatRoutes(a), s.skillRoutes(a)...), s.teamRoutes(a)...), append(s.guardRoutes(a), s.assistantRoutes(a)...)...), append(append(s.budgetRoutes(a), s.auditRoutes(a)...), s.backupRoutes(a)...)...), append(append(append(s.scimRoutes(), s.gitRoutes(a)...), s.voiceRoutes(a)...), s.mfaRoutes(a)...)...)...)
}

// Shutdown cancels in-flight runs and waits for them to persist state.
func (s *Server) Shutdown(ctx context.Context) {
	s.closing.Store(true)
	s.mu.Lock()
	for _, c := range s.cancels {
		c()
	}
	s.mu.Unlock()
	done := make(chan struct{})
	go func() { s.runs.Wait(); close(done) }()
	select {
	case <-done:
	case <-ctx.Done():
	}
}

// ---------- middleware ----------

func (s *Server) recoverer(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		defer func() {
			if v := recover(); v != nil {
				if v == http.ErrAbortHandler {
					panic(v)
				}
				slog.Error("panic", "err", v, "stack", string(debug.Stack()))
				writeErr(w, 500, "internal error")
			}
		}()
		next.ServeHTTP(w, r)
	})
}

func (s *Server) securityHeaders(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		h := w.Header()
		h.Set("X-Content-Type-Options", "nosniff")
		h.Set("X-Frame-Options", "DENY")
		h.Set("Referrer-Policy", "no-referrer")
		h.Set("Content-Security-Policy", "default-src 'none'; style-src 'unsafe-inline'; frame-ancestors 'none'")
		h.Set("Cache-Control", "no-store")
		if s.Cfg.Server.TLSCertFile != "" || strings.HasPrefix(s.Cfg.Server.PublicURL, "https://") {
			h.Set("Strict-Transport-Security", "max-age=63072000; includeSubDomains")
		}
		next.ServeHTTP(w, r)
	})
}

type statusWriter struct {
	http.ResponseWriter
	status int
}

func (w *statusWriter) WriteHeader(c int) { w.status = c; w.ResponseWriter.WriteHeader(c) }
func (w *statusWriter) Flush() {
	if f, ok := w.ResponseWriter.(http.Flusher); ok {
		f.Flush()
	}
}
func (w *statusWriter) Unwrap() http.ResponseWriter { return w.ResponseWriter }

func (s *Server) logRequests(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		start := time.Now()
		rid := newRequestID()
		w.Header().Set("X-Request-Id", rid)
		sw := &statusWriter{ResponseWriter: w, status: 200}
		next.ServeHTTP(sw, r)
		// The route pattern, not the path: ids in paths would make a
		// series per object.
		route := "unmatched"
		if _, p, ok := strings.Cut(r.Pattern, " "); ok {
			route = p
		} else if r.Pattern != "" {
			route = r.Pattern
		}
		metrics.HTTPRequests.Inc(route, r.Method, strconv.Itoa(sw.status))
		metrics.HTTPDuration.Since(start, route)
		// Path only: never log query strings (OIDC codes) or headers (tokens).
		slog.Info("http", "rid", rid, "method", r.Method, "path", r.URL.Path, "status", sw.status,
			"dur_ms", time.Since(start).Milliseconds(), "ip", s.clientIP(r))
	})
}

func newRequestID() string {
	b := make([]byte, 8)
	_, _ = rand.Read(b)
	return hex.EncodeToString(b)
}

func (s *Server) clientIP(r *http.Request) string {
	if s.Cfg.Server.TrustProxyHeaders {
		if xff := r.Header.Get("X-Forwarded-For"); xff != "" {
			parts := strings.Split(xff, ",")
			return strings.TrimSpace(parts[len(parts)-1]) // nearest proxy-appended hop
		}
	}
	host, _, err := net.SplitHostPort(r.RemoteAddr)
	if err != nil {
		return r.RemoteAddr
	}
	return host
}

// limit applies a rate limit for key. When the request may not proceed it
// writes the response (429 when the limit is hit, 503 when the shared
// backend is down and rate_limit.fail_closed is on) and returns false.
func (s *Server) limit(w http.ResponseWriter, r *http.Request, key, retryAfter string) bool {
	ok, err := s.Limiter.Allow(r.Context(), key)
	if err != nil {
		closed := s.Cfg.RateLimit.FailsClosed()
		slog.Warn("rate limiter unavailable", "backend", s.Limiter.Name(), "err", err, "fail_closed", closed)
		if !closed {
			return true
		}
		metrics.RateLimited.Inc("unavailable")
		w.Header().Set("Retry-After", "30")
		writeErr(w, 503, "rate limiter unavailable")
		return false
	}
	if !ok {
		metrics.RateLimited.Inc("limit")
		if retryAfter != "" {
			w.Header().Set("Retry-After", retryAfter)
		}
		writeErr(w, 429, "rate limit exceeded")
	}
	return ok
}

func (s *Server) ipLimited(h http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if !s.limit(w, r, "ip:"+s.clientIP(r), "10") {
			return
		}
		h(w, r)
	}
}

// authed authenticates the bearer token, enforces perm (if non-empty) and
// the route's re-check level (recent), and applies per-user rate limiting.
func (s *Server) authed(perm auth.Permission, recent string, h http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		tok, viaCookie := s.credentials(r)
		if tok == "" {
			w.Header().Set("WWW-Authenticate", `Bearer realm="harness"`)
			writeErr(w, 401, "authentication required")
			return
		}
		if viaCookie && !s.checkCSRF(r) {
			writeErr(w, 403, "CSRF check failed")
			return
		}
		if !s.limit(w, r, "ip:"+s.clientIP(r), "") {
			return
		}
		p, err := s.Tokens.Verify(r.Context(), tok)
		if err == nil && viaCookie && p.TokenKind != "session" {
			err = auth.ErrUnauthenticated // cookies only ever carry login sessions
		}
		if err != nil {
			if viaCookie {
				s.clearLoginCookies(w)
			}
			writeErr(w, 401, "invalid or expired credentials")
			return
		}
		if !s.limit(w, r, "user:"+p.User.ID, "5") {
			return
		}
		if perm != "" && !p.Can(perm) {
			writeErr(w, 403, "forbidden")
			return
		}
		if !s.recentOK(w, r, recent, p) {
			return
		}
		h(w, r.WithContext(context.WithValue(r.Context(), principalKey, p)))
	}
}

// ---------- helpers ----------

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}

func writeErr(w http.ResponseWriter, status int, msg string) {
	writeJSON(w, status, map[string]string{"error": msg})
}

func readJSON(w http.ResponseWriter, r *http.Request, v any) bool {
	dec := json.NewDecoder(r.Body)
	dec.DisallowUnknownFields()
	if err := dec.Decode(v); err != nil {
		var mbe *http.MaxBytesError
		if errors.As(err, &mbe) {
			writeErr(w, 413, "request body too large")
		} else {
			writeErr(w, 400, "invalid JSON body: "+err.Error())
		}
		return false
	}
	return true
}

func (s *Server) internal(w http.ResponseWriter, r *http.Request, err error) {
	slog.Error("handler error", "path", r.URL.Path, "err", err)
	writeErr(w, 500, "internal error")
}

func (s *Server) audit(r *http.Request, action, target string, detail any) {
	actor := ""
	if p := principal(r); p != nil {
		actor = p.User.ID
	} else if strings.HasPrefix(r.URL.Path, "/scim/") {
		actor = "scim" // the identity provider, authenticated by scim.token_env
	}
	if err := s.Store.Audit(context.WithoutCancel(r.Context()), actor, action, target, s.clientIP(r), detail); err != nil {
		slog.Error("audit write failed", "action", action, "err", err)
	}
}

// loadOwnedSession returns the session if the caller owns it or holds allPerm.
// Missing and unauthorized both yield 404 to avoid leaking existence.
func (s *Server) loadOwnedSession(w http.ResponseWriter, r *http.Request, allPerm auth.Permission) (*store.Session, bool) {
	p := principal(r)
	sess, err := s.Store.GetSession(r.Context(), r.PathValue("id"))
	if err != nil {
		if errors.Is(err, store.ErrNotFound) {
			writeErr(w, 404, "session not found")
		} else {
			s.internal(w, r, err)
		}
		return nil, false
	}
	if sess.UserID != p.User.ID && !p.Can(allPerm) {
		writeErr(w, 404, "session not found")
		return nil, false
	}
	return sess, true
}

func (s *Server) ready(w http.ResponseWriter, r *http.Request) {
	ctx, cancel := context.WithTimeout(r.Context(), 2*time.Second)
	defer cancel()
	if err := s.Store.Ping(ctx); err != nil {
		writeErr(w, 503, "database unavailable")
		return
	}
	writeJSON(w, 200, map[string]string{"status": "ready"})
}

func (s *Server) trackRun(id string, cancel context.CancelFunc) {
	s.mu.Lock()
	s.cancels[id] = cancel
	s.mu.Unlock()
}

func (s *Server) untrackRun(id string) {
	s.mu.Lock()
	delete(s.cancels, id)
	s.mu.Unlock()
}

func (s *Server) cancelLocal(id string) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	if c, ok := s.cancels[id]; ok {
		c()
		return true
	}
	return false
}

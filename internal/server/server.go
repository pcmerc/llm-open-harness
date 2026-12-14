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
	"strings"
	"sync"
	"time"

	"github.com/pcmerc/llm-open-harness/internal/agent"
	"github.com/pcmerc/llm-open-harness/internal/auth"
	"github.com/pcmerc/llm-open-harness/internal/config"
	"github.com/pcmerc/llm-open-harness/internal/llm/registry"
	"github.com/pcmerc/llm-open-harness/internal/ratelimit"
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

	cop *http.CrossOriginProtection

	mu      sync.Mutex
	cancels map[string]context.CancelFunc
	runs    sync.WaitGroup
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
	mux := http.NewServeMux()

	// Web UI (static, no credentials needed to load it).
	mux.Handle("GET /ui/", s.uiHandler())
	mux.HandleFunc("GET /{$}", func(w http.ResponseWriter, r *http.Request) { http.Redirect(w, r, "/ui/", http.StatusFound) })
	mux.HandleFunc("POST /auth/web/login", s.ipLimited(s.webLogin))

	// Unauthenticated.
	mux.HandleFunc("GET /healthz", func(w http.ResponseWriter, r *http.Request) { writeJSON(w, 200, map[string]string{"status": "ok"}) })
	mux.HandleFunc("GET /readyz", s.ready)
	mux.HandleFunc("GET /auth/providers", s.authProviders)
	mux.HandleFunc("GET /auth/oidc/{provider}/login", s.ipLimited(s.oidcLogin))
	mux.HandleFunc("GET /auth/oidc/callback", s.ipLimited(s.oidcCallback))
	mux.HandleFunc("POST /auth/exchange", s.ipLimited(s.exchange))

	// Authenticated.
	a := func(perm auth.Permission, h http.HandlerFunc) http.HandlerFunc { return s.authed(perm, h) }
	mux.HandleFunc("POST /auth/logout", a("", s.logout))
	mux.HandleFunc("GET /v1/me", a("", s.me))
	mux.HandleFunc("GET /v1/models", a(auth.PermModelsList, s.listModels))
	mux.HandleFunc("GET /v1/apikeys", a(auth.PermAPIKeysOwn, s.listAPIKeys))
	mux.HandleFunc("POST /v1/apikeys", a(auth.PermAPIKeysOwn, s.createAPIKey))
	mux.HandleFunc("DELETE /v1/apikeys/{id}", a(auth.PermAPIKeysOwn, s.deleteAPIKey))
	mux.HandleFunc("GET /v1/sessions", a(auth.PermSessionReadOwn, s.listSessions))
	mux.HandleFunc("POST /v1/sessions", a(auth.PermSessionCreate, s.createSession))
	mux.HandleFunc("GET /v1/sessions/{id}", a(auth.PermSessionReadOwn, s.getSession))
	mux.HandleFunc("DELETE /v1/sessions/{id}", a(auth.PermSessionDelete, s.deleteSession))
	mux.HandleFunc("POST /v1/sessions/{id}/messages", a(auth.PermSessionRunOwn, s.postMessage))
	mux.HandleFunc("POST /v1/sessions/{id}/cancel", a(auth.PermSessionRunOwn, s.cancelRun))
	mux.HandleFunc("GET /v1/sessions/{id}/messages", a(auth.PermSessionReadOwn, s.listMessages))
	mux.HandleFunc("GET /v1/sessions/{id}/events", a(auth.PermSessionReadOwn, s.events))
	mux.HandleFunc("GET /v1/sessions/{id}/approvals", a(auth.PermSessionReadOwn, s.listApprovals))
	mux.HandleFunc("GET /v1/sessions/{id}/files", a(auth.PermSessionReadOwn, s.listFiles))
	mux.HandleFunc("GET /v1/sessions/{id}/files/content", a(auth.PermSessionReadOwn, s.downloadFile))
	mux.HandleFunc("PUT /v1/sessions/{id}/files/content", a(auth.PermSessionRunOwn, s.uploadFile))
	mux.HandleFunc("GET /v1/sessions/{id}/archive", a(auth.PermSessionReadOwn, s.downloadArchive))
	mux.HandleFunc("POST /v1/sessions/{id}/archive", a(auth.PermSessionRunOwn, s.uploadArchive))
	mux.HandleFunc("POST /v1/approvals/{id}", a(auth.PermApprovalOwn, s.decideApproval))
	mux.HandleFunc("GET /v1/admin/users", a(auth.PermUsersManage, s.adminListUsers))
	mux.HandleFunc("POST /v1/admin/users", a(auth.PermUsersManage, s.adminCreateUser))
	mux.HandleFunc("PATCH /v1/admin/users/{id}", a(auth.PermUsersManage, s.adminUpdateUser))
	mux.HandleFunc("GET /v1/admin/audit", a(auth.PermAuditRead, s.adminAudit))

	return s.recoverer(s.securityHeaders(s.logRequests(s.bodyLimit(mux))))
}

// Shutdown cancels in-flight runs and waits for them to persist state.
func (s *Server) Shutdown(ctx context.Context) {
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

// allow applies a rate limit, honoring the fail-open/closed setting when
// the shared backend is unavailable.
func (s *Server) allow(r *http.Request, key string) bool {
	ok, err := s.Limiter.Allow(r.Context(), key)
	if err != nil {
		slog.Warn("rate limiter unavailable", "backend", s.Limiter.Name(), "err", err, "fail_closed", s.Cfg.RateLimit.FailClosed)
		return !s.Cfg.RateLimit.FailClosed
	}
	return ok
}

func (s *Server) ipLimited(h http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if !s.allow(r, "ip:"+s.clientIP(r)) {
			w.Header().Set("Retry-After", "10")
			writeErr(w, 429, "rate limit exceeded")
			return
		}
		h(w, r)
	}
}

// authed authenticates the bearer token, enforces perm (if non-empty) and
// applies per-user rate limiting.
func (s *Server) authed(perm auth.Permission, h http.HandlerFunc) http.HandlerFunc {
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
		if !s.allow(r, "ip:"+s.clientIP(r)) {
			writeErr(w, 429, "rate limit exceeded")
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
		if !s.allow(r, "user:"+p.User.ID) {
			w.Header().Set("Retry-After", "5")
			writeErr(w, 429, "rate limit exceeded")
			return
		}
		if perm != "" && !p.Can(perm) {
			writeErr(w, 403, "forbidden")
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

package server

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"html/template"
	"log/slog"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/pcmerc/llm-open-harness/internal/agent"
	"github.com/pcmerc/llm-open-harness/internal/auth"
	"github.com/pcmerc/llm-open-harness/internal/llm"
	"github.com/pcmerc/llm-open-harness/internal/metrics"
	"github.com/pcmerc/llm-open-harness/internal/store"
)

// ---------- auth ----------

func (s *Server) authProviders(w http.ResponseWriter, r *http.Request) {
	var ps []string
	if s.OIDC != nil {
		ps = s.OIDC.Providers()
	}
	writeJSON(w, 200, map[string]any{"oidc": ps})
}

func (s *Server) oidcLogin(w http.ResponseWriter, r *http.Request) {
	if s.OIDC == nil {
		writeErr(w, 404, "sso not configured")
		return
	}
	if r.URL.Query().Get("web") == "1" {
		s.startWebOIDC(w, r)
		return
	}
	port := 0
	if v := r.URL.Query().Get("cli_port"); v != "" {
		p, err := strconv.Atoi(v)
		if err != nil || p < 1024 || p > 65535 {
			writeErr(w, 400, "invalid cli_port")
			return
		}
		port = p
	}
	u, err := s.OIDC.LoginURL(r.Context(), r.PathValue("provider"), port, false)
	if err != nil {
		writeErr(w, 400, err.Error())
		return
	}
	http.Redirect(w, r, u, http.StatusFound)
}

var codePage = template.Must(template.New("code").Parse(`<!doctype html><html><head><meta charset="utf-8"><title>Signed in</title>
<style>body{font-family:system-ui,sans-serif;max-width:40rem;margin:4rem auto;padding:0 1rem}code{display:block;padding:1rem;background:#f3f3f3;word-break:break-all}</style></head>
<body><h1>Signed in as {{.Email}}</h1><p>Paste this one-time code into the CLI within 2 minutes:</p><code>harness login --code {{.Code}}</code></body></html>`))

func (s *Server) oidcCallback(w http.ResponseWriter, r *http.Request) {
	if s.OIDC == nil {
		writeErr(w, 404, "sso not configured")
		return
	}
	q := r.URL.Query()
	if e := q.Get("error"); e != "" {
		writeErr(w, 400, "identity provider error: "+e)
		return
	}
	res, err := s.OIDC.Callback(r.Context(), q.Get("state"), q.Get("code"))
	if err != nil {
		slog.Warn("sso login failed", "err", err, "ip", s.clientIP(r))
		_ = s.Store.Audit(r.Context(), "", "auth.sso_failed", "", s.clientIP(r), map[string]string{"error": err.Error()})
		writeErr(w, 403, "login failed: "+err.Error())
		return
	}
	_ = s.Store.Audit(r.Context(), res.User.ID, "auth.sso_login", res.User.ID, s.clientIP(r), nil)
	if len(res.TeamsAdded)+len(res.TeamsRemoved) > 0 {
		_ = s.Store.Audit(r.Context(), res.User.ID, "team.sync", res.User.ID, s.clientIP(r),
			map[string]any{"source": store.TeamSourceSSO, "added": res.TeamsAdded, "removed": res.TeamsRemoved})
	}
	if res.CLIPort == auth.WebLogin {
		s.finishWebOIDC(w, r, q.Get("state"), res)
		return
	}
	s.afterFirstFactor(w, r, ssoFactor(res), true)
}

func ssoFactor(res *auth.CallbackResult) firstFactor {
	return firstFactor{user: res.User, source: "sso:" + res.Provider, cliPort: res.CLIPort, mode: res.MFAMode,
		tokenMFA: res.TokenMFA, authTime: res.AuthTime}
}

// afterFirstFactor goes on with a sign-in whose first step passed: to a
// session or login code when MFA is met or not needed, else to an MFA
// challenge. nav: the request is a browser navigation (SSO callback),
// answered with redirects and pages; otherwise JSON (API key sign-in).
func (s *Server) afterFirstFactor(w http.ResponseWriter, r *http.Request, f firstFactor, nav bool) {
	ctx := r.Context()
	done, at, method, setup, err := s.mfaNext(ctx, f)
	if errors.Is(err, errNoTokenMFA) {
		s.auditAs(r, f.user.ID, "auth.mfa_missing", f.user.ID, map[string]any{"source": f.source})
		writeErr(w, 403, "login failed: "+err.Error())
		return
	}
	if err != nil {
		s.internal(w, r, err)
		return
	}
	if !done {
		if err := s.startChallenge(ctx, w, f); err != nil {
			s.internal(w, r, err)
			return
		}
		if nav {
			http.Redirect(w, r, "/ui/#/mfa", http.StatusFound)
			return
		}
		next := "verify"
		if setup {
			next = "setup"
		}
		writeJSON(w, 200, map[string]any{"mfa": next})
		return
	}
	out, err := s.signInDone(ctx, w, f.user.ID, f.cliPort, at, method)
	if err != nil {
		s.internal(w, r, err)
		return
	}
	switch {
	case !nav:
		writeJSON(w, 200, map[string]any{"user": f.user})
	case out["code"] != nil:
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		_ = codePage.Execute(w, map[string]string{"Email": f.user.Email, "Code": out["code"].(string)})
	default:
		http.Redirect(w, r, out["redirect"].(string), http.StatusFound)
	}
}

func (s *Server) exchange(w http.ResponseWriter, r *http.Request) {
	if s.OIDC == nil {
		writeErr(w, 404, "sso not configured")
		return
	}
	var in struct {
		Code string `json:"code"`
	}
	if !readJSON(w, r, &in) {
		return
	}
	tok, exp, err := s.OIDC.ExchangeCode(r.Context(), in.Code)
	if err != nil {
		writeErr(w, 401, "invalid or expired code")
		return
	}
	writeJSON(w, 200, map[string]any{"token": tok, "expires_at": exp})
}

func (s *Server) logout(w http.ResponseWriter, r *http.Request) {
	p := principal(r)
	s.clearLoginCookies(w)
	if p.TokenKind != "session" {
		writeErr(w, 400, "logout applies to login sessions; delete API keys via /v1/apikeys")
		return
	}
	if err := s.Store.DeleteTokenByHash(r.Context(), p.TokenHash); err != nil {
		s.internal(w, r, err)
		return
	}
	s.audit(r, "auth.logout", p.User.ID, nil)
	w.WriteHeader(204)
}

func (s *Server) me(w http.ResponseWriter, r *http.Request) {
	p := principal(r)
	used, _ := s.Store.UsageToday(r.Context(), p.User.ID)
	writeJSON(w, 200, map[string]any{"user": p.User, "auth": p.TokenKind, "tokens_used_today": used,
		"tokens_per_day": s.Cfg.RateLimit.TokensPerDay, "chat": !s.Cfg.Chat.Disabled, "skills": !s.Cfg.Skills.Disabled,
		"assistants":    !s.Cfg.Chat.Disabled && !s.Cfg.Chat.Assistants.Disabled,
		"skill_scripts": s.skillScripts != nil, "skills_github": !s.Cfg.Skills.Disabled && !s.Cfg.Skills.GitHub.Disabled,
		"git": s.Cfg.Git.Enabled, "voice": s.voiceSettings(p.User.Role),
		// mfa: off, optional or required, and how this sign-in met it.
		"mfa": map[string]any{"mode": s.Cfg.Auth.MFA.Mode, "required": s.Cfg.Auth.MFA.IsRequired(), "method": p.MFAMethod},
		// api_keys: whether this person may create keys, and the longest lifetime.
		"api_keys": map[string]any{"allowed": s.Cfg.Auth.APIKeys.RoleAllowed(p.User.Role), "max_days": s.Cfg.Auth.APIKeys.MaxDays},
		// Users see how long their chats and sessions are kept (0 = kept).
		"retention": map[string]int{"chat_days": s.Cfg.Retention.ChatDays, "session_days": s.Cfg.Retention.SessionDays}})
}

// ---------- models ----------

func (s *Server) listModels(w http.ResponseWriter, r *http.Request) {
	role := principal(r).User.Role
	type m struct {
		Alias         string   `json:"alias"`
		Provider      string   `json:"provider"`
		Model         string   `json:"model"`
		ContextWindow int      `json:"context_window"`
		Efforts       []string `json:"efforts"`
		DefaultEffort string   `json:"default_effort,omitempty"`
		Tools         bool     `json:"tools"`       // false: answers in text only
		Attachments   []string `json:"attachments"` // file kinds chat may attach
		// ReadByVision lists the kinds the chat vision model reads for it
		// (image: pictures; pdf: scanned PDFs).
		ReadByVision []string `json:"read_by_vision"`
		Local        bool     `json:"local"`
	}
	out := []m{}
	for _, x := range s.Models.Models() {
		if x.AllowedFor(role) {
			var vision []string
			if s.Chat != nil && !s.Cfg.Chat.Disabled {
				vision = s.Chat.Vision.Kinds(x)
			}
			out = append(out, m{x.Alias, x.ModelConfig.Provider, x.Model, x.ContextWindow, orEmpty(x.Efforts), x.DefaultEffort,
				x.ToolsEnabled(), orEmpty(x.Media), orEmpty(vision), x.Local})
		}
	}
	writeJSON(w, 200, out)
}

// ---------- API keys ----------

func (s *Server) listAPIKeys(w http.ResponseWriter, r *http.Request) {
	ks, err := s.Store.ListTokens(r.Context(), principal(r).User.ID, "api_key")
	if err != nil {
		s.internal(w, r, err)
		return
	}
	if ks == nil {
		ks = []*store.Token{}
	}
	writeJSON(w, 200, ks)
}

func (s *Server) createAPIKey(w http.ResponseWriter, r *http.Request) {
	var in struct {
		Name    string `json:"name"`
		TTLDays int    `json:"ttl_days"`
	}
	if !readJSON(w, r, &in) {
		return
	}
	if in.Name == "" || len(in.Name) > 100 {
		writeErr(w, 400, "name is required (max 100 chars)")
		return
	}
	p := principal(r)
	keys := s.Cfg.Auth.APIKeys
	if !keys.RoleAllowed(p.User.Role) {
		writeErr(w, 403, "API keys are turned off for your role")
		return
	}
	if in.TTLDays < 0 || in.TTLDays > keys.MaxDays {
		writeErr(w, 400, fmt.Sprintf("ttl_days must be 0..%d", keys.MaxDays))
		return
	}
	if in.TTLDays == 0 {
		in.TTLDays = min(90, keys.MaxDays)
	}
	tok, rec, err := s.Tokens.IssueAPIKey(r.Context(), p.User.ID, in.Name, time.Duration(in.TTLDays)*24*time.Hour)
	if err != nil {
		s.internal(w, r, err)
		return
	}
	s.audit(r, "apikey.create", rec.ID, map[string]any{"name": in.Name, "ttl_days": in.TTLDays})
	writeJSON(w, 201, map[string]any{"key": tok, "record": rec, "note": "store this key now; it cannot be shown again"})
}

func (s *Server) deleteAPIKey(w http.ResponseWriter, r *http.Request) {
	p := principal(r)
	owner := p.User.ID
	if p.Can(auth.PermUsersManage) {
		owner = "" // admins may revoke any key
	}
	if err := s.Store.DeleteToken(r.Context(), r.PathValue("id"), owner); err != nil {
		if errors.Is(err, store.ErrNotFound) {
			writeErr(w, 404, "key not found")
			return
		}
		s.internal(w, r, err)
		return
	}
	s.audit(r, "apikey.revoke", r.PathValue("id"), nil)
	w.WriteHeader(204)
}

// ---------- sessions ----------

func (s *Server) listSessions(w http.ResponseWriter, r *http.Request) {
	p := principal(r)
	uid := p.User.ID
	if r.URL.Query().Get("all") == "true" && p.Can(auth.PermSessionReadAll) {
		uid = ""
	}
	limit, _ := strconv.Atoi(r.URL.Query().Get("limit"))
	var ss []*store.Session
	var err error
	if r.URL.Query().Get("scope") == "shared" {
		ss, err = s.Store.ListSharedWith(r.Context(), p.User.ID, limit)
	} else {
		ss, err = s.Store.ListSessions(r.Context(), uid, limit)
	}
	if err != nil {
		s.internal(w, r, err)
		return
	}
	if ss == nil {
		ss = []*store.Session{}
	}
	writeJSON(w, 200, ss)
}

func (s *Server) createSession(w http.ResponseWriter, r *http.Request) {
	var in struct {
		Title     string              `json:"title"`
		Model     string              `json:"model"`
		ProjectID string              `json:"project_id"`
		Config    store.SessionConfig `json:"config"`
		// Repo is a Git repository to clone at the first run
		// (git.enabled); the project's repository when omitted.
		Repo *store.RepoSpec `json:"repo"`
	}
	if !readJSON(w, r, &in) {
		return
	}
	p := principal(r)
	sess, status, msg := s.newSession(r.Context(), p.User, in.Title, in.Model, in.ProjectID, in.Config, in.Repo)
	if sess == nil {
		if status == 500 {
			s.internal(w, r, errors.New(msg))
		} else {
			writeErr(w, status, msg)
		}
		return
	}
	d := map[string]any{"model": sess.Model, "project": sess.ProjectID,
		"verify_commands": sess.Config.VerifyCommands, "auto_approve": sess.Config.AutoApprove}
	repo, err := s.sessionRepoView(r.Context(), sess.ID)
	if err != nil {
		s.internal(w, r, err)
		return
	}
	if repo != nil {
		d["repo"] = repo.Host + ":" + repo.Repo + "@" + repo.BaseBranch
	}
	s.audit(r, "session.create", sess.ID, d)
	writeJSON(w, 201, struct {
		*store.Session
		Repo *repoView `json:"repo,omitempty"`
	}{sess, repo})
}

// newSession validates and creates a session for user. A project supplies
// defaults for the model, verify commands and auto-approved tools.
func (s *Server) newSession(ctx context.Context, user *store.User, title, model, projectID string, cfg store.SessionConfig, repo *store.RepoSpec) (*store.Session, int, string) {
	proj, ok := s.ownedProjectFor(ctx, projectID, user.ID)
	if !ok {
		return nil, 400, "unknown project"
	}
	if proj != nil {
		if model == "" {
			model = proj.DefaultModel
		}
		if cfg.VerifyCommands == nil {
			cfg.VerifyCommands = proj.Config.VerifyCommands
		}
		if cfg.AutoApprove == nil {
			cfg.AutoApprove = proj.Config.AutoApprove
		}
		if repo == nil && proj.Config.Repo != nil && s.Cfg.Git.Enabled {
			repo = proj.Config.Repo
		}
	}
	m, ok := s.Models.Model(model)
	if !ok || !m.AllowedFor(user.Role) {
		return nil, 400, "unknown or unauthorized model"
	}
	if cfg.Effort != "" && !slices.Contains(m.Efforts, cfg.Effort) {
		return nil, 400, "effort is not offered for this model"
	}
	if !textOK(title, 200) || !textOK(cfg.SystemPrompt, 20000) {
		return nil, 400, "title, system_prompt or verify_commands too large"
	}
	if msg := s.validateRunConfig(user.Role, cfg.VerifyCommands, cfg.AutoApprove, cfg.DisabledTools); msg != "" {
		if strings.HasPrefix(msg, "unknown tool ") {
			msg = "auto_approve references " + msg
		}
		return nil, 400, msg
	}
	var sr *store.SessionRepo
	if repo != nil && repo.Host != "" {
		var status int
		var msg string
		if sr, status, msg = s.resolveRepo(ctx, user, repo); sr == nil {
			return nil, status, msg
		}
	}
	sess := &store.Session{UserID: user.ID, Title: strings.TrimSpace(title), Model: model, ProjectID: projectID, Config: cfg}
	if err := s.Store.CreateSession(ctx, sess); err != nil {
		return nil, 500, err.Error()
	}
	if sr != nil {
		sr.SessionID = sess.ID
		if err := s.Store.PutSessionRepo(ctx, sr); err != nil {
			_ = s.Store.DeleteSession(context.WithoutCancel(ctx), sess.ID)
			return nil, 500, err.Error()
		}
	}
	return sess, 201, ""
}

func (s *Server) getSession(w http.ResponseWriter, r *http.Request) {
	sess, access, ok := s.loadReadableSession(w, r)
	if !ok {
		return
	}
	seq, err := s.Store.LastEventSeq(r.Context(), sess.ID)
	if err != nil {
		s.internal(w, r, err)
		return
	}
	repo, err := s.sessionRepoView(r.Context(), sess.ID)
	if err != nil {
		s.internal(w, r, err)
		return
	}
	writeJSON(w, 200, struct {
		*store.Session
		LastEventSeq int64     `json:"last_event_seq"`
		Access       string    `json:"access"` // owner | admin | shared
		Repo         *repoView `json:"repo,omitempty"`
	}{sess, seq, access, repo})
}

func (s *Server) deleteSession(w http.ResponseWriter, r *http.Request) {
	sess, ok := s.loadOwnedSession(w, r, auth.PermSessionAdminAll)
	if !ok {
		return
	}
	if sess.Status == agent.StatusRunning || sess.Status == agent.StatusWaiting {
		writeErr(w, 409, "session is running; cancel it first")
		return
	}
	if err := s.Store.DeleteSession(r.Context(), sess.ID); err != nil {
		s.internal(w, r, err)
		return
	}
	s.removeWorkspace(sess.ID)
	s.audit(r, "session.delete", sess.ID, nil)
	w.WriteHeader(204)
}

func (s *Server) postMessage(w http.ResponseWriter, r *http.Request) {
	sess, ok := s.loadOwnedSession(w, r, auth.PermSessionAdminAll)
	if !ok {
		return
	}
	var in struct {
		Text string `json:"text"`
		// Attachments are workspace paths.
		Attachments []string `json:"attachments"`
		WebSearch   bool     `json:"web_search"`
		// AllowSensitive sends text the sensitive-data policy warns
		// about, after the user was asked.
		AllowSensitive bool `json:"allow_sensitive"`
	}
	if !readJSON(w, r, &in) {
		return
	}
	if (strings.TrimSpace(in.Text) == "" && len(in.Attachments) == 0) || len(in.Text) > 200_000 || !utf8.ValidString(in.Text) {
		writeErr(w, 400, "text must be non-empty valid UTF-8 up to 200k bytes")
		return
	}
	owner, err := s.Store.GetUser(r.Context(), sess.UserID)
	if err != nil {
		s.internal(w, r, err)
		return
	}
	opts := agent.RunOptions{WebSearch: in.WebSearch && s.Runner.Search != nil}
	if len(in.Attachments) > 0 {
		m, ok := s.Models.Model(sess.Model)
		if !ok {
			writeErr(w, 400, "the session's model is not configured")
			return
		}
		// A run can't start while files are read: the workspace is held.
		release, ok := s.holdWorkspace(w, r, sess)
		if !ok {
			return
		}
		blocks, names, err := s.sessionAttachments(r.Context(), sess, owner, m, in.Attachments)
		release()
		var ae *attachError
		switch {
		case errors.As(err, &ae):
			writeErr(w, 400, ae.msg)
			return
		case err != nil:
			s.internal(w, r, err)
			return
		}
		opts.Attachments, opts.AttachedPaths = blocks, names
	}
	// The run uses the owner's policy.
	checks := []guardText{{"message", in.Text}}
	for _, b := range opts.Attachments {
		if b.Type == llm.BlockText {
			checks = append(checks, guardText{"attached file", b.Text})
		}
	}
	masked, ok := s.guardCheck(w, r, owner.ID, in.AllowSensitive, true, checks...)
	if !ok {
		return
	}
	if err := s.launchRun(sess, owner, in.Text, opts); err != nil {
		switch {
		case s.writeBudgetRefusal(w, r, owner.ID, err):
		case errors.Is(err, errTooManyRuns):
			writeErr(w, 429, "too many concurrent runs")
		case errors.Is(err, errLimiterDown):
			writeErr(w, 503, "rate limiter unavailable")
		case errors.Is(err, agent.ErrBusy):
			writeErr(w, 409, "session is already running")
		default:
			s.internal(w, r, err)
		}
		return
	}
	s.audit(r, "session.run", sess.ID, map[string]any{"chars": len(in.Text), "attachments": len(opts.Attachments), "web_search": opts.WebSearch})
	out := map[string]any{"status": "accepted", "events": "/v1/sessions/" + sess.ID + "/events"}
	if len(masked) > 0 {
		out["guard"] = map[string]any{"masked": masked}
	}
	writeJSON(w, 202, out)
}

var (
	errTooManyRuns = errors.New("too many concurrent runs")
	errLimiterDown = errors.New("rate limiter unavailable")
)

// launchRun starts a run in the background with the session owner's
// identity, budget and concurrency slot. Both user messages and scheduled
// runs come through here.
func (s *Server) launchRun(sess *store.Session, owner *store.User, text string, opts agent.RunOptions) error {
	ctx := context.Background()
	// A used-up monthly budget refuses the run before it takes a slot.
	if err := s.checkSpend(ctx, owner.ID); err != nil {
		return err
	}
	// Slot TTL bounds how long a crashed replica can hold it.
	release, ok, err := s.Limiter.Acquire(ctx, "runs:"+owner.ID, s.Cfg.Agent.RunTimeout+5*time.Minute)
	if err != nil {
		slog.Warn("concurrency limiter unavailable", "err", err)
		if s.Cfg.RateLimit.FailsClosed() {
			metrics.RateLimited.Inc("unavailable")
			return errLimiterDown
		}
		release, ok = func() {}, true
	}
	if !ok {
		metrics.RateLimited.Inc("concurrent_runs")
		return errTooManyRuns
	}
	lease, err := s.Runner.Start(ctx, sess.ID)
	if err != nil {
		release()
		return err
	}
	// The run outlives the request; it is bounded by agent.run_timeout.
	rctx, cancel := context.WithCancel(ctx)
	s.trackRun(sess.ID, cancel)
	s.runs.Add(1)
	go func() {
		var runErr error
		// Runs last, after the slot is released: a turn that finished
		// cleanly starts the next queued message. A failed or stopped turn
		// pauses the queue until someone chooses Run next.
		defer func() {
			if runErr == nil {
				if err := s.drainQueue(sess.ID); err != nil && !errors.Is(err, errQueueEmpty) {
					slog.Warn("start queued message", "session", sess.ID, "err", err)
				}
			}
		}()
		defer s.runs.Done()
		defer release()
		defer s.untrackRun(sess.ID)
		defer cancel()
		if runErr = s.Runner.RunWith(rctx, lease, owner, text, opts); runErr != nil {
			slog.Warn("run ended with error", "session", sess.ID, "err", runErr)
		}
	}()
	return nil
}

func (s *Server) cancelRun(w http.ResponseWriter, r *http.Request) {
	sess, ok := s.loadOwnedSession(w, r, auth.PermSessionAdminAll)
	if !ok {
		return
	}
	if !s.cancelLocal(sess.ID) {
		// Running on another replica: it watches for this status.
		if err := s.Store.SetSessionStatus(r.Context(), sess.ID, agent.StatusCancelling); err != nil {
			s.internal(w, r, err)
			return
		}
	}
	s.audit(r, "session.cancel", sess.ID, nil)
	writeJSON(w, 202, map[string]string{"status": "cancelling"})
}

func (s *Server) listMessages(w http.ResponseWriter, r *http.Request) {
	sess, _, ok := s.loadReadableSession(w, r)
	if !ok {
		return
	}
	ms, err := s.Store.ListMessages(r.Context(), sess.ID, false)
	if err != nil {
		s.internal(w, r, err)
		return
	}
	if ms == nil {
		ms = []store.StoredMessage{}
	}
	// Reasoning blocks are opaque provider data kept for replay; clients
	// (and read-only guests) don't need them.
	for i := range ms {
		if !bytes.Contains(ms[i].Content, []byte(`"reasoning"`)) {
			continue
		}
		var blocks []llm.ContentBlock
		if json.Unmarshal(ms[i].Content, &blocks) == nil {
			if raw, err := json.Marshal(llm.WithoutReasoning(blocks)); err == nil {
				ms[i].Content = raw
			}
		}
	}
	writeJSON(w, 200, ms)
}

// events returns events after ?after=N as JSON, or streams them as SSE when
// the client sends Accept: text/event-stream.
func (s *Server) events(w http.ResponseWriter, r *http.Request) {
	sess, _, ok := s.loadReadableSession(w, r)
	if !ok {
		return
	}
	after, _ := strconv.ParseInt(r.URL.Query().Get("after"), 10, 64)
	if v := r.Header.Get("Last-Event-ID"); v != "" {
		after, _ = strconv.ParseInt(v, 10, 64)
	}
	if !strings.Contains(r.Header.Get("Accept"), "text/event-stream") {
		evs, err := s.Store.ListEvents(r.Context(), sess.ID, after, 500)
		if err != nil {
			s.internal(w, r, err)
			return
		}
		if evs == nil {
			evs = []store.Event{}
		}
		writeJSON(w, 200, evs)
		return
	}
	flusher, ok := w.(http.Flusher)
	if !ok {
		writeErr(w, 500, "streaming unsupported")
		return
	}
	// Streams are long-lived; lift the server write timeout for this response.
	_ = http.NewResponseController(w).SetWriteDeadline(time.Time{})
	w.Header().Set("Content-Type", "text/event-stream")
	w.Header().Set("X-Accel-Buffering", "no")
	w.WriteHeader(200)
	flusher.Flush()

	wake, unsub := s.Runner.Bus.Subscribe(sess.ID)
	defer unsub()
	poll := time.NewTicker(time.Second) // picks up events from other replicas
	defer poll.Stop()
	keepalive := time.NewTicker(15 * time.Second)
	defer keepalive.Stop()
	for {
		evs, err := s.Store.ListEvents(r.Context(), sess.ID, after, 500)
		if err != nil {
			return
		}
		for _, e := range evs {
			fmt.Fprintf(w, "id: %d\nevent: %s\ndata: %s\n\n", e.Seq, e.Type, e.Data)
			after = e.Seq
		}
		if len(evs) > 0 {
			flusher.Flush()
		}
		select {
		case <-r.Context().Done():
			return
		case <-wake:
		case <-poll.C:
		case <-keepalive.C:
			fmt.Fprint(w, ": keepalive\n\n")
			flusher.Flush()
		}
	}
}

// ---------- approvals ----------

func (s *Server) listApprovals(w http.ResponseWriter, r *http.Request) {
	sess, _, ok := s.loadReadableSession(w, r)
	if !ok {
		return
	}
	as, err := s.Store.ListApprovals(r.Context(), sess.ID, r.URL.Query().Get("status"))
	if err != nil {
		s.internal(w, r, err)
		return
	}
	if as == nil {
		as = []*store.Approval{}
	}
	writeJSON(w, 200, as)
}

func (s *Server) decideApproval(w http.ResponseWriter, r *http.Request) {
	var in struct {
		Decision string `json:"decision"` // approve | deny
		Reason   string `json:"reason"`
	}
	if !readJSON(w, r, &in) {
		return
	}
	status := map[string]string{"approve": "approved", "deny": "denied"}[in.Decision]
	if status == "" {
		writeErr(w, 400, "decision must be approve or deny")
		return
	}
	if len(in.Reason) > 2000 {
		writeErr(w, 400, "reason too long")
		return
	}
	a, err := s.Store.GetApproval(r.Context(), r.PathValue("id"))
	if err != nil {
		writeErr(w, 404, "approval not found")
		return
	}
	sess, err := s.Store.GetSession(r.Context(), a.SessionID)
	if err != nil {
		writeErr(w, 404, "approval not found")
		return
	}
	p := principal(r)
	if sess.UserID != p.User.ID && !p.Can(auth.PermApprovalAll) {
		writeErr(w, 404, "approval not found")
		return
	}
	if err := s.Store.DecideApproval(r.Context(), a.ID, status, p.User.ID, in.Reason); err != nil {
		if errors.Is(err, store.ErrConflict) {
			writeErr(w, 409, "approval already decided")
			return
		}
		s.internal(w, r, err)
		return
	}
	s.Runner.Bus.Notify("approval:" + a.ID)
	s.audit(r, "approval."+status, a.ID, map[string]any{"session": a.SessionID, "tool": a.ToolName, "subject": a.Subject})
	writeJSON(w, 200, map[string]string{"status": status})
}

// ---------- admin ----------

func (s *Server) adminListUsers(w http.ResponseWriter, r *http.Request) {
	us, err := s.Store.ListUsers(r.Context())
	if err != nil {
		s.internal(w, r, err)
		return
	}
	counts, err := s.Store.MFAFactorCounts(r.Context())
	if err != nil {
		s.internal(w, r, err)
		return
	}
	// Each user with how many second factors they have set up.
	type row struct {
		*store.User
		MFAFactors int `json:"mfa_factors"`
	}
	out := make([]row, len(us))
	for i, u := range us {
		out[i] = row{u, counts[u.ID]}
	}
	writeJSON(w, 200, out)
}

func (s *Server) adminCreateUser(w http.ResponseWriter, r *http.Request) {
	var in struct {
		Email string `json:"email"`
		Name  string `json:"name"`
		Role  string `json:"role"`
		// Invite emails the new user a link to sign in (when email is on).
		Invite bool `json:"invite"`
	}
	if !readJSON(w, r, &in) {
		return
	}
	in.Email = strings.ToLower(strings.TrimSpace(in.Email))
	if !strings.Contains(in.Email, "@") || len(in.Email) > 320 || !auth.ValidRole(in.Role) {
		writeErr(w, 400, "valid email and role (admin|operator|viewer) required")
		return
	}
	u := &store.User{Email: in.Email, Name: in.Name, Role: in.Role}
	if err := s.Store.CreateUser(r.Context(), u); err != nil {
		if errors.Is(err, store.ErrConflict) {
			writeErr(w, 409, "user exists")
			return
		}
		s.internal(w, r, err)
		return
	}
	invited := in.Invite && s.Cfg.Mail.EventEnabled(store.MailInvite)
	if invited {
		s.Store.EnqueueMail(r.Context(), u.ID, store.MailInvite, u.ID)
	}
	s.audit(r, "user.create", u.ID, map[string]any{"email": u.Email, "role": u.Role, "invited": invited})
	writeJSON(w, 201, struct {
		*store.User
		Invited bool `json:"invited"`
	}{u, invited})
}

func (s *Server) adminUpdateUser(w http.ResponseWriter, r *http.Request) {
	var in struct {
		Role     *string `json:"role"`
		Disabled *bool   `json:"disabled"`
	}
	if !readJSON(w, r, &in) {
		return
	}
	u, err := s.Store.GetUser(r.Context(), r.PathValue("id"))
	if err != nil {
		writeErr(w, 404, "user not found")
		return
	}
	p := principal(r)
	if u.ID == p.User.ID {
		writeErr(w, 400, "admins cannot change their own role or status")
		return
	}
	if u.DeleteAfter != nil {
		writeErr(w, 409, "this account is scheduled for deletion; restore it first")
		return
	}
	revoke := false
	if in.Role != nil {
		if !auth.ValidRole(*in.Role) {
			writeErr(w, 400, "invalid role")
			return
		}
		revoke = revoke || *in.Role != u.Role
		u.Role = *in.Role
	}
	if in.Disabled != nil {
		revoke = revoke || (*in.Disabled && !u.Disabled)
		u.Disabled = *in.Disabled
	}
	if err := s.Store.UpdateUser(r.Context(), u); err != nil {
		s.internal(w, r, err)
		return
	}
	if revoke {
		// Privilege changes take effect immediately: kill all credentials.
		_ = s.Store.DeleteUserTokens(r.Context(), u.ID)
	}
	s.audit(r, "user.update", u.ID, map[string]any{"role": u.Role, "disabled": u.Disabled, "tokens_revoked": revoke})
	writeJSON(w, 200, u)
}

func (s *Server) adminAudit(w http.ResponseWriter, r *http.Request) {
	limit, _ := strconv.Atoi(r.URL.Query().Get("limit"))
	es, err := s.Store.ListAudit(r.Context(), limit)
	if err != nil {
		s.internal(w, r, err)
		return
	}
	writeJSON(w, 200, es)
}

// orEmpty keeps JSON lists as [] rather than null.
func orEmpty(xs []string) []string {
	if xs == nil {
		return []string{}
	}
	return xs
}

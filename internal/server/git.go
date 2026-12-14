package server

// Git repositories in Code sessions (git.enabled). Users connect their
// GitHub or GitLab account (an OAuth sign-in to the host's app, or a
// personal access token); the token is sealed at rest and used only here,
// on the server: the clone at a session's first run, and the git_fetch,
// git_push and create_pull_request tools. The sandbox never sees it.

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"time"
	"unicode"

	"golang.org/x/oauth2"

	"github.com/pcmerc/llm-open-harness/internal/agent"
	"github.com/pcmerc/llm-open-harness/internal/auth"
	"github.com/pcmerc/llm-open-harness/internal/gitrepo"
	"github.com/pcmerc/llm-open-harness/internal/llm"
	"github.com/pcmerc/llm-open-harness/internal/store"
	"github.com/pcmerc/llm-open-harness/internal/tools"
)

// Names of the Git tools. git_push and create_pull_request always ask the
// user (see policy.Guarded) unless the session auto-approves them.
const (
	gitFetchName = "git_fetch"
	gitPushName  = "git_push"
	gitPRName    = "create_pull_request"
)

// GitToolNames lists the tools a session with a repository gets.
var GitToolNames = []string{gitFetchName, gitPushName, gitPRName}

const gitStateCookie = "harness_git_state"

func (s *Server) gitRoutes(a func(m, p string, perm auth.Permission, h http.HandlerFunc) route) []route {
	on := s.gitOn
	return []route{
		a("GET", "/v1/git/hosts", "", on(s.listGitHosts)),
		a("POST", "/v1/git/hosts/{host}/connect", "", on(s.connectGit)),
		a("PUT", "/v1/git/hosts/{host}/token", "", on(s.putGitToken)),
		a("DELETE", "/v1/git/hosts/{host}", "", on(s.disconnectGit)),
		a("GET", "/v1/git/hosts/{host}/repos", "", on(s.listGitRepos)),
		{method: "GET", pattern: "/auth/git/callback", public: true, ipLimited: true, h: on(s.gitCallback)},
	}
}

func (s *Server) gitOn(h http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if !s.Cfg.Git.Enabled {
			writeErr(w, 404, "Git repositories are turned off")
			return
		}
		h(w, r)
	}
}

// gitProvider returns the client for a configured host.
func (s *Server) gitProvider(host string) (*gitrepo.Provider, bool) {
	h, ok := s.Cfg.Git.Host(host)
	if !ok {
		return nil, false
	}
	return gitrepo.NewProvider(h, s.gitTransport), true
}

func (s *Server) gitLimits() gitrepo.Limits {
	return gitrepo.Limits{MaxBytes: s.Cfg.Git.MaxRepoBytes, Timeout: s.Cfg.Git.Timeout}
}

// errReconnect means the user must connect their account again.
var errReconnect = errors.New("your Git account isn't connected, or its sign-in expired: connect it again in Git accounts")

// gitAccount returns a user's account on host with a usable token,
// refreshing an expiring OAuth token. Of replicas refreshing at once, one
// stores its token and the others use it.
func (s *Server) gitAccount(ctx context.Context, userID string, p *gitrepo.Provider) (*store.GitAccount, error) {
	a, err := s.Store.GetGitAccount(ctx, userID, p.Host.Name)
	if errors.Is(err, store.ErrNotFound) {
		return nil, errReconnect
	}
	if err != nil {
		return nil, err
	}
	if a.Kind != store.GitOAuth || a.ExpiresAt.IsZero() || time.Until(a.ExpiresAt) > 2*time.Minute {
		return a, nil
	}
	if a.RefreshToken == "" || !p.Host.OAuthEnabled() {
		return nil, errReconnect
	}
	octx := context.WithValue(ctx, oauth2.HTTPClient, p.HTTPClient())
	tok, err := p.OAuth("").TokenSource(octx, &oauth2.Token{RefreshToken: a.RefreshToken, Expiry: time.Unix(1, 0)}).Token()
	if err != nil {
		slog.Warn("git token refresh failed", "host", p.Host.Name, "user_id", userID, "err", err)
		return nil, errReconnect
	}
	refresh := tok.RefreshToken
	if refresh == "" {
		refresh = a.RefreshToken
	}
	ok, err := s.Store.UpdateGitTokens(ctx, a, tok.AccessToken, refresh, tok.Expiry)
	if err != nil {
		return nil, err
	}
	if !ok {
		// Another replica refreshed first; its token is the good one.
		return s.Store.GetGitAccount(ctx, userID, p.Host.Name)
	}
	return a, nil
}

// ---------- accounts ----------

type gitHostView struct {
	Name      string    `json:"name"`
	Type      string    `json:"type"`
	URL       string    `json:"url"`
	OAuth     bool      `json:"oauth"`
	Tokens    bool      `json:"tokens"`
	Connected bool      `json:"connected"`
	Login     string    `json:"login,omitempty"`
	Kind      string    `json:"kind,omitempty"`
	Since     time.Time `json:"since,omitzero"`
}

func (s *Server) listGitHosts(w http.ResponseWriter, r *http.Request) {
	accts, err := s.Store.ListGitAccounts(r.Context(), principal(r).User.ID)
	if err != nil {
		s.internal(w, r, err)
		return
	}
	mine := map[string]*store.GitAccount{}
	for _, a := range accts {
		mine[a.Host] = a
	}
	out := []gitHostView{}
	for _, h := range s.Cfg.Git.Hosts {
		v := gitHostView{Name: h.Name, Type: h.Type, URL: h.URL, OAuth: h.OAuthEnabled(), Tokens: h.TokensAllowed()}
		if a := mine[h.Name]; a != nil {
			v.Connected, v.Login, v.Kind, v.Since = true, a.Login, a.Kind, a.CreatedAt
		}
		out = append(out, v)
	}
	writeJSON(w, 200, out)
}

func hashState(state string) string {
	sum := sha256.Sum256([]byte(state))
	return hex.EncodeToString(sum[:])
}

// connectGit starts an OAuth sign-in to the host's app. The state is
// bound to this user (in the database) and to this browser (a cookie), so
// nobody else can finish it.
func (s *Server) connectGit(w http.ResponseWriter, r *http.Request) {
	p, ok := s.gitProvider(r.PathValue("host"))
	if !ok {
		writeErr(w, 404, "unknown Git host")
		return
	}
	if !p.Host.OAuthEnabled() {
		writeErr(w, 400, "this host takes personal access tokens only")
		return
	}
	if !s.limit(w, r, "gitconnect:"+principal(r).User.ID, "60") {
		return
	}
	var b [32]byte
	_, _ = rand.Read(b[:])
	state := base64.RawURLEncoding.EncodeToString(b[:])
	verifier := oauth2.GenerateVerifier()
	if err := s.Store.PutGitOAuthState(r.Context(), hashState(state), principal(r).User.ID, p.Host.Name, verifier, 10*time.Minute); err != nil {
		s.internal(w, r, err)
		return
	}
	u := p.OAuth(s.gitRedirect()).AuthCodeURL(state, oauth2.S256ChallengeOption(verifier))
	http.SetCookie(w, &http.Cookie{Name: gitStateCookie, Value: state, Path: "/auth/git/callback",
		MaxAge: 600, HttpOnly: true, Secure: s.secureCookies(), SameSite: http.SameSiteLaxMode})
	writeJSON(w, 200, map[string]string{"url": u})
}

func (s *Server) gitRedirect() string {
	return strings.TrimRight(s.Cfg.Server.PublicURL, "/") + "/auth/git/callback"
}

// gitCallback finishes the sign-in and returns to the Git accounts page.
// Failures are shown there by a fixed code, never by text from the URL.
func (s *Server) gitCallback(w http.ResponseWriter, r *http.Request) {
	back := func(code string) {
		http.SetCookie(w, &http.Cookie{Name: gitStateCookie, Value: "", Path: "/auth/git/callback", MaxAge: -1,
			HttpOnly: true, Secure: s.secureCookies(), SameSite: http.SameSiteLaxMode})
		http.Redirect(w, r, "/ui/#/git?result="+code, http.StatusFound)
	}
	q := r.URL.Query()
	state := q.Get("state")
	c, err := r.Cookie(gitStateCookie)
	if state == "" || err != nil || subtle.ConstantTimeCompare([]byte(c.Value), []byte(state)) != 1 {
		back("browser")
		return
	}
	userID, host, verifier, err := s.Store.TakeGitOAuthState(r.Context(), hashState(state))
	if err != nil {
		back("expired")
		return
	}
	// The browser must still be signed in as the user who started it.
	tok, _ := s.credentials(r)
	pr, err := s.Tokens.Verify(r.Context(), tok)
	if err != nil || pr.User.ID != userID {
		back("browser")
		return
	}
	if q.Get("error") != "" || q.Get("code") == "" {
		back("denied")
		return
	}
	p, ok := s.gitProvider(host)
	if !ok {
		back("failed")
		return
	}
	octx := context.WithValue(r.Context(), oauth2.HTTPClient, p.HTTPClient())
	t, err := p.OAuth(s.gitRedirect()).Exchange(octx, q.Get("code"), oauth2.VerifierOption(verifier))
	if err != nil || t.AccessToken == "" {
		slog.Warn("git oauth exchange failed", "host", host, "err", err)
		back("failed")
		return
	}
	login, err := p.User(r.Context(), t.AccessToken)
	if err != nil {
		back("failed")
		return
	}
	a := &store.GitAccount{UserID: userID, Host: host, Kind: store.GitOAuth, Login: login,
		Token: t.AccessToken, RefreshToken: t.RefreshToken, ExpiresAt: t.Expiry}
	if err := s.Store.PutGitAccount(r.Context(), a); err != nil {
		s.internal(w, r, err)
		return
	}
	_ = s.Store.Audit(r.Context(), userID, "git.connect", host, s.clientIP(r), map[string]any{"host": host, "login": login, "kind": store.GitOAuth})
	back("connected")
}

// putGitToken saves a personal access token after checking it with the
// host.
func (s *Server) putGitToken(w http.ResponseWriter, r *http.Request) {
	p, ok := s.gitProvider(r.PathValue("host"))
	if !ok {
		writeErr(w, 404, "unknown Git host")
		return
	}
	if !p.Host.TokensAllowed() {
		writeErr(w, 400, "this host doesn't take personal access tokens; connect with sign-in")
		return
	}
	var in struct {
		Token string `json:"token"`
	}
	if !readJSON(w, r, &in) {
		return
	}
	tok := strings.TrimSpace(in.Token)
	if tok == "" || len(tok) > 1024 || strings.ContainsFunc(tok, func(c rune) bool { return c <= ' ' || c > '~' }) {
		writeErr(w, 400, "that doesn't look like an access token")
		return
	}
	uid := principal(r).User.ID
	if !s.limit(w, r, "gitconnect:"+uid, "60") {
		return
	}
	login, err := p.User(r.Context(), tok)
	if errors.Is(err, gitrepo.ErrUnauthorized) {
		writeErr(w, 400, "the host didn't accept that token: check that it's current and has the scopes the help lists")
		return
	}
	if err != nil {
		writeErr(w, 502, "couldn't check the token with the host: "+err.Error())
		return
	}
	if err := s.Store.PutGitAccount(r.Context(), &store.GitAccount{UserID: uid, Host: p.Host.Name, Kind: store.GitToken, Login: login, Token: tok}); err != nil {
		s.internal(w, r, err)
		return
	}
	s.audit(r, "git.connect", p.Host.Name, map[string]any{"host": p.Host.Name, "login": login, "kind": store.GitToken})
	writeJSON(w, 200, map[string]string{"login": login})
}

func (s *Server) disconnectGit(w http.ResponseWriter, r *http.Request) {
	host := r.PathValue("host")
	uid := principal(r).User.ID
	a, err := s.Store.GetGitAccount(r.Context(), uid, host)
	if errors.Is(err, store.ErrNotFound) {
		writeErr(w, 404, "not connected")
		return
	}
	if err != nil {
		s.internal(w, r, err)
		return
	}
	if p, ok := s.gitProvider(host); ok && a.Kind == store.GitOAuth {
		ctx, cancel := context.WithTimeout(r.Context(), 10*time.Second)
		if err := p.Revoke(ctx, a.Token); err != nil {
			slog.Warn("git token revoke failed", "host", host, "err", err)
		}
		cancel()
	}
	if err := s.Store.DeleteGitAccount(r.Context(), uid, host); err != nil && !errors.Is(err, store.ErrNotFound) {
		s.internal(w, r, err)
		return
	}
	s.audit(r, "git.disconnect", host, map[string]any{"host": host, "login": a.Login})
	w.WriteHeader(204)
}

func (s *Server) listGitRepos(w http.ResponseWriter, r *http.Request) {
	p, ok := s.gitProvider(r.PathValue("host"))
	if !ok {
		writeErr(w, 404, "unknown Git host")
		return
	}
	a, err := s.gitAccount(r.Context(), principal(r).User.ID, p)
	if err != nil {
		s.gitErr(w, r, err)
		return
	}
	q := r.URL.Query().Get("q")
	if len(q) > 100 {
		writeErr(w, 400, "query too long")
		return
	}
	repos, err := p.Repos(r.Context(), a.Token, q)
	if err != nil {
		s.gitErr(w, r, err)
		return
	}
	out := []gitrepo.Repo{}
	for _, x := range repos {
		if p.Host.RepoAllowed(x.Name) {
			out = append(out, x)
		}
	}
	writeJSON(w, 200, out)
}

// gitErr answers with a Git host error: the host's refusal as 4xx, other
// failures as 502.
func (s *Server) gitErr(w http.ResponseWriter, r *http.Request, err error) {
	switch {
	case errors.Is(err, errReconnect), errors.Is(err, gitrepo.ErrUnauthorized):
		writeErr(w, 409, errReconnect.Error())
	case errors.Is(err, gitrepo.ErrNotFound):
		writeErr(w, 404, "repository not found, or your account can't reach it")
	case strings.HasPrefix(err.Error(), "the Git host answered"), strings.HasSuffix(err.Error(), "is unreachable"):
		writeErr(w, 502, err.Error())
	default:
		s.internal(w, r, err)
	}
}

// ---------- sessions ----------

// resolveRepo checks that user may work on spec and fills in the branch.
// It returns the record to save with the new session.
func (s *Server) resolveRepo(ctx context.Context, user *store.User, spec *store.RepoSpec) (*store.SessionRepo, int, string) {
	if !s.Cfg.Git.Enabled {
		return nil, 400, "Git repositories are turned off"
	}
	p, ok := s.gitProvider(spec.Host)
	if !ok {
		return nil, 400, "unknown Git host"
	}
	name := strings.TrimSuffix(strings.Trim(strings.TrimSpace(spec.Repo), "/"), ".git")
	if !gitrepo.ValidRepo(p.Host.Type, name) {
		return nil, 400, "repo must be owner/name"
	}
	if !p.Host.RepoAllowed(name) {
		return nil, 403, "this repository isn't allowed on this server (git.hosts[].allowed_repos)"
	}
	if spec.Branch != "" && !gitrepo.ValidBranch(spec.Branch) {
		return nil, 400, "invalid branch name"
	}
	a, err := s.gitAccount(ctx, user.ID, p)
	if err != nil {
		if errors.Is(err, errReconnect) {
			return nil, 409, err.Error()
		}
		return nil, 500, err.Error()
	}
	info, err := p.Repo(ctx, a.Token, name)
	switch {
	case errors.Is(err, gitrepo.ErrUnauthorized):
		return nil, 409, errReconnect.Error()
	case errors.Is(err, gitrepo.ErrNotFound):
		return nil, 404, "repository not found, or your account can't reach it"
	case err != nil:
		return nil, 502, err.Error()
	}
	branch := spec.Branch
	if branch == "" {
		branch = info.DefaultBranch
	}
	if branch == "" {
		return nil, 400, "the repository is empty"
	}
	return &store.SessionRepo{Host: p.Host.Name, Repo: info.Name, BaseBranch: branch, State: store.RepoPending}, 0, ""
}

// prepareRepo is the runner's Repo hook: clone at the first run (or after
// a failed clone), then offer the Git tools.
func (s *Server) prepareRepo(ctx context.Context, sess *store.Session, user *store.User, root *os.Root, rootPath string) (*agent.RepoRun, error) {
	sr, err := s.Store.GetSessionRepo(ctx, sess.ID)
	if errors.Is(err, store.ErrNotFound) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	p, ok := s.gitProvider(sr.Host)
	if !ok || !s.Cfg.Git.Enabled {
		return nil, fmt.Errorf("Git host %q is no longer configured", sr.Host)
	}
	if sr.State != store.RepoReady {
		if err := s.cloneRepo(ctx, sess, user, p, sr, root, rootPath); err != nil {
			return nil, err
		}
	}
	return &agent.RepoRun{Tools: s.gitTools(sess, user, p), Prompt: s.repoPrompt(p, sr)}, nil
}

// cloneRepo clones into a staging directory beside the workspaces, then
// moves each top-level entry into the workspace; files the user uploaded
// before the first run win over files of the same name.
func (s *Server) cloneRepo(ctx context.Context, sess *store.Session, user *store.User, p *gitrepo.Provider, sr *store.SessionRepo, root *os.Root, rootPath string) error {
	fail := func(err error) error {
		sr.State, sr.Error = store.RepoFailed, err.Error()
		_ = s.Store.UpdateSessionRepo(context.WithoutCancel(ctx), sr)
		s.Runner.Emit(context.WithoutCancel(ctx), sess.ID, "repo", map[string]any{"state": "failed", "repo": sr.Repo, "error": sr.Error})
		return fmt.Errorf("cloning %s failed: %w", sr.Repo, err)
	}
	if _, err := root.Lstat(".git"); err == nil {
		return fail(errors.New("the workspace already has a .git"))
	}
	a, err := s.gitAccount(ctx, user.ID, p)
	if err != nil {
		return fail(err)
	}
	s.Runner.Emit(ctx, sess.ID, "repo", map[string]any{"state": "cloning", "repo": sr.Repo, "branch": sr.BaseBranch})
	stageDir := filepath.Join(filepath.Dir(rootPath), ".git-staging", sess.ID+"-"+store.NewID()[:8])
	if err := os.MkdirAll(stageDir, 0o750); err != nil {
		return fail(err)
	}
	defer os.RemoveAll(stageDir)
	stage, err := os.OpenRoot(stageDir)
	if err != nil {
		return fail(err)
	}
	defer stage.Close()
	name := user.Name
	if name == "" {
		name = user.Email
	}
	head, err := gitrepo.Clone(ctx, stage, p.CloneURL(sr.Repo), sr.BaseBranch, p.GitAuth(a.Token), gitrepo.Identity{Name: name, Email: user.Email}, s.gitLimits())
	if err != nil {
		return fail(err)
	}
	entries, err := os.ReadDir(stageDir)
	if err != nil {
		return fail(err)
	}
	var kept []string
	for _, e := range entries {
		if _, err := root.Lstat(e.Name()); err == nil {
			kept = append(kept, e.Name())
			continue
		}
		if err := os.Rename(filepath.Join(stageDir, e.Name()), filepath.Join(rootPath, e.Name())); err != nil {
			return fail(err)
		}
	}
	sr.State, sr.Error, sr.Head = store.RepoReady, "", head
	if err := s.Store.UpdateSessionRepo(ctx, sr); err != nil {
		return err
	}
	_ = s.Store.Audit(context.WithoutCancel(ctx), user.ID, "git.clone", sess.ID, "", map[string]any{"host": sr.Host, "repo": sr.Repo, "branch": sr.BaseBranch, "commit": head})
	ev := map[string]any{"state": "ready", "repo": sr.Repo, "branch": sr.BaseBranch, "commit": head}
	if len(kept) > 0 {
		ev["kept"] = kept
	}
	s.Runner.Emit(ctx, sess.ID, "repo", ev)
	return nil
}

func (s *Server) repoPrompt(p *gitrepo.Provider, sr *store.SessionRepo) string {
	var b strings.Builder
	fmt.Fprintf(&b, "Git: the workspace is a clone of %s on %s, branch %s.\n", sr.Repo, p.Host.Name, sr.BaseBranch)
	b.WriteString("Use git in the sandbox to look at history and to commit (git add, git commit). The sandbox has no Git credentials, so don't try to push from it or to add credentials.\n")
	if sr.Branch != "" {
		fmt.Fprintf(&b, "Your work is published on branch %s; git_push pushes your latest commit there (fast-forward only).", sr.Branch)
	} else {
		fmt.Fprintf(&b, "To publish, commit, then call git_push: it pushes your current commit to a new branch named %s<name> (the user approves each push). You can never push to an existing branch.", s.Cfg.Git.BranchPrefix)
	}
	b.WriteString(" Then create_pull_request opens a pull request into " + sr.BaseBranch + ". git_fetch brings a branch from the repository into origin/<branch>.")
	return b.String()
}

// ---------- tools ----------

func (s *Server) gitTools(sess *store.Session, user *store.User, p *gitrepo.Provider) []tools.Tool {
	return []tools.Tool{
		&gitFetchTool{s: s, sess: sess, user: user, p: p},
		&gitPushTool{s: s, sess: sess, user: user, p: p},
		&gitPRTool{s: s, sess: sess, user: user, p: p},
	}
}

type gitTool struct {
	s    *Server
	sess *store.Session
	user *store.User
	p    *gitrepo.Provider
}

func (t *gitTool) repo(ctx context.Context) (*store.SessionRepo, *store.GitAccount, error) {
	sr, err := t.s.Store.GetSessionRepo(ctx, t.sess.ID)
	if err != nil {
		return nil, nil, err
	}
	if sr.State != store.RepoReady {
		return nil, nil, errors.New("the repository isn't cloned")
	}
	a, err := t.s.gitAccount(ctx, t.user.ID, t.p)
	return sr, a, err
}

func (t *gitTool) audit(ctx context.Context, action string, detail map[string]any) {
	_ = t.s.Store.Audit(context.WithoutCancel(ctx), t.user.ID, action, t.sess.ID, "", detail)
}

func (t *gitTool) workspace() (*os.Root, error) {
	root, _, err := t.s.Runner.Workspace(t.sess.ID)
	return root, err
}

type gitFetchTool struct{ gitTool }

func (t *gitFetchTool) Spec() llm.ToolSpec {
	return llm.ToolSpec{Name: gitFetchName,
		Description: "Fetch a branch of this session's repository (default: the branch it was cloned from) into origin/<branch> in the workspace, so you can merge or rebase onto it with git. Runs on the server with the user's Git account.",
		InputSchema: json.RawMessage(`{"type":"object","properties":{"branch":{"type":"string","description":"Branch to fetch; default the base branch"}}}`)}
}

func (t *gitFetchTool) Subject(in json.RawMessage) string {
	var v struct{ Branch string }
	_ = json.Unmarshal(in, &v)
	return v.Branch
}

func (t *gitFetchTool) ReadOnly() bool { return true } // brings commits in; changes no files and nothing remote

func (t *gitFetchTool) Run(ctx context.Context, _ *tools.Env, in json.RawMessage) (string, error) {
	sr, a, err := t.repo(ctx)
	if err != nil {
		return "", err
	}
	branch := t.Subject(in)
	if branch == "" {
		branch = sr.BaseBranch
	}
	if !gitrepo.ValidBranch(branch) {
		return "", errors.New("invalid branch name")
	}
	root, err := t.workspace()
	if err != nil {
		return "", err
	}
	defer root.Close()
	got, err := gitrepo.Fetch(ctx, root, t.p.CloneURL(sr.Repo), branch, t.p.GitAuth(a.Token), t.s.gitLimits())
	if err != nil {
		return "", err
	}
	return fmt.Sprintf("Fetched %s: origin/%s is at %s.", branch, branch, got[:12]), nil
}

type gitPushTool struct{ gitTool }

func (t *gitPushTool) Spec() llm.ToolSpec {
	return llm.ToolSpec{Name: gitPushName,
		Description: "Push your latest commit (the workspace's HEAD) to this session's branch of the repository, on the server with the user's Git account. " +
			"The first push creates a new branch named " + t.s.Cfg.Git.BranchPrefix + "<branch>; later pushes go to the same branch and must fast-forward. " +
			"Commit with git first. The user approves each push.",
		InputSchema: json.RawMessage(`{"type":"object","properties":{"branch":{"type":"string","description":"Name for the new branch on the first push (letters, digits, - and /); the prefix is added. Ignored later."}}}`)}
}

func (t *gitPushTool) Subject(in json.RawMessage) string {
	var v struct{ Branch string }
	_ = json.Unmarshal(in, &v)
	if sr, err := t.s.Store.GetSessionRepo(context.Background(), t.sess.ID); err == nil {
		if sr.Branch != "" {
			return sr.Repo + " → " + sr.Branch
		}
		if b, err := t.branchName(v.Branch); err == nil {
			return sr.Repo + " → " + b
		}
	}
	return v.Branch
}

func (t *gitPushTool) ReadOnly() bool { return false }

// branchName turns the agent's suggestion into a prefixed branch name.
func (t *gitPushTool) branchName(want string) (string, error) {
	prefix := t.s.Cfg.Git.BranchPrefix
	want = strings.TrimPrefix(strings.TrimSpace(want), prefix)
	if want == "" {
		want = "session-" + t.sess.ID[:8]
	}
	b := prefix + want
	if !gitrepo.ValidBranch(b) {
		return "", errors.New("invalid branch name: use letters, digits, -, _ and /")
	}
	return b, nil
}

func (t *gitPushTool) Run(ctx context.Context, _ *tools.Env, in json.RawMessage) (string, error) {
	var v struct{ Branch string }
	_ = json.Unmarshal(in, &v)
	sr, a, err := t.repo(ctx)
	if err != nil {
		return "", err
	}
	branch, first := sr.Branch, sr.Branch == ""
	if first {
		if branch, err = t.branchName(v.Branch); err != nil {
			return "", err
		}
		// Never push onto a branch this session didn't create.
		exists, err := gitrepo.BranchExists(ctx, t.p.CloneURL(sr.Repo), branch, t.p.GitAuth(a.Token), t.s.gitLimits())
		if err != nil {
			return "", err
		}
		if exists {
			return "", fmt.Errorf("branch %s already exists in %s: choose another name", branch, sr.Repo)
		}
	}
	root, err := t.workspace()
	if err != nil {
		return "", err
	}
	defer root.Close()
	commit, err := gitrepo.Push(ctx, root, t.p.CloneURL(sr.Repo), branch, t.p.GitAuth(a.Token), t.s.gitLimits())
	if err != nil {
		return "", err
	}
	sr.Branch, sr.Pushed = branch, commit
	if err := t.s.Store.UpdateSessionRepo(ctx, sr); err != nil {
		return "", err
	}
	t.audit(ctx, "git.push", map[string]any{"host": sr.Host, "repo": sr.Repo, "branch": branch, "commit": commit, "new_branch": first})
	t.s.Runner.Emit(ctx, t.sess.ID, "repo", map[string]any{"state": "pushed", "repo": sr.Repo, "branch": branch, "commit": commit})
	return fmt.Sprintf("Pushed %s to %s on %s: %s", commit[:12], branch, sr.Repo, t.p.WebURL(sr.Repo, branch)), nil
}

type gitPRTool struct{ gitTool }

func (t *gitPRTool) Spec() llm.ToolSpec {
	what := "pull request"
	if t.p.Host.Type == "gitlab" {
		what = "merge request"
	}
	return llm.ToolSpec{Name: gitPRName,
		Description: "Open a " + what + " from this session's pushed branch into the branch the repository was cloned from, on the server with the user's Git account. " +
			"Push with git_push first. If one is already open, returns it. The user approves it.",
		InputSchema: json.RawMessage(`{"type":"object","properties":{"title":{"type":"string","description":"Title, one line"},"body":{"type":"string","description":"Description in Markdown: what changed and how it was tested"},"draft":{"type":"boolean","description":"Open as a draft"}},"required":["title"]}`)}
}

type prInput struct {
	Title string `json:"title"`
	Body  string `json:"body"`
	Draft bool   `json:"draft"`
}

func (t *gitPRTool) Subject(in json.RawMessage) string {
	var v prInput
	_ = json.Unmarshal(in, &v)
	return v.Title
}

func (t *gitPRTool) ReadOnly() bool { return false }

func (t *gitPRTool) Run(ctx context.Context, _ *tools.Env, in json.RawMessage) (string, error) {
	var v prInput
	if err := json.Unmarshal(in, &v); err != nil {
		return "", errors.New("invalid input")
	}
	v.Title = strings.TrimSpace(v.Title)
	if v.Title == "" || len(v.Title) > 250 || strings.ContainsFunc(v.Title, unicode.IsControl) || len(v.Body) > 60000 {
		return "", errors.New("the title must be one line of at most 250 characters, and the body at most 60000")
	}
	sr, a, err := t.repo(ctx)
	if err != nil {
		return "", err
	}
	if sr.Branch == "" {
		return "", errors.New("nothing is pushed yet: commit, then call git_push first")
	}
	if sr.PRURL != "" {
		return "Already open: " + sr.PRURL, nil
	}
	u, err := t.p.PullRequest(ctx, a.Token, sr.Repo, sr.Branch, sr.BaseBranch, v.Title, v.Body, v.Draft)
	if err != nil {
		return "", err
	}
	if pu, err := url.Parse(u); err != nil || (pu.Scheme != "https" && pu.Scheme != "http") {
		return "", errors.New("the Git host returned no link")
	}
	sr.PRURL = u
	if err := t.s.Store.UpdateSessionRepo(ctx, sr); err != nil {
		return "", err
	}
	t.audit(ctx, "git.pull_request", map[string]any{"host": sr.Host, "repo": sr.Repo, "branch": sr.Branch, "base": sr.BaseBranch, "url": u})
	t.s.Runner.Emit(ctx, t.sess.ID, "repo", map[string]any{"state": "pull_request", "repo": sr.Repo, "branch": sr.Branch, "url": u})
	return "Opened " + u, nil
}

// repoView is a session's repository as the API shows it.
type repoView struct {
	*store.SessionRepo
	URL       string `json:"url"`
	BranchURL string `json:"branch_url,omitempty"`
}

func (s *Server) sessionRepoView(ctx context.Context, id string) (*repoView, error) {
	sr, err := s.Store.GetSessionRepo(ctx, id)
	if errors.Is(err, store.ErrNotFound) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	v := &repoView{SessionRepo: sr}
	if h, ok := s.Cfg.Git.Host(sr.Host); ok {
		p := gitrepo.NewProvider(h, nil)
		v.URL = p.WebURL(sr.Repo, "")
		if sr.Branch != "" {
			v.BranchURL = p.WebURL(sr.Repo, sr.Branch)
		}
	}
	return v, nil
}

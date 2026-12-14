package server

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/cgi"
	"net/http/httptest"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/pcmerc/llm-open-harness/internal/agent"
	"github.com/pcmerc/llm-open-harness/internal/config"
	"github.com/pcmerc/llm-open-harness/internal/llm"
	"github.com/pcmerc/llm-open-harness/internal/store"
)

// fakeGitHub is a GitHub look-alike: the REST API under /api, OAuth under
// /login/oauth, and real Git smart HTTP (git http-backend) for *.git.
type fakeGitHub struct {
	srv   *httptest.Server
	repos string // bare repositories
	mu    sync.Mutex
	valid map[string]string // token -> login
	pulls []map[string]any
	revoked,
	refreshed int
	nextToken int
}

func newFakeGitHub(t *testing.T) *fakeGitHub {
	t.Helper()
	gitBin, err := exec.LookPath("git")
	if err != nil {
		t.Skip("git not installed")
	}
	f := &fakeGitHub{repos: t.TempDir(), valid: map[string]string{"pat-good": "ada"}}
	backend := &cgi.Handler{Path: gitBin, Args: []string{"http-backend"},
		Env: []string{"GIT_PROJECT_ROOT=" + f.repos, "GIT_HTTP_EXPORT_ALL=1", "REMOTE_USER=x"}}
	mux := http.NewServeMux()
	auth := func(r *http.Request) (string, bool) {
		f.mu.Lock()
		defer f.mu.Unlock()
		tok, _ := strings.CutPrefix(r.Header.Get("Authorization"), "Bearer ")
		login, ok := f.valid[tok]
		return login, ok
	}
	api := func(h func(w http.ResponseWriter, r *http.Request, login string)) http.HandlerFunc {
		return func(w http.ResponseWriter, r *http.Request) {
			login, ok := auth(r)
			if !ok {
				http.Error(w, `{"message":"Bad credentials"}`, 401)
				return
			}
			h(w, r, login)
		}
	}
	js := func(w http.ResponseWriter, code int, v any) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(code)
		json.NewEncoder(w).Encode(v)
	}
	repo := func(name string, push bool) map[string]any {
		return map[string]any{"full_name": name, "default_branch": "main", "private": true, "permissions": map[string]bool{"push": push}}
	}
	mux.HandleFunc("GET /api/user", api(func(w http.ResponseWriter, r *http.Request, login string) {
		js(w, 200, map[string]string{"login": login})
	}))
	mux.HandleFunc("GET /api/user/repos", api(func(w http.ResponseWriter, r *http.Request, _ string) {
		js(w, 200, []any{repo("acme/app", true), repo("other/secret", true)})
	}))
	mux.HandleFunc("GET /api/repos/{o}/{n}", api(func(w http.ResponseWriter, r *http.Request, _ string) {
		name := r.PathValue("o") + "/" + r.PathValue("n")
		if _, err := os.Stat(filepath.Join(f.repos, name+".git")); err != nil {
			js(w, 404, map[string]string{"message": "Not Found"})
			return
		}
		js(w, 200, repo(name, true))
	}))
	mux.HandleFunc("POST /api/repos/{o}/{n}/pulls", api(func(w http.ResponseWriter, r *http.Request, _ string) {
		var in map[string]any
		json.NewDecoder(r.Body).Decode(&in)
		f.mu.Lock()
		f.pulls = append(f.pulls, in)
		f.mu.Unlock()
		js(w, 201, map[string]any{"html_url": f.srv.URL + "/" + r.PathValue("o") + "/" + r.PathValue("n") + "/pull/1"})
	}))
	mux.HandleFunc("DELETE /api/applications/{id}/grant", func(w http.ResponseWriter, r *http.Request) {
		if id, secret, ok := r.BasicAuth(); !ok || id != "cid" || secret != "client-secret-value" {
			http.Error(w, "no", 401)
			return
		}
		f.mu.Lock()
		f.revoked++
		f.mu.Unlock()
		w.WriteHeader(204)
	})
	mux.HandleFunc("POST /login/oauth/access_token", func(w http.ResponseWriter, r *http.Request) {
		r.ParseForm()
		if r.Form.Get("client_secret") != "client-secret-value" {
			js(w, 401, map[string]string{"error": "bad_client"})
			return
		}
		switch r.Form.Get("grant_type") {
		case "authorization_code":
			if r.Form.Get("code") != "good-code" || r.Form.Get("code_verifier") == "" {
				js(w, 400, map[string]string{"error": "bad_verification_code"})
				return
			}
		case "refresh_token":
			if !strings.HasPrefix(r.Form.Get("refresh_token"), "refresh-") {
				js(w, 400, map[string]string{"error": "bad_refresh_token"})
				return
			}
			f.mu.Lock()
			f.refreshed++
			f.mu.Unlock()
		}
		f.mu.Lock()
		f.nextToken++
		tok := "oauth-" + string(rune('0'+f.nextToken))
		f.valid[tok] = "ada"
		f.mu.Unlock()
		js(w, 200, map[string]any{"access_token": tok, "refresh_token": "refresh-" + tok, "expires_in": 28800, "token_type": "bearer"})
	})
	mux.HandleFunc("/", func(w http.ResponseWriter, r *http.Request) {
		if !strings.Contains(r.URL.Path, ".git/") {
			http.NotFound(w, r)
			return
		}
		_, pw, _ := r.BasicAuth()
		f.mu.Lock()
		_, ok := f.valid[pw]
		f.mu.Unlock()
		if !ok {
			w.Header().Set("WWW-Authenticate", `Basic realm="git"`)
			http.Error(w, "auth", 401)
			return
		}
		backend.ServeHTTP(w, r)
	})
	f.srv = httptest.NewServer(mux)
	t.Cleanup(f.srv.Close)
	return f
}

// bare creates owner/name.git with a commit on main.
func (f *fakeGitHub) bare(t *testing.T, name string) {
	t.Helper()
	src := t.TempDir()
	git := func(dir string, args ...string) {
		t.Helper()
		cmd := exec.Command("git", args...)
		cmd.Dir = dir
		cmd.Env = append(os.Environ(), "GIT_AUTHOR_NAME=a", "GIT_AUTHOR_EMAIL=a@x", "GIT_COMMITTER_NAME=a", "GIT_COMMITTER_EMAIL=a@x", "GIT_CONFIG_NOSYSTEM=1")
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v %s", args, err, out)
		}
	}
	git(src, "init", "-q", "-b", "main")
	os.WriteFile(filepath.Join(src, "README.md"), []byte("app\n"), 0o644)
	git(src, "add", ".")
	git(src, "commit", "-q", "-m", "init")
	dst := filepath.Join(f.repos, name+".git")
	os.MkdirAll(filepath.Dir(dst), 0o755)
	git(f.repos, "clone", "-q", "--bare", src, dst)
	git(dst, "config", "http.receivepack", "true")
}

func (f *fakeGitHub) ref(t *testing.T, name, ref string) string {
	out, err := exec.Command("git", "--git-dir", filepath.Join(f.repos, name+".git"), "rev-parse", "--verify", "-q", ref).Output()
	if err != nil {
		return ""
	}
	return strings.TrimSpace(string(out))
}

func gitEnv(t *testing.T) (*env, *fakeGitHub) {
	t.Helper()
	f := newFakeGitHub(t)
	f.bare(t, "acme/app")
	e := setup(t)
	t.Setenv("TEST_GIT_SECRET", "client-secret-value")
	e.srvCfg.Server.PublicURL = e.srv.URL
	e.srvCfg.Git = config.Git{Enabled: true, Hosts: []config.GitHost{{Name: "gh", Type: "github", URL: f.srv.URL, APIURL: f.srv.URL + "/api",
		OAuth: config.GitOAuth{ClientID: "cid", ClientSecretEnv: "TEST_GIT_SECRET"}, AllowedRepos: []string{"acme/*"}}}}
	e.srvCfg.Git.BranchPrefix, e.srvCfg.Git.MaxRepoBytes, e.srvCfg.Git.Timeout = "harness/", 50<<20, time.Minute
	e.runner.Repo = e.server.prepareRepo
	return e, f
}

func TestGitSessions(t *testing.T) {
	e, f := gitEnv(t)
	ctx := context.Background()

	var hosts []gitHostView
	if c := e.call(t, "alice", "GET", "/v1/git/hosts", nil, &hosts); c != 200 || len(hosts) != 1 || hosts[0].Connected || !hosts[0].OAuth || !hosts[0].Tokens {
		t.Fatalf("hosts: %d %+v", c, hosts)
	}
	// The Git tools can be auto-approved: they're listed, and they ask.
	var pl struct{ Tools []toolInfo }
	e.call(t, "alice", "GET", "/v1/plugins", nil, &pl)
	asks := map[string]string{}
	for _, ti := range pl.Tools {
		asks[ti.Name] = ti.Decision
	}
	if asks[gitPushName] != "ask" || asks[gitPRName] != "ask" || asks[gitFetchName] == "" {
		t.Fatalf("plugins git tools: %v", asks)
	}
	var me map[string]any
	if e.call(t, "alice", "GET", "/v1/me", nil, &me); me["git"] != true {
		t.Fatalf("me.git: %v", me["git"])
	}
	// A session can't use a repository before the account is connected.
	if c := e.call(t, "alice", "POST", "/v1/sessions", map[string]any{"model": "fake", "repo": map[string]string{"host": "gh", "repo": "acme/app"}}, nil); c != 409 {
		t.Fatalf("unconnected: %d", c)
	}
	if c := e.call(t, "alice", "PUT", "/v1/git/hosts/gh/token", map[string]string{"token": "pat-bad"}, nil); c != 400 {
		t.Fatalf("bad token: %d", c)
	}
	if c := e.call(t, "alice", "PUT", "/v1/git/hosts/gh/token", map[string]string{"token": "pat-good"}, nil); c != 200 {
		t.Fatalf("token: %d", c)
	}
	var repos []map[string]any
	if c := e.call(t, "alice", "GET", "/v1/git/hosts/gh/repos", nil, &repos); c != 200 || len(repos) != 1 || repos[0]["name"] != "acme/app" {
		t.Fatalf("repos (allowed_repos filters other/secret): %d %v", c, repos)
	}
	for repo, want := range map[string]int{"other/secret": 403, "acme/missing": 404, "../etc": 400, "acme/app/x": 400} {
		if c := e.call(t, "alice", "POST", "/v1/sessions", map[string]any{"model": "fake", "repo": map[string]string{"host": "gh", "repo": repo}}, nil); c != want {
			t.Errorf("repo %s: %d, want %d", repo, c, want)
		}
	}
	if c := e.call(t, "alice", "POST", "/v1/sessions", map[string]any{"model": "fake", "repo": map[string]string{"host": "gh", "repo": "acme/app", "branch": "a..b"}}, nil); c != 400 {
		t.Fatalf("bad branch: %d", c)
	}

	var sess struct {
		store.Session
		Repo *repoView `json:"repo"`
	}
	if c := e.call(t, "alice", "POST", "/v1/sessions", map[string]any{"model": "fake", "repo": map[string]string{"host": "gh", "repo": "acme/app"},
		"config": map[string]any{"auto_approve": []string{"bash", "create_pull_request"}}}, &sess); c != 201 {
		t.Fatalf("create: %d", c)
	}
	if sess.Repo == nil || sess.Repo.State != store.RepoPending || sess.Repo.BaseBranch != "main" || sess.Repo.URL != f.srv.URL+"/acme/app" {
		t.Fatalf("repo: %+v", sess.Repo)
	}

	e.model.steps = []llm.Message{
		toolUse("t1", "bash", `{"command":"cat README.md && echo feature > feature.txt && git add . && git commit -qm 'add feature' && git log --oneline | wc -l"}`),
		toolUse("t2", "git_push", `{"branch":"feature"}`), // asks: not auto-approved
		toolUse("t3", "create_pull_request", `{"title":"Add feature","body":"Adds feature.txt"}`),
		toolUse("t4", "git_fetch", `{}`),
		llm.TextMessage(llm.RoleAssistant, "done"),
	}
	if c := e.call(t, "alice", "POST", "/v1/sessions/"+sess.ID+"/messages", map[string]string{"text": "add a feature"}, nil); c != 202 {
		t.Fatalf("run: %d", c)
	}
	ev := waitFor(t, e, sess.ID, agent.EvApprovalRequest, 0)
	var ar struct {
		ApprovalID string `json:"approval_id"`
		Subject    string `json:"subject"`
	}
	json.Unmarshal(ev.Data, &ar)
	if !strings.Contains(string(ev.Data), "acme/app → harness/feature") {
		t.Fatalf("approval doesn't say where it pushes: %s", ev.Data)
	}
	if c := e.call(t, "alice", "POST", "/v1/approvals/"+ar.ApprovalID, map[string]string{"decision": "approve"}, nil); c != 200 {
		t.Fatalf("approve: %d", c)
	}
	waitFor(t, e, sess.ID, agent.EvRunFinished, 0)

	var evs []store.Event
	e.call(t, "alice", "GET", "/v1/sessions/"+sess.ID+"/events?after=0", nil, &evs)
	results := map[string]string{}
	for _, ev := range evs {
		if ev.Type == agent.EvToolResult {
			var v struct {
				Tool    string `json:"tool"`
				Output  string `json:"output"`
				IsError bool   `json:"is_error"`
			}
			json.Unmarshal(ev.Data, &v)
			if v.IsError {
				t.Errorf("%s failed: %s", v.Tool, v.Output)
			}
			results[v.Tool] = v.Output
		}
	}
	if !strings.Contains(results["bash"], "app") || !strings.Contains(results["bash"], "2") {
		t.Fatalf("bash in the clone: %q", results["bash"])
	}
	pushed := f.ref(t, "acme/app", "refs/heads/harness/feature")
	if pushed == "" || !strings.Contains(results["git_push"], pushed[:12]) {
		t.Fatalf("push: %q, remote %s", results["git_push"], pushed)
	}
	if f.ref(t, "acme/app", "refs/heads/main") == pushed {
		t.Fatal("pushed to main")
	}
	if len(f.pulls) != 1 || f.pulls[0]["head"] != "harness/feature" || f.pulls[0]["base"] != "main" || f.pulls[0]["title"] != "Add feature" {
		t.Fatalf("pull request: %+v", f.pulls)
	}
	var got struct {
		Repo *repoView `json:"repo"`
	}
	e.call(t, "alice", "GET", "/v1/sessions/"+sess.ID, nil, &got)
	if got.Repo == nil || got.Repo.State != store.RepoReady || got.Repo.Branch != "harness/feature" || got.Repo.Pushed != pushed ||
		!strings.HasSuffix(got.Repo.PRURL, "/acme/app/pull/1") || got.Repo.BranchURL == "" {
		t.Fatalf("session repo: %+v", got.Repo)
	}
	// The token is nowhere in the workspace.
	ws := filepath.Join(e.ws, sess.ID)
	filepath.Walk(ws, func(p string, fi os.FileInfo, err error) error {
		if err == nil && fi.Mode().IsRegular() {
			if b, _ := os.ReadFile(p); strings.Contains(string(b), "pat-good") {
				t.Errorf("token in %s", p)
			}
		}
		return nil
	})

	// A second run pushes to the same branch; a new branch name is ignored.
	e.model.steps = []llm.Message{
		toolUse("u1", "bash", `{"command":"echo more >> feature.txt && git commit -qam more"}`),
		toolUse("u2", "git_push", `{"branch":"other"}`),
		llm.TextMessage(llm.RoleAssistant, "done"),
	}
	e.model.calls = 0
	seq, _ := e.st.LastEventSeq(ctx, sess.ID)
	e.call(t, "alice", "POST", "/v1/sessions/"+sess.ID+"/messages", map[string]string{"text": "more"}, nil)
	ev = waitFor(t, e, sess.ID, agent.EvApprovalRequest, seq)
	json.Unmarshal(ev.Data, &ar)
	e.call(t, "alice", "POST", "/v1/approvals/"+ar.ApprovalID, map[string]string{"decision": "approve"}, nil)
	waitFor(t, e, sess.ID, agent.EvRunFinished, seq)
	if p2 := f.ref(t, "acme/app", "refs/heads/harness/feature"); p2 == pushed || p2 == "" || f.ref(t, "acme/app", "refs/heads/harness/other") != "" {
		t.Fatalf("second push: %s (was %s)", p2, pushed)
	}

	audit, _ := e.st.ListAudit(ctx, 200)
	seen := map[string]bool{}
	for _, a := range audit {
		seen[a.Action] = true
		if strings.Contains(string(a.Detail), "pat-good") {
			t.Errorf("token in audit %s", a.Action)
		}
	}
	for _, want := range []string{"git.connect", "git.clone", "git.push", "git.pull_request"} {
		if !seen[want] {
			t.Errorf("no %s audit", want)
		}
	}

	// Bob can't use Alice's account, and a project carries a default repo.
	if c := e.call(t, "bob", "POST", "/v1/sessions", map[string]any{"model": "fake", "repo": map[string]string{"host": "gh", "repo": "acme/app"}}, nil); c != 409 {
		t.Fatalf("bob without an account: %d", c)
	}
	var proj store.Project
	if c := e.call(t, "alice", "POST", "/v1/projects", map[string]any{"name": "App", "config": map[string]any{"repo": map[string]string{"host": "gh", "repo": "acme/app.git"}}}, &proj); c != 201 || proj.Config.Repo == nil || proj.Config.Repo.Repo != "acme/app" {
		t.Fatalf("project: %d %+v", c, proj.Config.Repo)
	}
	if c := e.call(t, "alice", "POST", "/v1/projects", map[string]any{"name": "Bad", "config": map[string]any{"repo": map[string]string{"host": "gh", "repo": "other/secret"}}}, nil); c != 400 {
		t.Fatalf("project with a disallowed repo: %d", c)
	}
	var ps struct {
		Repo *repoView `json:"repo"`
	}
	if c := e.call(t, "alice", "POST", "/v1/sessions", map[string]any{"model": "fake", "project_id": proj.ID}, &ps); c != 201 || ps.Repo == nil || ps.Repo.Repo != "acme/app" {
		t.Fatalf("project session: %d %+v", c, ps.Repo)
	}
}

func TestGitOAuthConnect(t *testing.T) {
	e, f := gitEnv(t)
	ctx := context.Background()
	var start struct {
		URL string `json:"url"`
	}
	req, _ := http.NewRequest("POST", e.srv.URL+"/v1/git/hosts/gh/connect", nil)
	req.Header.Set("Authorization", "Bearer "+e.toks["alice"])
	res, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	json.NewDecoder(res.Body).Decode(&start)
	res.Body.Close()
	var cookie *http.Cookie
	for _, c := range res.Cookies() {
		if c.Name == gitStateCookie {
			cookie = c
		}
	}
	u, _ := url.Parse(start.URL)
	q := u.Query()
	if res.StatusCode != 200 || cookie == nil || q.Get("state") != cookie.Value || q.Get("code_challenge_method") != "S256" ||
		q.Get("client_id") != "cid" || q.Get("redirect_uri") != e.srv.URL+"/auth/git/callback" || !strings.HasPrefix(start.URL, f.srv.URL+"/login/oauth/authorize") {
		t.Fatalf("connect: %d %s %+v", res.StatusCode, start.URL, cookie)
	}

	noRedirect := &http.Client{CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	callback := func(who, state, code string, withCookie bool) string {
		t.Helper()
		req, _ := http.NewRequest("GET", e.srv.URL+"/auth/git/callback?"+url.Values{"state": {state}, "code": {code}}.Encode(), nil)
		if who != "" {
			req.Header.Set("Authorization", "Bearer "+e.toks[who])
		}
		if withCookie {
			req.AddCookie(&http.Cookie{Name: gitStateCookie, Value: state})
		}
		res, err := noRedirect.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		res.Body.Close()
		return res.Header.Get("Location")
	}
	state := q.Get("state")
	if loc := callback("alice", state, "good-code", false); !strings.HasSuffix(loc, "result=browser") {
		t.Fatalf("no state cookie: %s", loc)
	}
	// Signed in as someone else: refused, and the state is spent.
	if loc := callback("bob", state, "good-code", true); !strings.HasSuffix(loc, "result=browser") {
		t.Fatalf("other user: %s", loc)
	}
	if loc := callback("alice", state, "good-code", true); !strings.HasSuffix(loc, "result=expired") {
		t.Fatalf("reused state: %s", loc)
	}
	// A fresh start completes.
	req, _ = http.NewRequest("POST", e.srv.URL+"/v1/git/hosts/gh/connect", nil)
	req.Header.Set("Authorization", "Bearer "+e.toks["alice"])
	res, _ = http.DefaultClient.Do(req)
	json.NewDecoder(res.Body).Decode(&start)
	res.Body.Close()
	u, _ = url.Parse(start.URL)
	if loc := callback("alice", u.Query().Get("state"), "good-code", true); !strings.HasSuffix(loc, "result=connected") {
		t.Fatalf("callback: %s", loc)
	}
	uid := e.userID(t, "alice")
	a, err := e.st.GetGitAccount(ctx, uid, "gh")
	if err != nil || a.Kind != store.GitOAuth || a.Login != "ada" || !strings.HasPrefix(a.Token, "oauth-") || a.RefreshToken == "" || a.ExpiresAt.IsZero() {
		t.Fatalf("account: %+v %v", a, err)
	}

	// An expiring token is refreshed on use.
	old := a.Token
	if _, err := e.st.UpdateGitTokens(ctx, a, a.Token, a.RefreshToken, time.Now().Add(time.Minute)); err != nil {
		t.Fatal(err)
	}
	if c := e.call(t, "alice", "GET", "/v1/git/hosts/gh/repos", nil, nil); c != 200 {
		t.Fatalf("repos after refresh: %d", c)
	}
	a, _ = e.st.GetGitAccount(ctx, uid, "gh")
	if f.refreshed != 1 || a.Token == old || time.Until(a.ExpiresAt) < time.Hour {
		t.Fatalf("refresh: %d %+v", f.refreshed, a)
	}

	// Disconnecting revokes the grant and forgets the token.
	if c := e.call(t, "alice", "DELETE", "/v1/git/hosts/gh", nil, nil); c != 204 || f.revoked != 1 {
		t.Fatalf("disconnect: %d revoked %d", c, f.revoked)
	}
	if _, err := e.st.GetGitAccount(ctx, uid, "gh"); err == nil {
		t.Fatal("account kept")
	}

	// Turned off: every Git route is gone.
	e.srvCfg.Git.Enabled = false
	if c := e.call(t, "alice", "GET", "/v1/git/hosts", nil, nil); c != 404 {
		t.Fatalf("off: %d", c)
	}
}

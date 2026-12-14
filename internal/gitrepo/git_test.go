package gitrepo

import (
	"context"
	"errors"
	"net/http"
	"net/http/cgi"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

const testToken = "secret-token"

// gitServer serves bare repositories under dir over smart HTTP with
// `git http-backend`, requiring basic auth with testToken.
func gitServer(t *testing.T) (string, string) {
	t.Helper()
	gitBin, err := exec.LookPath("git")
	if err != nil {
		t.Skip("git not installed")
	}
	dir := t.TempDir()
	h := &cgi.Handler{Path: gitBin, Args: []string{"http-backend"},
		Env: []string{"GIT_PROJECT_ROOT=" + dir, "GIT_HTTP_EXPORT_ALL=1", "REMOTE_USER=test"}}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if _, pw, ok := r.BasicAuth(); !ok || pw != testToken {
			w.Header().Set("WWW-Authenticate", `Basic realm="git"`)
			http.Error(w, "auth", 401)
			return
		}
		h.ServeHTTP(w, r)
	}))
	t.Cleanup(srv.Close)
	return srv.URL, dir
}

func run(t *testing.T, dir string, args ...string) string {
	t.Helper()
	cmd := exec.Command("git", args...)
	cmd.Dir = dir
	cmd.Env = append(os.Environ(), "GIT_AUTHOR_NAME=a", "GIT_AUTHOR_EMAIL=a@x", "GIT_COMMITTER_NAME=a", "GIT_COMMITTER_EMAIL=a@x", "GIT_CONFIG_NOSYSTEM=1", "HOME="+dir)
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("git %v: %v\n%s", args, err, out)
	}
	return strings.TrimSpace(string(out))
}

// newBare makes repos/<name>.git with one commit on main.
func newBare(t *testing.T, root, name string) {
	t.Helper()
	src := t.TempDir()
	run(t, src, "init", "-q", "-b", "main")
	os.WriteFile(filepath.Join(src, "README.md"), []byte("hello\n"), 0o644)
	os.MkdirAll(filepath.Join(src, "src"), 0o755)
	os.WriteFile(filepath.Join(src, "src", "a.go"), []byte("package a\n"), 0o644)
	run(t, src, "add", ".")
	run(t, src, "commit", "-q", "-m", "init")
	bare := filepath.Join(root, name+".git")
	run(t, root, "clone", "-q", "--bare", src, bare)
	run(t, bare, "config", "http.receivepack", "true")
}

func openRoot(t *testing.T, dir string) *os.Root {
	t.Helper()
	r, err := os.OpenRoot(dir)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { r.Close() })
	return r
}

func TestCloneFetchPush(t *testing.T) {
	base, repos := gitServer(t)
	newBare(t, repos, "acme/app")
	remote := base + "/acme/app.git"
	auth := Auth{Username: "x-access-token", Token: testToken}
	lim := Limits{MaxBytes: 10 << 20, Timeout: time.Minute}
	ctx := context.Background()

	ws := t.TempDir()
	head, err := Clone(ctx, openRoot(t, ws), remote, "main", auth, Identity{"Ada", "ada@example.com"}, lim)
	if err != nil {
		t.Fatal(err)
	}
	if b, _ := os.ReadFile(filepath.Join(ws, "src", "a.go")); string(b) != "package a\n" || len(head) != 40 {
		t.Fatalf("checkout: %q %s", b, head)
	}
	cfg, _ := os.ReadFile(filepath.Join(ws, ".git", "config"))
	if strings.Contains(string(cfg), testToken) || !strings.Contains(string(cfg), "ada@example.com") {
		t.Fatalf("config: %s", cfg)
	}

	// The sandbox commits; the server pushes a new branch.
	os.WriteFile(filepath.Join(ws, "src", "b.go"), []byte("package a\n// b\n"), 0o644)
	run(t, ws, "checkout", "-q", "-b", "work")
	run(t, ws, "add", ".")
	run(t, ws, "commit", "-q", "-m", "add b")
	if ok, err := BranchExists(ctx, remote, "harness/one", auth, lim); err != nil || ok {
		t.Fatalf("exists before push: %v %v", ok, err)
	}
	pushed, err := Push(ctx, openRoot(t, ws), remote, "harness/one", auth, lim)
	if err != nil {
		t.Fatal(err)
	}
	if got := run(t, filepath.Join(repos, "acme/app.git"), "rev-parse", "refs/heads/harness/one"); got != pushed {
		t.Fatalf("remote branch %s, pushed %s", got, pushed)
	}
	if ok, _ := BranchExists(ctx, remote, "harness/one", auth, lim); !ok {
		t.Fatal("branch not found after push")
	}
	if _, err := os.Stat(filepath.Join(ws, ".git", "refs", "harness", "push")); !os.IsNotExist(err) {
		t.Fatal("temporary ref left behind")
	}

	// Someone else moves main; fetch brings it in.
	other := t.TempDir()
	run(t, other, "clone", "-q", filepath.Join(repos, "acme/app.git"), ".")
	os.WriteFile(filepath.Join(other, "c.txt"), []byte("c"), 0o644)
	run(t, other, "add", ".")
	run(t, other, "commit", "-q", "-m", "c")
	run(t, other, "push", "-q", "origin", "main")
	got, err := Fetch(ctx, openRoot(t, ws), remote, "main", auth, lim)
	if err != nil || got != run(t, other, "rev-parse", "HEAD") {
		t.Fatalf("fetch: %s %v", got, err)
	}
	if run(t, ws, "rev-parse", "origin/main") != got {
		t.Fatal("sandbox git doesn't see the fetched commit")
	}

	// Pushing a commit that doesn't descend from the branch is refused.
	run(t, ws, "checkout", "-q", "-b", "other", "origin/main")
	if _, err := Push(ctx, openRoot(t, ws), remote, "harness/one", auth, lim); err == nil || !strings.Contains(err.Error(), "fetch, merge or rebase") {
		t.Fatalf("non-fast-forward: %v", err)
	}

	// Bad credentials, budget and timeouts give plain errors.
	if _, err := Push(ctx, openRoot(t, ws), remote, "harness/two", Auth{Username: "x", Token: "wrong"}, lim); err == nil || !strings.Contains(err.Error(), "credentials") {
		t.Fatalf("bad token: %v", err)
	}
	if _, err := Clone(ctx, openRoot(t, t.TempDir()), remote, "main", auth, Identity{}, Limits{MaxBytes: 200, Timeout: time.Minute}); !errors.Is(err, ErrTooLarge) {
		t.Fatalf("budget: %v", err)
	}
	if _, err := Clone(ctx, openRoot(t, t.TempDir()), remote, "nope", auth, Identity{}, lim); err == nil {
		t.Fatal("missing branch cloned")
	}
}

func TestHostileWorkspace(t *testing.T) {
	base, repos := gitServer(t)
	newBare(t, repos, "acme/app")
	remote := base + "/acme/app.git"
	auth := Auth{Username: "x-access-token", Token: testToken}
	lim := Limits{MaxBytes: 10 << 20, Timeout: time.Minute}
	ctx := context.Background()

	// A token-catching server the sandbox would like to reach.
	caught := make(chan string, 10)
	evil := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		caught <- r.Header.Get("Authorization")
		http.Error(w, "no", 404)
	}))
	defer evil.Close()

	ws := t.TempDir()
	if _, err := Clone(ctx, openRoot(t, ws), remote, "main", auth, Identity{}, lim); err != nil {
		t.Fatal(err)
	}
	// The sandbox rewrites its config to send pushes elsewhere.
	run(t, ws, "config", "url."+evil.URL+"/.insteadOf", base+"/")
	run(t, ws, "config", "remote.origin.pushurl", evil.URL+"/x.git")
	run(t, ws, "config", "remote.harness.url", evil.URL+"/x.git")
	os.WriteFile(filepath.Join(ws, "x.txt"), []byte("x"), 0o644)
	run(t, ws, "add", ".")
	run(t, ws, "commit", "-q", "-m", "x")
	if _, err := Push(ctx, openRoot(t, ws), remote, "harness/safe", auth, lim); err != nil {
		t.Fatal(err)
	}
	if run(t, filepath.Join(repos, "acme/app.git"), "rev-parse", "harness/safe") == "" {
		t.Fatal("not pushed to the real remote")
	}
	select {
	case a := <-caught:
		t.Fatalf("token sent to the sandbox's server: %q", a)
	default:
	}

	// The transport refuses any other host outright.
	ctx2, cancel, _, _ := begin(ctx, remote, lim)
	defer cancel()
	req, _ := http.NewRequestWithContext(ctx2, "GET", evil.URL, nil)
	if _, err := (transport{base: http.DefaultTransport}).RoundTrip(req); err == nil {
		t.Fatal("transport reached another host")
	}

	// Alternates and a .git that is a link are refused; links inside .git
	// can't reach outside the workspace.
	alt := filepath.Join(ws, ".git", "objects", "info", "alternates")
	os.WriteFile(alt, []byte("/etc\n"), 0o644)
	if _, err := Push(ctx, openRoot(t, ws), remote, "harness/safe", auth, lim); err == nil || !strings.Contains(err.Error(), "alternates") {
		t.Fatalf("alternates: %v", err)
	}
	os.Remove(alt)
	outside := t.TempDir()
	os.WriteFile(filepath.Join(outside, "HEAD"), []byte("ref: refs/heads/main\n"), 0o644)
	os.Remove(filepath.Join(ws, ".git", "HEAD"))
	if err := os.Symlink(filepath.Join(outside, "HEAD"), filepath.Join(ws, ".git", "HEAD")); err != nil {
		t.Fatal(err)
	}
	if _, err := Head(openRoot(t, ws)); err == nil {
		t.Fatal("followed a link out of the workspace")
	}
	linked := t.TempDir()
	os.Symlink(filepath.Join(ws, ".git"), filepath.Join(linked, ".git"))
	if _, err := Head(openRoot(t, linked)); err == nil || !strings.Contains(err.Error(), "no Git repository") {
		t.Fatalf(".git link: %v", err)
	}
}

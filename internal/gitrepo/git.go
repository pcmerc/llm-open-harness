// Package gitrepo clones, fetches and pushes Git repositories for Code
// sessions, on the server, so the user's token never enters the sandbox.
//
// The workspace (and the .git in it) is written by the sandbox, so it is
// treated as hostile:
//   - every file is reached through an *os.Root (see rootFS);
//   - remotes are built from the server's own URL, never read from the
//     workspace's .git/config (no insteadOf, pushurl or credential
//     settings apply);
//   - each operation may only talk to its host, over http(s), within a
//     byte budget and a deadline; file, ssh and git transports are off;
//   - repositories with alternates are refused.
package gitrepo

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"strings"
	"sync"
	"time"

	"github.com/go-git/go-billy/v5"
	git "github.com/go-git/go-git/v5"
	gitconfig "github.com/go-git/go-git/v5/config"
	"github.com/go-git/go-git/v5/plumbing"
	"github.com/go-git/go-git/v5/plumbing/cache"
	"github.com/go-git/go-git/v5/plumbing/transport/client"
	githttp "github.com/go-git/go-git/v5/plumbing/transport/http"
	"github.com/go-git/go-git/v5/storage/filesystem"
	"github.com/go-git/go-git/v5/storage/memory"
)

// Auth is how the server signs in to the Git host.
type Auth struct {
	Username string // x-access-token (GitHub), oauth2 (GitLab)
	Token    string
}

func (a Auth) basic() *githttp.BasicAuth {
	if a.Token == "" {
		return nil
	}
	return &githttp.BasicAuth{Username: a.Username, Password: a.Token}
}

// Limits bound one operation.
type Limits struct {
	MaxBytes int64
	Timeout  time.Duration
}

// Identity is written to the clone's config, so commits made in the
// sandbox name the user.
type Identity struct{ Name, Email string }

// ErrTooLarge is returned when an operation passes Limits.MaxBytes.
var ErrTooLarge = errors.New("repository transfer exceeds git.max_repo_bytes")

// ---------- transport ----------

type opKey struct{}

// op is the budget and allowed host of one operation, carried in the
// request context to the shared transport.
type op struct {
	scheme, host string
	max          int64
	mu           sync.Mutex
	n            int64
}

// over reports whether the operation ran past its budget.
func (o *op) over() bool {
	o.mu.Lock()
	defer o.mu.Unlock()
	return o.max > 0 && o.n > o.max
}

// fail explains err, as ErrTooLarge when the budget was what stopped it
// (go-git flattens transport errors into text).
func (o *op) fail(err error) error {
	if o.over() {
		return ErrTooLarge
	}
	return describe(err)
}

func (o *op) add(n int) error {
	o.mu.Lock()
	defer o.mu.Unlock()
	o.n += int64(n)
	if o.max > 0 && o.n > o.max {
		return ErrTooLarge
	}
	return nil
}

type countReader struct {
	io.ReadCloser
	o *op
}

func (c *countReader) Read(p []byte) (int, error) {
	n, err := c.ReadCloser.Read(p)
	if n > 0 {
		if e := c.o.add(n); e != nil {
			return n, e
		}
	}
	return n, err
}

// transport refuses any request outside its operation's host and counts
// bytes both ways.
type transport struct{ base http.RoundTripper }

func (t transport) RoundTrip(req *http.Request) (*http.Response, error) {
	o, _ := req.Context().Value(opKey{}).(*op)
	if o == nil {
		return nil, errors.New("gitrepo: request outside an operation")
	}
	if req.URL.Scheme != o.scheme || req.URL.Host != o.host {
		return nil, fmt.Errorf("gitrepo: refusing request to %s://%s", req.URL.Scheme, req.URL.Host)
	}
	if req.Body != nil {
		req.Body = &countReader{ReadCloser: req.Body, o: o}
	}
	res, err := t.base.RoundTrip(req)
	if err != nil {
		return nil, err
	}
	res.Body = &countReader{ReadCloser: res.Body, o: o}
	return res, nil
}

var installOnce sync.Once

// install routes go-git's http(s) through the guarded transport and
// removes the file, ssh and git transports.
func install() {
	installOnce.Do(func() {
		base := http.DefaultTransport.(*http.Transport).Clone()
		hc := &http.Client{
			Transport: transport{base: base},
			CheckRedirect: func(req *http.Request, via []*http.Request) error {
				if len(via) >= 5 {
					return errors.New("too many redirects")
				}
				return nil // the transport refuses other hosts
			},
		}
		c := githttp.NewClient(hc)
		client.InstallProtocol("https", c)
		client.InstallProtocol("http", c)
		for _, s := range []string{"file", "ssh", "git"} {
			client.InstallProtocol(s, nil)
		}
	})
}

// begin starts an operation on remote: a deadline and a budget.
func begin(ctx context.Context, remote string, lim Limits) (context.Context, context.CancelFunc, *op, error) {
	install()
	u, err := url.Parse(remote)
	if err != nil || (u.Scheme != "https" && u.Scheme != "http") || u.Host == "" || u.User != nil {
		return nil, nil, nil, fmt.Errorf("gitrepo: bad remote URL")
	}
	o := &op{scheme: u.Scheme, host: u.Host, max: lim.MaxBytes}
	ctx = context.WithValue(ctx, opKey{}, o)
	if lim.Timeout > 0 {
		c, cancel := context.WithTimeout(ctx, lim.Timeout)
		return c, cancel, o, nil
	}
	c, cancel := context.WithCancel(ctx)
	return c, cancel, o, nil
}

// ---------- repository access ----------

// open opens the repository in a workspace root, refusing a .git that
// isn't a plain directory and alternates (which reach other object
// stores).
func open(ws *os.Root) (*git.Repository, *filesystem.Storage, error) {
	fi, err := ws.Lstat(".git")
	if err != nil || !fi.IsDir() {
		return nil, nil, errors.New("the workspace has no Git repository (.git)")
	}
	if _, err := ws.Lstat(".git/objects/info/alternates"); err == nil {
		return nil, nil, errors.New("repositories with alternates are not supported")
	}
	wt := newRootFS(ws)
	dot, _ := wt.Chroot(".git")
	st := filesystem.NewStorageWithOptions(dot, cache.NewObjectLRUDefault(), filesystem.Options{AlternatesFS: emptyFS(dot)})
	repo, err := git.Open(st, wt)
	if err != nil {
		return nil, nil, fmt.Errorf("open repository: %w", err)
	}
	return repo, st, nil
}

// emptyFS confines alternates to the .git itself (they are refused
// anyway).
func emptyFS(dot billy.Filesystem) billy.Filesystem { return dot }

// Clone clones branch of remote into dst, an empty directory, and writes
// the identity and the remote "origin" (without credentials) to its
// config. It returns the commit checked out.
func Clone(ctx context.Context, dst *os.Root, remote, branch string, auth Auth, id Identity, lim Limits) (string, error) {
	ctx, cancel, o, err := begin(ctx, remote, lim)
	if err != nil {
		return "", err
	}
	defer cancel()
	wt := newRootFS(dst)
	dot, _ := wt.Chroot(".git")
	st := filesystem.NewStorage(dot, cache.NewObjectLRUDefault())
	repo, err := git.CloneContext(ctx, st, wt, &git.CloneOptions{
		URL:           remote,
		Auth:          auth.basic(),
		ReferenceName: plumbing.NewBranchReferenceName(branch),
		SingleBranch:  true,
		Tags:          git.NoTags,
	})
	if err != nil {
		return "", o.fail(err)
	}
	cfg, err := repo.Config()
	if err != nil {
		return "", err
	}
	cfg.User.Name, cfg.User.Email = id.Name, id.Email
	if err := repo.SetConfig(cfg); err != nil {
		return "", err
	}
	head, err := repo.Head()
	if err != nil {
		return "", err
	}
	return head.Hash().String(), nil
}

// remote returns a remote that exists only in memory, so nothing in the
// workspace's config can change where it points.
func remoteFor(st *filesystem.Storage, url string) *git.Remote {
	return git.NewRemote(st, &gitconfig.RemoteConfig{Name: "harness", URLs: []string{url}})
}

// BranchExists reports whether branch exists on remote.
func BranchExists(ctx context.Context, remote, branch string, auth Auth, lim Limits) (bool, error) {
	ctx, cancel, o, err := begin(ctx, remote, lim)
	if err != nil {
		return false, err
	}
	defer cancel()
	r := git.NewRemote(memory.NewStorage(), &gitconfig.RemoteConfig{Name: "harness", URLs: []string{remote}})
	refs, err := r.ListContext(ctx, &git.ListOptions{Auth: auth.basic()})
	if err != nil {
		return false, o.fail(err)
	}
	want := plumbing.NewBranchReferenceName(branch)
	for _, ref := range refs {
		if ref.Name() == want {
			return true, nil
		}
	}
	return false, nil
}

// Head returns the commit checked out in the workspace.
func Head(ws *os.Root) (string, error) {
	repo, _, err := open(ws)
	if err != nil {
		return "", err
	}
	h, err := repo.Head()
	if err != nil {
		return "", errors.New("nothing is committed yet")
	}
	return h.Hash().String(), nil
}

// Push pushes the workspace's HEAD commit to branch on remote, fast
// forward only. It returns the commit pushed.
func Push(ctx context.Context, ws *os.Root, remote, branch string, auth Auth, lim Limits) (string, error) {
	repo, st, err := open(ws)
	if err != nil {
		return "", err
	}
	h, err := repo.Head()
	if err != nil {
		return "", errors.New("nothing is committed yet: commit your changes with git first")
	}
	ctx, cancel, o, err := begin(ctx, remote, lim)
	if err != nil {
		return "", err
	}
	defer cancel()
	// Push a ref of our own, so HEAD may be a branch of any name or
	// detached.
	tmp := plumbing.ReferenceName("refs/harness/push")
	if err := st.SetReference(plumbing.NewHashReference(tmp, h.Hash())); err != nil {
		return "", err
	}
	defer st.RemoveReference(tmp)
	spec := gitconfig.RefSpec(string(tmp) + ":" + string(plumbing.NewBranchReferenceName(branch)))
	err = remoteFor(st, remote).PushContext(ctx, &git.PushOptions{RemoteName: "harness", RefSpecs: []gitconfig.RefSpec{spec}, Auth: auth.basic()})
	if err != nil && !errors.Is(err, git.NoErrAlreadyUpToDate) {
		return "", o.fail(err)
	}
	return h.Hash().String(), nil
}

// Fetch fetches branch from remote into refs/remotes/origin/<branch> of
// the workspace repository, so the agent can merge or rebase in the
// sandbox. It returns the fetched commit.
func Fetch(ctx context.Context, ws *os.Root, remote, branch string, auth Auth, lim Limits) (string, error) {
	repo, st, err := open(ws)
	if err != nil {
		return "", err
	}
	ctx, cancel, o, err := begin(ctx, remote, lim)
	if err != nil {
		return "", err
	}
	defer cancel()
	dst := plumbing.NewRemoteReferenceName("origin", branch)
	spec := gitconfig.RefSpec("+" + string(plumbing.NewBranchReferenceName(branch)) + ":" + string(dst))
	err = remoteFor(st, remote).FetchContext(ctx, &git.FetchOptions{RemoteName: "harness", RefSpecs: []gitconfig.RefSpec{spec}, Auth: auth.basic(), Tags: git.NoTags})
	if err != nil && !errors.Is(err, git.NoErrAlreadyUpToDate) {
		return "", o.fail(err)
	}
	ref, err := repo.Reference(dst, true)
	if err != nil {
		return "", err
	}
	return ref.Hash().String(), nil
}

// describe turns transport errors into messages fit for the agent and
// the user, without URLs or credentials.
func describe(err error) error {
	switch {
	case errors.Is(err, ErrTooLarge):
		return ErrTooLarge
	case errors.Is(err, context.DeadlineExceeded):
		return errors.New("timed out (git.timeout)")
	case errors.Is(err, git.ErrNonFastForwardUpdate) || strings.Contains(err.Error(), "non-fast-forward"):
		return errors.New("the branch on the server has commits the workspace lacks: fetch, merge or rebase, then push again")
	}
	msg := err.Error()
	switch {
	case strings.Contains(msg, "authentication required"), strings.Contains(msg, "authorization failed"):
		return errors.New("the Git host refused the credentials: reconnect your account")
	case strings.Contains(msg, "repository not found"):
		return errors.New("repository not found, or your account can't reach it")
	case strings.Contains(msg, "couldn't find remote ref"), strings.Contains(msg, "reference not found"):
		return errors.New("branch not found")
	}
	// Strip anything URL-shaped.
	if i := strings.Index(msg, "http"); i >= 0 {
		msg = msg[:i] + "…"
	}
	return errors.New(msg)
}

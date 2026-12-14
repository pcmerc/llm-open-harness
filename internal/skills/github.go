package skills

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"regexp"
	"strings"
	"time"
)

// Repo is a GitHub repository folder at a pinned commit.
type Repo struct {
	Owner  string `json:"owner"`
	Name   string `json:"repo"`
	Commit string `json:"commit"`
	// Path is a folder in the repository ("" for all of it).
	Path string `json:"path,omitempty"`
}

// String names the source, e.g. github.com/o/r@<commit>:skills.
func (r Repo) String() string {
	s := "github.com/" + r.Owner + "/" + r.Name + "@" + r.Commit
	if r.Path != "" {
		s += ":" + r.Path
	}
	return s
}

var (
	ownerRe  = regexp.MustCompile(`^[A-Za-z0-9](?:[A-Za-z0-9-]{0,38})$`)
	repoRe   = regexp.MustCompile(`^[A-Za-z0-9._-]{1,100}$`)
	commitRe = regexp.MustCompile(`^(?:[0-9a-f]{40}|[0-9a-f]{64})$`)
)

// ParseRepo checks a repository ("owner/name" or its github.com URL), a
// full commit id and an optional folder. Branches and tags are refused:
// they can move, and an install must be exactly what was reviewed.
func ParseRepo(repo, commit, dir string) (Repo, error) {
	repo = strings.TrimSpace(repo)
	if rest, ok := strings.CutPrefix(repo, "https://github.com/"); ok {
		repo = rest
	} else if rest, ok := strings.CutPrefix(repo, "github.com/"); ok {
		repo = rest
	}
	repo = strings.TrimSuffix(strings.TrimSuffix(repo, "/"), ".git")
	owner, name, ok := strings.Cut(repo, "/")
	if !ok || !ownerRe.MatchString(owner) || !repoRe.MatchString(name) || name == "." || name == ".." {
		return Repo{}, errors.New("repository must be owner/name or https://github.com/owner/name")
	}
	commit = strings.ToLower(strings.TrimSpace(commit))
	if !commitRe.MatchString(commit) {
		return Repo{}, errors.New("commit must be a full commit id (40 hex characters), not a branch or tag")
	}
	dir = strings.Trim(strings.TrimSpace(dir), "/")
	if dir != "" {
		cd, err := CleanPath(dir)
		if err != nil {
			return Repo{}, errors.New("path must be a folder in the repository")
		}
		dir = cd
	}
	return Repo{Owner: owner, Name: name, Commit: commit, Path: dir}, nil
}

// GitHub downloads repository archives.
type GitHub struct {
	// APIBase is https://api.github.com unless set (tests).
	APIBase string
	// Token, when set, is sent to the API (private repositories, rate
	// limits). It is never sent anywhere else.
	Token     string
	Limits    TarLimits
	Client    *http.Client
	UserAgent string
}

// archiveHosts are where the API may redirect a download.
var archiveHosts = map[string]bool{"codeload.github.com": true}

func (g *GitHub) client() *http.Client {
	base := g.Client
	if base == nil {
		base = &http.Client{Transport: &http.Transport{Proxy: http.ProxyFromEnvironment, TLSHandshakeTimeout: 15 * time.Second,
			ResponseHeaderTimeout: 60 * time.Second}}
	}
	apiHost := ""
	if u, err := url.Parse(g.apiBase()); err == nil {
		apiHost = u.Host
	}
	c := *base
	c.CheckRedirect = func(req *http.Request, via []*http.Request) error {
		if len(via) >= 3 {
			return errors.New("too many redirects")
		}
		if req.URL.Host == apiHost && req.URL.Scheme == via[0].URL.Scheme {
			return nil
		}
		if req.URL.Scheme != "https" || !archiveHosts[req.URL.Host] {
			return fmt.Errorf("refusing a redirect to %s", req.URL.Host)
		}
		// The token is for the API only.
		req.Header.Del("Authorization")
		return nil
	}
	return &c
}

func (g *GitHub) apiBase() string {
	if g.APIBase != "" {
		return strings.TrimSuffix(g.APIBase, "/")
	}
	return "https://api.github.com"
}

// Fetch downloads the repository at its commit and reads the skills in
// its folder, each checked against lim.
func (g *GitHub) Fetch(ctx context.Context, r Repo, lim Limits) ([]*Import, error) {
	u := g.apiBase() + "/repos/" + url.PathEscape(r.Owner) + "/" + url.PathEscape(r.Name) + "/tarball/" + r.Commit
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u, nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("Accept", "application/vnd.github+json")
	ua := g.UserAgent
	if ua == "" {
		ua = "llm-open-harness"
	}
	req.Header.Set("User-Agent", ua)
	if g.Token != "" {
		req.Header.Set("Authorization", "Bearer "+g.Token)
	}
	resp, err := g.client().Do(req)
	if err != nil {
		var ue *url.Error
		if errors.As(err, &ue) {
			err = ue.Err
		}
		return nil, fmt.Errorf("download failed: %v", err)
	}
	defer resp.Body.Close()
	switch {
	case resp.StatusCode == http.StatusNotFound:
		return nil, errors.New("repository or commit not found (private repositories need skills.github.token_env)")
	case resp.StatusCode == http.StatusForbidden || resp.StatusCode == http.StatusTooManyRequests:
		return nil, fmt.Errorf("GitHub refused the download (HTTP %d); try again later or set skills.github.token_env", resp.StatusCode)
	case resp.StatusCode != http.StatusOK:
		return nil, fmt.Errorf("GitHub answered HTTP %d", resp.StatusCode)
	}
	if resp.ContentLength > g.Limits.MaxBytes {
		return nil, fmt.Errorf("the archive is larger than %d bytes", g.Limits.MaxBytes)
	}
	return FromTarGz(resp.Body, r.Path, g.Limits, lim)
}

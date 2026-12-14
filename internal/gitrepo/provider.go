package gitrepo

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"regexp"
	"strings"
	"time"
	"unicode"

	"golang.org/x/oauth2"

	"github.com/pcmerc/llm-open-harness/internal/config"
)

// Provider talks to one GitHub or GitLab server's REST API and OAuth
// endpoints, and only to them.
type Provider struct {
	Host config.GitHost
	hc   *http.Client
}

// Errors from the host's API.
var (
	ErrUnauthorized = errors.New("the Git host refused the credentials: reconnect your account")
	ErrNotFound     = errors.New("not found, or your account can't reach it")
)

// NewProvider returns a client for h. base is the transport to use (nil:
// the default).
func NewProvider(h config.GitHost, base http.RoundTripper) *Provider {
	if base == nil {
		base = http.DefaultTransport
	}
	allowed := map[string]bool{}
	for _, raw := range []string{h.URL, h.APIURL} {
		if u, err := url.Parse(raw); err == nil {
			allowed[u.Scheme+"://"+u.Host] = true
		}
	}
	hc := &http.Client{
		Timeout:   30 * time.Second,
		Transport: pinned{base: base, allowed: allowed},
		CheckRedirect: func(req *http.Request, via []*http.Request) error {
			if len(via) >= 3 {
				return errors.New("too many redirects")
			}
			return nil // pinned refuses other hosts
		},
	}
	return &Provider{Host: h, hc: hc}
}

// pinned refuses requests to any host but the configured ones.
type pinned struct {
	base    http.RoundTripper
	allowed map[string]bool
}

func (p pinned) RoundTrip(req *http.Request) (*http.Response, error) {
	if !p.allowed[req.URL.Scheme+"://"+req.URL.Host] {
		return nil, fmt.Errorf("gitrepo: refusing request to %s", req.URL.Host)
	}
	return p.base.RoundTrip(req)
}

// HTTPClient is the pinned client, for the OAuth exchange.
func (p *Provider) HTTPClient() *http.Client { return p.hc }

// GitAuth is how git operations sign in with token.
func (p *Provider) GitAuth(token string) Auth {
	if p.Host.Type == "gitlab" {
		return Auth{Username: "oauth2", Token: token}
	}
	return Auth{Username: "x-access-token", Token: token}
}

// CloneURL is the HTTPS address of repo.
func (p *Provider) CloneURL(repo string) string { return p.Host.URL + "/" + repo + ".git" }

// WebURL is the web page of repo, or of a branch of it.
func (p *Provider) WebURL(repo, branch string) string {
	u := p.Host.URL + "/" + repo
	if branch == "" {
		return u
	}
	if p.Host.Type == "gitlab" {
		return u + "/-/tree/" + escapePath(branch)
	}
	return u + "/tree/" + escapePath(branch)
}

func escapePath(s string) string {
	parts := strings.Split(s, "/")
	for i, p := range parts {
		parts[i] = url.PathEscape(p)
	}
	return strings.Join(parts, "/")
}

// OAuth returns the OAuth configuration for connecting accounts.
func (p *Provider) OAuth(redirect string) *oauth2.Config {
	c := &oauth2.Config{ClientID: p.Host.OAuth.ClientID, ClientSecret: config.Secret(p.Host.OAuth.ClientSecretEnv), RedirectURL: redirect}
	if p.Host.Type == "gitlab" {
		// api: merge requests need it; read_user names the account.
		c.Endpoint = oauth2.Endpoint{AuthURL: p.Host.URL + "/oauth/authorize", TokenURL: p.Host.URL + "/oauth/token", AuthStyle: oauth2.AuthStyleInParams}
		c.Scopes = []string{"api", "read_user"}
	} else {
		// A GitHub App takes its permissions from the app and ignores
		// scopes; a classic OAuth app needs repo.
		c.Endpoint = oauth2.Endpoint{AuthURL: p.Host.URL + "/login/oauth/authorize", TokenURL: p.Host.URL + "/login/oauth/access_token", AuthStyle: oauth2.AuthStyleInParams}
		c.Scopes = []string{"repo"}
	}
	return c
}

// call does one API request with token and decodes a JSON answer into
// out (nil: discard). Answers are capped at 4 MiB.
func (p *Provider) call(ctx context.Context, token, method, path string, body, out any) (int, error) {
	var rd io.Reader
	if body != nil {
		b, err := json.Marshal(body)
		if err != nil {
			return 0, err
		}
		rd = bytes.NewReader(b)
	}
	req, err := http.NewRequestWithContext(ctx, method, p.Host.APIURL+path, rd)
	if err != nil {
		return 0, err
	}
	req.Header.Set("Accept", "application/json")
	if p.Host.Type == "github" {
		req.Header.Set("Accept", "application/vnd.github+json")
		req.Header.Set("X-GitHub-Api-Version", "2022-11-28")
	}
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	res, err := p.hc.Do(req)
	if err != nil {
		return 0, fmt.Errorf("%s is unreachable", p.Host.Name)
	}
	defer res.Body.Close()
	data, err := io.ReadAll(io.LimitReader(res.Body, 4<<20))
	if err != nil {
		return res.StatusCode, err
	}
	switch {
	case res.StatusCode == 401:
		return 401, ErrUnauthorized
	case res.StatusCode == 404:
		return 404, ErrNotFound
	case res.StatusCode >= 300:
		return res.StatusCode, apiError(res.StatusCode, data)
	}
	if out != nil {
		if err := json.Unmarshal(data, out); err != nil {
			return res.StatusCode, fmt.Errorf("unexpected answer from %s", p.Host.Name)
		}
	}
	return res.StatusCode, nil
}

// apiError keeps the host's own short message (one line, printable).
func apiError(code int, data []byte) error {
	var e struct {
		Message any `json:"message"`
		Error   any `json:"error"`
		Errors  []struct {
			Message string `json:"message"`
		} `json:"errors"`
	}
	_ = json.Unmarshal(data, &e)
	msg := fmt.Sprint(firstNonNil(e.Message, e.Error))
	if len(e.Errors) > 0 && e.Errors[0].Message != "" {
		msg += ": " + e.Errors[0].Message
	}
	msg = strings.Map(func(r rune) rune {
		if unicode.IsPrint(r) {
			return r
		}
		return ' '
	}, msg)
	if len(msg) > 300 {
		msg = msg[:300]
	}
	return fmt.Errorf("the Git host answered %d: %s", code, msg)
}

func firstNonNil(v ...any) any {
	for _, x := range v {
		if x != nil {
			return x
		}
	}
	return ""
}

// User returns the login of the account token belongs to.
func (p *Provider) User(ctx context.Context, token string) (string, error) {
	var u struct {
		Login    string `json:"login"`
		Username string `json:"username"`
	}
	if _, err := p.call(ctx, token, "GET", "/user", nil, &u); err != nil {
		return "", err
	}
	if p.Host.Type == "gitlab" {
		return u.Username, nil
	}
	return u.Login, nil
}

// Repo describes a repository the user can reach.
type Repo struct {
	Name          string `json:"name"` // owner/name
	DefaultBranch string `json:"default_branch"`
	Private       bool   `json:"private"`
	CanPush       bool   `json:"can_push"`
	Description   string `json:"description,omitempty"`
}

type ghRepo struct {
	FullName      string `json:"full_name"`
	DefaultBranch string `json:"default_branch"`
	Private       bool   `json:"private"`
	Description   string `json:"description"`
	Permissions   struct {
		Push bool `json:"push"`
	} `json:"permissions"`
}

func (r ghRepo) repo() Repo {
	return Repo{Name: r.FullName, DefaultBranch: r.DefaultBranch, Private: r.Private, CanPush: r.Permissions.Push, Description: r.Description}
}

type glAccess struct {
	AccessLevel int `json:"access_level"`
}

type glProject struct {
	Path          string `json:"path_with_namespace"`
	DefaultBranch string `json:"default_branch"`
	Visibility    string `json:"visibility"`
	Description   string `json:"description"`
	Permissions   struct {
		Project *glAccess `json:"project_access"`
		Group   *glAccess `json:"group_access"`
	} `json:"permissions"`
}

func (r glProject) repo() Repo {
	lvl := 0
	for _, a := range []*glAccess{r.Permissions.Project, r.Permissions.Group} {
		if a != nil && a.AccessLevel > lvl {
			lvl = a.AccessLevel
		}
	}
	// 30 is Developer, the first level that may push branches.
	return Repo{Name: r.Path, DefaultBranch: r.DefaultBranch, Private: r.Visibility != "public", CanPush: lvl >= 30, Description: r.Description}
}

// Repo returns one repository.
func (p *Provider) Repo(ctx context.Context, token, name string) (*Repo, error) {
	if p.Host.Type == "gitlab" {
		var r glProject
		if _, err := p.call(ctx, token, "GET", "/projects/"+url.PathEscape(name), nil, &r); err != nil {
			return nil, err
		}
		out := r.repo()
		return &out, nil
	}
	var r ghRepo
	if _, err := p.call(ctx, token, "GET", "/repos/"+name, nil, &r); err != nil {
		return nil, err
	}
	out := r.repo()
	return &out, nil
}

// Repos lists up to 100 repositories the user works on, most recently
// active first, optionally only those whose name contains query.
func (p *Provider) Repos(ctx context.Context, token, query string) ([]Repo, error) {
	out := []Repo{}
	query = strings.ToLower(strings.TrimSpace(query))
	if p.Host.Type == "gitlab" {
		v := url.Values{"membership": {"true"}, "per_page": {"100"}, "order_by": {"last_activity_at"}, "archived": {"false"}}
		if query != "" {
			v.Set("search", query)
		}
		var rs []glProject
		if _, err := p.call(ctx, token, "GET", "/projects?"+v.Encode(), nil, &rs); err != nil {
			return nil, err
		}
		for _, r := range rs {
			out = append(out, r.repo())
		}
		return out, nil
	}
	var rs []ghRepo
	if _, err := p.call(ctx, token, "GET", "/user/repos?per_page=100&sort=pushed&affiliation=owner,collaborator,organization_member", nil, &rs); err != nil {
		return nil, err
	}
	for _, r := range rs {
		if query == "" || strings.Contains(strings.ToLower(r.FullName), query) {
			out = append(out, r.repo())
		}
	}
	return out, nil
}

// PullRequest asks for a pull (GitLab: merge) request from head into base,
// or returns the one already open. It returns its web address.
func (p *Provider) PullRequest(ctx context.Context, token, repo, head, base, title, body string, draft bool) (string, error) {
	var res struct {
		HTMLURL string `json:"html_url"`
		WebURL  string `json:"web_url"`
	}
	if p.Host.Type == "gitlab" {
		if draft {
			title = "Draft: " + title
		}
		path := "/projects/" + url.PathEscape(repo) + "/merge_requests"
		code, err := p.call(ctx, token, "POST", path, map[string]any{"source_branch": head, "target_branch": base, "title": title, "description": body}, &res)
		if code == 409 {
			var open []struct {
				WebURL string `json:"web_url"`
			}
			v := url.Values{"source_branch": {head}, "target_branch": {base}, "state": {"opened"}}
			if _, err := p.call(ctx, token, "GET", path+"?"+v.Encode(), nil, &open); err == nil && len(open) > 0 {
				return open[0].WebURL, nil
			}
		}
		return res.WebURL, err
	}
	code, err := p.call(ctx, token, "POST", "/repos/"+repo+"/pulls", map[string]any{"title": title, "head": head, "base": base, "body": body, "draft": draft}, &res)
	if code == 422 {
		owner, _, _ := strings.Cut(repo, "/")
		var open []struct {
			HTMLURL string `json:"html_url"`
		}
		v := url.Values{"head": {owner + ":" + head}, "base": {base}, "state": {"open"}}
		if _, e := p.call(ctx, token, "GET", "/repos/"+repo+"/pulls?"+v.Encode(), nil, &open); e == nil && len(open) > 0 {
			return open[0].HTMLURL, nil
		}
	}
	return res.HTMLURL, err
}

// Revoke withdraws an OAuth token (best effort: the account is removed
// here either way).
func (p *Provider) Revoke(ctx context.Context, token string) error {
	if !p.Host.OAuthEnabled() || token == "" {
		return nil
	}
	secret := config.Secret(p.Host.OAuth.ClientSecretEnv)
	var req *http.Request
	var err error
	if p.Host.Type == "gitlab" {
		form := url.Values{"token": {token}, "client_id": {p.Host.OAuth.ClientID}, "client_secret": {secret}}
		req, err = http.NewRequestWithContext(ctx, "POST", p.Host.URL+"/oauth/revoke", strings.NewReader(form.Encode()))
		if err == nil {
			req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
		}
	} else {
		b, _ := json.Marshal(map[string]string{"access_token": token})
		req, err = http.NewRequestWithContext(ctx, "DELETE", p.Host.APIURL+"/applications/"+url.PathEscape(p.Host.OAuth.ClientID)+"/grant", bytes.NewReader(b))
		if err == nil {
			req.SetBasicAuth(p.Host.OAuth.ClientID, secret)
			req.Header.Set("Accept", "application/vnd.github+json")
		}
	}
	if err != nil {
		return err
	}
	res, err := p.hc.Do(req)
	if err != nil {
		return err
	}
	res.Body.Close()
	if res.StatusCode >= 300 && res.StatusCode != 404 {
		return fmt.Errorf("revoke: %d", res.StatusCode)
	}
	return nil
}

// ---------- names ----------

var (
	repoSegment = regexp.MustCompile(`^[A-Za-z0-9_][A-Za-z0-9_.-]*$`)
)

// ValidRepo checks a repository name for the host type: owner/name on
// GitHub, group/…/name (up to 20 levels) on GitLab.
func ValidRepo(hostType, name string) bool {
	if len(name) > 255 {
		return false
	}
	parts := strings.Split(name, "/")
	if len(parts) < 2 || (hostType == "github" && len(parts) != 2) || len(parts) > 20 {
		return false
	}
	for _, p := range parts {
		if !repoSegment.MatchString(p) || strings.HasSuffix(p, ".git") || strings.Contains(p, "..") {
			return false
		}
	}
	return true
}

// ValidBranch checks a branch name against Git's rules for ref names,
// a little stricter (printable ASCII, at most 200 bytes).
func ValidBranch(b string) bool {
	if b == "" || len(b) > 200 || b == "@" || strings.HasPrefix(b, "-") {
		return false
	}
	for _, r := range b {
		if r <= ' ' || r >= 0x7f || strings.ContainsRune("~^:?*[\\", r) {
			return false
		}
	}
	if strings.Contains(b, "..") || strings.Contains(b, "@{") || strings.Contains(b, "//") ||
		strings.HasPrefix(b, "/") || strings.HasSuffix(b, "/") || strings.HasSuffix(b, ".") {
		return false
	}
	for _, seg := range strings.Split(b, "/") {
		if strings.HasPrefix(seg, ".") || strings.HasSuffix(seg, ".lock") {
			return false
		}
	}
	return true
}

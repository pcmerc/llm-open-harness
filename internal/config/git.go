package config

import (
	"fmt"
	"net"
	"net/url"
	"path"
	"regexp"
	"strings"
	"time"
)

// Git lets Code sessions work on a GitHub or GitLab repository. The server
// clones the repository into the session's workspace and, when the agent
// asks and the user approves, pushes a branch and opens a pull (or merge)
// request. Users connect their own account; the token is sealed at rest
// and used only by the server, never inside the sandbox. Off by default.
type Git struct {
	Enabled bool `yaml:"enabled"`
	// BranchPrefix starts every branch the agent pushes; it never pushes
	// to a branch without it, nor to one that existed before. Default
	// "harness/".
	BranchPrefix string `yaml:"branch_prefix"`
	// MaxRepoBytes bounds what one clone or fetch downloads and what one
	// push uploads. Default 1 GiB, at most 50 GiB.
	MaxRepoBytes int64 `yaml:"max_repo_bytes"`
	// Timeout bounds one clone, fetch or push. Default 10m, at most 2h.
	Timeout time.Duration `yaml:"timeout"`
	Hosts   []GitHost     `yaml:"hosts"`
}

// GitHost is one GitHub or GitLab server.
type GitHost struct {
	// Name identifies the host in the API and UI ([a-z0-9-], 1-32).
	Name string `yaml:"name"`
	// Type is github or gitlab.
	Type string `yaml:"type"`
	// URL is the web address. Default https://github.com or
	// https://gitlab.com; set it for GitHub Enterprise Server or a
	// self-managed GitLab.
	URL string `yaml:"url"`
	// APIURL overrides the REST API address. Default
	// https://api.github.com for github.com, <url>/api/v3 for GitHub
	// Enterprise and <url>/api/v4 for GitLab.
	APIURL string `yaml:"api_url"`
	// OAuth lets users connect with a sign-in to a GitHub App (its
	// client id and secret) or a GitLab application.
	OAuth GitOAuth `yaml:"oauth"`
	// Tokens lets users paste a personal access token. Default true.
	Tokens *bool `yaml:"tokens"`
	// AllowedRepos limits the repositories sessions may use, as
	// owner/name patterns where * matches one path segment (acme/*). Empty
	// allows any repository the user can reach.
	AllowedRepos []string `yaml:"allowed_repos"`
}

// GitOAuth is an OAuth application on the Git host.
type GitOAuth struct {
	ClientID        string `yaml:"client_id"`
	ClientSecretEnv string `yaml:"client_secret_env"`
}

// TokensAllowed reports whether users may paste personal access tokens.
func (h GitHost) TokensAllowed() bool { return h.Tokens == nil || *h.Tokens }

// OAuthEnabled reports whether users can connect with an OAuth sign-in.
func (h GitHost) OAuthEnabled() bool { return h.OAuth.ClientID != "" }

// Host returns the configured host by name.
func (g Git) Host(name string) (GitHost, bool) {
	for _, h := range g.Hosts {
		if h.Name == name {
			return h, true
		}
	}
	return GitHost{}, false
}

// RepoAllowed reports whether repo (owner/name, GitLab groups allowed)
// matches the host's allowed_repos.
func (h GitHost) RepoAllowed(repo string) bool {
	if len(h.AllowedRepos) == 0 {
		return true
	}
	for _, p := range h.AllowedRepos {
		if ok, _ := path.Match(strings.ToLower(p), strings.ToLower(repo)); ok {
			return true
		}
	}
	return false
}

var gitHostName = regexp.MustCompile(`^[a-z0-9][a-z0-9-]{0,31}$`)

func (g *Git) applyDefaults() {
	if g.BranchPrefix == "" {
		g.BranchPrefix = "harness/"
	}
	if g.MaxRepoBytes == 0 {
		g.MaxRepoBytes = 1 << 30
	}
	if g.Timeout == 0 {
		g.Timeout = 10 * time.Minute
	}
	for i := range g.Hosts {
		h := &g.Hosts[i]
		if h.URL == "" {
			switch h.Type {
			case "github":
				h.URL = "https://github.com"
			case "gitlab":
				h.URL = "https://gitlab.com"
			}
		}
		h.URL = strings.TrimRight(h.URL, "/")
		if h.APIURL == "" {
			switch {
			case h.Type == "github" && h.URL == "https://github.com":
				h.APIURL = "https://api.github.com"
			case h.Type == "github":
				h.APIURL = h.URL + "/api/v3"
			case h.Type == "gitlab":
				h.APIURL = h.URL + "/api/v4"
			}
		}
		h.APIURL = strings.TrimRight(h.APIURL, "/")
	}
}

var branchPrefixRe = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._-]*/$`)

func (c *Config) validateGit() error {
	g := c.Git
	if !g.Enabled {
		return nil
	}
	if !c.Encryption.Enabled() {
		return fmt.Errorf("config: git needs encryption.key_env, so users' Git tokens are encrypted at rest")
	}
	if !branchPrefixRe.MatchString(g.BranchPrefix) || strings.Contains(g.BranchPrefix, "..") || len(g.BranchPrefix) > 64 {
		return fmt.Errorf("config: git.branch_prefix must be one path segment ending in / (like harness/)")
	}
	if g.MaxRepoBytes < 1<<20 || g.MaxRepoBytes > 50<<30 {
		return fmt.Errorf("config: git.max_repo_bytes must be 1 MiB-50 GiB")
	}
	if g.Timeout < 10*time.Second || g.Timeout > 2*time.Hour {
		return fmt.Errorf("config: git.timeout must be 10s-2h")
	}
	if len(g.Hosts) == 0 || len(g.Hosts) > 20 {
		return fmt.Errorf("config: git.hosts must list 1-20 hosts")
	}
	seen := map[string]bool{}
	for _, h := range g.Hosts {
		if !gitHostName.MatchString(h.Name) || seen[h.Name] {
			return fmt.Errorf("config: git.hosts[].name %q must be unique, [a-z0-9-] and at most 32 characters", h.Name)
		}
		seen[h.Name] = true
		if h.Type != "github" && h.Type != "gitlab" {
			return fmt.Errorf("config: git.hosts[%s].type must be github or gitlab", h.Name)
		}
		for _, u := range []string{h.URL, h.APIURL} {
			if err := gitURLOK(u); err != nil {
				return fmt.Errorf("config: git.hosts[%s]: %w", h.Name, err)
			}
		}
		if h.OAuthEnabled() {
			if h.OAuth.ClientSecretEnv == "" || !envName.MatchString(h.OAuth.ClientSecretEnv) {
				return fmt.Errorf("config: git.hosts[%s].oauth.client_secret_env must name an environment variable, not hold the secret itself", h.Name)
			}
			if Secret(h.OAuth.ClientSecretEnv) == "" {
				return fmt.Errorf("config: git.hosts[%s].oauth.client_secret_env: %s is not set", h.Name, h.OAuth.ClientSecretEnv)
			}
			if c.Server.PublicURL == "" {
				return fmt.Errorf("config: git.hosts[%s].oauth needs server.public_url for the sign-in callback", h.Name)
			}
		} else if h.OAuth.ClientSecretEnv != "" {
			return fmt.Errorf("config: git.hosts[%s].oauth.client_id is required with client_secret_env", h.Name)
		}
		if !h.OAuthEnabled() && !h.TokensAllowed() {
			return fmt.Errorf("config: git.hosts[%s] needs oauth or tokens, or users can't connect", h.Name)
		}
		if len(h.AllowedRepos) > 200 {
			return fmt.Errorf("config: git.hosts[%s].allowed_repos: at most 200 patterns", h.Name)
		}
		for _, p := range h.AllowedRepos {
			if _, err := path.Match(p, ""); err != nil || !strings.Contains(p, "/") || len(p) > 255 {
				return fmt.Errorf("config: git.hosts[%s].allowed_repos: %q must be an owner/name pattern", h.Name, p)
			}
		}
	}
	return nil
}

// gitURLOK accepts https URLs, and http only for loopback (tests and
// local development).
func gitURLOK(raw string) error {
	u, err := url.Parse(raw)
	if err != nil || u.Host == "" || u.User != nil || u.RawQuery != "" || u.Fragment != "" {
		return fmt.Errorf("%q is not a valid URL", raw)
	}
	switch u.Scheme {
	case "https":
		return nil
	case "http":
		host := u.Hostname()
		if ip := net.ParseIP(host); host == "localhost" || (ip != nil && ip.IsLoopback()) {
			return nil
		}
	}
	return fmt.Errorf("%q must use https", raw)
}

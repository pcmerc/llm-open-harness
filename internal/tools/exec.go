package tools

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"slices"
	"strings"
	"syscall"
	"time"

	"github.com/pcmerc/llm-open-harness/internal/llm"
)

// ---- bash ----

type Bash struct{}

func (Bash) ReadOnly() bool { return false }
func (Bash) Subject(in json.RawMessage) string {
	var v struct {
		Command string `json:"command"`
	}
	_ = json.Unmarshal(in, &v)
	return v.Command
}
func (Bash) Spec() llm.ToolSpec {
	return llm.ToolSpec{
		Name: "bash",
		Description: "Run a shell command in an isolated sandbox with the workspace mounted at /workspace (the working directory). " +
			"No network access by default. Returns exit code, stdout and stderr.",
		InputSchema: schema(`{"type":"object","properties":{"command":{"type":"string"},"timeout_seconds":{"type":"integer","minimum":1,"maximum":600}},"required":["command"],"additionalProperties":false}`),
	}
}

func (Bash) Run(ctx context.Context, env *Env, input json.RawMessage) (string, error) {
	var in struct {
		Command string `json:"command"`
		Timeout int    `json:"timeout_seconds"`
	}
	if err := decode(input, &in); err != nil {
		return "", err
	}
	if strings.TrimSpace(in.Command) == "" {
		return "", errors.New("command is empty")
	}
	if len(in.Command) > 32<<10 {
		return "", errors.New("command too long")
	}
	return RunCommand(ctx, env, in.Command, time.Duration(in.Timeout)*time.Second)
}

// RunCommand executes through the sandbox and formats a model-readable result.
// Shared by the bash tool and the verification loop.
func RunCommand(ctx context.Context, env *Env, command string, timeout time.Duration) (string, error) {
	if env.Exec == nil {
		return "", errors.New("no executor configured")
	}
	res, err := env.Exec.Exec(ctx, sandboxReq(env, command, timeout))
	if err != nil {
		return "", err
	}
	var b strings.Builder
	fmt.Fprintf(&b, "exit_code: %d\n", res.ExitCode)
	if res.TimedOut {
		b.WriteString("TIMED OUT\n")
	}
	if res.Stdout != "" {
		b.WriteString("stdout:\n" + res.Stdout + "\n")
	}
	if res.Stderr != "" {
		b.WriteString("stderr:\n" + res.Stderr + "\n")
	}
	if res.Truncated {
		b.WriteString("[output truncated]\n")
	}
	if res.ExitCode != 0 {
		return b.String(), &ExitError{Code: res.ExitCode}
	}
	return b.String(), nil
}

// ExitError marks a non-zero exit; output is still returned to the model.
type ExitError struct{ Code int }

func (e *ExitError) Error() string { return fmt.Sprintf("command exited with code %d", e.Code) }

// ---- http_fetch ----

// HTTPFetch performs GET requests to an explicit host allowlist. Private,
// loopback, link-local and metadata addresses are always refused, checked at
// dial time so DNS rebinding cannot bypass it.
type HTTPFetch struct {
	AllowedHosts []string
	client       *http.Client
}

func NewHTTPFetch(allowed []string) *HTTPFetch {
	h := &HTTPFetch{AllowedHosts: allowed}
	dialer := &net.Dialer{Timeout: 10 * time.Second, Control: func(_, address string, _ syscall.RawConn) error {
		host, _, err := net.SplitHostPort(address)
		if err != nil {
			return err
		}
		ip, err := netip.ParseAddr(host)
		if err != nil {
			return err
		}
		if !PublicIP(ip) {
			return fmt.Errorf("refusing to connect to non-public address %s", ip)
		}
		return nil
	}}
	h.client = &http.Client{
		Timeout: 30 * time.Second,
		Transport: &http.Transport{
			DialContext:            dialer.DialContext,
			Proxy:                  nil, // never route via env proxies: they would bypass the IP check
			TLSHandshakeTimeout:    10 * time.Second,
			MaxResponseHeaderBytes: 64 << 10,
		},
		CheckRedirect: func(req *http.Request, via []*http.Request) error {
			if len(via) >= 5 {
				return errors.New("too many redirects")
			}
			return h.checkURL(req.URL)
		},
	}
	return h
}

// PublicIP reports whether ip is a globally routable unicast address.
func PublicIP(ip netip.Addr) bool {
	ip = ip.Unmap()
	if ip.IsLoopback() || ip.IsPrivate() || ip.IsLinkLocalUnicast() || ip.IsLinkLocalMulticast() ||
		ip.IsMulticast() || ip.IsUnspecified() || ip.IsInterfaceLocalMulticast() || !ip.IsValid() {
		return false
	}
	for _, p := range blockedPrefixes {
		if p.Contains(ip) {
			return false
		}
	}
	return true
}

var blockedPrefixes = []netip.Prefix{
	netip.MustParsePrefix("0.0.0.0/8"),
	netip.MustParsePrefix("100.64.0.0/10"), // CGNAT
	netip.MustParsePrefix("192.0.0.0/24"),
	netip.MustParsePrefix("198.18.0.0/15"),
	netip.MustParsePrefix("240.0.0.0/4"),
	netip.MustParsePrefix("64:ff9b::/96"), // NAT64 can map to private v4
	netip.MustParsePrefix("fc00::/7"),
}

func (h *HTTPFetch) checkURL(u *url.URL) error {
	if u.Scheme != "https" && u.Scheme != "http" {
		return fmt.Errorf("scheme %q not allowed", u.Scheme)
	}
	if u.User != nil {
		return errors.New("credentials in URL not allowed")
	}
	host := strings.ToLower(u.Hostname())
	if !hostAllowed(host, h.AllowedHosts) {
		return fmt.Errorf("host %q is not in the http_fetch allowlist", host)
	}
	return nil
}

func hostAllowed(host string, allowed []string) bool {
	for _, a := range allowed {
		a = strings.ToLower(a)
		if strings.HasPrefix(a, "*.") {
			if strings.HasSuffix(host, a[1:]) {
				return true
			}
		} else if host == a {
			return true
		}
	}
	return false
}

func (h *HTTPFetch) ReadOnly() bool { return true }
func (h *HTTPFetch) Subject(in json.RawMessage) string {
	var v struct {
		URL string `json:"url"`
	}
	_ = json.Unmarshal(in, &v)
	return v.URL
}
func (h *HTTPFetch) Spec() llm.ToolSpec {
	return llm.ToolSpec{
		Name:        "http_fetch",
		Description: "HTTP GET a URL on an allowlisted host. Returns status and body (text, truncated). Allowed hosts: " + strings.Join(h.AllowedHosts, ", "),
		InputSchema: schema(`{"type":"object","properties":{"url":{"type":"string"}},"required":["url"],"additionalProperties":false}`),
	}
}

func (h *HTTPFetch) Run(ctx context.Context, env *Env, input json.RawMessage) (string, error) {
	var in struct {
		URL string `json:"url"`
	}
	if err := decode(input, &in); err != nil {
		return "", err
	}
	u, err := url.Parse(in.URL)
	if err != nil {
		return "", err
	}
	if err := h.checkURL(u); err != nil {
		return "", err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u.String(), nil)
	if err != nil {
		return "", err
	}
	req.Header.Set("User-Agent", "llm-open-harness/0.1")
	resp, err := h.client.Do(req)
	if err != nil {
		return "", err
	}
	defer resp.Body.Close()
	ct := resp.Header.Get("Content-Type")
	textual := ct == "" || slices.ContainsFunc([]string{"text/", "json", "xml", "javascript", "yaml"}, func(s string) bool { return strings.Contains(ct, s) })
	if !textual {
		return fmt.Sprintf("status: %d\ncontent-type: %s\n[binary body omitted]", resp.StatusCode, ct), nil
	}
	max := env.MaxOutput
	if max <= 0 {
		max = 64 << 10
	}
	body, err := io.ReadAll(io.LimitReader(resp.Body, int64(max)+1))
	if err != nil {
		return "", err
	}
	return fmt.Sprintf("status: %d\ncontent-type: %s\n\n%s", resp.StatusCode, ct, Truncate(string(body), max)), nil
}

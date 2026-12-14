package chat

import (
	"net/url"
	"regexp"
	"strings"

	"github.com/pcmerc/llm-open-harness/internal/egress"
)

// urlRe finds http(s) URLs in text a user wrote.
var urlRe = regexp.MustCompile(`(?i)\bhttps?://[^\s<>"'` + "`" + `{}|\\^\[\]]+`)

// maxGivenURLs bounds the URLs collected from one conversation.
const maxGivenURLs = 500

// ExtractURLs returns the normalized http(s) URLs found in text, in order,
// without duplicates. Trailing punctuation that usually ends a sentence is
// not part of the URL.
func ExtractURLs(text string) []string {
	var out []string
	seen := map[string]bool{}
	for _, m := range urlRe.FindAllString(text, -1) {
		m = strings.TrimRight(m, ".,;:!?)'\"")
		n, ok := NormalizeURL(m)
		if ok && !seen[n] {
			seen[n] = true
			out = append(out, n)
		}
	}
	return out
}

// NormalizeURL returns the form URLs are compared in: scheme and host in
// lower case, default port and fragment dropped, an empty path as "/". It
// refuses anything but http(s) URLs with a host and no credentials.
func NormalizeURL(raw string) (string, bool) {
	if len(raw) > 4096 {
		return "", false
	}
	u, err := url.Parse(strings.TrimSpace(raw))
	if err != nil || u.User != nil || u.Opaque != "" {
		return "", false
	}
	u.Scheme = strings.ToLower(u.Scheme)
	if u.Scheme != "http" && u.Scheme != "https" {
		return "", false
	}
	host := egress.NormalizeHost(u.Hostname())
	if host == "" {
		return "", false
	}
	port := u.Port()
	if (u.Scheme == "http" && port == "80") || (u.Scheme == "https" && port == "443") {
		port = ""
	}
	if strings.Contains(host, ":") {
		host = "[" + host + "]"
	}
	u.Host = host
	if port != "" {
		u.Host += ":" + port
	}
	u.Fragment, u.RawFragment = "", ""
	if u.Path == "" {
		u.Path = "/"
	}
	return u.String(), true
}

// Gate decides which URLs the model may fetch: those the user wrote in the
// conversation (exactly, after normalization), or any URL on an admin
// allowlisted host. A URL the model makes up, for example one that carries
// conversation data in its query, is refused, so fetching can't be used to
// send data out of the chat.
type Gate struct {
	given   map[string]bool
	allowed []string
}

// NewGate builds a gate from the user's messages and the admin allowlist.
func NewGate(userTexts []string, allowedHosts []string) *Gate {
	g := &Gate{given: map[string]bool{}, allowed: allowedHosts}
	for _, t := range userTexts {
		for _, u := range ExtractURLs(t) {
			if len(g.given) >= maxGivenURLs {
				return g
			}
			g.given[u] = true
		}
	}
	return g
}

// Add allows URLs the app itself found (search results): the search
// service chose them, not the model, so they can't carry chat data out.
func (g *Gate) Add(urls []string) {
	for _, u := range urls {
		if n, ok := NormalizeURL(u); ok && len(g.given) < 2*maxGivenURLs {
			g.given[n] = true
		}
	}
}

// Allowed reports whether raw may be fetched, and its normalized form.
func (g *Gate) Allowed(raw string) (string, bool) {
	n, ok := NormalizeURL(raw)
	if !ok {
		return "", false
	}
	if g.given[n] {
		return n, true
	}
	u, _ := url.Parse(n)
	return n, egress.Match(egress.NormalizeHost(u.Hostname()), g.allowed)
}

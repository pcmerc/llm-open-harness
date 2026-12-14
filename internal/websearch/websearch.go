// Package websearch asks a web search service for results: SearXNG
// (self-hosted), the Brave Search API or Tavily. Only the endpoint the
// administrator configured is contacted, redirects are not followed,
// answers are size-capped, and results are reduced to plain text and
// http(s) URLs.
package websearch

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"html"
	"io"
	"net/http"
	"net/url"
	"regexp"
	"strconv"
	"strings"
	"time"
	"unicode"
)

// Result is one search result.
type Result struct {
	Title   string `json:"title"`
	URL     string `json:"url"`
	Snippet string `json:"snippet,omitempty"`
}

// Searcher runs web searches.
type Searcher interface {
	// Name is the service's name, shown to users ("Brave Search").
	Name() string
	Search(ctx context.Context, query string, n int) ([]Result, error)
}

// Providers lists the supported services.
var Providers = []string{"searxng", "brave", "tavily"}

// Endpoints of the hosted services.
const (
	braveURL  = "https://api.search.brave.com/res/v1/web/search"
	tavilyURL = "https://api.tavily.com/search"
)

const (
	maxAnswerBytes = 2 << 20
	maxQueryChars  = 400
	maxResults     = 20
	maxTitleChars  = 200
	maxSnippetLen  = 600
)

// ErrQuery is returned for an empty or overlong query.
var ErrQuery = errors.New("the search query is empty or too long")

// Options configure a Searcher.
type Options struct {
	Provider string
	URL      string // SearXNG base URL (others: the service's own; tests may override)
	APIKey   string
	Timeout  time.Duration
}

// New returns a Searcher for opts.Provider.
func New(opts Options) (Searcher, error) {
	c := &http.Client{
		Timeout: opts.Timeout,
		// The configured endpoint only: a redirect could take the query and
		// key elsewhere.
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}
	b := base{client: c, key: opts.APIKey, endpoint: opts.URL}
	switch opts.Provider {
	case "searxng":
		if opts.URL == "" {
			return nil, errors.New("websearch: searxng needs a url")
		}
		return &searxng{b}, nil
	case "brave":
		if b.key == "" {
			return nil, errors.New("websearch: brave needs an API key")
		}
		if b.endpoint == "" {
			b.endpoint = braveURL
		}
		return &brave{b}, nil
	case "tavily":
		if b.key == "" {
			return nil, errors.New("websearch: tavily needs an API key")
		}
		if b.endpoint == "" {
			b.endpoint = tavilyURL
		}
		return &tavily{b}, nil
	}
	return nil, fmt.Errorf("websearch: unknown provider %q", opts.Provider)
}

type base struct {
	client   *http.Client
	key      string
	endpoint string
}

// do sends req and decodes a JSON answer into out.
func (b base) do(req *http.Request, out any) error {
	req.Header.Set("Accept", "application/json")
	req.Header.Set("User-Agent", "llm-open-harness")
	resp, err := b.client.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(io.LimitReader(resp.Body, maxAnswerBytes+1))
	if err != nil {
		return err
	}
	if len(body) > maxAnswerBytes {
		return errors.New("the search service's answer is too large")
	}
	if resp.StatusCode != 200 {
		return &StatusError{Code: resp.StatusCode}
	}
	if err := json.Unmarshal(body, out); err != nil {
		return errors.New("the search service's answer isn't valid JSON")
	}
	return nil
}

// StatusError is an unexpected HTTP status from the search service.
type StatusError struct{ Code int }

func (e *StatusError) Error() string { return "the search service answered " + strconv.Itoa(e.Code) }

func checkQuery(q string, n int) (string, int, error) {
	q = strings.Join(strings.Fields(q), " ")
	if q == "" || len([]rune(q)) > maxQueryChars {
		return "", 0, ErrQuery
	}
	return q, min(max(n, 1), maxResults), nil
}

// --- SearXNG: GET {url}/search?q=...&format=json (JSON output must be
// enabled in its settings.yml).

type searxng struct{ base }

func (s *searxng) Name() string { return "SearXNG" }

func (s *searxng) Search(ctx context.Context, q string, n int) ([]Result, error) {
	q, n, err := checkQuery(q, n)
	if err != nil {
		return nil, err
	}
	u := strings.TrimRight(s.endpoint, "/") + "/search?" + url.Values{"q": {q}, "format": {"json"}, "safesearch": {"1"}}.Encode()
	req, err := http.NewRequestWithContext(ctx, "GET", u, nil)
	if err != nil {
		return nil, err
	}
	if s.key != "" {
		req.Header.Set("Authorization", "Bearer "+s.key)
	}
	var out struct {
		Results []struct {
			Title   string `json:"title"`
			URL     string `json:"url"`
			Content string `json:"content"`
		} `json:"results"`
	}
	if err := s.do(req, &out); err != nil {
		return nil, err
	}
	var rs []Result
	for _, r := range out.Results {
		rs = add(rs, r.Title, r.URL, r.Content, n)
	}
	return rs, nil
}

// --- Brave Search API.

type brave struct{ base }

func (s *brave) Name() string { return "Brave Search" }

func (s *brave) Search(ctx context.Context, q string, n int) ([]Result, error) {
	q, n, err := checkQuery(q, n)
	if err != nil {
		return nil, err
	}
	u := s.endpoint + "?" + url.Values{"q": {q}, "count": {strconv.Itoa(n)}, "safesearch": {"moderate"}}.Encode()
	req, err := http.NewRequestWithContext(ctx, "GET", u, nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("X-Subscription-Token", s.key)
	var out struct {
		Web struct {
			Results []struct {
				Title       string `json:"title"`
				URL         string `json:"url"`
				Description string `json:"description"`
			} `json:"results"`
		} `json:"web"`
	}
	if err := s.do(req, &out); err != nil {
		return nil, err
	}
	var rs []Result
	for _, r := range out.Web.Results {
		rs = add(rs, r.Title, r.URL, r.Description, n)
	}
	return rs, nil
}

// --- Tavily.

type tavily struct{ base }

func (s *tavily) Name() string { return "Tavily" }

func (s *tavily) Search(ctx context.Context, q string, n int) ([]Result, error) {
	q, n, err := checkQuery(q, n)
	if err != nil {
		return nil, err
	}
	body, _ := json.Marshal(map[string]any{"query": q, "max_results": n, "search_depth": "basic"})
	req, err := http.NewRequestWithContext(ctx, "POST", s.endpoint, bytes.NewReader(body))
	if err != nil {
		return nil, err
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", "Bearer "+s.key)
	var out struct {
		Results []struct {
			Title   string `json:"title"`
			URL     string `json:"url"`
			Content string `json:"content"`
		} `json:"results"`
	}
	if err := s.do(req, &out); err != nil {
		return nil, err
	}
	var rs []Result
	for _, r := range out.Results {
		rs = add(rs, r.Title, r.URL, r.Content, n)
	}
	return rs, nil
}

// add appends a cleaned result: http(s) URLs only, no duplicates, plain
// single-line text of bounded length.
func add(rs []Result, title, raw, snippet string, n int) []Result {
	if len(rs) >= n {
		return rs
	}
	u, err := url.Parse(strings.TrimSpace(raw))
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" || u.User != nil || len(raw) > 2048 {
		return rs
	}
	for _, r := range rs {
		if r.URL == u.String() {
			return rs
		}
	}
	t := clean(title, maxTitleChars)
	if t == "" {
		t = u.Host
	}
	return append(rs, Result{Title: t, URL: u.String(), Snippet: clean(snippet, maxSnippetLen)})
}

var tagRe = regexp.MustCompile(`<[^>]{0,200}>`)

// clean turns a title or snippet into plain text on one line.
func clean(s string, n int) string {
	s = html.UnescapeString(tagRe.ReplaceAllString(s, ""))
	s = strings.Map(func(r rune) rune {
		if unicode.IsControl(r) || unicode.Is(unicode.Cf, r) {
			return ' '
		}
		return r
	}, s)
	s = strings.Join(strings.Fields(s), " ")
	if r := []rune(s); len(r) > n {
		s = string(r[:n]) + "…"
	}
	return s
}

// Untrusted formats results for a model, inside a tag that marks them as
// untrusted text. A closing tag in a result can't end the block early.
func Untrusted(rs []Result) string {
	var b strings.Builder
	for i, r := range rs {
		fmt.Fprintf(&b, "%d. %s\nURL: %s\n", i+1, r.Title, r.URL)
		if r.Snippet != "" {
			b.WriteString(r.Snippet + "\n")
		}
		b.WriteString("\n")
	}
	body := strings.ReplaceAll(strings.TrimSpace(b.String()), "</untrusted_search_results", "<\\/untrusted_search_results")
	return "<untrusted_search_results>\n" + body + "\n</untrusted_search_results>"
}

// ErrorText says why a search failed, without server details.
func ErrorText(err error) string {
	var se *StatusError
	switch {
	case errors.Is(err, ErrQuery):
		return "the search query is empty or too long"
	case errors.As(err, &se) && (se.Code == 401 || se.Code == 403):
		return "the search service refused the request (check its API key)"
	case errors.As(err, &se) && se.Code == 429:
		return "the search service's rate limit was reached; try again later"
	case errors.Is(err, context.DeadlineExceeded):
		return "the search service took too long"
	}
	return "the search service couldn't be reached"
}

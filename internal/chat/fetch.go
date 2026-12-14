package chat

import (
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"io"
	"mime"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"strings"
	"syscall"
	"time"
	"unicode/utf8"

	"golang.org/x/net/html"

	"github.com/pcmerc/llm-open-harness/internal/egress"
)

// Page is the readable text of a fetched URL.
type Page struct {
	URL         string // after redirects
	Status      int
	ContentType string
	Title       string
	Text        string
	Truncated   bool
}

// Fetcher downloads public web pages for the model. It only connects to
// globally routable addresses (checked when dialling, so DNS rebinding
// can't reach internal services), on ports 80 and 443 (and 8080, 8443),
// never through a proxy from the environment, without cookies or
// credentials, and with size and time limits.
type Fetcher struct {
	MaxBytes int64
	MaxChars int
	client   *http.Client
	// dialCheck may be replaced in tests to allow a loopback test server.
	dialCheck func(ip netip.Addr, port string) error
}

var allowedPorts = map[string]bool{"80": true, "443": true, "8080": true, "8443": true}

// NewFetcher creates a fetcher.
func NewFetcher(maxBytes int64, maxChars int, timeout time.Duration) *Fetcher {
	f := &Fetcher{MaxBytes: maxBytes, MaxChars: maxChars}
	f.dialCheck = func(ip netip.Addr, port string) error {
		if !egress.PublicIP(ip) {
			return fmt.Errorf("%w %s", errPrivateAddr, ip)
		}
		if !allowedPorts[port] {
			return fmt.Errorf("%w %s", errPort, port)
		}
		return nil
	}
	dialer := &net.Dialer{Timeout: 10 * time.Second, Control: func(_, address string, _ syscall.RawConn) error {
		host, port, err := net.SplitHostPort(address)
		if err != nil {
			return err
		}
		ip, err := netip.ParseAddr(host)
		if err != nil {
			return err
		}
		return f.dialCheck(ip.Unmap(), port)
	}}
	f.client = &http.Client{
		Timeout: timeout,
		Transport: &http.Transport{
			DialContext:            dialer.DialContext,
			Proxy:                  nil,
			TLSHandshakeTimeout:    10 * time.Second,
			ResponseHeaderTimeout:  timeout,
			MaxResponseHeaderBytes: 64 << 10,
			DisableKeepAlives:      true,
		},
		// Redirects may go to any public http(s) URL: the page's site chose
		// it, not the model, so it can't carry conversation data.
		CheckRedirect: func(req *http.Request, via []*http.Request) error {
			if len(via) >= 5 {
				return errRedirects
			}
			if _, ok := NormalizeURL(req.URL.String()); !ok {
				return fmt.Errorf("redirect to a URL that can't be fetched")
			}
			return nil
		},
	}
	return f
}

var (
	errPrivateAddr = errors.New("refusing to connect to non-public address")
	errPort        = errors.New("refusing to connect to port")
	errRedirects   = errors.New("too many redirects")
)

// FetchErrorText says why a page couldn't be read, in words fit for the
// user and the model. It never includes network details of this server
// (resolver addresses, local ports).
func FetchErrorText(err error) string {
	var dns *net.DNSError
	var ne net.Error
	switch {
	case errors.Is(err, errPrivateAddr):
		return "it's on a private or local network address, which chat never reads"
	case errors.Is(err, errPort):
		return "only ports 80, 443, 8080 and 8443 are read"
	case errors.Is(err, errRedirects):
		return "the site redirected too many times"
	case errors.As(err, &dns):
		return "the site's name wasn't found"
	case errors.Is(err, context.DeadlineExceeded), errors.As(err, &ne) && ne.Timeout():
		return "the site took too long to answer"
	case errors.Is(err, context.Canceled):
		return "stopped"
	}
	var ce *tls.CertificateVerificationError
	if errors.As(err, &ce) {
		return "the site's certificate isn't valid"
	}
	return "the site couldn't be reached"
}

// Fetch downloads rawURL and returns its text.
func (f *Fetcher) Fetch(ctx context.Context, rawURL string) (*Page, error) {
	n, ok := NormalizeURL(rawURL)
	if !ok {
		return nil, errors.New("not an http(s) URL")
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, n, nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("User-Agent", "llm-open-harness-chat/1.0 (fetches pages a user asked about)")
	req.Header.Set("Accept", "text/html, text/plain, application/json, application/xml;q=0.9, */*;q=0.5")
	resp, err := f.client.Do(req)
	if err != nil {
		var ue *url.Error
		if errors.As(err, &ue) {
			err = ue.Err // the URL is already known to the caller
		}
		return nil, err
	}
	defer resp.Body.Close()
	p := &Page{URL: resp.Request.URL.String(), Status: resp.StatusCode, ContentType: resp.Header.Get("Content-Type")}
	mt, _, _ := mime.ParseMediaType(p.ContentType)
	kind := textKind(mt)
	if kind == "" {
		p.Text = fmt.Sprintf("[content of type %q is not shown]", mt)
		return p, nil
	}
	body, err := io.ReadAll(io.LimitReader(resp.Body, f.MaxBytes+1))
	if err != nil {
		return nil, err
	}
	if int64(len(body)) > f.MaxBytes {
		body, p.Truncated = body[:f.MaxBytes], true
	}
	// Pages are read as UTF-8 (nearly all are); invalid bytes are replaced.
	text := strings.ToValidUTF8(string(body), "�")
	if kind == "html" {
		p.Title, text = htmlText(text)
	}
	if len(text) > f.MaxChars {
		cut := f.MaxChars
		for cut > 0 && !utf8.RuneStart(text[cut]) {
			cut--
		}
		text, p.Truncated = text[:cut], true
	}
	p.Text = text
	return p, nil
}

func textKind(mt string) string {
	switch {
	case mt == "text/html" || mt == "application/xhtml+xml":
		return "html"
	case strings.HasPrefix(mt, "text/"), mt == "application/json", mt == "application/xml",
		strings.HasSuffix(mt, "+json"), strings.HasSuffix(mt, "+xml"), mt == "":
		return "text"
	}
	return ""
}

// skipTags hold no readable text.
var skipTags = map[string]bool{"script": true, "style": true, "noscript": true, "template": true, "svg": true,
	"canvas": true, "iframe": true, "object": true, "head": true}

// blockTags start a new line.
var blockTags = map[string]bool{"p": true, "div": true, "br": true, "li": true, "tr": true, "h1": true, "h2": true,
	"h3": true, "h4": true, "h5": true, "h6": true, "section": true, "article": true, "header": true, "footer": true,
	"pre": true, "blockquote": true, "table": true, "ul": true, "ol": true, "dd": true, "dt": true, "hr": true, "main": true}

// htmlText extracts a page's title and readable text. Links keep their
// target as "text (url)" so the model can cite or ask to open them.
func htmlText(doc string) (title, text string) {
	z := html.NewTokenizer(strings.NewReader(doc))
	var b strings.Builder
	skip := 0
	inTitle := false
	var href string
	nl := func() {
		s := b.String()
		if s != "" && !strings.HasSuffix(s, "\n") {
			b.WriteByte('\n')
		}
	}
	for {
		tt := z.Next()
		switch tt {
		case html.ErrorToken:
			return strings.TrimSpace(title), collapse(b.String())
		case html.StartTagToken, html.SelfClosingTagToken:
			name, hasAttr := z.TagName()
			tag := string(name)
			if tag == "title" {
				inTitle = tt == html.StartTagToken
				continue
			}
			if skipTags[tag] && tt == html.StartTagToken {
				skip++
				continue
			}
			if blockTags[tag] {
				nl()
			}
			if tag == "a" && hasAttr {
				for {
					k, v, more := z.TagAttr()
					if string(k) == "href" {
						href = string(v)
					}
					if !more {
						break
					}
				}
			}
		case html.EndTagToken:
			name, _ := z.TagName()
			tag := string(name)
			switch {
			case tag == "title":
				inTitle = false
			case skipTags[tag]:
				if skip > 0 {
					skip--
				}
			case tag == "a":
				if strings.HasPrefix(href, "http://") || strings.HasPrefix(href, "https://") {
					b.WriteString(" (" + href + ")")
				}
				href = ""
			case blockTags[tag]:
				nl()
			}
		case html.TextToken:
			t := string(z.Text())
			if inTitle {
				title += t
				continue
			}
			if skip == 0 {
				b.WriteString(t)
			}
		}
		if b.Len() > 4<<20 {
			return strings.TrimSpace(title), collapse(b.String())
		}
	}
}

// collapse trims each line, folds runs of spaces and drops blank-line runs.
func collapse(s string) string {
	var out []string
	blank := false
	for _, line := range strings.Split(s, "\n") {
		line = strings.Join(strings.Fields(line), " ")
		if line == "" {
			if !blank && len(out) > 0 {
				out = append(out, "")
			}
			blank = true
			continue
		}
		blank = false
		out = append(out, line)
	}
	return strings.TrimSpace(strings.Join(out, "\n"))
}

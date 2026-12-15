package server

import (
	"bytes"
	"encoding/json"
	"io"
	"io/fs"
	"net/http"
	"net/http/httptest"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/pcmerc/llm-open-harness/internal/auth"
	"github.com/pcmerc/llm-open-harness/internal/config"
	"github.com/pcmerc/llm-open-harness/internal/store"
)

// browser is a minimal cookie-carrying client (no cookie jar, so tests see
// exactly what is sent).
type browser struct {
	t       *testing.T
	base    string
	cookies map[string]*http.Cookie
}

func (b *browser) do(method, path string, body any, hdr map[string]string) (*http.Response, []byte) {
	b.t.Helper()
	var rd io.Reader
	if body != nil {
		raw, _ := json.Marshal(body)
		rd = bytes.NewReader(raw)
	}
	req, _ := http.NewRequest(method, b.base+path, rd)
	for _, c := range b.cookies {
		req.AddCookie(c)
	}
	for k, v := range hdr {
		req.Header.Set(k, v)
	}
	client := &http.Client{CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	resp, err := client.Do(req)
	if err != nil {
		b.t.Fatal(err)
	}
	defer resp.Body.Close()
	out, _ := io.ReadAll(resp.Body)
	for _, c := range resp.Cookies() {
		if c.MaxAge < 0 {
			delete(b.cookies, c.Name)
		} else {
			b.cookies[c.Name] = c
		}
	}
	return resp, out
}

func (b *browser) csrf() map[string]string {
	return map[string]string{"X-CSRF-Token": b.cookies["olh_csrf"].Value}
}

func TestUIServedWithStrictCSP(t *testing.T) {
	e := setup(t)
	b := &browser{t: t, base: e.srv.URL, cookies: map[string]*http.Cookie{}}
	resp, body := b.do("GET", "/ui/", nil, nil)
	if resp.StatusCode != 200 || !strings.Contains(string(body), `src="app.js"`) {
		t.Fatalf("ui index: %d %s", resp.StatusCode, body)
	}
	if got := resp.Header.Get("Content-Security-Policy"); got != uiCSP {
		t.Fatalf("CSP = %q", got)
	}
	if resp.Header.Get("X-Frame-Options") != "DENY" {
		t.Fatal("missing frame protection")
	}
	resp, _ = b.do("GET", "/ui/app.js", nil, nil)
	if resp.StatusCode != 200 || !strings.Contains(resp.Header.Get("Content-Type"), "javascript") {
		t.Fatalf("app.js: %d %s", resp.StatusCode, resp.Header.Get("Content-Type"))
	}
	resp, _ = b.do("GET", "/ui/views/session.js", nil, nil)
	if resp.StatusCode != 200 || !strings.Contains(resp.Header.Get("Content-Type"), "javascript") {
		t.Fatalf("views/session.js: %d %s", resp.StatusCode, resp.Header.Get("Content-Type"))
	}
	if resp, _ = b.do("GET", "/ui/views/", nil, nil); resp.StatusCode != 404 {
		t.Fatalf("directory listing: %d", resp.StatusCode)
	}
	resp, _ = b.do("GET", "/", nil, nil)
	if resp.StatusCode != 302 || resp.Header.Get("Location") != "/ui/" {
		t.Fatalf("root redirect: %d %s", resp.StatusCode, resp.Header.Get("Location"))
	}
}

// TestUISourceHasNoHTMLSinks guards the "textContent only" rule.
func TestUISourceHasNoHTMLSinks(t *testing.T) {
	files, err := fs.Glob(uiFiles, "ui/*.js")
	if err != nil {
		t.Fatal(err)
	}
	views, _ := fs.Glob(uiFiles, "ui/views/*.js")
	frames, _ := fs.Glob(uiFiles, "ui/frame/*.js")
	files = append(append(files, views...), frames...)
	if len(files) < 10 {
		t.Fatalf("expected the UI modules, found %v", files)
	}
	for _, f := range files {
		js, _ := uiFiles.ReadFile(f)
		for _, bad := range []string{"innerHTML", "outerHTML", "insertAdjacentHTML", "document.write", "eval(", "new Function", "setTimeout(\"", "localStorage", "sessionStorage", "style:", "setAttribute(\"style", "javascript:"} {
			if countOutsideHeader(js, bad) > 0 {
				t.Errorf("%s uses %s", f, bad)
			}
		}
	}
	html, _ := uiFiles.ReadFile("ui/index.html")
	if regexp.MustCompile(`(?i)<script[^>]*>[^<]+</script>|\son[a-z]+=|style=`).Match(html) {
		t.Error("index.html has inline script, handlers or styles (blocked by CSP)")
	}
	frame, _ := uiFiles.ReadFile("ui/frame/diagram.html")
	if len(frame) == 0 || regexp.MustCompile(`(?i)<script[^>]*>[^<]+</script>|\son[a-z]+=|style=|https?:`).Match(frame) {
		t.Error("diagram.html has inline script, handlers, styles or external URLs")
	}
}

// countOutsideHeader counts occurrences after the leading comment block.
func countOutsideHeader(src []byte, s string) int {
	if i := bytes.Index(src, []byte(`"use strict"`)); i >= 0 {
		src = src[i:]
	}
	return bytes.Count(src, []byte(s))
}

func TestCookieLoginAndCSRF(t *testing.T) {
	e := setup(t)
	b := &browser{t: t, base: e.srv.URL, cookies: map[string]*http.Cookie{}}

	if resp, _ := b.do("POST", "/auth/web/login", map[string]string{"api_key": "olh_k_wrong"}, nil); resp.StatusCode != 401 {
		t.Fatalf("bad key: %d", resp.StatusCode)
	}
	if resp, _ := b.do("POST", "/auth/web/login", map[string]string{"api_key": e.toks["alice"]},
		map[string]string{"Sec-Fetch-Site": "cross-site", "Origin": "https://evil.example"}); resp.StatusCode != 403 {
		t.Fatalf("cross-site login (login CSRF): %d", resp.StatusCode)
	}
	resp, _ := b.do("POST", "/auth/web/login", map[string]string{"api_key": e.toks["alice"]}, nil)
	if resp.StatusCode != 200 {
		t.Fatalf("login: %d", resp.StatusCode)
	}
	sc, cc := b.cookies["olh_session"], b.cookies["olh_csrf"]
	if sc == nil || cc == nil {
		t.Fatalf("cookies not set: %v", b.cookies)
	}
	if !sc.HttpOnly || sc.SameSite != http.SameSiteStrictMode || !strings.HasPrefix(sc.Value, "olh_s_") {
		t.Fatalf("session cookie attributes: %+v", sc)
	}
	if cc.HttpOnly || len(cc.Value) != 64 {
		t.Fatalf("csrf cookie: %+v", cc)
	}

	// GET works with the cookie alone.
	if resp, _ := b.do("GET", "/v1/me", nil, nil); resp.StatusCode != 200 {
		t.Fatalf("me via cookie: %d", resp.StatusCode)
	}
	create := map[string]any{"model": "fake"}
	if resp, _ := b.do("POST", "/v1/sessions", create, nil); resp.StatusCode != 403 {
		t.Fatalf("POST without CSRF token: %d", resp.StatusCode)
	}
	if resp, _ := b.do("POST", "/v1/sessions", create, map[string]string{"X-CSRF-Token": strings.Repeat("0", 64)}); resp.StatusCode != 403 {
		t.Fatalf("POST with wrong CSRF token: %d", resp.StatusCode)
	}
	hdr := b.csrf()
	hdr["Sec-Fetch-Site"], hdr["Origin"] = "cross-site", "https://evil.example"
	if resp, _ := b.do("POST", "/v1/sessions", create, hdr); resp.StatusCode != 403 {
		t.Fatalf("cross-site POST: %d", resp.StatusCode)
	}
	hdr = b.csrf()
	hdr["Sec-Fetch-Site"] = "same-origin"
	resp, body := b.do("POST", "/v1/sessions", create, hdr)
	if resp.StatusCode != 201 {
		t.Fatalf("same-origin POST: %d %s", resp.StatusCode, body)
	}
	var s store.Session
	_ = json.Unmarshal(body, &s)
	var got map[string]any
	_, body = b.do("GET", "/v1/sessions/"+s.ID, nil, nil)
	_ = json.Unmarshal(body, &got)
	if _, ok := got["last_event_seq"]; !ok || got["id"] != s.ID {
		t.Fatalf("session response: %s", body)
	}

	// A cookie carrying an API key (not a login session) is refused.
	evil := &browser{t: t, base: e.srv.URL, cookies: map[string]*http.Cookie{"olh_session": {Name: "olh_session", Value: e.toks["alice"]}}}
	if resp, _ := evil.do("GET", "/v1/me", nil, nil); resp.StatusCode != 401 {
		t.Fatalf("api key in cookie: %d", resp.StatusCode)
	}

	// Logout needs CSRF too, and revokes the session server-side.
	stolen := *b.cookies["olh_session"]
	if resp, _ := b.do("POST", "/auth/logout", nil, nil); resp.StatusCode != 403 {
		t.Fatalf("logout without CSRF: %d", resp.StatusCode)
	}
	if resp, _ := b.do("POST", "/auth/logout", nil, b.csrf()); resp.StatusCode != 204 {
		t.Fatalf("logout: %d", resp.StatusCode)
	}
	if b.cookies["olh_session"] != nil {
		t.Fatal("session cookie not cleared")
	}
	replay := &browser{t: t, base: e.srv.URL, cookies: map[string]*http.Cookie{"olh_session": &stolen}}
	if resp, _ := replay.do("GET", "/v1/me", nil, nil); resp.StatusCode != 401 {
		t.Fatalf("revoked session still valid: %d", resp.StatusCode)
	}

	// Bearer clients are unaffected by CSRF rules.
	if c := e.call(t, "alice", "POST", "/v1/sessions", create, nil); c != 201 {
		t.Fatalf("bearer POST: %d", c)
	}
}

func TestSecureCookieNamesAndOIDCStateBinding(t *testing.T) {
	cfg, _ := config.Parse([]byte("server: {public_url: 'https://harness.example.com'}\n"))
	s := &Server{Cfg: cfg}
	if s.sessionCookie() != "__Host-olh_session" || s.csrfCookie() != "__Host-olh_csrf" || !s.secureCookies() {
		t.Fatal("https deployments must use __Host- Secure cookies")
	}
	rec := httptest.NewRecorder()
	s.setLoginCookies(rec, "olh_s_x", time.Now().Add(time.Hour))
	for _, c := range rec.Result().Cookies() {
		if !c.Secure || c.Path != "/" || c.Domain != "" {
			t.Fatalf("cookie %s not __Host- compliant: %+v", c.Name, c)
		}
	}

	// A web OIDC callback without the state cookie from this browser fails.
	e := setup(t)
	srv := &Server{Cfg: cfg, Store: e.st}
	req := httptest.NewRequest("GET", "/auth/oidc/callback?state=abc&code=x", nil)
	rec = httptest.NewRecorder()
	srv.finishWebOIDC(rec, req, "abc", &auth.CallbackResult{User: &store.User{ID: "u"}, CLIPort: auth.WebLogin})
	if rec.Code != 403 {
		t.Fatalf("missing state cookie: %d", rec.Code)
	}
	req.AddCookie(&http.Cookie{Name: oidcStateCookie, Value: "other"})
	rec = httptest.NewRecorder()
	srv.finishWebOIDC(rec, req, "abc", &auth.CallbackResult{User: &store.User{ID: "u"}, CLIPort: auth.WebLogin})
	if rec.Code != 403 {
		t.Fatalf("mismatched state cookie: %d", rec.Code)
	}
}

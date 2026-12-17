package server

// Browser support: the embedded web UI, cookie sessions and CSRF defences.
//
// The API keeps accepting bearer tokens (CLI, automation). Browsers get a
// session token in an HttpOnly, SameSite=Strict cookie that scripts cannot
// read. Every state-changing request authenticated by that cookie must also
// pass:
//   - net/http.CrossOriginProtection (Sec-Fetch-Site / Origin checks), and
//   - a double-submit token: the X-CSRF-Token header must equal the
//     readable olh_csrf cookie, which a cross-site page cannot read or set
//     (the __Host- prefix stops subdomains from planting it over HTTPS).
//
// The UI is static files with a strict CSP (no inline script, no eval, no
// third-party origins), and it renders all model and tool output with
// textContent, never as HTML.

import (
	"compress/gzip"
	"crypto/rand"
	"crypto/subtle"
	"embed"
	"encoding/hex"
	"io"
	"io/fs"
	"log/slog"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/pcmerc/llm-open-harness/internal/auth"
	"github.com/pcmerc/llm-open-harness/internal/config"
)

//go:embed ui
var uiFiles embed.FS

// uiCSP lets the page draw diagrams (blob: images) with the diagram frame
// and play answers read aloud by the server (blob: audio).
const uiCSP = "default-src 'none'; script-src 'self'; style-src 'self'; connect-src 'self'; img-src 'self' data: blob:; media-src blob:; " +
	"frame-src 'self'; frame-ancestors 'none'; base-uri 'none'; form-action 'self'"

// frameCSP is for ui/frame/: the diagram renderer, a sandboxed frame (an
// opaque origin: no cookies, storage or access to the page) that may only
// run the server's own scripts and can't load or send anything. Mermaid
// puts styles inline in the SVG it makes.
const frameCSP = "default-src 'none'; script-src 'self'; style-src 'unsafe-inline'; img-src data:; font-src data:; " +
	"frame-ancestors 'self'; base-uri 'none'; form-action 'none'; sandbox allow-scripts"

const oidcStateCookie = "olh_oidc_state"

// serveGzipped serves a script kept gzipped in the UI files (name + ".gz"):
// as is to browsers that accept gzip, unpacked to others.
func serveGzipped(w http.ResponseWriter, r *http.Request, files fs.FS, name string) bool {
	if !strings.HasSuffix(name, ".js") {
		return false
	}
	f, err := files.Open(name + ".gz")
	if err != nil {
		return false
	}
	defer f.Close()
	h := w.Header()
	h.Set("Content-Type", "text/javascript; charset=utf-8")
	h.Set("Vary", "Accept-Encoding")
	if strings.Contains(r.Header.Get("Accept-Encoding"), "gzip") {
		h.Set("Content-Encoding", "gzip")
		_, _ = io.Copy(w, f)
		return true
	}
	zr, err := gzip.NewReader(f)
	if err != nil {
		http.Error(w, "unreadable file", http.StatusInternalServerError)
		return true
	}
	_, _ = io.Copy(w, zr)
	return true
}

func (s *Server) secureCookies() bool {
	return s.Cfg.Server.TLSCertFile != "" || strings.HasPrefix(s.Cfg.Server.PublicURL, "https://")
}

// Cookie names use the __Host- prefix whenever cookies are Secure.
func (s *Server) cookieName(base string) string {
	if s.secureCookies() {
		return "__Host-" + base
	}
	return base
}

func (s *Server) sessionCookie() string { return s.cookieName("olh_session") }
func (s *Server) csrfCookie() string    { return s.cookieName("olh_csrf") }

func (s *Server) setLoginCookies(w http.ResponseWriter, token string, exp time.Time) {
	b := make([]byte, 32)
	_, _ = rand.Read(b)
	http.SetCookie(w, &http.Cookie{Name: s.sessionCookie(), Value: token, Path: "/", Expires: exp,
		HttpOnly: true, Secure: s.secureCookies(), SameSite: http.SameSiteStrictMode})
	http.SetCookie(w, &http.Cookie{Name: s.csrfCookie(), Value: hex.EncodeToString(b), Path: "/", Expires: exp,
		HttpOnly: false, Secure: s.secureCookies(), SameSite: http.SameSiteStrictMode})
}

func (s *Server) clearLoginCookies(w http.ResponseWriter) {
	for _, n := range []string{s.sessionCookie(), s.csrfCookie()} {
		http.SetCookie(w, &http.Cookie{Name: n, Value: "", Path: "/", MaxAge: -1,
			HttpOnly: n == s.sessionCookie(), Secure: s.secureCookies(), SameSite: http.SameSiteStrictMode})
	}
}

func (s *Server) newCrossOrigin() *http.CrossOriginProtection {
	cop := http.NewCrossOriginProtection()
	if u, err := url.Parse(s.Cfg.Server.PublicURL); err == nil && u.Scheme != "" && u.Host != "" {
		// Behind a reverse proxy the Host header may differ from the public origin.
		if err := cop.AddTrustedOrigin(u.Scheme + "://" + u.Host); err != nil {
			slog.Warn("cannot trust public_url origin for CSRF checks", "err", err)
		}
	}
	return cop
}

func safeMethod(m string) bool {
	return m == http.MethodGet || m == http.MethodHead || m == http.MethodOptions
}

// checkCSRF validates a cookie-authenticated request.
func (s *Server) checkCSRF(r *http.Request) bool {
	if safeMethod(r.Method) {
		return true
	}
	if s.cop.Check(r) != nil {
		return false
	}
	c, err := r.Cookie(s.csrfCookie())
	hdr := r.Header.Get("X-CSRF-Token")
	return err == nil && len(c.Value) == 64 && subtle.ConstantTimeCompare([]byte(c.Value), []byte(hdr)) == 1
}

// credentials extracts the token and whether it came from the cookie.
func (s *Server) credentials(r *http.Request) (tok string, cookie bool) {
	if t, ok := strings.CutPrefix(r.Header.Get("Authorization"), "Bearer "); ok {
		return t, false
	}
	if c, err := r.Cookie(s.sessionCookie()); err == nil {
		return c.Value, true
	}
	return "", false
}

// webLogin exchanges an API key for a browser session (for deployments
// without SSO). The key itself is never stored in the browser.
func (s *Server) webLogin(w http.ResponseWriter, r *http.Request) {
	if s.cop.Check(r) != nil {
		writeErr(w, 403, "cross-origin request rejected")
		return
	}
	var in struct {
		APIKey string `json:"api_key"`
	}
	if !readJSON(w, r, &in) {
		return
	}
	p, err := s.Tokens.Verify(r.Context(), strings.TrimSpace(in.APIKey))
	if err != nil || p.TokenKind != "api_key" {
		_ = s.Store.Audit(r.Context(), "", "auth.web_login_failed", "", s.clientIP(r), nil)
		writeErr(w, 401, "invalid API key")
		return
	}
	_ = s.Store.Audit(r.Context(), p.User.ID, "auth.web_login", p.User.ID, s.clientIP(r), nil)
	// The key is the first factor; the harness's own factors are the second.
	s.afterFirstFactor(w, r, firstFactor{user: p.User, source: "api_key", cliPort: auth.WebLogin, mode: config.MFAHarness}, false)
}

// startWebOIDC binds the OIDC state to this browser so a login started by
// someone else cannot be completed here (login CSRF).
func (s *Server) startWebOIDC(w http.ResponseWriter, r *http.Request) {
	// fresh=1 signs the person in again at the provider, for a re-check.
	u, err := s.OIDC.LoginURL(r.Context(), r.PathValue("provider"), auth.WebLogin, r.URL.Query().Get("fresh") == "1")
	if err != nil {
		writeErr(w, 400, err.Error())
		return
	}
	pu, err := url.Parse(u)
	if err != nil {
		s.internal(w, r, err)
		return
	}
	// Lax: the callback is a top-level navigation back from the IdP.
	http.SetCookie(w, &http.Cookie{Name: oidcStateCookie, Value: pu.Query().Get("state"), Path: "/auth/oidc/callback",
		MaxAge: 600, HttpOnly: true, Secure: s.secureCookies(), SameSite: http.SameSiteLaxMode})
	http.Redirect(w, r, u, http.StatusFound)
}

func (s *Server) finishWebOIDC(w http.ResponseWriter, r *http.Request, state string, res *auth.CallbackResult) {
	http.SetCookie(w, &http.Cookie{Name: oidcStateCookie, Value: "", Path: "/auth/oidc/callback", MaxAge: -1,
		HttpOnly: true, Secure: s.secureCookies(), SameSite: http.SameSiteLaxMode})
	c, err := r.Cookie(oidcStateCookie)
	if err != nil || state == "" || subtle.ConstantTimeCompare([]byte(c.Value), []byte(state)) != 1 {
		_ = s.Store.Audit(r.Context(), res.User.ID, "auth.sso_state_mismatch", res.User.ID, s.clientIP(r), nil)
		writeErr(w, 403, "login was not started in this browser")
		return
	}
	s.afterFirstFactor(w, r, ssoFactor(res), true)
}

// uiHandler serves the embedded UI with its own CSP.
func (s *Server) uiHandler() http.Handler {
	sub, err := fs.Sub(uiFiles, "ui")
	if err != nil {
		panic(err)
	}
	files := http.StripPrefix("/ui/", http.FileServerFS(sub))
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		h := w.Header()
		h.Set("Content-Security-Policy", uiCSP)
		h.Set("Cross-Origin-Opener-Policy", "same-origin")
		h.Set("Cross-Origin-Resource-Policy", "same-origin")
		// The microphone is for voice input, on this page only (the
		// sandboxed frame is another origin), and only when it is on.
		mic := "microphone=()"
		if s.Cfg.Voice.MicrophoneOn() {
			mic = "microphone=(self)"
		}
		h.Set("Permissions-Policy", "camera=(), "+mic+", geolocation=()")
		h.Set("Cache-Control", "no-cache")
		if strings.HasSuffix(r.URL.Path, "/") && r.URL.Path != "/ui/" {
			http.NotFound(w, r) // no directory listings
			return
		}
		switch {
		case strings.HasPrefix(r.URL.Path, "/ui/frame/"):
			// The sandboxed frame has an opaque origin, so its own script
			// is a cross-origin load.
			h.Set("Content-Security-Policy", frameCSP)
			h.Set("Permissions-Policy", "camera=(), microphone=(), geolocation=()")
			h.Set("X-Frame-Options", "SAMEORIGIN")
			h.Set("Cross-Origin-Resource-Policy", "cross-origin")
		case strings.HasPrefix(r.URL.Path, "/ui/vendor/"):
			h.Set("Cross-Origin-Resource-Policy", "cross-origin")
			h.Set("Cache-Control", "public, max-age=31536000, immutable") // versioned paths
			if serveGzipped(w, r, sub, strings.TrimPrefix(r.URL.Path, "/ui/")) {
				return
			}
		}
		files.ServeHTTP(w, r)
	})
}

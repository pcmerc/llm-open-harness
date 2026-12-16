package server

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/pcmerc/llm-open-harness/internal/auth"
	"github.com/pcmerc/llm-open-harness/internal/config"
	"github.com/pcmerc/llm-open-harness/internal/store"
)

type mfaCreds struct {
	secret   string
	recovery []string
}

// mfaLogin signs who in in a new browser with their API key and passes
// MFA: the first time it sets up an authenticator app, later it uses a
// recovery code (each TOTP code works once, and tests sign in quickly).
func mfaLogin(t *testing.T, e *env, who string) *browser {
	t.Helper()
	b := &browser{t: t, base: e.srv.URL, cookies: map[string]*http.Cookie{}}
	resp, body := b.do("POST", "/auth/web/login", map[string]string{"api_key": e.toks[who]}, nil)
	if resp.StatusCode != 200 {
		t.Fatalf("login: %d %s", resp.StatusCode, body)
	}
	var next struct{ MFA string }
	_ = json.Unmarshal(body, &next)
	switch next.MFA {
	case "":
		return b
	case "setup":
		resp, body = b.do("POST", "/auth/mfa/setup", map[string]string{"kind": "totp"}, nil)
		var s struct{ Secret, URI, QR string }
		if resp.StatusCode != 200 || json.Unmarshal(body, &s) != nil || s.Secret == "" {
			t.Fatalf("setup: %d %s", resp.StatusCode, body)
		}
		resp, body = b.do("POST", "/auth/mfa/setup/finish", map[string]string{"kind": "totp", "name": "Phone",
			"code": auth.TOTPCode(s.Secret, time.Now())}, nil)
		var out struct {
			RecoveryCodes []string `json:"recovery_codes"`
		}
		if resp.StatusCode != 200 || json.Unmarshal(body, &out) != nil || len(out.RecoveryCodes) != auth.RecoveryCodes {
			t.Fatalf("setup finish: %d %s", resp.StatusCode, body)
		}
		e.mfa[who] = &mfaCreds{secret: s.Secret, recovery: out.RecoveryCodes}
	case "verify":
		c := e.mfa[who]
		if c == nil || len(c.recovery) == 0 {
			t.Fatalf("%s has no recovery code left", who)
		}
		code := c.recovery[0]
		c.recovery = c.recovery[1:]
		if resp, body := b.do("POST", "/auth/mfa/verify", map[string]string{"method": "recovery", "code": code}, nil); resp.StatusCode != 200 {
			t.Fatalf("verify: %d %s", resp.StatusCode, body)
		}
	default:
		t.Fatalf("login answer %s", body)
	}
	if b.cookies["olh_session"] == nil || b.cookies["olh_mfa"] != nil {
		t.Fatalf("after MFA: cookies %v", b.cookies)
	}
	return b
}

func errCode(body []byte) string {
	var v struct{ Code string }
	_ = json.Unmarshal(body, &v)
	return v.Code
}

func TestMFASignIn(t *testing.T) {
	e := setup(t)
	b := &browser{t: t, base: e.srv.URL, cookies: map[string]*http.Cookie{}}
	resp, body := b.do("POST", "/auth/web/login", map[string]string{"api_key": e.toks["alice"]}, nil)
	if resp.StatusCode != 200 || !strings.Contains(string(body), `"mfa":"setup"`) || b.cookies["olh_session"] != nil {
		t.Fatalf("login without a factor: %d %s %v", resp.StatusCode, body, b.cookies)
	}
	mc := b.cookies["olh_mfa"]
	if mc == nil || !mc.HttpOnly || mc.SameSite != http.SameSiteStrictMode {
		t.Fatalf("challenge cookie %+v", mc)
	}
	// The challenge cookie is no session.
	if resp, _ := b.do("GET", "/v1/me", nil, nil); resp.StatusCode != 401 {
		t.Fatalf("me during the challenge: %d", resp.StatusCode)
	}
	resp, body = b.do("GET", "/auth/mfa", nil, nil)
	var st struct {
		Email   string
		Setup   bool
		Allowed map[string]bool
		CLI     bool
	}
	if resp.StatusCode != 200 || json.Unmarshal(body, &st) != nil || !st.Setup || st.Email != "alice@example.com" ||
		!st.Allowed["totp"] || st.Allowed["passkey"] || st.CLI {
		t.Fatalf("status: %d %s", resp.StatusCode, body)
	}
	if resp, body := b.do("POST", "/auth/mfa/setup", map[string]string{"kind": "passkey"}, nil); resp.StatusCode != 400 {
		t.Fatalf("passkey without public_url: %d %s", resp.StatusCode, body)
	}
	hdr := map[string]string{"Sec-Fetch-Site": "cross-site", "Origin": "https://evil.example"}
	if resp, _ := b.do("POST", "/auth/mfa/setup", map[string]string{"kind": "totp"}, hdr); resp.StatusCode != 403 {
		t.Fatalf("cross-site setup: %d", resp.StatusCode)
	}
	resp, body = b.do("POST", "/auth/mfa/setup", map[string]string{"kind": "totp"}, nil)
	var s struct{ Secret, URI, QR string }
	if resp.StatusCode != 200 || json.Unmarshal(body, &s) != nil || !strings.HasPrefix(s.URI, "otpauth://totp/") ||
		!strings.HasPrefix(s.QR, "data:image/png;base64,") {
		t.Fatalf("setup: %d %s", resp.StatusCode, body)
	}
	if resp, body := b.do("POST", "/auth/mfa/setup/finish", map[string]string{"kind": "totp", "code": "000000"}, nil); resp.StatusCode != 401 || errCode(body) != "mfa_wrong" {
		t.Fatalf("wrong setup code: %d %s", resp.StatusCode, body)
	}
	if resp, body := b.do("POST", "/auth/mfa/setup/finish", map[string]string{"kind": "totp", "name": "Line\nbreak",
		"code": auth.TOTPCode(s.Secret, time.Now())}, nil); resp.StatusCode != 400 {
		t.Fatalf("bad name: %d %s", resp.StatusCode, body)
	}
	resp, body = b.do("POST", "/auth/mfa/setup/finish", map[string]string{"kind": "totp", "name": "Phone", "code": auth.TOTPCode(s.Secret, time.Now())}, nil)
	var fin struct {
		Redirect      string
		RecoveryCodes []string `json:"recovery_codes"`
	}
	if resp.StatusCode != 200 || json.Unmarshal(body, &fin) != nil || fin.Redirect != "/ui/" || len(fin.RecoveryCodes) != 10 {
		t.Fatalf("finish: %d %s", resp.StatusCode, body)
	}
	if b.cookies["olh_session"] == nil || b.cookies["olh_mfa"] != nil {
		t.Fatalf("cookies after MFA: %v", b.cookies)
	}
	var me struct {
		MFA struct {
			Required bool
			Method   string
		}
	}
	if resp, body := b.do("GET", "/v1/me", nil, nil); resp.StatusCode != 200 || json.Unmarshal(body, &me) != nil || !me.MFA.Required || me.MFA.Method != "totp" {
		t.Fatalf("me: %d %s", resp.StatusCode, body)
	}
	// The challenge is spent.
	if resp, _ := b.do("POST", "/auth/mfa/verify", map[string]string{"method": "totp", "code": "123456"}, nil); resp.StatusCode != 401 {
		t.Fatalf("reused challenge: %d", resp.StatusCode)
	}

	// A second sign-in asks for the factor; setting up another is refused.
	b2 := &browser{t: t, base: e.srv.URL, cookies: map[string]*http.Cookie{}}
	if resp, body := b2.do("POST", "/auth/web/login", map[string]string{"api_key": e.toks["alice"]}, nil); !strings.Contains(string(body), `"mfa":"verify"`) {
		t.Fatalf("second login: %d %s", resp.StatusCode, body)
	}
	if resp, _ := b2.do("POST", "/auth/mfa/setup", map[string]string{"kind": "totp"}, nil); resp.StatusCode != 403 {
		t.Fatalf("setup with a factor: %d", resp.StatusCode)
	}
	// The code used to set up the app is spent.
	if resp, body := b2.do("POST", "/auth/mfa/verify", map[string]string{"method": "totp", "code": auth.TOTPCode(s.Secret, time.Now())}, nil); resp.StatusCode != 401 {
		t.Fatalf("reused TOTP code: %d %s", resp.StatusCode, body)
	}
	resp, body = b2.do("POST", "/auth/mfa/verify", map[string]string{"method": "recovery", "code": strings.ToUpper(fin.RecoveryCodes[0])}, nil)
	if resp.StatusCode != 200 || !strings.Contains(string(body), `"recovery_left":9`) {
		t.Fatalf("recovery code: %d %s", resp.StatusCode, body)
	}
	// A recovery code works once.
	b3 := &browser{t: t, base: e.srv.URL, cookies: map[string]*http.Cookie{}}
	b3.do("POST", "/auth/web/login", map[string]string{"api_key": e.toks["alice"]}, nil)
	if resp, _ := b3.do("POST", "/auth/mfa/verify", map[string]string{"method": "recovery", "code": fin.RecoveryCodes[0]}, nil); resp.StatusCode != 401 {
		t.Fatalf("recovery code reused: %d", resp.StatusCode)
	}
	// Wrong answers end the challenge after 5.
	for i := 0; i < 4; i++ {
		b3.do("POST", "/auth/mfa/verify", map[string]string{"method": "totp", "code": "000000"}, nil)
	}
	if b3.cookies["olh_mfa"] != nil {
		t.Fatal("challenge outlived 5 wrong answers")
	}
	if resp, body := b3.do("POST", "/auth/mfa/verify", map[string]string{"method": "recovery", "code": fin.RecoveryCodes[1]}, nil); resp.StatusCode != 401 || errCode(body) != "mfa_expired" {
		t.Fatalf("after the challenge ended: %d %s", resp.StatusCode, body)
	}

	acts := auditActions(t, e)
	for _, a := range []string{"auth.web_login", "mfa.factor_add", "mfa.recovery_new", "auth.mfa_passed", "auth.mfa_failed", "mfa.recovery_used"} {
		if !acts[a] {
			t.Errorf("no %s audit entry", a)
		}
	}
}

func auditActions(t *testing.T, e *env) map[string]bool {
	t.Helper()
	es, err := e.st.ListAudit(context.Background(), 500)
	if err != nil {
		t.Fatal(err)
	}
	out := map[string]bool{}
	for _, a := range es {
		out[a.Action] = true
	}
	return out
}

func TestMFARecentCheckAndAPIKeys(t *testing.T) {
	e := setup(t)
	e.srvCfg.Auth.APIKeys.AdminActions = false // the default
	team := map[string]any{"name": "Ops"}
	var resp struct{ Error, Code string }
	if c := e.call(t, "admin", "POST", "/v1/admin/teams", team, &resp); c != 403 || resp.Code != "mfa_sign_in" {
		t.Fatalf("admin action with an API key: %d %+v", c, resp)
	}
	if c := e.call(t, "admin", "GET", "/v1/admin/users", nil, nil); c != 200 {
		t.Fatalf("admin read with an API key: %d", c)
	}
	if c := e.call(t, "alice", "POST", "/v1/apikeys", map[string]any{"name": "k"}, &resp); c != 403 || resp.Code != "mfa_sign_in" {
		t.Fatalf("key made with a key: %d %+v", c, resp)
	}

	b := mfaLogin(t, e, "admin")
	if r, body := b.do("POST", "/v1/admin/teams", team, b.csrf()); r.StatusCode != 201 {
		t.Fatalf("admin action right after MFA: %d %s", r.StatusCode, body)
	}
	// An hour later the session needs a re-check.
	hash := e.server.Tokens.Hash(b.cookies["olh_session"].Value)
	if err := e.st.SetTokenMFA(context.Background(), hash, time.Now().Add(-time.Hour), "totp"); err != nil {
		t.Fatal(err)
	}
	r, body := b.do("POST", "/v1/admin/teams", map[string]any{"name": "Dev"}, b.csrf())
	if r.StatusCode != 403 || errCode(body) != "mfa_recent" {
		t.Fatalf("stale MFA: %d %s", r.StatusCode, body)
	}
	if r, body := b.do("GET", "/v1/admin/users", nil, nil); r.StatusCode != 200 || !strings.Contains(string(body), `"mfa_factors":1`) {
		t.Fatalf("reads need no re-check: %d %s", r.StatusCode, body)
	}
	// The setup code is spent: the next step's code works.
	next := auth.TOTPCode(e.mfa["admin"].secret, time.Now().Add(30*time.Second))
	if r, body := b.do("POST", "/v1/me/mfa/verify", map[string]string{"method": "totp", "code": next}, b.csrf()); r.StatusCode != 200 {
		t.Fatalf("re-check: %d %s", r.StatusCode, body)
	}
	if r, body := b.do("POST", "/v1/admin/teams", map[string]any{"name": "Dev"}, b.csrf()); r.StatusCode != 201 {
		t.Fatalf("after the re-check: %d %s", r.StatusCode, body)
	}
	if c := e.call(t, "admin", "POST", "/v1/me/mfa/verify", map[string]string{"method": "totp", "code": "1"}, nil); c != 403 {
		t.Fatalf("re-check with an API key: %d", c)
	}

	// API keys are made from a session that passed MFA, within the cap.
	if r, body := b.do("POST", "/v1/apikeys", map[string]any{"name": "ci", "ttl_days": 91}, b.csrf()); r.StatusCode != 400 {
		t.Fatalf("key past max_days: %d %s", r.StatusCode, body)
	}
	r, body = b.do("POST", "/v1/apikeys", map[string]any{"name": "ci"}, b.csrf())
	var k struct {
		Key    string
		Record store.Token
	}
	if r.StatusCode != 201 || json.Unmarshal(body, &k) != nil || k.Record.ExpiresAt.After(time.Now().Add(91*24*time.Hour)) {
		t.Fatalf("make key: %d %s", r.StatusCode, body)
	}
	e.srvCfg.Auth.APIKeys.AdminActions = true
	e.toks["ci"] = k.Key
	if c := e.call(t, "ci", "POST", "/v1/admin/teams", map[string]any{"name": "QA"}, nil); c != 201 {
		t.Fatalf("admin_actions on: %d", c)
	}

	// Turning keys off for a role stops existing keys and refuses new ones.
	ab := mfaLogin(t, e, "bob")
	e.server.Tokens.KeyAllowed = config.APIKeys{Roles: []string{"admin"}}.RoleAllowed
	e.srvCfg.Auth.APIKeys.Roles = []string{"admin"}
	if c := e.call(t, "alice", "GET", "/v1/me", nil, nil); c != 401 {
		t.Fatalf("operator key with keys off for operators: %d", c)
	}
	if r, body := ab.do("POST", "/v1/apikeys", map[string]any{"name": "x"}, ab.csrf()); r.StatusCode != 403 {
		t.Fatalf("key for a role without keys: %d %s", r.StatusCode, body)
	}
}

func TestMFAFactorsAndReset(t *testing.T) {
	e := setup(t)
	b := mfaLogin(t, e, "alice")
	var mine struct {
		Required     bool
		Factors      []store.MFAFactor
		RecoveryLeft int `json:"recovery_left"`
		Method       string
		FreshUntil   time.Time `json:"fresh_until"`
	}
	r, body := b.do("GET", "/v1/me/mfa", nil, nil)
	if r.StatusCode != 200 || json.Unmarshal(body, &mine) != nil || len(mine.Factors) != 1 || mine.RecoveryLeft != 10 ||
		mine.Method != "totp" || time.Until(mine.FreshUntil) < 10*time.Minute || strings.Contains(string(body), e.mfa["alice"].secret) {
		t.Fatalf("my mfa: %d %s", r.StatusCode, body)
	}
	first := mine.Factors[0].ID
	if r, _ := b.do("DELETE", "/v1/me/mfa/factors/"+first, nil, b.csrf()); r.StatusCode != 409 {
		t.Fatalf("removing the only factor: %d", r.StatusCode)
	}
	r, body = b.do("POST", "/v1/me/mfa/factors", map[string]string{"kind": "totp"}, b.csrf())
	var s struct{ Secret string }
	if r.StatusCode != 200 || json.Unmarshal(body, &s) != nil {
		t.Fatalf("add factor: %d %s", r.StatusCode, body)
	}
	r, body = b.do("POST", "/v1/me/mfa/factors/finish", map[string]string{"kind": "totp", "name": "Tablet", "code": auth.TOTPCode(s.Secret, time.Now())}, b.csrf())
	if r.StatusCode != 201 || strings.Contains(string(body), "recovery_codes") {
		t.Fatalf("finish adding: %d %s", r.StatusCode, body)
	}
	if r, _ := b.do("DELETE", "/v1/me/mfa/factors/"+first, nil, b.csrf()); r.StatusCode != 204 {
		t.Fatalf("remove: %d", r.StatusCode)
	}
	r, body = b.do("POST", "/v1/me/mfa/recovery", nil, b.csrf())
	if r.StatusCode != 200 || strings.Count(string(body), "-") != 10 {
		t.Fatalf("new recovery codes: %d %s", r.StatusCode, body)
	}
	// Bob can't touch Alice's factors.
	bb := mfaLogin(t, e, "bob")
	if r, _ := bb.do("DELETE", "/v1/me/mfa/factors/"+first, nil, bb.csrf()); r.StatusCode != 404 {
		t.Fatalf("someone else's factor: %d", r.StatusCode)
	}

	// Wrong re-checks in a row lock the checks.
	for i := 0; i < mfaMaxFailures; i++ {
		bb.do("POST", "/v1/me/mfa/verify", map[string]string{"method": "totp", "code": "000000"}, bb.csrf())
	}
	good := auth.TOTPCode(e.mfa["bob"].secret, time.Now().Add(30*time.Second))
	if r, body := bb.do("POST", "/v1/me/mfa/verify", map[string]string{"method": "totp", "code": good}, bb.csrf()); r.StatusCode != 429 || errCode(body) != "mfa_locked" {
		t.Fatalf("after %d failures: %d %s", mfaMaxFailures, r.StatusCode, body)
	}

	// An admin resets Alice's factors: her sessions end, her key works,
	// and her next browser sign-in sets up a factor again.
	var users []struct {
		ID, Email string
	}
	e.call(t, "admin", "GET", "/v1/admin/users", nil, &users)
	var aliceID string
	for _, u := range users {
		if u.Email == "alice@example.com" {
			aliceID = u.ID
		}
	}
	if c := e.call(t, "alice", "DELETE", "/v1/admin/users/"+aliceID+"/mfa", nil, nil); c != 403 {
		t.Fatalf("operator reset: %d", c)
	}
	if c := e.call(t, "admin", "DELETE", "/v1/admin/users/"+aliceID+"/mfa", nil, nil); c != 204 {
		t.Fatalf("reset: %d", c)
	}
	if r, _ := b.do("GET", "/v1/me", nil, nil); r.StatusCode != 401 {
		t.Fatalf("session after reset: %d", r.StatusCode)
	}
	if c := e.call(t, "alice", "GET", "/v1/me", nil, nil); c != 200 {
		t.Fatalf("key after reset: %d", c)
	}
	nb := &browser{t: t, base: e.srv.URL, cookies: map[string]*http.Cookie{}}
	if _, body := nb.do("POST", "/auth/web/login", map[string]string{"api_key": e.toks["alice"]}, nil); !strings.Contains(string(body), `"mfa":"setup"`) {
		t.Fatalf("sign-in after reset: %s", body)
	}
	acts := auditActions(t, e)
	for _, a := range []string{"mfa.factor_remove", "mfa.reset", "auth.mfa_locked"} {
		if !acts[a] {
			t.Errorf("no %s audit entry", a)
		}
	}
}

func TestMFAOptional(t *testing.T) {
	e := setup(t)
	e.srvCfg.Auth.MFA.Mode = config.MFAOptional
	e.srvCfg.Auth.APIKeys.AdminActions = false
	b := &browser{t: t, base: e.srv.URL, cookies: map[string]*http.Cookie{}}
	if r, body := b.do("POST", "/auth/web/login", map[string]string{"api_key": e.toks["admin"]}, nil); r.StatusCode != 200 || b.cookies["olh_session"] == nil {
		t.Fatalf("login without a factor: %d %s", r.StatusCode, body)
	}
	old := &browser{t: t, base: e.srv.URL, cookies: map[string]*http.Cookie{}}
	old.do("POST", "/auth/web/login", map[string]string{"api_key": e.toks["admin"]}, nil)
	var me struct {
		MFA struct{ Mode string } `json:"mfa"`
	}
	if _, body := b.do("GET", "/v1/me", nil, nil); json.Unmarshal(body, &me) != nil || me.MFA.Mode != "optional" {
		t.Fatalf("me: %s", body)
	}
	// Nobody has turned it on: no re-checks, keys may administer.
	if c := e.call(t, "admin", "POST", "/v1/admin/teams", map[string]any{"name": "Ops"}, nil); c != 201 {
		t.Fatalf("admin with a key: %d", c)
	}
	if r, body := b.do("POST", "/v1/admin/teams", map[string]any{"name": "Ops2"}, b.csrf()); r.StatusCode != 201 {
		t.Fatalf("admin without a factor: %d %s", r.StatusCode, body)
	}
	// The admin turns it on; that session counts as checked from now.
	_, body := b.do("POST", "/v1/me/mfa/factors", map[string]string{"kind": "totp"}, b.csrf())
	var s struct{ Secret string }
	_ = json.Unmarshal(body, &s)
	if r, body := b.do("POST", "/v1/me/mfa/factors/finish", map[string]string{"kind": "totp", "code": auth.TOTPCode(s.Secret, time.Now())}, b.csrf()); r.StatusCode != 201 ||
		!strings.Contains(string(body), "recovery_codes") {
		t.Fatalf("finish: %d %s", r.StatusCode, body)
	}
	if r, body := b.do("POST", "/v1/admin/teams", map[string]any{"name": "Ops3"}, b.csrf()); r.StatusCode != 201 {
		t.Fatalf("admin right after turning MFA on: %d %s", r.StatusCode, body)
	}
	// Their session from before has no check, so it is re-checked now.
	if r, body := old.do("POST", "/v1/me/mfa/recovery", nil, old.csrf()); r.StatusCode != 403 || errCode(body) != "mfa_recent" {
		t.Fatalf("older session: %d %s", r.StatusCode, body)
	}
	// Their next sign-in asks for the factor.
	b2 := &browser{t: t, base: e.srv.URL, cookies: map[string]*http.Cookie{}}
	if _, body := b2.do("POST", "/auth/web/login", map[string]string{"api_key": e.toks["admin"]}, nil); !strings.Contains(string(body), `"mfa":"verify"`) {
		t.Fatalf("login with a factor: %s", body)
	}
	// Optional MFA lets them remove their last factor.
	var m struct {
		Factors []struct{ ID string } `json:"factors"`
	}
	_, body = b.do("GET", "/v1/me/mfa", nil, nil)
	if json.Unmarshal(body, &m) != nil || len(m.Factors) != 1 {
		t.Fatalf("factors: %s", body)
	}
	if r, body := b.do("DELETE", "/v1/me/mfa/factors/"+m.Factors[0].ID, nil, b.csrf()); r.StatusCode != 204 {
		t.Fatalf("remove last factor: %d %s", r.StatusCode, body)
	}
}

func TestMFAOff(t *testing.T) {
	e := setup(t)
	// The admin set up a factor while MFA was required.
	mfaLogin(t, e, "admin")
	e.srvCfg.Auth.MFA.Mode = config.MFAOff
	e.srvCfg.Auth.APIKeys.AdminActions = false
	b := &browser{t: t, base: e.srv.URL, cookies: map[string]*http.Cookie{}}
	if r, body := b.do("POST", "/auth/web/login", map[string]string{"api_key": e.toks["admin"]}, nil); r.StatusCode != 200 ||
		b.cookies["olh_session"] == nil || strings.Contains(string(body), `"mfa"`) {
		t.Fatalf("login with MFA off ignores factors: %d %s", r.StatusCode, body)
	}
	for _, rt := range [][2]string{{"GET", "/v1/me/mfa"}, {"POST", "/v1/me/mfa/factors"}, {"GET", "/auth/mfa"}} {
		if r, body := b.do(rt[0], rt[1], map[string]string{"kind": "totp"}, b.csrf()); r.StatusCode != 404 || errCode(body) != "mfa_off" {
			t.Fatalf("%s %s with MFA off: %d %s", rt[0], rt[1], r.StatusCode, body)
		}
	}
	if r, body := b.do("POST", "/v1/admin/teams", map[string]any{"name": "Ops"}, b.csrf()); r.StatusCode != 201 {
		t.Fatalf("no re-checks with MFA off: %d %s", r.StatusCode, body)
	}
	if c := e.call(t, "admin", "POST", "/v1/admin/teams", map[string]any{"name": "Ops2"}, nil); c != 201 {
		t.Fatalf("admin with a key, MFA off: %d", c)
	}
	// Admins can still clear factors set up earlier.
	u, _ := e.st.GetUserByEmail(context.Background(), "admin@example.com")
	if r, body := b.do("DELETE", "/v1/admin/users/"+u.ID+"/mfa", nil, b.csrf()); r.StatusCode != 204 {
		t.Fatalf("reset with MFA off: %d %s", r.StatusCode, body)
	}
}

func TestMFANext(t *testing.T) {
	e := setup(t)
	ctx := context.Background()
	u, _ := e.st.GetUserByEmail(ctx, "alice@example.com")
	at := time.Now().Add(-time.Minute)
	for _, c := range []struct {
		name          string
		mode          string
		token, factor bool
		done, setup   bool
		method        string
		err           error
	}{
		{"auto, token MFA", config.MFAAuto, true, false, true, false, "sso:okta", nil},
		{"auto, no token MFA", config.MFAAuto, false, false, false, true, "", nil},
		{"token, token MFA", config.MFAToken, true, false, true, false, "sso:okta", nil},
		{"token, no token MFA", config.MFAToken, false, false, false, false, "", errNoTokenMFA},
		{"harness ignores the token", config.MFAHarness, true, false, false, true, "", nil},
		{"auto with a factor", config.MFAAuto, false, true, false, false, "", nil},
	} {
		t.Run(c.name, func(t *testing.T) {
			if c.factor {
				_ = e.st.AddMFAFactor(ctx, &store.MFAFactor{UserID: u.ID, Kind: store.FactorTOTP, Secret: auth.NewTOTPSecret()}, 10)
				defer e.st.ResetMFA(ctx, u.ID)
			}
			done, mfaAt, method, setup, err := e.server.mfaNext(ctx, firstFactor{user: u, source: "sso:okta", mode: c.mode, tokenMFA: c.token, authTime: at})
			if done != c.done || setup != c.setup || method != c.method || err != c.err || (method != "" && !mfaAt.Equal(at)) {
				t.Fatalf("got done=%v setup=%v method=%q err=%v", done, setup, method, err)
			}
		})
	}
	// Optional: no factor, no challenge; off: never, whatever the token says.
	e.srvCfg.Auth.MFA.Mode = config.MFAOptional
	if done, _, method, _, err := e.server.mfaNext(ctx, firstFactor{user: u, source: "sso:okta", mode: config.MFAAuto}); !done || method != "" || err != nil {
		t.Fatalf("optional without a factor: done=%v method=%q err=%v", done, method, err)
	}
	e.srvCfg.Auth.MFA.Mode = config.MFAOff
	_ = e.st.AddMFAFactor(ctx, &store.MFAFactor{UserID: u.ID, Kind: store.FactorTOTP, Secret: auth.NewTOTPSecret()}, 10)
	for _, mode := range []string{config.MFAAuto, config.MFAToken} {
		if done, _, method, _, err := e.server.mfaNext(ctx, firstFactor{user: u, source: "sso:okta", mode: mode, tokenMFA: true, authTime: at}); !done || method != "" || err != nil {
			t.Fatalf("off (%s): done=%v method=%q err=%v", mode, done, method, err)
		}
	}
}

// A CLI sign-in that needs the harness's factor finishes in the browser:
// the CLI gets its one-time code (by loopback redirect or on the code
// page) only after MFA, and the session it trades it for records MFA.
func TestMFAChallengeForCLI(t *testing.T) {
	e := setup(t)
	ctx := context.Background()
	u, _ := e.st.GetUserByEmail(ctx, "alice@example.com")
	secret := auth.NewTOTPSecret()
	if err := e.st.AddMFAFactor(ctx, &store.MFAFactor{UserID: u.ID, Kind: store.FactorTOTP, Secret: secret}, 10); err != nil {
		t.Fatal(err)
	}
	for i, port := range []int{4242, 0} {
		rec := httptest.NewRecorder()
		if err := e.server.startChallenge(ctx, rec, firstFactor{user: u, source: "sso:okta", cliPort: port, mode: config.MFAAuto}); err != nil {
			t.Fatal(err)
		}
		b := &browser{t: t, base: e.srv.URL, cookies: map[string]*http.Cookie{}}
		for _, c := range rec.Result().Cookies() {
			b.cookies[c.Name] = c
		}
		if r, body := b.do("GET", "/auth/mfa", nil, nil); r.StatusCode != 200 || !strings.Contains(string(body), `"cli":true`) {
			t.Fatalf("status: %d %s", r.StatusCode, body)
		}
		code := auth.TOTPCode(secret, time.Now().Add(time.Duration(i)*30*time.Second))
		r, body := b.do("POST", "/auth/mfa/verify", map[string]string{"method": "totp", "code": code}, nil)
		var out struct{ Redirect, Code string }
		if r.StatusCode != 200 || json.Unmarshal(body, &out) != nil {
			t.Fatalf("verify: %d %s", r.StatusCode, body)
		}
		if b.cookies["olh_session"] != nil {
			t.Fatal("a CLI sign-in set browser session cookies")
		}
		login := out.Code
		if port > 0 {
			pu, err := url.Parse(out.Redirect)
			if err != nil || pu.Host != "127.0.0.1:4242" || pu.Path != "/callback" {
				t.Fatalf("redirect %q", out.Redirect)
			}
			login = pu.Query().Get("code")
		}
		tok, _, err := e.server.Tokens.ExchangeCode(ctx, login)
		if err != nil {
			t.Fatal(err)
		}
		p, err := e.server.Tokens.Verify(ctx, tok)
		if err != nil || p.MFAMethod != "totp" || time.Since(p.MFAAt) > time.Minute {
			t.Fatalf("CLI session: %+v %v", p, err)
		}
	}
}

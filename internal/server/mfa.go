package server

// Multi-factor authentication.
//
// A sign-in has two steps. The first factor is SSO (OIDC) or, without
// SSO, an API key pasted in the browser. What happens next is decided by
// mfaNext:
//   - the ID token reports MFA (amr/acr) and the provider's mfa setting
//     accepts it: the session starts, MFA met at the token's auth_time;
//   - otherwise, when the person has factors of the harness's own
//     (authenticator app, passkey) or MFA is required: a challenge. The
//     browser gets an HttpOnly, SameSite=Strict cookie naming it and the
//     UI's #/mfa page asks for a factor (or sets the first one up). Only
//     then does the session start, or the CLI get its login code.
//
// A login session records when and how it passed MFA. Sensitive routes
// (administration, new API keys, factor changes) need an MFA check within
// auth.mfa.recent; the person re-checks with a factor (or signs in again
// with SSO) and the session's MFA time moves forward. API keys carry no
// second factor: they can't make keys or change factors, and do
// administration only with auth.api_keys.admin_actions.
//
// Wrong answers count per challenge (mfaMaxAttempts, then sign in again)
// and per person (mfaMaxFailures in a row lock checks for mfaLock).

import (
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"rsc.io/qr"

	"github.com/pcmerc/llm-open-harness/internal/auth"
	"github.com/pcmerc/llm-open-harness/internal/config"
	"github.com/pcmerc/llm-open-harness/internal/store"
)

const (
	mfaChallengeTTL = 10 * time.Minute
	mfaMaxAttempts  = 5
	mfaMaxFailures  = 10
	mfaLock         = 15 * time.Minute
)

// Route re-check levels.
const (
	recentAdmin   = "admin"   // API keys only with auth.api_keys.admin_actions
	recentSession = "session" // never API keys
)

func (s *Server) mfaRoutes(a func(m, p string, perm auth.Permission, h http.HandlerFunc) route) []route {
	ipl := func(m, p string, h http.HandlerFunc) route {
		return route{method: m, pattern: p, public: true, ipLimited: true, h: s.mfaOn(h)}
	}
	me := func(m, p string, h http.HandlerFunc) route { return a(m, p, "", s.mfaOn(h)) }
	sess := func(m, p string, h http.HandlerFunc) route {
		rt := me(m, p, h)
		rt.recent = recentSession
		return rt
	}
	return []route{
		ipl("GET", "/auth/mfa", s.mfaStatus),
		ipl("POST", "/auth/mfa/passkey", s.mfaPasskeyOptions),
		ipl("POST", "/auth/mfa/verify", s.mfaVerify),
		ipl("POST", "/auth/mfa/setup", s.mfaSetupBegin),
		ipl("POST", "/auth/mfa/setup/finish", s.mfaSetupFinish),
		ipl("POST", "/auth/mfa/cancel", s.mfaCancel),

		me("GET", "/v1/me/mfa", s.myMFA),
		me("POST", "/v1/me/mfa/passkey", s.stepUpPasskeyOptions),
		me("POST", "/v1/me/mfa/verify", s.stepUpVerify),
		sess("POST", "/v1/me/mfa/factors", s.addFactorBegin),
		sess("POST", "/v1/me/mfa/factors/finish", s.addFactorFinish),
		sess("DELETE", "/v1/me/mfa/factors/{id}", s.deleteFactor),
		sess("POST", "/v1/me/mfa/recovery", s.newRecoveryCodes),
		// Resets work with MFA off too, to clear factors set up earlier.
		a("DELETE", "/v1/admin/users/{id}/mfa", auth.PermUsersManage, s.adminResetMFA),
	}
}

// mfaOn answers 404 while two-step sign-in is off (auth.mfa.mode: off).
func (s *Server) mfaOn(h http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if s.Cfg.Auth.MFA.IsOff() {
			writeErrCode(w, 404, "mfa_off", "two-step sign-in is off on this server")
			return
		}
		h(w, r)
	}
}

// setupMFA applies the API key settings and readies passkeys.
func (s *Server) setupMFA() {
	if s.Tokens != nil {
		k := s.Cfg.Auth.APIKeys
		s.Tokens.KeyAllowed, s.Tokens.KeyMaxAge = k.RoleAllowed, k.MaxAge()
	}
	m := s.Cfg.Auth.MFA
	if !m.PasskeysOn() || s.passkeys != nil {
		return
	}
	if s.Cfg.Server.PublicURL == "" {
		slog.Info("passkeys are off: they need server.public_url")
		return
	}
	pk, err := auth.NewPasskeys(m.Issuer, s.Cfg.Server.PublicURL)
	if err != nil {
		slog.Warn("passkeys are off", "err", err)
		return
	}
	s.passkeys = pk
}

func (s *Server) mfaCookie() string { return s.cookieName("olh_mfa") }

// ---------- the sign-in decision ----------

// firstFactor is a sign-in whose first step passed.
type firstFactor struct {
	user     *store.User
	source   string // "sso:<provider>" or "api_key"
	cliPort  int    // auth.WebLogin, 0 (code page) or a CLI's loopback port
	mode     string // the provider's mfa setting (api_key: harness)
	tokenMFA bool
	authTime time.Time
}

var errNoTokenMFA = errors.New("the identity provider didn't report MFA for this sign-in")

// mfaNext decides what a sign-in needs: done (the session can start, with
// MFA at mfaAt by method, or without MFA when method is ""), or a
// challenge (setup: the person has no factor yet and sets one up).
func (s *Server) mfaNext(ctx context.Context, f firstFactor) (done bool, mfaAt time.Time, method string, setup bool, err error) {
	if s.Cfg.Auth.MFA.IsOff() {
		return true, time.Time{}, "", false, nil
	}
	required := s.Cfg.Auth.MFA.IsRequired()
	if f.tokenMFA && f.mode != config.MFAHarness {
		return true, f.authTime, f.source, false, nil
	}
	if f.mode == config.MFAToken {
		if required {
			return false, time.Time{}, "", false, errNoTokenMFA
		}
		return true, time.Time{}, "", false, nil
	}
	n, err := s.Store.CountMFAFactors(ctx, f.user.ID)
	if err != nil {
		return false, time.Time{}, "", false, err
	}
	switch {
	case n > 0:
		return false, time.Time{}, "", false, nil
	case required:
		return false, time.Time{}, "", true, nil
	}
	return true, time.Time{}, "", false, nil
}

// startChallenge stores a sign-in challenge and gives the browser its
// cookie.
func (s *Server) startChallenge(ctx context.Context, w http.ResponseWriter, f firstFactor) error {
	tok := auth.NewChallengeToken()
	c := &store.MFAChallenge{Hash: s.Tokens.Hash(tok), UserID: f.user.ID, Purpose: store.ChallengeLogin,
		Source: f.source, CLIPort: f.cliPort, Data: "{}", ExpiresAt: time.Now().Add(mfaChallengeTTL)}
	if err := s.Store.PutMFAChallenge(ctx, c); err != nil {
		return err
	}
	http.SetCookie(w, &http.Cookie{Name: s.mfaCookie(), Value: tok, Path: "/", MaxAge: int(mfaChallengeTTL.Seconds()),
		HttpOnly: true, Secure: s.secureCookies(), SameSite: http.SameSiteStrictMode})
	return nil
}

func (s *Server) clearMFACookie(w http.ResponseWriter) {
	http.SetCookie(w, &http.Cookie{Name: s.mfaCookie(), Value: "", Path: "/", MaxAge: -1,
		HttpOnly: true, Secure: s.secureCookies(), SameSite: http.SameSiteStrictMode})
}

// signInDone ends a sign-in: a browser session (cookies), or a login code
// for a CLI. It returns what the browser does next.
func (s *Server) signInDone(ctx context.Context, w http.ResponseWriter, userID string, cliPort int, mfaAt time.Time, method string) (map[string]any, error) {
	if cliPort == auth.WebLogin {
		tok, exp, err := s.Tokens.IssueSession(ctx, userID, mfaAt, method)
		if err != nil {
			return nil, err
		}
		s.setLoginCookies(w, tok, exp)
		return map[string]any{"redirect": "/ui/"}, nil
	}
	code, err := s.Tokens.IssueLoginCode(ctx, userID, mfaAt, method)
	if err != nil {
		return nil, err
	}
	if cliPort > 0 {
		// Loopback redirect (RFC 8252). Only a one-time, 2-minute code travels in the URL.
		return map[string]any{"redirect": fmt.Sprintf("http://127.0.0.1:%d/callback?code=%s", cliPort, url.QueryEscape(code))}, nil
	}
	return map[string]any{"code": code}, nil
}

// ---------- challenge state ----------

// challengeData is a challenge's state (sealed): a factor being set up
// (kind, the TOTP secret or the passkey ceremony) or a passkey check.
type challengeData struct {
	Kind   string `json:"kind,omitempty"`
	Secret string `json:"secret,omitempty"`
	State  string `json:"state,omitempty"`
	Check  string `json:"check,omitempty"`
}

func readData(c *store.MFAChallenge) challengeData {
	var d challengeData
	_ = json.Unmarshal([]byte(c.Data), &d)
	return d
}

func (s *Server) saveData(ctx context.Context, c *store.MFAChallenge, d challengeData) error {
	b, _ := json.Marshal(d)
	c.Data = string(b)
	return s.Store.SetMFAChallengeData(ctx, c)
}

// loginChallenge loads the sign-in challenge named by the browser's
// cookie. POSTs must be same-origin.
func (s *Server) loginChallenge(w http.ResponseWriter, r *http.Request) (*store.MFAChallenge, *store.User, bool) {
	if !safeMethod(r.Method) && s.cop.Check(r) != nil {
		writeErr(w, 403, "cross-origin request rejected")
		return nil, nil, false
	}
	ck, err := r.Cookie(s.mfaCookie())
	if err == nil && len(ck.Value) <= 128 && strings.HasPrefix(ck.Value, "olh_m_") {
		c, err := s.Store.GetMFAChallenge(r.Context(), s.Tokens.Hash(ck.Value))
		if err == nil && c.Purpose == store.ChallengeLogin {
			u, err := s.Store.GetUser(r.Context(), c.UserID)
			if err == nil && !u.Disabled {
				return c, u, true
			}
		}
	}
	s.clearMFACookie(w)
	writeErrCode(w, 401, "mfa_expired", "this sign-in has expired; sign in again")
	return nil, nil, false
}

// sessionChallenge is the re-check or set-up challenge of a login session
// (one of each at a time). It is keyed by the session, not by a cookie.
func (s *Server) sessionChallengeHash(p *auth.Principal, purpose string) string {
	h := sha256.Sum256([]byte(purpose + "|" + p.TokenHash))
	return hex.EncodeToString(h[:])
}

func (s *Server) sessionChallenge(ctx context.Context, p *auth.Principal, purpose string) (*store.MFAChallenge, error) {
	c, err := s.Store.GetMFAChallenge(ctx, s.sessionChallengeHash(p, purpose))
	if err != nil {
		return nil, err
	}
	if c.UserID != p.User.ID || c.SessionHash != p.TokenHash || c.Purpose != purpose {
		return nil, store.ErrNotFound
	}
	return c, nil
}

func (s *Server) newSessionChallenge(ctx context.Context, p *auth.Principal, purpose string, d challengeData) error {
	b, _ := json.Marshal(d)
	return s.Store.PutMFAChallenge(ctx, &store.MFAChallenge{Hash: s.sessionChallengeHash(p, purpose), UserID: p.User.ID,
		Purpose: purpose, SessionHash: p.TokenHash, Data: string(b), ExpiresAt: time.Now().Add(mfaChallengeTTL)})
}

// ---------- checking a factor ----------

type mfaAnswer struct {
	Method     string          `json:"method"` // totp | recovery | passkey
	Code       string          `json:"code"`
	Credential json.RawMessage `json:"credential"`
}

// checkFactor checks an answer. On success it returns the method; on
// failure it has written the response. onWrong (if set) runs before a
// wrong answer's response is written, so it may still set cookies.
func (s *Server) checkFactor(w http.ResponseWriter, r *http.Request, u *store.User, in mfaAnswer, passkeyState, purpose string, onWrong func()) (string, bool) {
	ctx := r.Context()
	if until, err := s.Store.MFALockedUntil(ctx, u.ID); err != nil {
		s.internal(w, r, err)
		return "", false
	} else if !until.IsZero() {
		w.Header().Set("Retry-After", strconv.Itoa(int(time.Until(until).Seconds())+1))
		writeErrCode(w, 429, "mfa_locked", "too many wrong answers: try again after "+until.Format("15:04")+" UTC")
		return "", false
	}
	ok, err := false, error(nil)
	switch in.Method {
	case store.FactorTOTP:
		if len(in.Code) > 32 {
			break
		}
		var fs []*store.MFAFactor
		if fs, err = s.Store.ListMFAFactors(ctx, u.ID, store.FactorTOTP); err != nil {
			break
		}
		for _, f := range fs {
			if step, good := auth.CheckTOTP(f.Secret, in.Code, f.LastStep, time.Now()); good {
				// A code works once, even when two requests race.
				ok = s.Store.UseTOTP(ctx, f.ID, step) == nil
				break
			}
		}
	case "recovery":
		if len(in.Code) > 64 {
			break
		}
		if err = s.Store.UseRecoveryCode(ctx, u.ID, s.Tokens.HashRecovery(u.ID, in.Code)); err == nil {
			ok = true
			s.auditAs(r, u.ID, "mfa.recovery_used", u.ID, map[string]any{"purpose": purpose})
			s.Store.EnqueueMail(ctx, u.ID, store.MailSecurity, u.ID)
		} else if errors.Is(err, store.ErrNotFound) {
			err = nil
		}
	case store.FactorPasskey:
		if s.passkeys == nil || passkeyState == "" {
			writeErr(w, 400, "start the passkey check first")
			return "", false
		}
		var fs []*store.MFAFactor
		if fs, err = s.Store.ListMFAFactors(ctx, u.ID, store.FactorPasskey); err != nil {
			break
		}
		var have []auth.Passkey
		if have, err = auth.LoadPasskeys(fs); err != nil {
			break
		}
		id, cred, perr := s.passkeys.FinishLogin(u, have, passkeyState, in.Credential)
		if perr == nil {
			err = s.Store.UpdatePasskey(ctx, id, cred)
			ok = err == nil
		} else {
			slog.Info("passkey check failed", "user_id", u.ID, "err", perr)
		}
	default:
		writeErr(w, 400, "method must be totp, recovery or passkey")
		return "", false
	}
	if err != nil {
		s.internal(w, r, err)
		return "", false
	}
	if !ok {
		locked, err := s.Store.MFAFailed(ctx, u.ID, mfaMaxFailures, mfaLock)
		if err != nil {
			s.internal(w, r, err)
			return "", false
		}
		s.auditAs(r, u.ID, "auth.mfa_failed", u.ID, map[string]any{"method": in.Method, "purpose": purpose})
		if locked {
			s.auditAs(r, u.ID, "auth.mfa_locked", u.ID, map[string]any{"minutes": int(mfaLock.Minutes())})
		}
		if onWrong != nil {
			onWrong()
		}
		writeErrCode(w, 401, "mfa_wrong", "that didn't work; check it and try again")
		return "", false
	}
	if err := s.Store.MFASucceeded(ctx, u.ID); err != nil {
		slog.Warn("mfa: failure count not reset", "user_id", u.ID, "err", err)
	}
	return in.Method, true
}

// auditAs records an audit event for a person who isn't signed in yet.
func (s *Server) auditAs(r *http.Request, actor, action, target string, detail any) {
	if err := s.Store.Audit(context.WithoutCancel(r.Context()), actor, action, target, s.clientIP(r), detail); err != nil {
		slog.Error("audit write failed", "action", action, "err", err)
	}
}

// ---------- sign-in challenge routes (/auth/mfa) ----------

func (s *Server) factorSummary(ctx context.Context, userID string) (map[string]int, error) {
	fs, err := s.Store.ListMFAFactors(ctx, userID, "")
	if err != nil {
		return nil, err
	}
	out := map[string]int{store.FactorTOTP: 0, store.FactorPasskey: 0}
	for _, f := range fs {
		out[f.Kind]++
	}
	n, err := s.Store.CountRecoveryCodes(ctx, userID)
	out["recovery"] = n
	return out, err
}

func (s *Server) allowedFactors() map[string]bool {
	return map[string]bool{store.FactorTOTP: s.Cfg.Auth.MFA.TOTPOn(), store.FactorPasskey: s.passkeys != nil}
}

func (s *Server) mfaStatus(w http.ResponseWriter, r *http.Request) {
	c, u, ok := s.loginChallenge(w, r)
	if !ok {
		return
	}
	have, err := s.factorSummary(r.Context(), u.ID)
	if err != nil {
		s.internal(w, r, err)
		return
	}
	writeJSON(w, 200, map[string]any{"email": u.Email, "setup": have[store.FactorTOTP]+have[store.FactorPasskey] == 0,
		"have": have, "allowed": s.allowedFactors(), "cli": c.CLIPort != auth.WebLogin, "expires_at": c.ExpiresAt})
}

func (s *Server) mfaPasskeyOptions(w http.ResponseWriter, r *http.Request) {
	c, u, ok := s.loginChallenge(w, r)
	if !ok {
		return
	}
	opts, state, ok := s.passkeyOptions(w, r, u)
	if !ok {
		return
	}
	d := readData(c)
	d.Check = state
	if err := s.saveData(r.Context(), c, d); err != nil {
		s.internal(w, r, err)
		return
	}
	writeJSON(w, 200, opts)
}

// passkeyOptions begins a passkey check for u.
func (s *Server) passkeyOptions(w http.ResponseWriter, r *http.Request, u *store.User) (any, string, bool) {
	if s.passkeys == nil {
		writeErr(w, 400, "passkeys are off on this server")
		return nil, "", false
	}
	fs, err := s.Store.ListMFAFactors(r.Context(), u.ID, store.FactorPasskey)
	if err != nil {
		s.internal(w, r, err)
		return nil, "", false
	}
	have, err := auth.LoadPasskeys(fs)
	if err != nil {
		s.internal(w, r, err)
		return nil, "", false
	}
	if len(have) == 0 {
		writeErr(w, 400, "you have no passkey")
		return nil, "", false
	}
	opts, state, err := s.passkeys.BeginLogin(u, have)
	if err != nil {
		s.internal(w, r, err)
		return nil, "", false
	}
	return opts, state, true
}

func (s *Server) mfaVerify(w http.ResponseWriter, r *http.Request) {
	c, u, ok := s.loginChallenge(w, r)
	if !ok {
		return
	}
	var in mfaAnswer
	if !readJSON(w, r, &in) {
		return
	}
	method, ok := s.checkFactor(w, r, u, in, readData(c).Check, store.ChallengeLogin, s.failChallenge(w, r, c))
	if !ok {
		return
	}
	s.finishChallenge(w, r, c, u, method, nil)
}

// finishChallenge completes a sign-in challenge once (the challenge is
// deleted first, so a second answer can't reuse it).
func (s *Server) finishChallenge(w http.ResponseWriter, r *http.Request, c *store.MFAChallenge, u *store.User, method string, extra map[string]any) {
	if err := s.Store.TakeMFAChallenge(r.Context(), c.Hash); err != nil {
		s.clearMFACookie(w)
		writeErrCode(w, 401, "mfa_expired", "this sign-in has expired; sign in again")
		return
	}
	s.clearMFACookie(w)
	out, err := s.signInDone(r.Context(), w, u.ID, c.CLIPort, time.Now().UTC(), method)
	if err != nil {
		s.internal(w, r, err)
		return
	}
	s.auditAs(r, u.ID, "auth.mfa_passed", u.ID, map[string]any{"method": method, "purpose": store.ChallengeLogin, "source": c.Source})
	if left, err := s.Store.CountRecoveryCodes(r.Context(), u.ID); err == nil && method == "recovery" {
		out["recovery_left"] = left
	}
	for k, v := range extra {
		out[k] = v
	}
	writeJSON(w, 200, out)
}

// failChallenge counts a wrong answer to a sign-in challenge; after
// mfaMaxAttempts the challenge is gone and so is its cookie.
func (s *Server) failChallenge(w http.ResponseWriter, r *http.Request, c *store.MFAChallenge) func() {
	return func() {
		if gone, _ := s.Store.FailMFAChallenge(r.Context(), c.Hash, mfaMaxAttempts); gone {
			s.clearMFACookie(w)
		}
	}
}

func (s *Server) mfaCancel(w http.ResponseWriter, r *http.Request) {
	c, _, ok := s.loginChallenge(w, r)
	if !ok {
		return
	}
	_ = s.Store.TakeMFAChallenge(r.Context(), c.Hash)
	s.clearMFACookie(w)
	w.WriteHeader(204)
}

// ---------- setting up a factor ----------

type setupInput struct {
	Kind       string          `json:"kind"`
	Name       string          `json:"name"`
	Code       string          `json:"code"`
	Credential json.RawMessage `json:"credential"`
}

// beginSetup starts setting up a factor of kind for u and returns what
// the browser shows (TOTP: the secret and QR code; passkey: options).
func (s *Server) beginSetup(w http.ResponseWriter, r *http.Request, u *store.User, kind string) (challengeData, map[string]any, bool) {
	if !s.allowedFactors()[kind] {
		writeErr(w, 400, "kind must be one of the factors this server allows (totp, passkey)")
		return challengeData{}, nil, false
	}
	if n, err := s.Store.CountMFAFactors(r.Context(), u.ID); err != nil {
		s.internal(w, r, err)
		return challengeData{}, nil, false
	} else if n >= s.Cfg.Auth.MFA.MaxFactors {
		writeErr(w, 409, fmt.Sprintf("you have %d factors, the most allowed; remove one first", n))
		return challengeData{}, nil, false
	}
	d := challengeData{Kind: kind}
	if kind == store.FactorTOTP {
		d.Secret = auth.NewTOTPSecret()
		uri := auth.TOTPURI(s.Cfg.Auth.MFA.Issuer, u.Email, d.Secret)
		out := map[string]any{"kind": kind, "secret": d.Secret, "uri": uri}
		if code, err := qr.Encode(uri, qr.M); err == nil {
			out["qr"] = "data:image/png;base64," + base64.StdEncoding.EncodeToString(code.PNG())
		}
		return d, out, true
	}
	fs, err := s.Store.ListMFAFactors(r.Context(), u.ID, store.FactorPasskey)
	if err != nil {
		s.internal(w, r, err)
		return challengeData{}, nil, false
	}
	have, err := auth.LoadPasskeys(fs)
	if err != nil {
		s.internal(w, r, err)
		return challengeData{}, nil, false
	}
	opts, state, err := s.passkeys.BeginRegister(u, have)
	if err != nil {
		s.internal(w, r, err)
		return challengeData{}, nil, false
	}
	d.State = state
	return d, map[string]any{"kind": kind, "options": opts}, true
}

// finishSetup checks the new factor and stores it. first reports that it
// is the person's first factor: they get recovery codes.
func (s *Server) finishSetup(w http.ResponseWriter, r *http.Request, u *store.User, d challengeData, in setupInput, onWrong func()) (f *store.MFAFactor, first bool, ok bool) {
	if d.Kind == "" || in.Kind != d.Kind {
		writeErr(w, 400, "start setting up this kind of factor first")
		return nil, false, false
	}
	name := strings.TrimSpace(in.Name)
	if utf8.RuneCountInString(name) > 60 || strings.ContainsAny(name, "\r\n") {
		writeErr(w, 400, "name: at most 60 characters on one line")
		return nil, false, false
	}
	f = &store.MFAFactor{UserID: u.ID, Kind: d.Kind, Name: name}
	switch d.Kind {
	case store.FactorTOTP:
		step, good := auth.CheckTOTP(d.Secret, in.Code, 0, time.Now())
		if !good {
			onWrong()
			writeErrCode(w, 401, "mfa_wrong", "that code didn't match; check the app's clock and try the newest code")
			return nil, false, false
		}
		f.Secret, f.LastStep = d.Secret, step
		if f.Name == "" {
			f.Name = "Authenticator app"
		}
	case store.FactorPasskey:
		fs, err := s.Store.ListMFAFactors(r.Context(), u.ID, store.FactorPasskey)
		if err != nil {
			s.internal(w, r, err)
			return nil, false, false
		}
		have, err := auth.LoadPasskeys(fs)
		if err != nil {
			s.internal(w, r, err)
			return nil, false, false
		}
		cred, err := s.passkeys.FinishRegister(u, have, d.State, in.Credential)
		if err != nil {
			slog.Info("passkey set-up failed", "user_id", u.ID, "err", err)
			onWrong()
			writeErrCode(w, 401, "mfa_wrong", "the passkey couldn't be set up; try again")
			return nil, false, false
		}
		f.Secret = cred
		if f.Name == "" {
			f.Name = "Passkey"
		}
	}
	n, err := s.Store.CountMFAFactors(r.Context(), u.ID)
	if err != nil {
		s.internal(w, r, err)
		return nil, false, false
	}
	if err := s.Store.AddMFAFactor(r.Context(), f, s.Cfg.Auth.MFA.MaxFactors); err != nil {
		if errors.Is(err, store.ErrLimit) {
			writeErr(w, 409, "you have the most factors allowed; remove one first")
		} else {
			s.internal(w, r, err)
		}
		return nil, false, false
	}
	s.auditAs(r, u.ID, "mfa.factor_add", f.ID, map[string]any{"kind": f.Kind})
	s.Store.EnqueueMail(r.Context(), u.ID, store.MailSecurity, u.ID)
	return f, n == 0, true
}

// recoveryCodes replaces a person's recovery codes and returns them (shown
// once).
func (s *Server) recoveryCodes(ctx context.Context, userID string) ([]string, error) {
	codes := auth.NewRecoveryCodes(auth.RecoveryCodes)
	hs := make([]string, len(codes))
	for i, c := range codes {
		hs[i] = s.Tokens.HashRecovery(userID, c)
	}
	return codes, s.Store.ReplaceRecoveryCodes(ctx, userID, hs)
}

// mfaSetupBegin sets up the first factor of a person signing in. Only
// people with no factor may: everyone else answers with one they have.
func (s *Server) mfaSetupBegin(w http.ResponseWriter, r *http.Request) {
	c, u, ok := s.loginChallenge(w, r)
	if !ok {
		return
	}
	var in struct {
		Kind string `json:"kind"`
	}
	if !readJSON(w, r, &in) {
		return
	}
	if n, err := s.Store.CountMFAFactors(r.Context(), u.ID); err != nil {
		s.internal(w, r, err)
		return
	} else if n > 0 {
		writeErr(w, 403, "you already have a factor: use it to sign in, then add more under Security")
		return
	}
	d, out, ok := s.beginSetup(w, r, u, in.Kind)
	if !ok {
		return
	}
	if err := s.saveData(r.Context(), c, d); err != nil {
		s.internal(w, r, err)
		return
	}
	writeJSON(w, 200, out)
}

func (s *Server) mfaSetupFinish(w http.ResponseWriter, r *http.Request) {
	c, u, ok := s.loginChallenge(w, r)
	if !ok {
		return
	}
	var in setupInput
	if !readJSON(w, r, &in) {
		return
	}
	if n, err := s.Store.CountMFAFactors(r.Context(), u.ID); err != nil {
		s.internal(w, r, err)
		return
	} else if n > 0 {
		writeErr(w, 403, "you already have a factor: use it to sign in")
		return
	}
	f, _, ok := s.finishSetup(w, r, u, readData(c), in, s.failChallenge(w, r, c))
	if !ok {
		return
	}
	codes, err := s.recoveryCodes(r.Context(), u.ID)
	if err != nil {
		s.internal(w, r, err)
		return
	}
	s.auditAs(r, u.ID, "mfa.recovery_new", u.ID, nil)
	s.finishChallenge(w, r, c, u, f.Kind, map[string]any{"recovery_codes": codes})
}

// ---------- signed in: status, re-check, factors ----------

func (s *Server) myMFA(w http.ResponseWriter, r *http.Request) {
	p := principal(r)
	fs, err := s.Store.ListMFAFactors(r.Context(), p.User.ID, "")
	if err != nil {
		s.internal(w, r, err)
		return
	}
	if fs == nil {
		fs = []*store.MFAFactor{}
	}
	left, err := s.Store.CountRecoveryCodes(r.Context(), p.User.ID)
	if err != nil {
		s.internal(w, r, err)
		return
	}
	m := s.Cfg.Auth.MFA
	out := map[string]any{"mode": m.Mode, "required": m.IsRequired(), "recent_minutes": int(m.Recent.Minutes()), "factors": fs,
		"recovery_left": left, "allowed": s.allowedFactors(), "auth": p.TokenKind, "max_factors": m.MaxFactors}
	if p.TokenKind == "session" {
		out["method"] = p.MFAMethod
		if !p.MFAAt.IsZero() {
			out["at"] = p.MFAAt
			out["fresh_until"] = p.MFAAt.Add(m.Recent)
		}
		// People whose sign-in MFA came from SSO re-check by signing in
		// again there.
		if prov, ok := strings.CutPrefix(p.MFAMethod, "sso:"); ok && s.OIDC != nil {
			out["sso"] = prov
		}
	}
	if until, err := s.Store.MFALockedUntil(r.Context(), p.User.ID); err == nil && !until.IsZero() {
		out["locked_until"] = until
	}
	writeJSON(w, 200, out)
}

// sessionOnly refuses API keys for routes that act on a login session.
func sessionOnly(w http.ResponseWriter, p *auth.Principal) bool {
	if p.TokenKind != "session" {
		writeErrCode(w, 403, "mfa_sign_in", "this needs a sign-in in the browser or with harness login, not an API key")
		return false
	}
	return true
}

func (s *Server) stepUpPasskeyOptions(w http.ResponseWriter, r *http.Request) {
	p := principal(r)
	if !sessionOnly(w, p) {
		return
	}
	opts, state, ok := s.passkeyOptions(w, r, p.User)
	if !ok {
		return
	}
	if err := s.newSessionChallenge(r.Context(), p, store.ChallengeStepUp, challengeData{Check: state}); err != nil {
		s.internal(w, r, err)
		return
	}
	writeJSON(w, 200, opts)
}

// stepUpVerify re-checks a signed-in person: their session's MFA time
// moves to now.
func (s *Server) stepUpVerify(w http.ResponseWriter, r *http.Request) {
	p := principal(r)
	if !sessionOnly(w, p) {
		return
	}
	var in mfaAnswer
	if !readJSON(w, r, &in) {
		return
	}
	var c *store.MFAChallenge
	state := ""
	if in.Method == store.FactorPasskey {
		var err error
		if c, err = s.sessionChallenge(r.Context(), p, store.ChallengeStepUp); err == nil {
			state = readData(c).Check
		}
	}
	method, ok := s.checkFactor(w, r, p.User, in, state, store.ChallengeStepUp, nil)
	if c != nil {
		_ = s.Store.TakeMFAChallenge(r.Context(), c.Hash)
	}
	if !ok {
		return
	}
	at := time.Now().UTC()
	if err := s.Store.SetTokenMFA(r.Context(), p.TokenHash, at, method); err != nil {
		s.internal(w, r, err)
		return
	}
	s.audit(r, "auth.mfa_passed", p.User.ID, map[string]any{"method": method, "purpose": store.ChallengeStepUp})
	out := map[string]any{"at": at, "fresh_until": at.Add(s.Cfg.Auth.MFA.Recent)}
	if method == "recovery" {
		out["recovery_left"], _ = s.Store.CountRecoveryCodes(r.Context(), p.User.ID)
	}
	writeJSON(w, 200, out)
}

func (s *Server) addFactorBegin(w http.ResponseWriter, r *http.Request) {
	p := principal(r)
	if !sessionOnly(w, p) {
		return
	}
	var in struct {
		Kind string `json:"kind"`
	}
	if !readJSON(w, r, &in) {
		return
	}
	d, out, ok := s.beginSetup(w, r, p.User, in.Kind)
	if !ok {
		return
	}
	if err := s.newSessionChallenge(r.Context(), p, store.ChallengeEnroll, d); err != nil {
		s.internal(w, r, err)
		return
	}
	writeJSON(w, 200, out)
}

func (s *Server) addFactorFinish(w http.ResponseWriter, r *http.Request) {
	p := principal(r)
	if !sessionOnly(w, p) {
		return
	}
	var in setupInput
	if !readJSON(w, r, &in) {
		return
	}
	c, err := s.sessionChallenge(r.Context(), p, store.ChallengeEnroll)
	if err != nil {
		writeErr(w, 400, "start setting up the factor first (or it took more than 10 minutes)")
		return
	}
	f, first, ok := s.finishSetup(w, r, p.User, readData(c), in, func() { _, _ = s.Store.FailMFAChallenge(r.Context(), c.Hash, mfaMaxAttempts) })
	if !ok {
		return
	}
	_ = s.Store.TakeMFAChallenge(r.Context(), c.Hash)
	out := map[string]any{"factor": f}
	if first {
		codes, err := s.recoveryCodes(r.Context(), p.User.ID)
		if err != nil {
			s.internal(w, r, err)
			return
		}
		s.audit(r, "mfa.recovery_new", p.User.ID, nil)
		out["recovery_codes"] = codes
		// Setting it up proved the factor: this session counts as checked
		// from now, so (with optional MFA) its sensitive actions are
		// re-checked from here on.
		if p.MFAAt.IsZero() {
			if err := s.Store.SetTokenMFA(r.Context(), p.TokenHash, time.Now().UTC(), f.Kind); err != nil {
				s.internal(w, r, err)
				return
			}
		}
	}
	writeJSON(w, 201, out)
}

// deleteFactor removes one of the caller's factors. With MFA required the
// last one stays: removing it would let the next sign-in set up a new
// factor with the first factor alone.
func (s *Server) deleteFactor(w http.ResponseWriter, r *http.Request) {
	p := principal(r)
	if !sessionOnly(w, p) {
		return
	}
	fs, err := s.Store.ListMFAFactors(r.Context(), p.User.ID, "")
	if err != nil {
		s.internal(w, r, err)
		return
	}
	var f *store.MFAFactor
	for _, x := range fs {
		if x.ID == r.PathValue("id") {
			f = x
		}
	}
	if f == nil {
		writeErr(w, 404, "factor not found")
		return
	}
	if len(fs) == 1 && s.Cfg.Auth.MFA.IsRequired() {
		writeErr(w, 409, "this is your only factor: add another before removing it")
		return
	}
	if err := s.Store.DeleteMFAFactor(r.Context(), f.ID, p.User.ID); err != nil {
		s.internal(w, r, err)
		return
	}
	if len(fs) == 1 {
		// No factor left: recovery codes have nothing to stand in for.
		_ = s.Store.ReplaceRecoveryCodes(r.Context(), p.User.ID, nil)
	}
	s.audit(r, "mfa.factor_remove", f.ID, map[string]any{"kind": f.Kind})
	s.Store.EnqueueMail(r.Context(), p.User.ID, store.MailSecurity, p.User.ID)
	w.WriteHeader(204)
}

func (s *Server) newRecoveryCodes(w http.ResponseWriter, r *http.Request) {
	p := principal(r)
	if !sessionOnly(w, p) {
		return
	}
	if n, err := s.Store.CountMFAFactors(r.Context(), p.User.ID); err != nil {
		s.internal(w, r, err)
		return
	} else if n == 0 {
		writeErr(w, 409, "set up a passkey or authenticator app first")
		return
	}
	codes, err := s.recoveryCodes(r.Context(), p.User.ID)
	if err != nil {
		s.internal(w, r, err)
		return
	}
	s.audit(r, "mfa.recovery_new", p.User.ID, nil)
	s.Store.EnqueueMail(r.Context(), p.User.ID, store.MailSecurity, p.User.ID)
	writeJSON(w, 200, map[string]any{"recovery_codes": codes})
}

// adminResetMFA removes a person's factors and recovery codes and ends
// their login sessions, for someone who lost their factors. With MFA
// required, their next sign-in sets up a new factor.
func (s *Server) adminResetMFA(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	u, err := s.Store.GetUser(r.Context(), id)
	if err != nil {
		if errors.Is(err, store.ErrNotFound) {
			writeErr(w, 404, "user not found")
		} else {
			s.internal(w, r, err)
		}
		return
	}
	if err := s.Store.ResetMFA(r.Context(), u.ID); err != nil {
		s.internal(w, r, err)
		return
	}
	if err := s.Store.DeleteUserTokensOfKind(r.Context(), u.ID, "session"); err != nil {
		s.internal(w, r, err)
		return
	}
	s.audit(r, "mfa.reset", u.ID, map[string]any{"email": u.Email})
	s.Store.EnqueueMail(r.Context(), u.ID, store.MailSecurity, u.ID)
	w.WriteHeader(204)
}

// ---------- re-checks ----------

// recentOK enforces a route's re-check level. It writes the refusal.
func (s *Server) recentOK(w http.ResponseWriter, r *http.Request, level string, p *auth.Principal) bool {
	switch {
	case level == "" || s.Cfg.Auth.MFA.IsOff():
		return true
	case !s.Cfg.Auth.MFA.IsRequired():
		// Optional MFA re-checks the sessions of people who turned it on:
		// those that passed a check, and older ones of people who have a
		// factor now. API keys aren't re-checked.
		if p.TokenKind != "session" {
			return true
		}
		if p.MFAMethod == "" {
			n, err := s.Store.CountMFAFactors(r.Context(), p.User.ID)
			if err != nil {
				s.internal(w, r, err)
				return false
			}
			if n == 0 {
				return true
			}
		}
	}
	if p.TokenKind != "session" {
		if level == recentAdmin && s.Cfg.Auth.APIKeys.AdminActions {
			return true
		}
		writeErrCode(w, 403, "mfa_sign_in", "this needs a sign-in with MFA, not an API key")
		return false
	}
	if p.MFAAt.IsZero() || time.Since(p.MFAAt) > s.Cfg.Auth.MFA.Recent {
		writeErrCode(w, 403, "mfa_recent", fmt.Sprintf("confirm it's you: this needs an MFA check from the last %d minutes (check again in the browser, or run harness login again)", int(s.Cfg.Auth.MFA.Recent.Minutes())))
		return false
	}
	return true
}

// writeErrCode writes an error with a machine-readable code.
func writeErrCode(w http.ResponseWriter, status int, code, msg string) {
	writeJSON(w, status, map[string]string{"error": msg, "code": code})
}

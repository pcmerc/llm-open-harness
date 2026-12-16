package auth

import (
	"context"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"strings"
	"time"

	"github.com/pcmerc/llm-open-harness/internal/store"
)

// Token prefixes make leaked credentials identifiable by secret scanners.
const (
	PrefixAPIKey  = "olh_k_"
	PrefixSession = "olh_s_"
)

var ErrUnauthenticated = errors.New("unauthenticated")

// Principal is the authenticated caller.
type Principal struct {
	User      *store.User
	TokenHash string
	TokenKind string
	// MFAAt and MFAMethod: when and how a login session passed MFA (zero
	// for API keys and sessions without MFA).
	MFAAt     time.Time
	MFAMethod string
}

func (p *Principal) Can(perm Permission) bool { return p != nil && Can(p.User.Role, perm) }

func randomToken(prefix string) string {
	b := make([]byte, 32)
	if _, err := rand.Read(b); err != nil {
		panic(err)
	}
	return prefix + base64.RawURLEncoding.EncodeToString(b)
}

// MinPepperBytes is the minimum length of the token-hashing secret.
const MinPepperBytes = 32

// Tokens issues and verifies bearer credentials.
//
// Only HMAC-SHA256(pepper, token) is stored. Tokens carry 256 bits of
// entropy, so a slow password KDF would add cost without security; the
// server-side pepper (never stored in the database) additionally means a
// leaked database cannot be used to check guesses or forge lookups offline.
type Tokens struct {
	Store      *store.Store
	SessionTTL time.Duration
	pepper     []byte
	// KeyAllowed reports whether people in a role may use API keys (nil:
	// all may); KeyMaxAge caps a key's age (0: no cap).
	KeyAllowed func(role string) bool
	KeyMaxAge  time.Duration
}

// NewTokens returns a token service keyed with pepper (at least 32 bytes).
// Changing the pepper invalidates every existing token.
func NewTokens(st *store.Store, sessionTTL time.Duration, pepper []byte) (*Tokens, error) {
	if len(pepper) < MinPepperBytes {
		return nil, errors.New("token pepper must be at least 32 bytes")
	}
	return &Tokens{Store: st, SessionTTL: sessionTTL, pepper: append([]byte(nil), pepper...)}, nil
}

// Hash returns the storage key for a bearer token.
func (t *Tokens) Hash(tok string) string {
	if len(t.pepper) < MinPepperBytes {
		panic("auth: Tokens used without NewTokens")
	}
	m := hmac.New(sha256.New, t.pepper)
	m.Write([]byte(tok))
	return hex.EncodeToString(m.Sum(nil))
}

// IssueSession creates a login session token for a user. mfaAt and
// mfaMethod record when and how the sign-in passed MFA (zero: it didn't).
func (t *Tokens) IssueSession(ctx context.Context, userID string, mfaAt time.Time, mfaMethod string) (string, time.Time, error) {
	tok := randomToken(PrefixSession)
	exp := time.Now().Add(t.SessionTTL).UTC()
	err := t.Store.CreateToken(ctx, &store.Token{Hash: t.Hash(tok), UserID: userID, Kind: "session", Prefix: tok[:10], ExpiresAt: exp,
		MFAAt: mfaAt, MFAMethod: mfaMethod})
	return tok, exp, err
}

// IssueLoginCode creates a one-time, 2-minute code a CLI trades for a
// login session (with the sign-in's MFA).
func (t *Tokens) IssueLoginCode(ctx context.Context, userID string, mfaAt time.Time, mfaMethod string) (string, error) {
	code := randomToken("olh_c_")
	err := t.Store.CreateToken(ctx, &store.Token{Hash: t.Hash(code), UserID: userID, Kind: "login_code",
		Prefix: code[:10], ExpiresAt: time.Now().Add(2 * time.Minute), MFAAt: mfaAt, MFAMethod: mfaMethod})
	return code, err
}

// ExchangeCode trades a one-time login code for a session token.
func (t *Tokens) ExchangeCode(ctx context.Context, code string) (string, time.Time, error) {
	if !strings.HasPrefix(code, "olh_c_") || len(code) > 128 {
		return "", time.Time{}, ErrUnauthenticated
	}
	h := t.Hash(code)
	rec, err := t.Store.GetTokenByHash(ctx, h)
	if err != nil || rec.Kind != "login_code" {
		return "", time.Time{}, ErrUnauthenticated
	}
	// Single use: whoever deletes the row wins.
	if err := t.Store.DeleteToken(ctx, rec.ID, rec.UserID); err != nil {
		return "", time.Time{}, ErrUnauthenticated
	}
	if time.Now().After(rec.ExpiresAt) {
		return "", time.Time{}, ErrUnauthenticated
	}
	return t.IssueSession(ctx, rec.UserID, rec.MFAAt, rec.MFAMethod)
}

// NewChallengeToken returns a random token for an MFA challenge.
func NewChallengeToken() string { return randomToken("olh_m_") }

// IssueAPIKey creates a long-lived API key. The plaintext is returned once.
func (t *Tokens) IssueAPIKey(ctx context.Context, userID, name string, ttl time.Duration) (string, *store.Token, error) {
	tok := randomToken(PrefixAPIKey)
	rec := &store.Token{Hash: t.Hash(tok), UserID: userID, Kind: "api_key", Name: name, Prefix: tok[:12]}
	if ttl > 0 {
		rec.ExpiresAt = time.Now().Add(ttl).UTC()
	}
	if err := t.Store.CreateToken(ctx, rec); err != nil {
		return "", nil, err
	}
	return tok, rec, nil
}

// Verify resolves a bearer token into a principal.
func (t *Tokens) Verify(ctx context.Context, tok string) (*Principal, error) {
	if !strings.HasPrefix(tok, PrefixAPIKey) && !strings.HasPrefix(tok, PrefixSession) {
		return nil, ErrUnauthenticated
	}
	if len(tok) > 128 {
		return nil, ErrUnauthenticated
	}
	h := t.Hash(tok)
	rec, err := t.Store.GetTokenByHash(ctx, h)
	if err != nil || (rec.Kind != "session" && rec.Kind != "api_key") {
		return nil, ErrUnauthenticated
	}
	if !rec.ExpiresAt.IsZero() && time.Now().After(rec.ExpiresAt) {
		_ = t.Store.DeleteTokenByHash(ctx, h)
		return nil, ErrUnauthenticated
	}
	u, err := t.Store.GetUser(ctx, rec.UserID)
	if err != nil || u.Disabled || !ValidRole(u.Role) {
		return nil, ErrUnauthenticated
	}
	if rec.Kind == "api_key" {
		// Keys stop working when turned off for the role or past the cap,
		// also keys made before the setting changed.
		if t.KeyAllowed != nil && !t.KeyAllowed(u.Role) {
			return nil, ErrUnauthenticated
		}
		if t.KeyMaxAge > 0 && time.Since(rec.CreatedAt) > t.KeyMaxAge {
			return nil, ErrUnauthenticated
		}
	}
	// Throttle last-used writes to once a minute.
	if time.Since(rec.LastUsedAt) > time.Minute {
		_ = t.Store.TouchToken(ctx, h)
	}
	p := &Principal{User: u, TokenHash: h, TokenKind: rec.Kind}
	if rec.Kind == "session" {
		p.MFAAt, p.MFAMethod = rec.MFAAt, rec.MFAMethod
	}
	return p, nil
}

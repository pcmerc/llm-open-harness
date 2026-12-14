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

// IssueSession creates a login session token for a user.
func (t *Tokens) IssueSession(ctx context.Context, userID string) (string, time.Time, error) {
	tok := randomToken(PrefixSession)
	exp := time.Now().Add(t.SessionTTL).UTC()
	err := t.Store.CreateToken(ctx, &store.Token{Hash: t.Hash(tok), UserID: userID, Kind: "session", Prefix: tok[:10], ExpiresAt: exp})
	return tok, exp, err
}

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
	// Throttle last-used writes to once a minute.
	if time.Since(rec.LastUsedAt) > time.Minute {
		_ = t.Store.TouchToken(ctx, h)
	}
	return &Principal{User: u, TokenHash: h, TokenKind: rec.Kind}, nil
}

package auth

import (
	"context"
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

// HashToken returns the storage key for a bearer token. Tokens carry 256 bits
// of entropy, so a fast hash is sufficient (no password-style KDF needed).
func HashToken(tok string) string {
	h := sha256.Sum256([]byte(tok))
	return hex.EncodeToString(h[:])
}

func randomToken(prefix string) string {
	b := make([]byte, 32)
	if _, err := rand.Read(b); err != nil {
		panic(err)
	}
	return prefix + base64.RawURLEncoding.EncodeToString(b)
}

// Tokens issues and verifies bearer credentials.
type Tokens struct {
	Store      *store.Store
	SessionTTL time.Duration
}

// IssueSession creates a login session token for a user.
func (t *Tokens) IssueSession(ctx context.Context, userID string) (string, time.Time, error) {
	tok := randomToken(PrefixSession)
	exp := time.Now().Add(t.SessionTTL).UTC()
	err := t.Store.CreateToken(ctx, &store.Token{Hash: HashToken(tok), UserID: userID, Kind: "session", Prefix: tok[:10], ExpiresAt: exp})
	return tok, exp, err
}

// IssueAPIKey creates a long-lived API key. The plaintext is returned once.
func (t *Tokens) IssueAPIKey(ctx context.Context, userID, name string, ttl time.Duration) (string, *store.Token, error) {
	tok := randomToken(PrefixAPIKey)
	rec := &store.Token{Hash: HashToken(tok), UserID: userID, Kind: "api_key", Name: name, Prefix: tok[:12]}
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
	h := HashToken(tok)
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

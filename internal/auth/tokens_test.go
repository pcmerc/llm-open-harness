package auth

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/pcmerc/llm-open-harness/internal/store"
)

func TestTokensUseKeyedHash(t *testing.T) {
	ctx := context.Background()
	st, err := store.Open(ctx, "sqlite", "file:"+filepath.Join(t.TempDir(), "t.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()

	if _, err := NewTokens(st, time.Hour, []byte("too-short")); err == nil {
		t.Fatal("short pepper accepted")
	}
	pepperA := []byte(strings.Repeat("a", 32))
	a, err := NewTokens(st, time.Hour, pepperA)
	if err != nil {
		t.Fatal(err)
	}
	pepperA[0] = 'z' // NewTokens must copy the key
	u := &store.User{Email: "u@example.com", Role: RoleOperator}
	if err := st.CreateUser(ctx, u); err != nil {
		t.Fatal(err)
	}
	key, rec, err := a.IssueAPIKey(ctx, u.ID, "k", time.Hour)
	if err != nil {
		t.Fatal(err)
	}
	p, err := a.Verify(ctx, key)
	if err != nil || p.User.ID != u.ID {
		t.Fatalf("verify: %v", err)
	}

	plain := sha256.Sum256([]byte(key))
	if rec.Hash == hex.EncodeToString(plain[:]) {
		t.Fatal("stored hash is an unkeyed SHA-256 of the token")
	}
	if _, err := st.GetTokenByHash(ctx, hex.EncodeToString(plain[:])); err == nil {
		t.Fatal("token findable by its unkeyed hash")
	}

	b, _ := NewTokens(st, time.Hour, []byte(strings.Repeat("b", 32)))
	if b.Hash(key) == a.Hash(key) {
		t.Fatal("hash does not depend on the pepper")
	}
	if _, err := b.Verify(ctx, key); err == nil {
		t.Fatal("token verified under a different pepper")
	}

	sess, _, err := a.IssueSession(ctx, u.ID, time.Time{}, "")
	if err != nil {
		t.Fatal(err)
	}
	if p, err := a.Verify(ctx, sess); err != nil || p.TokenKind != "session" || !p.MFAAt.IsZero() {
		t.Fatalf("session verify: %v", err)
	}

	// A login code carries the sign-in's MFA to the session it becomes,
	// once.
	at := time.Now().Add(-time.Minute).Truncate(time.Millisecond)
	code, err := a.IssueLoginCode(ctx, u.ID, at, "passkey")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := a.Verify(ctx, code); err == nil {
		t.Fatal("a login code works as a credential")
	}
	tok, _, err := a.ExchangeCode(ctx, code)
	if err != nil {
		t.Fatal(err)
	}
	if p, err := a.Verify(ctx, tok); err != nil || p.MFAMethod != "passkey" || !p.MFAAt.Equal(at) {
		t.Fatalf("session from code: %+v %v", p, err)
	}
	if _, _, err := a.ExchangeCode(ctx, code); err == nil {
		t.Fatal("login code used twice")
	}

	// API keys stop working when turned off for the role or past the cap.
	a.KeyAllowed = func(role string) bool { return role != RoleOperator }
	if _, err := a.Verify(ctx, key); err == nil {
		t.Fatal("key works for a role without keys")
	}
	if _, err := a.Verify(ctx, tok); err != nil {
		t.Fatal("turning keys off ended a login session")
	}
	a.KeyAllowed = nil
	a.KeyMaxAge = time.Nanosecond
	time.Sleep(2 * time.Millisecond)
	if _, err := a.Verify(ctx, key); err == nil {
		t.Fatal("key older than the cap works")
	}
	a.KeyMaxAge = time.Hour
	if _, err := a.Verify(ctx, key); err != nil {
		t.Fatalf("key within the cap: %v", err)
	}
}

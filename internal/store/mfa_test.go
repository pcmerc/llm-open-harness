package store

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"
)

func TestMFAStore(t *testing.T) {
	for driver, dsn := range dialects(t) {
		t.Run(driver, func(t *testing.T) {
			ctx := context.Background()
			s, err := Open(ctx, driver, dsn)
			if err != nil {
				t.Fatal(err)
			}
			defer s.Close()
			s.Keys = keyring(t, 1)
			must := func(err error) {
				t.Helper()
				if err != nil {
					t.Fatal(err)
				}
			}
			u := &User{Email: NewID() + "@example.com", Role: "operator"}
			must(s.CreateUser(ctx, u))

			f := &MFAFactor{UserID: u.ID, Kind: FactorTOTP, Name: "Phone", Secret: "JBSWY3DPEHPK3PXP"}
			must(s.AddMFAFactor(ctx, f, 2))
			must(s.AddMFAFactor(ctx, &MFAFactor{UserID: u.ID, Kind: FactorPasskey, Name: "Key", Secret: `{"id":"x"}`}, 2))
			if err := s.AddMFAFactor(ctx, &MFAFactor{UserID: u.ID, Kind: FactorTOTP, Name: "3"}, 2); !errors.Is(err, ErrLimit) {
				t.Fatalf("over the limit: %v", err)
			}
			var raw string
			must(s.queryRow(ctx, `SELECT secret FROM mfa_factors WHERE id=?`, f.ID).Scan(&raw))
			if strings.Contains(raw, "JBSWY3DP") {
				t.Fatal("TOTP secret stored in plaintext")
			}
			fs, err := s.ListMFAFactors(ctx, u.ID, FactorTOTP)
			must(err)
			if len(fs) != 1 || fs[0].Secret != "JBSWY3DPEHPK3PXP" || fs[0].Name != "Phone" {
				t.Fatalf("factors %+v", fs)
			}
			// Each TOTP step works once.
			must(s.UseTOTP(ctx, f.ID, 100))
			if err := s.UseTOTP(ctx, f.ID, 100); !errors.Is(err, ErrNotFound) {
				t.Fatalf("step reused: %v", err)
			}
			if err := s.UseTOTP(ctx, f.ID, 99); !errors.Is(err, ErrNotFound) {
				t.Fatalf("older step: %v", err)
			}
			must(s.UseTOTP(ctx, f.ID, 101))

			must(s.ReplaceRecoveryCodes(ctx, u.ID, []string{"h1", "h2"}))
			must(s.UseRecoveryCode(ctx, u.ID, "h1"))
			if err := s.UseRecoveryCode(ctx, u.ID, "h1"); !errors.Is(err, ErrNotFound) {
				t.Fatalf("code used twice: %v", err)
			}
			if n, _ := s.CountRecoveryCodes(ctx, u.ID); n != 1 {
				t.Fatalf("codes left %d", n)
			}

			c := &MFAChallenge{Hash: "c1", UserID: u.ID, Purpose: ChallengeLogin, Source: "api_key", CLIPort: -1,
				Data: `{"totp":"SECRET"}`, ExpiresAt: time.Now().Add(time.Minute)}
			must(s.PutMFAChallenge(ctx, c))
			got, err := s.GetMFAChallenge(ctx, "c1")
			must(err)
			if got.Data != c.Data || got.CLIPort != -1 || got.Purpose != ChallengeLogin {
				t.Fatalf("challenge %+v", got)
			}
			for i := 1; i <= 3; i++ {
				gone, err := s.FailMFAChallenge(ctx, "c1", 3)
				must(err)
				if gone != (i == 3) {
					t.Fatalf("attempt %d gone=%v", i, gone)
				}
			}
			if _, err := s.GetMFAChallenge(ctx, "c1"); !errors.Is(err, ErrNotFound) {
				t.Fatal("challenge outlived its attempts")
			}
			must(s.PutMFAChallenge(ctx, &MFAChallenge{Hash: "c2", UserID: u.ID, Purpose: ChallengeLogin, ExpiresAt: time.Now().Add(time.Minute)}))
			must(s.TakeMFAChallenge(ctx, "c2"))
			if err := s.TakeMFAChallenge(ctx, "c2"); !errors.Is(err, ErrNotFound) {
				t.Fatal("challenge completed twice")
			}
			must(s.PutMFAChallenge(ctx, &MFAChallenge{Hash: "old", UserID: u.ID, Purpose: ChallengeLogin, ExpiresAt: time.Now().Add(-time.Second)}))
			if _, err := s.GetMFAChallenge(ctx, "old"); !errors.Is(err, ErrNotFound) {
				t.Fatal("expired challenge returned")
			}

			// Lockout after max failures in a row; success resets the count.
			for i := 0; i < 2; i++ {
				locked, err := s.MFAFailed(ctx, u.ID, 3, time.Minute)
				must(err)
				if locked {
					t.Fatal("locked early")
				}
			}
			must(s.MFASucceeded(ctx, u.ID))
			for i := 1; i <= 3; i++ {
				locked, err := s.MFAFailed(ctx, u.ID, 3, time.Minute)
				must(err)
				if locked != (i == 3) {
					t.Fatalf("failure %d locked=%v", i, locked)
				}
			}
			if until, _ := s.MFALockedUntil(ctx, u.ID); until.IsZero() {
				t.Fatal("not locked")
			}

			tok := &Token{Hash: NewID(), UserID: u.ID, Kind: "session", ExpiresAt: time.Now().Add(time.Hour), MFAAt: time.Now(), MFAMethod: "totp"}
			must(s.CreateToken(ctx, tok))
			rt, err := s.GetTokenByHash(ctx, tok.Hash)
			must(err)
			if rt.MFAMethod != "totp" || rt.MFAAt.IsZero() {
				t.Fatalf("token mfa %+v", rt)
			}
			must(s.SetTokenMFA(ctx, tok.Hash, time.Now(), "passkey"))

			must(s.ResetMFA(ctx, u.ID))
			if n, _ := s.CountMFAFactors(ctx, u.ID); n != 0 {
				t.Fatal("reset kept factors")
			}
			if until, _ := s.MFALockedUntil(ctx, u.ID); !until.IsZero() {
				t.Fatal("reset kept the lock")
			}
		})
	}
}

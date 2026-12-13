package store

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"testing"
	"time"
)

// Set HARNESS_TEST_POSTGRES_DSN / HARNESS_TEST_MYSQL_DSN to also run against
// real servers (e.g. in CI with service containers).
func dialects(t *testing.T) map[string]string {
	d := map[string]string{"sqlite": "file:" + filepath.Join(t.TempDir(), "t.db")}
	if v := os.Getenv("HARNESS_TEST_POSTGRES_DSN"); v != "" {
		d["postgres"] = v
	}
	if v := os.Getenv("HARNESS_TEST_MYSQL_DSN"); v != "" {
		d["mysql"] = v
	}
	return d
}

func TestStoreAllDialects(t *testing.T) {
	for driver, dsn := range dialects(t) {
		t.Run(driver, func(t *testing.T) {
			ctx := context.Background()
			s, err := Open(ctx, driver, dsn)
			if err != nil {
				t.Fatal(err)
			}
			defer s.Close()
			// Re-open: migrations must be idempotent.
			s2, err := Open(ctx, driver, dsn)
			if err != nil {
				t.Fatal(err)
			}
			s2.Close()

			email := NewID() + "@example.com"
			u := &User{Email: email, Role: "operator"}
			if err := s.CreateUser(ctx, u); err != nil {
				t.Fatal(err)
			}
			if err := s.CreateUser(ctx, &User{Email: email, Role: "viewer"}); err != ErrConflict {
				t.Fatalf("duplicate email: %v", err)
			}
			got, err := s.GetUserByEmail(ctx, email)
			if err != nil || got.ID != u.ID {
				t.Fatal(err)
			}

			sess := &Session{UserID: u.ID, Model: "m", Config: SessionConfig{VerifyCommands: []string{"true"}}}
			if err := s.CreateSession(ctx, sess); err != nil {
				t.Fatal(err)
			}
			for i := 0; i < 3; i++ {
				if _, err := s.AppendMessage(ctx, sess.ID, "user", json.RawMessage(`[{"type":"text","text":"x"}]`)); err != nil {
					t.Fatal(err)
				}
			}
			if err := s.ApplyCompaction(ctx, sess.ID, "summary", 2); err != nil {
				t.Fatal(err)
			}
			active, _ := s.ListMessages(ctx, sess.ID, true)
			if len(active) != 1 || active[0].Seq != 3 {
				t.Fatalf("active=%v", active)
			}
			if sum, _ := s.GetSessionSummary(ctx, sess.ID); sum != "summary" {
				t.Fatal("summary not stored")
			}

			a := &Approval{SessionID: sess.ID, ToolName: "bash", ToolInput: json.RawMessage(`{}`), Subject: "ls"}
			if err := s.CreateApproval(ctx, a); err != nil {
				t.Fatal(err)
			}
			if err := s.DecideApproval(ctx, a.ID, "approved", u.ID, ""); err != nil {
				t.Fatal(err)
			}
			if err := s.DecideApproval(ctx, a.ID, "denied", u.ID, ""); err != ErrConflict {
				t.Fatalf("second decision must conflict: %v", err)
			}
			if ps, _ := s.ListApprovals(ctx, sess.ID, "pending"); len(ps) != 0 {
				t.Fatal("pending filter")
			}

			ok, err := s.AcquireLease(ctx, sess.ID, "a", time.Minute)
			if err != nil || !ok {
				t.Fatal("lease a", err)
			}
			if ok, _ := s.AcquireLease(ctx, sess.ID, "b", time.Minute); ok {
				t.Fatal("lease stolen")
			}

			s.AddUsage(ctx, u.ID, 10)
			s.AddUsage(ctx, u.ID, 5)
			if n, _ := s.UsageToday(ctx, u.ID); n != 15 {
				t.Fatalf("usage %d", n)
			}

			st := &OIDCState{State: NewID(), Provider: "p", Nonce: "n", Verifier: "v", ExpiresAt: time.Now().Add(time.Minute)}
			s.PutOIDCState(ctx, st)
			if _, err := s.TakeOIDCState(ctx, st.State); err != nil {
				t.Fatal(err)
			}
			if _, err := s.TakeOIDCState(ctx, st.State); err != ErrNotFound {
				t.Fatal("oidc state must be single-use")
			}

			if err := s.DeleteSession(ctx, sess.ID); err != nil {
				t.Fatal(err)
			}
			if ms, _ := s.ListMessages(ctx, sess.ID, false); len(ms) != 0 {
				t.Fatal("messages not deleted with session")
			}
		})
	}
}

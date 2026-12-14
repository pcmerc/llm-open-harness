package store

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"

	"github.com/pcmerc/llm-open-harness/internal/seal"
)

func keyring(t *testing.T, cur byte, prev ...byte) *seal.Keyring {
	t.Helper()
	var p [][]byte
	for _, b := range prev {
		p = append(p, bytes.Repeat([]byte{b}, 32))
	}
	k, err := seal.New(bytes.Repeat([]byte{cur}, 32), p...)
	if err != nil {
		t.Fatal(err)
	}
	return k
}

// rawContains reports whether any encrypted column holds needle in clear.
func rawContains(t *testing.T, s *Store, needle string) bool {
	t.Helper()
	for _, q := range []string{`SELECT content FROM messages`, `SELECT data FROM events`, `SELECT tool_input FROM approvals`,
		`SELECT subject FROM approvals`, `SELECT body FROM queued_messages`, `SELECT COALESCE(summary, '') FROM sessions`} {
		rows, err := s.db.Query(q)
		if err != nil {
			t.Fatal(err)
		}
		for rows.Next() {
			var v string
			if err := rows.Scan(&v); err != nil {
				t.Fatal(err)
			}
			if strings.Contains(v, needle) {
				rows.Close()
				return true
			}
		}
		rows.Close()
	}
	return false
}

func TestEncryptionAtRest(t *testing.T) {
	for driver, dsn := range dialects(t) {
		t.Run(driver, func(t *testing.T) {
			ctx := context.Background()
			s, err := Open(ctx, driver, dsn)
			if err != nil {
				t.Fatal(err)
			}
			defer s.Close()
			u := &User{Email: NewID() + "@example.com", Role: "operator"}
			if err := s.CreateUser(ctx, u); err != nil {
				t.Fatal(err)
			}
			sess := &Session{UserID: u.ID, Model: "m", Title: "enc test"}
			if err := s.CreateSession(ctx, sess); err != nil {
				t.Fatal(err)
			}
			secret := "TOPSECRET-" + NewID()[:8]

			// Rows written before encryption was turned on.
			legacy, _ := s.AppendMessage(ctx, sess.ID, "user", json.RawMessage(`[{"type":"text","text":"legacy `+secret+`"}]`))

			s.Keys = keyring(t, 1)
			if _, err := s.AppendMessage(ctx, sess.ID, "tool", json.RawMessage(`[{"type":"tool_result","tool_output":"out `+secret+`"}]`)); err != nil {
				t.Fatal(err)
			}
			if _, err := s.AppendEvent(ctx, sess.ID, "tool_result", map[string]string{"output": secret}); err != nil {
				t.Fatal(err)
			}
			a := &Approval{SessionID: sess.ID, ToolName: "bash", ToolInput: json.RawMessage(`{"command":"echo ` + secret + `"}`), Subject: "echo " + secret}
			if err := s.CreateApproval(ctx, a); err != nil {
				t.Fatal(err)
			}
			if err := s.EnqueueMessage(ctx, &QueuedMessage{SessionID: sess.ID, UserID: u.ID, Text: "queued " + secret}); err != nil {
				t.Fatal(err)
			}
			if err := s.ApplyCompaction(ctx, sess.ID, "summary "+secret, 0); err != nil {
				t.Fatal(err)
			}

			// Everything reads back, legacy plaintext included.
			msgs, err := s.ListMessages(ctx, sess.ID, false)
			if err != nil || len(msgs) != 2 || !strings.Contains(string(msgs[0].Content), "legacy") || !strings.Contains(string(msgs[1].Content), secret) {
				t.Fatalf("messages: %v %d", err, len(msgs))
			}
			evs, err := s.ListEvents(ctx, sess.ID, 0, 10)
			if err != nil || len(evs) != 1 || !strings.Contains(string(evs[0].Data), secret) {
				t.Fatalf("events: %v", err)
			}
			if e, err := s.LatestEvent(ctx, sess.ID, "tool_result"); err != nil || !strings.Contains(string(e.Data), secret) {
				t.Fatalf("latest event: %v", err)
			}
			if got, err := s.GetApproval(ctx, a.ID); err != nil || got.Subject != "echo "+secret || !strings.Contains(string(got.ToolInput), secret) {
				t.Fatalf("approval: %v", err)
			}
			if q, err := s.ListQueue(ctx, sess.ID); err != nil || len(q) != 1 || q[0].Text != "queued "+secret {
				t.Fatalf("queue: %v", err)
			}
			if sum, err := s.GetSessionSummary(ctx, sess.ID); err != nil || sum != "summary "+secret {
				t.Fatalf("summary: %q %v", sum, err)
			}

			// Search still finds encrypted message text.
			hits, err := s.Search(ctx, u.ID, "out "+secret, 10)
			if err != nil {
				t.Fatal(err)
			}
			found := false
			for _, h := range hits {
				found = found || (h.Kind == "message" && strings.Contains(h.Snippet, secret))
			}
			if !found {
				t.Fatalf("search over encrypted messages: %+v", hits)
			}

			// Only the legacy row is readable in the database.
			if !rawContains(t, s, "legacy "+secret) {
				t.Fatal("legacy row should still be plaintext before reencrypt")
			}
			for _, leak := range []string{"out " + secret, "queued " + secret, "summary " + secret, "echo " + secret} {
				if rawContains(t, s, leak) {
					t.Fatalf("%q stored in clear", leak)
				}
			}

			// A ciphertext moved to another row is rejected.
			var sealed string
			if err := s.db.QueryRow(s.rebind(`SELECT content FROM messages WHERE session_id=? AND seq=2`), sess.ID).Scan(&sealed); err != nil {
				t.Fatal(err)
			}
			if _, err := s.db.Exec(s.rebind(`UPDATE messages SET content=? WHERE session_id=? AND seq=?`), sealed, sess.ID, legacy); err != nil {
				t.Fatal(err)
			}
			if _, err := s.ListMessages(ctx, sess.ID, false); !errors.Is(err, seal.ErrCorrupt) {
				t.Fatalf("moved ciphertext must fail: %v", err)
			}
			legacyJSON := `[{"type":"text","text":"legacy ` + secret + `"}]`
			if _, err := s.db.Exec(s.rebind(`UPDATE messages SET content=? WHERE session_id=? AND seq=?`), legacyJSON, sess.ID, legacy); err != nil {
				t.Fatal(err)
			}

			// Rotate: new current key, old key kept for reading; reencrypt
			// seals the legacy row and moves everything to the new key.
			s.Keys = keyring(t, 2, 1)
			st, err := s.Reencrypt(ctx, nil)
			if err != nil {
				t.Fatal(err)
			}
			if st.Rewritten < 7 {
				t.Fatalf("reencrypt rewrote %d rows: %+v", st.Rewritten, st)
			}
			if rawContains(t, s, secret) {
				t.Fatal("plaintext left after reencrypt")
			}
			// Now the old key is no longer needed.
			s.Keys = keyring(t, 2)
			if msgs, err := s.ListMessages(ctx, sess.ID, false); err != nil || len(msgs) != 2 {
				t.Fatalf("after rotation: %v", err)
			}
			if st, err := s.Reencrypt(ctx, nil); err != nil || st.Rewritten != 0 {
				t.Fatalf("second reencrypt must be a no-op: %+v %v", st, err)
			}
			// Without the key, encrypted rows can't be read.
			s.Keys = nil
			if _, err := s.ListMessages(ctx, sess.ID, false); !errors.Is(err, seal.ErrNoKey) {
				t.Fatalf("no key: %v", err)
			}
		})
	}
}

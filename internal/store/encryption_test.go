package store

import (
	"bytes"
	"context"
	"database/sql"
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

// rawTables reports whether any column of the given tables holds needle.
func rawTables(t *testing.T, s *Store, needle string, tables ...string) bool {
	t.Helper()
	for _, tb := range tables {
		rows, err := s.db.Query(`SELECT * FROM ` + tb)
		if err != nil {
			t.Fatal(err)
		}
		cols, _ := rows.Columns()
		for rows.Next() {
			vals := make([]sql.NullString, len(cols))
			dst := make([]any, len(cols))
			for i := range vals {
				dst[i] = &vals[i]
			}
			if err := rows.Scan(dst...); err != nil {
				t.Fatal(err)
			}
			for _, v := range vals {
				if strings.Contains(v.String, needle) {
					rows.Close()
					return true
				}
			}
		}
		rows.Close()
	}
	return false
}

var userTables = []string{"sessions", "projects", "library_items", "schedules", "approvals", "audit_log"}

func TestEncryptedEntities(t *testing.T) {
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
			secret := "HUSH-" + NewID()[:10]
			// A legacy project written before encryption.
			old := &Project{UserID: u.ID, Name: "old " + secret, Instructions: "old instr"}
			if err := s.CreateProject(ctx, old); err != nil {
				t.Fatal(err)
			}

			s.Keys = keyring(t, 1)
			long := strings.Repeat("é", 200) + secret // a 200-character title is ~400 bytes
			sess := &Session{UserID: u.ID, Model: "m", Title: long, Config: SessionConfig{SystemPrompt: "sys " + secret}}
			if err := s.CreateSession(ctx, sess); err != nil {
				t.Fatal(err)
			}
			p := &Project{UserID: u.ID, Name: "proj " + secret, Description: "desc " + secret, Instructions: "instr " + secret, Memory: "mem " + secret,
				Config: ProjectConfig{VerifyCommands: []string{"make " + secret}}}
			if err := s.CreateProject(ctx, p); err != nil {
				t.Fatal(err)
			}
			it := &LibraryItem{UserID: u.ID, Kind: LibraryPrompt, Name: "lib " + secret, Description: "libdesc " + secret, Content: "prompt " + secret, SHA256: "sha " + secret}
			if err := s.CreateLibraryItem(ctx, it); err != nil {
				t.Fatal(err)
			}
			x := &Schedule{UserID: u.ID, Name: "sched " + secret, Cron: "@daily", Timezone: "UTC", Prompt: "run " + secret, OnApproval: "deny", Enabled: true}
			if err := s.CreateSchedule(ctx, x); err != nil {
				t.Fatal(err)
			}
			if err := s.RecordScheduleRun(ctx, x.ID, "failed", "", "err "+secret); err != nil {
				t.Fatal(err)
			}
			a := &Approval{SessionID: sess.ID, ToolName: "bash", ToolInput: json.RawMessage(`{}`), Subject: "x"}
			if err := s.CreateApproval(ctx, a); err != nil {
				t.Fatal(err)
			}
			if err := s.DecideApproval(ctx, a.ID, "denied", u.ID, "no "+secret); err != nil {
				t.Fatal(err)
			}
			if err := s.Audit(ctx, u.ID, "project.create", p.ID, "", map[string]string{"name": p.Name}); err != nil {
				t.Fatal(err)
			}
			// Updates seal too.
			sess.Title = "renamed " + secret
			if err := s.UpdateSession(ctx, sess); err != nil {
				t.Fatal(err)
			}

			// Nothing new is readable in the database; the legacy row is.
			if !rawTables(t, s, "old "+secret, "projects") {
				t.Fatal("legacy row should still be plaintext")
			}
			for _, leak := range []string{"renamed", "sys ", "proj ", "desc ", "instr ", "mem ", "make ", "lib ", "libdesc ", "prompt ", "sha ", "sched ", "run ", "err ", "no " + secret, `"name"`} {
				if rawTables(t, s, leak, userTables...) {
					t.Fatalf("%q stored in clear", leak)
				}
			}

			// Everything reads back.
			gs, err := s.GetSession(ctx, sess.ID)
			if err != nil || gs.Title != "renamed "+secret || gs.Config.SystemPrompt != "sys "+secret {
				t.Fatalf("session: %+v %v", gs, err)
			}
			if ps, err := s.ListProjects(ctx, u.ID); err != nil || len(ps) != 2 {
				t.Fatalf("projects: %v", err)
			}
			gp, err := s.GetProject(ctx, p.ID)
			if err != nil || gp.Name != p.Name || gp.Memory != p.Memory || gp.Instructions != p.Instructions || gp.Config.VerifyCommands[0] != "make "+secret {
				t.Fatalf("project: %+v %v", gp, err)
			}
			gi, err := s.GetLibraryItem(ctx, it.ID)
			if err != nil || gi.Name != it.Name || gi.Content != it.Content || gi.SHA256 != "sha "+secret {
				t.Fatalf("library: %+v %v", gi, err)
			}
			gx, err := s.GetSchedule(ctx, x.ID)
			if err != nil || gx.Name != x.Name || gx.Prompt != x.Prompt || gx.LastError != "err "+secret {
				t.Fatalf("schedule: %+v %v", gx, err)
			}
			if ga, err := s.GetApproval(ctx, a.ID); err != nil || ga.Reason != "no "+secret {
				t.Fatalf("approval reason: %v", err)
			}
			au, err := s.ListAudit(ctx, 10)
			if err != nil || len(au) != 1 || !strings.Contains(string(au[0].Detail), secret) {
				t.Fatalf("audit: %v", err)
			}

			// Search matches titles, projects (legacy included) and prompts.
			kinds := map[string]int{}
			hits, err := s.Search(ctx, u.ID, secret, 10)
			if err != nil {
				t.Fatal(err)
			}
			for _, h := range hits {
				kinds[h.Kind]++
			}
			if kinds["session"] != 1 || kinds["project"] != 2 || kinds["prompt"] != 1 {
				t.Fatalf("search: %v %+v", kinds, hits)
			}

			// A sealed name moved to another column fails.
			var sealedName string
			if err := s.db.QueryRow(s.rebind(`SELECT name FROM projects WHERE id=?`), p.ID).Scan(&sealedName); err != nil {
				t.Fatal(err)
			}
			if _, err := s.db.Exec(s.rebind(`UPDATE projects SET description=? WHERE id=?`), sealedName, p.ID); err != nil {
				t.Fatal(err)
			}
			if _, err := s.GetProject(ctx, p.ID); !errors.Is(err, seal.ErrCorrupt) {
				t.Fatalf("moved ciphertext: %v", err)
			}
			_ = s.UpdateProject(ctx, gp)

			// Rotate and reencrypt: the legacy row is sealed too.
			s.Keys = keyring(t, 2, 1)
			st, err := s.Reencrypt(ctx, nil)
			if err != nil || st.Rows == 0 || st.Rewritten == 0 {
				t.Fatalf("reencrypt: %+v %v", st, err)
			}
			if rawTables(t, s, secret, userTables...) {
				t.Fatal("plaintext left after reencrypt")
			}
			s.Keys = keyring(t, 2)
			if st, err := s.Reencrypt(ctx, nil); err != nil || st.Rewritten != 0 {
				t.Fatalf("second reencrypt: %+v %v", st, err)
			}
			if _, err := s.GetProject(ctx, old.ID); err != nil {
				t.Fatal(err)
			}

			// Without the key, rows fail closed; audit entries stay listed
			// with their details withheld.
			s.Keys = keyring(t, 3)
			if _, err := s.GetSession(ctx, sess.ID); !errors.Is(err, seal.ErrNoKey) {
				t.Fatalf("no key: %v", err)
			}
			au, err = s.ListAudit(ctx, 10)
			if err != nil || len(au) != 1 || strings.Contains(string(au[0].Detail), secret) {
				t.Fatalf("audit without key: %+v %v", au, err)
			}
		})
	}
}

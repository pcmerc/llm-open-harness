package store

import (
	"context"
	"errors"
	"testing"
	"time"
)

func TestDeleteUser(t *testing.T) {
	for driver, dsn := range dialects(t) {
		t.Run(driver, func(t *testing.T) {
			ctx := context.Background()
			s, err := Open(ctx, driver, dsn)
			if err != nil {
				t.Fatal(err)
			}
			defer s.Close()
			s.Keys = keyring(t, 1)
			mk := func(role string) *User {
				u := &User{Email: NewID() + "@example.com", Role: role}
				if err := s.CreateUser(ctx, u); err != nil {
					t.Fatal(err)
				}
				return u
			}
			admin, gone, other := mk("admin"), mk("operator"), mk("operator")
			must := func(err error) {
				t.Helper()
				if err != nil {
					t.Fatal(err)
				}
			}
			// Everything the user owns, and shares to and from them.
			sess := &Session{UserID: gone.ID, Model: "m", Status: "idle"}
			must(s.CreateSession(ctx, sess))
			_, err = s.AppendMessage(ctx, sess.ID, "user", []byte(`[{"type":"text","text":"hi"}]`))
			must(err)
			must(s.AddShare(ctx, sess.ID, other.ID, gone.ID))
			otherSess := &Session{UserID: other.ID, Model: "m", Status: "idle"}
			must(s.CreateSession(ctx, otherSess))
			must(s.AddShare(ctx, otherSess.ID, gone.ID, other.ID))
			c := &Chat{UserID: gone.ID, Title: "t"}
			must(s.CreateChat(ctx, c))
			must(s.AddChatMessage(ctx, gone.ID, &ChatMessage{ChatID: c.ID, Role: ChatUser, Content: "x", Status: ChatDone}))
			must(s.CreateChatAttachment(ctx, &ChatAttachment{UserID: gone.ID, ChatID: c.ID, Name: "a.txt", MediaType: "text/plain", Data: []byte("data")}))
			must(s.AddChatShare(ctx, c.ID, other.ID, gone.ID))
			must(s.CreateChatMemory(ctx, &ChatMemory{UserID: gone.ID, Content: "likes tea"}))
			must(s.CreateLibraryItem(ctx, &LibraryItem{UserID: gone.ID, Kind: LibraryPrompt, Name: "p", Content: "c"}))
			must(s.PutPrefs(ctx, gone.ID, `{"theme":"dark"}`))
			shared := &Skill{UserID: gone.ID, Name: "shared-one", Files: map[string]string{"SKILL.md": "x"}, Shared: true, Enabled: true}
			private := &Skill{UserID: gone.ID, Name: "mine", Files: map[string]string{"SKILL.md": "y"}, Enabled: true}
			must(s.CreateSkill(ctx, shared))
			must(s.CreateSkill(ctx, private))
			must(s.RecordUsage(ctx, UsageEvent{UserID: gone.ID, Model: "m", Source: UsageChat, Input: 1, Output: 1}))
			must(s.CreateToken(ctx, &Token{Hash: NewID(), UserID: gone.ID, Kind: "api_key"}))

			// Scheduling disables the account; restoring re-enables it.
			due := time.Now().Add(time.Hour)
			must(s.ScheduleUserDeletion(ctx, gone.ID, admin.ID, due))
			u, err := s.GetUser(ctx, gone.ID)
			if err != nil || !u.Disabled || u.DeleteAfter == nil || u.DeleteRequestedBy != admin.ID {
				t.Fatalf("scheduled: %+v %v", u, err)
			}
			if xs, _ := s.UsersDueForDeletion(ctx, time.Now()); containsUser(xs, gone.ID) {
				t.Fatal("not due yet")
			}
			must(s.RestoreUser(ctx, gone.ID))
			if u, _ := s.GetUser(ctx, gone.ID); u.Disabled || u.DeleteAfter != nil {
				t.Fatalf("restored: %+v", u)
			}
			if err := s.RestoreUser(ctx, gone.ID); !errors.Is(err, ErrNotFound) {
				t.Fatalf("restoring an account not being deleted: %v", err)
			}
			must(s.ScheduleUserDeletion(ctx, gone.ID, admin.ID, time.Now().Add(-time.Minute)))
			xs, err := s.UsersDueForDeletion(ctx, time.Now())
			if err != nil || !containsUser(xs, gone.ID) || containsUser(xs, other.ID) {
				t.Fatalf("due: %v %v", xs, err)
			}

			sessions, err := s.DeleteUser(ctx, gone.ID, admin.ID)
			if err != nil || len(sessions) != 1 || sessions[0] != sess.ID {
				t.Fatalf("delete: %v %v", sessions, err)
			}
			if _, err := s.GetUser(ctx, gone.ID); !errors.Is(err, ErrNotFound) {
				t.Fatalf("user still there: %v", err)
			}
			for _, q := range []string{
				`SELECT COUNT(*) FROM sessions WHERE user_id=?`, `SELECT COUNT(*) FROM chats WHERE user_id=?`,
				`SELECT COUNT(*) FROM chat_attachments WHERE user_id=?`, `SELECT COUNT(*) FROM chat_memories WHERE user_id=?`,
				`SELECT COUNT(*) FROM library_items WHERE user_id=?`, `SELECT COUNT(*) FROM user_prefs WHERE user_id=?`,
				`SELECT COUNT(*) FROM skills WHERE user_id=?`, `SELECT COUNT(*) FROM usage_models WHERE user_id=?`,
				`SELECT COUNT(*) FROM usage_daily WHERE user_id=?`, `SELECT COUNT(*) FROM tokens WHERE user_id=?`,
				`SELECT COUNT(*) FROM session_shares WHERE user_id=?`, `SELECT COUNT(*) FROM chat_shares WHERE user_id=?`,
			} {
				var n int
				if err := s.queryRow(ctx, q, gone.ID).Scan(&n); err != nil || n != 0 {
					t.Errorf("%s: %d left (%v)", q, n, err)
				}
			}
			var n int
			must(s.queryRow(ctx, `SELECT COUNT(*) FROM messages WHERE session_id=?`, sess.ID).Scan(&n))
			if n != 0 {
				t.Error("session messages left")
			}
			must(s.queryRow(ctx, `SELECT COUNT(*) FROM chat_shares WHERE chat_id=?`, c.ID).Scan(&n))
			if n != 0 {
				t.Error("shares of the deleted chat left")
			}
			if _, err := s.GetSession(ctx, otherSess.ID); err != nil {
				t.Fatal("another user's session must stay")
			}
			// The shared skill now belongs to the admin; the private one is gone.
			if sk, err := s.GetSkill(ctx, shared.ID, true); err != nil || sk.UserID != admin.ID || sk.Files["SKILL.md"] != "x" || sk.Name != "shared-one" {
				t.Fatalf("shared skill: %+v %v", sk, err)
			}
			if _, err := s.GetSkill(ctx, private.ID, false); !errors.Is(err, ErrNotFound) {
				t.Fatalf("private skill: %v", err)
			}
			// Deleting again is harmless.
			if _, err := s.DeleteUser(ctx, gone.ID, admin.ID); err != nil {
				t.Fatal(err)
			}
			// Shared skills are visible to every user, and the other store
			// tests share this database.
			must(s.DeleteSkill(ctx, shared.ID))
		})
	}
}

func containsUser(us []*User, id string) bool {
	for _, u := range us {
		if u.ID == id {
			return true
		}
	}
	return false
}

func TestRetentionQueries(t *testing.T) {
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
			old := time.Now().AddDate(0, 0, -40)
			age := func(table, id string) {
				t.Helper()
				if _, err := s.exec(ctx, `UPDATE `+table+` SET updated_at=? WHERE id=?`, ms(old), id); err != nil {
					t.Fatal(err)
				}
			}
			oldChat, newChat, busyChat := &Chat{UserID: u.ID}, &Chat{UserID: u.ID}, &Chat{UserID: u.ID}
			for _, c := range []*Chat{oldChat, newChat, busyChat} {
				if err := s.CreateChat(ctx, c); err != nil {
					t.Fatal(err)
				}
			}
			age("chats", oldChat.ID)
			age("chats", busyChat.ID)
			if _, err := s.exec(ctx, `UPDATE chats SET run_until=? WHERE id=?`, ms(time.Now().Add(time.Minute)), busyChat.ID); err != nil {
				t.Fatal(err)
			}
			ids, err := s.StaleChats(ctx, time.Now().AddDate(0, 0, -30), 100)
			if err != nil || !contains(ids, oldChat.ID) || contains(ids, newChat.ID) || contains(ids, busyChat.ID) {
				t.Fatalf("stale chats: %v %v", ids, err)
			}

			mkSess := func(status string) *Session {
				x := &Session{UserID: u.ID, Model: "m", Status: status}
				if err := s.CreateSession(ctx, x); err != nil {
					t.Fatal(err)
				}
				age("sessions", x.ID)
				return x
			}
			idle, running, scheduled := mkSess("idle"), mkSess("running"), mkSess("idle")
			if err := s.CreateSchedule(ctx, &Schedule{UserID: u.ID, Name: "n", Cron: "0 * * * *", Timezone: "UTC", Prompt: "p", SessionID: scheduled.ID, OnApproval: "deny", Enabled: true}); err != nil {
				t.Fatal(err)
			}
			ids, err = s.StaleSessions(ctx, time.Now().AddDate(0, 0, -30), 100)
			if err != nil || !contains(ids, idle.ID) || contains(ids, running.ID) || contains(ids, scheduled.ID) {
				t.Fatalf("stale sessions: %v %v", ids, err)
			}

			if err := s.Audit(ctx, u.ID, "test.old", "", "", nil); err != nil {
				t.Fatal(err)
			}
			if _, err := s.exec(ctx, `UPDATE audit_log SET created_at=? WHERE action='test.old'`, ms(old)); err != nil {
				t.Fatal(err)
			}
			if n, err := s.DeleteAuditBefore(ctx, time.Now().AddDate(0, 0, -30), 0); err != nil || n < 1 {
				t.Fatalf("audit: %d %v", n, err)
			}
			if _, err := s.exec(ctx, `INSERT INTO usage_models (user_id, day, model, source, requests) VALUES (?,?,?,?,1)`, u.ID, Day(old), "m", UsageChat); err != nil {
				t.Fatal(err)
			}
			if err := s.RecordUsage(ctx, UsageEvent{UserID: u.ID, Model: "m", Source: UsageChat, Input: 1}); err != nil {
				t.Fatal(err)
			}
			if n, err := s.DeleteUsageBefore(ctx, Day(time.Now().AddDate(0, 0, -30))); err != nil || n < 1 {
				t.Fatalf("usage: %d %v", n, err)
			}
			if rows, _ := s.UsageReport(ctx, UsageQuery{From: Day(old), To: Day(time.Now()), UserID: u.ID, By: "day"}); len(rows) != 1 {
				t.Fatalf("today's usage must stay: %+v", rows)
			}
		})
	}
}

func contains(xs []string, x string) bool {
	for _, v := range xs {
		if v == x {
			return true
		}
	}
	return false
}

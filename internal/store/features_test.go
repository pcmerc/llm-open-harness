package store

import (
	"context"
	"encoding/json"
	"strings"
	"testing"
	"time"
)

func TestProjectsLibrarySchedulesPrefsSearch(t *testing.T) {
	for driver, dsn := range dialects(t) {
		t.Run(driver, func(t *testing.T) {
			ctx := context.Background()
			s, err := Open(ctx, driver, dsn)
			if err != nil {
				t.Fatal(err)
			}
			defer s.Close()
			u := &User{Email: NewID() + "@example.com", Role: "operator"}
			other := &User{Email: NewID() + "@example.com", Role: "operator"}
			for _, x := range []*User{u, other} {
				if err := s.CreateUser(ctx, x); err != nil {
					t.Fatal(err)
				}
			}

			// Projects and session membership.
			p := &Project{UserID: u.ID, Name: "Billing service", Instructions: "Use Go 1.26", Config: ProjectConfig{DisabledTools: []string{"http_fetch"}}}
			if err := s.CreateProject(ctx, p); err != nil {
				t.Fatal(err)
			}
			sess := &Session{UserID: u.ID, Title: "Fix invoice rounding", ProjectID: p.ID, Model: "m"}
			if err := s.CreateSession(ctx, sess); err != nil {
				t.Fatal(err)
			}
			loose := &Session{UserID: u.ID, Title: "scratch", Model: "m"}
			_ = s.CreateSession(ctx, loose)
			in, _ := s.ListSessionsIn(ctx, u.ID, p.ID, 10)
			if len(in) != 1 || in[0].ID != sess.ID {
				t.Fatalf("sessions in project: %+v", in)
			}
			p.Memory = "Tests live in ./internal"
			if err := s.UpdateProject(ctx, p); err != nil {
				t.Fatal(err)
			}
			if got, _ := s.GetProject(ctx, p.ID); got.Memory != p.Memory || got.Config.DisabledTools[0] != "http_fetch" {
				t.Fatalf("project round trip: %+v", got)
			}
			sess.Title, sess.Config.DisabledTools = "Fix invoice rounding (v2)", []string{"bash"}
			if err := s.UpdateSession(ctx, sess); err != nil {
				t.Fatal(err)
			}
			if got, _ := s.GetSession(ctx, sess.ID); got.Title != sess.Title || got.ProjectID != p.ID || got.Config.DisabledTools[0] != "bash" {
				t.Fatalf("session update: %+v", got)
			}

			// Library.
			it := &LibraryItem{UserID: u.ID, Kind: LibraryPrompt, Name: "Code review", Content: "Review for 100% coverage_gaps"}
			if err := s.CreateLibraryItem(ctx, it); err != nil {
				t.Fatal(err)
			}
			if items, _ := s.ListLibrary(ctx, u.ID, LibraryPrompt); len(items) != 1 {
				t.Fatalf("library list: %v", items)
			}
			if items, _ := s.ListLibrary(ctx, other.ID, ""); len(items) != 0 {
				t.Fatal("library leaked across users")
			}

			// Search: own content only; LIKE wildcards are literal.
			_, _ = s.AppendMessage(ctx, sess.ID, "user", json.RawMessage(`[{"type":"text","text":"The INVOICE total is off by one cent"}]`))
			hits, err := s.Search(ctx, u.ID, "invoice", 10)
			if err != nil {
				t.Fatal(err)
			}
			kinds := map[string]int{}
			for _, h := range hits {
				kinds[h.Kind]++
			}
			if kinds["session"] != 1 || kinds["message"] != 1 {
				t.Fatalf("search hits: %+v", hits)
			}
			if hits, _ := s.Search(ctx, other.ID, "invoice", 10); len(hits) != 0 {
				t.Fatalf("search leaked across users: %+v", hits)
			}
			if hits, _ := s.Search(ctx, u.ID, "100%", 10); len(hits) != 1 || hits[0].Kind != "prompt" {
				t.Fatalf("literal %%: %+v", hits)
			}
			if hits, _ := s.Search(ctx, u.ID, "_", 10); len(hits) != 1 {
				t.Fatalf("literal _ should match only coverage_gaps: %+v", hits)
			}
			if hits, _ := s.Search(ctx, u.ID, "%", 10); len(hits) != 1 {
				t.Fatalf("literal %% alone: %+v", hits)
			}

			// Schedules: exactly one claimant per due time.
			due := time.Now().Add(-time.Minute).Truncate(time.Millisecond)
			sc := &Schedule{UserID: u.ID, Name: "nightly", Cron: "0 2 * * *", Timezone: "UTC", Prompt: "run tests", OnApproval: "deny", Enabled: true, NextRunAt: due}
			if err := s.CreateSchedule(ctx, sc); err != nil {
				t.Fatal(err)
			}
			ds, _ := s.DueSchedules(ctx, time.Now(), 10)
			if len(ds) != 1 {
				t.Fatalf("due: %d", len(ds))
			}
			next := due.Add(24 * time.Hour)
			ok1, err := s.ClaimSchedule(ctx, sc.ID, ds[0].NextRunAt, next)
			ok2, _ := s.ClaimSchedule(ctx, sc.ID, ds[0].NextRunAt, next)
			if err != nil || !ok1 || ok2 {
				t.Fatalf("claim: %v %v %v", ok1, ok2, err)
			}
			if ds, _ := s.DueSchedules(ctx, time.Now(), 10); len(ds) != 0 {
				t.Fatal("claimed schedule still due")
			}

			// Prefs upsert.
			for _, v := range []string{`{"a":1}`, `{"a":2}`, `{"a":2}`} {
				if err := s.PutPrefs(ctx, u.ID, v); err != nil {
					t.Fatal(err)
				}
			}
			if v, _ := s.GetPrefs(ctx, u.ID); v != `{"a":2}` {
				t.Fatalf("prefs: %q", v)
			}

			// Deleting a project keeps its sessions and drops its schedules.
			sc2 := &Schedule{UserID: u.ID, Name: "p", Cron: "0 * * * *", Timezone: "UTC", Prompt: "x", ProjectID: p.ID, OnApproval: "deny", Enabled: true}
			_ = s.CreateSchedule(ctx, sc2)
			if err := s.DeleteProject(ctx, p.ID); err != nil {
				t.Fatal(err)
			}
			if got, err := s.GetSession(ctx, sess.ID); err != nil || got.ProjectID != "" {
				t.Fatalf("session after project delete: %+v %v", got, err)
			}
			if _, err := s.GetSchedule(ctx, sc2.ID); err != ErrNotFound {
				t.Fatalf("schedule after project delete: %v", err)
			}
		})
	}
}

// Compacting streamed deltas must never let later events reuse a sequence
// number that live clients have already seen.
func TestCompactEventsKeepsSequence(t *testing.T) {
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
			sess := &Session{UserID: u.ID, Model: "m"}
			if err := s.CreateSession(ctx, sess); err != nil {
				t.Fatal(err)
			}
			start, _ := s.AppendEvent(ctx, sess.ID, "run_started", map[string]any{})
			var last int64
			for i := 0; i < 4; i++ {
				e, err := s.AppendEvent(ctx, sess.ID, "assistant_delta", map[string]any{"text": "x"})
				if err != nil {
					t.Fatal(err)
				}
				last = e.Seq
			}
			if err := s.CompactEventsAfter(ctx, sess.ID, "assistant_delta", start.Seq); err != nil {
				t.Fatal(err)
			}
			next, err := s.AppendEvent(ctx, sess.ID, "assistant_message", map[string]any{})
			if err != nil {
				t.Fatal(err)
			}
			if next.Seq <= last {
				t.Fatalf("seq %d reused (last delta was %d)", next.Seq, last)
			}
			evs, err := s.ListEvents(ctx, sess.ID, 0, 100)
			if err != nil {
				t.Fatal(err)
			}
			var types []string
			for _, e := range evs {
				types = append(types, e.Type)
			}
			if want := "run_started stream_compacted assistant_message"; strings.Join(types, " ") != want {
				t.Fatalf("events = %v, want %s", types, want)
			}
			// Nothing to compact is fine.
			if err := s.CompactEventsAfter(ctx, sess.ID, "assistant_delta", next.Seq); err != nil {
				t.Fatal(err)
			}
		})
	}
}

func TestSharesQueueAndLatestEvent(t *testing.T) {
	for driver, dsn := range dialects(t) {
		t.Run(driver, func(t *testing.T) {
			ctx := context.Background()
			s, err := Open(ctx, driver, dsn)
			if err != nil {
				t.Fatal(err)
			}
			defer s.Close()
			owner := &User{Email: NewID() + "@example.com", Role: "operator"}
			guest := &User{Email: NewID() + "@example.com", Name: "Guest", Role: "viewer"}
			for _, u := range []*User{owner, guest} {
				if err := s.CreateUser(ctx, u); err != nil {
					t.Fatal(err)
				}
			}
			sess := &Session{UserID: owner.ID, Model: "m", Title: "shared"}
			if err := s.CreateSession(ctx, sess); err != nil {
				t.Fatal(err)
			}
			if ok, _ := s.IsSharedWith(ctx, sess.ID, guest.ID); ok {
				t.Fatal("shared before AddShare")
			}
			for range 2 { // idempotent
				if err := s.AddShare(ctx, sess.ID, guest.ID, owner.ID); err != nil {
					t.Fatal(err)
				}
			}
			sh, err := s.ListShares(ctx, sess.ID)
			if err != nil || len(sh) != 1 || sh[0].Email != guest.Email || sh[0].Name != "Guest" {
				t.Fatalf("shares: %v %+v", err, sh)
			}
			list, err := s.ListSharedWith(ctx, guest.ID, 10)
			if err != nil || len(list) != 1 || list[0].Title != "shared" {
				t.Fatalf("shared with: %v %+v", err, list)
			}

			var ids []string
			for _, txt := range []string{"a", "b", "c"} {
				q := &QueuedMessage{SessionID: sess.ID, UserID: owner.ID, Text: txt, WebSearch: txt == "a"}
				if err := s.EnqueueMessage(ctx, q); err != nil {
					t.Fatal(err)
				}
				ids = append(ids, q.ID)
				time.Sleep(2 * time.Millisecond)
			}
			if err := s.DeleteQueued(ctx, sess.ID, ids[1]); err != nil {
				t.Fatal(err)
			}
			if err := s.DeleteQueued(ctx, "other", ids[2]); err == nil {
				t.Fatal("deleted another session's queued message")
			}
			first, err := s.PopQueued(ctx, sess.ID)
			if err != nil || first == nil || first.Text != "a" || !first.WebSearch {
				t.Fatalf("pop: %v %+v", err, first)
			}
			if err := s.RequeueMessage(ctx, first); err != nil {
				t.Fatal(err)
			}
			if q, _ := s.ListQueue(ctx, sess.ID); len(q) != 2 || q[0].Text != "a" || !q[0].WebSearch || q[1].Text != "c" || q[1].WebSearch {
				t.Fatalf("queue order after requeue: %+v", q)
			}

			if ev, err := s.LatestEvent(ctx, sess.ID, "plan_updated"); err != nil || ev != nil {
				t.Fatalf("latest with none: %v %+v", err, ev)
			}
			s.AppendEvent(ctx, sess.ID, "plan_updated", map[string]any{"n": 1})
			s.AppendEvent(ctx, sess.ID, "plan_updated", map[string]any{"n": 2})
			s.AppendEvent(ctx, sess.ID, "run_finished", map[string]any{})
			if ev, err := s.LatestEvent(ctx, sess.ID, "plan_updated"); err != nil || ev == nil || !strings.Contains(string(ev.Data), "2") {
				t.Fatalf("latest: %v %+v", err, ev)
			}

			if err := s.DeleteSession(ctx, sess.ID); err != nil {
				t.Fatal(err)
			}
			if ok, _ := s.IsSharedWith(ctx, sess.ID, guest.ID); ok {
				t.Fatal("share outlived session")
			}
			if q, _ := s.ListQueue(ctx, sess.ID); len(q) != 0 {
				t.Fatal("queue outlived session")
			}
		})
	}
}

package store

import (
	"context"
	"encoding/json"
	"testing"
	"time"
)

func TestMailOutbox(t *testing.T) {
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
			sess := &Session{UserID: u.ID, Model: "m"}
			if err := s.CreateSession(ctx, sess); err != nil {
				t.Fatal(err)
			}
			pending := func(uid string) []OutboxMail {
				t.Helper()
				ms, err := s.ClaimMail(ctx, time.Now().Add(time.Hour), time.Minute, 1000)
				if err != nil {
					t.Fatal(err)
				}
				var out []OutboxMail
				for _, m := range ms {
					if m.UserID == uid {
						out = append(out, m)
					}
					// Release so later claims see them again.
					if err := s.RetryMail(ctx, m.ID, time.Now()); err != nil {
						t.Fatal(err)
					}
				}
				return out
			}

			// Off by default: nothing is queued.
			a := &Approval{SessionID: sess.ID, ToolName: "bash", ToolInput: json.RawMessage(`{}`), Subject: "x"}
			if err := s.CreateApproval(ctx, a); err != nil {
				t.Fatal(err)
			}
			if got := pending(u.ID); len(got) != 0 {
				t.Fatalf("queued while off: %v", got)
			}

			s.Mail = &MailPolicy{Kinds: map[string]bool{MailApproval: true, MailShare: true, MailScheduleFailed: true, MailInvite: true}, MaxPerUserHour: 5}
			a2 := &Approval{SessionID: sess.ID, ToolName: "bash", ToolInput: json.RawMessage(`{}`), Subject: "y"}
			if err := s.CreateApproval(ctx, a2); err != nil {
				t.Fatal(err)
			}
			// Held back for a couple of minutes, so not due yet.
			// Other tests may share this database: look only at this user.
			ms, _ := s.ClaimMail(ctx, time.Now(), time.Minute, 100)
			for _, m := range ms {
				_ = s.RetryMail(ctx, m.ID, time.Now())
				if m.UserID == u.ID {
					t.Fatalf("approval mail due immediately: %v", m)
				}
			}
			// A second approval in the same session does not queue another.
			if err := s.CreateApproval(ctx, &Approval{SessionID: sess.ID, ToolName: "bash", ToolInput: json.RawMessage(`{}`), Subject: "z"}); err != nil {
				t.Fatal(err)
			}
			got := pending(u.ID)
			if len(got) != 1 || got[0].Kind != MailApproval || got[0].Ref != sess.ID {
				t.Fatalf("approval mail: %+v", got)
			}
			if ok, err := s.MailRelevant(ctx, got[0]); err != nil || !ok {
				t.Fatalf("relevant: %v %v", ok, err)
			}
			for _, x := range []*Approval{a, a2} {
				_ = s.DecideApproval(ctx, x.ID, "approved", u.ID, "")
			}
			aps, _ := s.ListApprovals(ctx, sess.ID, "pending")
			for _, x := range aps {
				_ = s.DecideApproval(ctx, x.ID, "approved", u.ID, "")
			}
			if ok, _ := s.MailRelevant(ctx, got[0]); ok {
				t.Fatal("decided approval still relevant")
			}

			// Leases: a claimed message is not handed to a second sender.
			var first []OutboxMail
			all, err := s.ClaimMail(ctx, time.Now().Add(time.Hour), time.Hour, 1000)
			if err != nil {
				t.Fatal(err)
			}
			for _, m := range all {
				if m.UserID == u.ID {
					first = append(first, m)
				}
			}
			if len(first) != 1 {
				t.Fatalf("claim: %v", first)
			}
			again, _ := s.ClaimMail(ctx, time.Now().Add(time.Hour), time.Hour, 1000)
			for _, m := range again {
				if m.UserID == u.ID {
					t.Fatalf("claimed twice: %v", m)
				}
			}
			for _, m := range append(all, again...) {
				if m.UserID != u.ID {
					_ = s.RetryMail(ctx, m.ID, time.Now())
				}
			}
			if first[0].Attempts != 2 {
				t.Fatalf("attempts: %d", first[0].Attempts)
			}
			if err := s.FinishMail(ctx, first[0].ID, MailSent); err != nil {
				t.Fatal(err)
			}
			// Sent recently: the cooldown stops a repeat for this session.
			s.EnqueueMail(ctx, u.ID, MailApproval, sess.ID)
			if got := pending(u.ID); len(got) != 0 {
				t.Fatalf("repeat within cooldown: %v", got)
			}

			// Opt-out is respected at enqueue time.
			if err := s.SetMailOptOut(ctx, other.ID, MailShare, true); err != nil {
				t.Fatal(err)
			}
			if err := s.SetMailOptOut(ctx, other.ID, MailShare, true); err != nil {
				t.Fatal("opting out twice:", err)
			}
			if err := s.AddShare(ctx, sess.ID, other.ID, u.ID); err != nil {
				t.Fatal(err)
			}
			if got := pending(other.ID); len(got) != 0 {
				t.Fatalf("queued despite opt-out: %v", got)
			}
			if off, _ := s.MailOptOuts(ctx, other.ID); !off[MailShare] {
				t.Fatal("opt-out not listed")
			}
			_ = s.RemoveShare(ctx, sess.ID, other.ID)
			if err := s.SetMailOptOut(ctx, other.ID, MailShare, false); err != nil {
				t.Fatal(err)
			}
			if err := s.AddShare(ctx, sess.ID, other.ID, u.ID); err != nil {
				t.Fatal(err)
			}
			got = pending(other.ID)
			if len(got) != 1 || got[0].Kind != MailShare {
				t.Fatalf("share mail: %+v", got)
			}
			if ok, _ := s.MailRelevant(ctx, got[0]); !ok {
				t.Fatal("share not relevant")
			}

			// Schedules: a failed run and an automatic disable queue one mail.
			x := &Schedule{UserID: u.ID, Name: "n", Cron: "@daily", Timezone: "UTC", Prompt: "p", OnApproval: "deny", Enabled: true}
			if err := s.CreateSchedule(ctx, x); err != nil {
				t.Fatal(err)
			}
			_ = s.RecordScheduleRun(ctx, x.ID, "started", "", "")
			_ = s.RecordScheduleRun(ctx, x.ID, "failed", "", "boom")
			_ = s.DisableSchedule(ctx, x.ID, "gone")
			var sched []OutboxMail
			for _, m := range pending(u.ID) {
				if m.Kind == MailScheduleFailed {
					sched = append(sched, m)
				}
			}
			if len(sched) != 1 || sched[0].Ref != x.ID {
				t.Fatalf("schedule mail: %+v", sched)
			}

			// Invitations apply until the user first signs in.
			s.EnqueueMail(ctx, other.ID, MailInvite, other.ID)
			inv := OutboxMail{UserID: other.ID, Kind: MailInvite, Ref: other.ID}
			if ok, _ := s.MailRelevant(ctx, inv); !ok {
				t.Fatal("invite not relevant")
			}
			other.LastLoginAt = time.Now()
			if err := s.UpdateUser(ctx, other); err != nil {
				t.Fatal(err)
			}
			if ok, _ := s.MailRelevant(ctx, inv); ok {
				t.Fatal("invite relevant after sign-in")
			}

			// The hourly cap drops the rest.
			for i := 0; i < 10; i++ {
				s.EnqueueMail(ctx, other.ID, MailShare, NewID())
			}
			var n int
			if err := s.queryRow(ctx, `SELECT COUNT(*) FROM mail_outbox WHERE user_id=?`, other.ID).Scan(&n); err != nil {
				t.Fatal(err)
			}
			if n != 5 {
				t.Fatalf("hourly cap: %d rows", n)
			}

			counts, err := s.MailCounts(ctx)
			if err != nil || counts[MailSent] < 1 || counts[MailPending] == 0 {
				t.Fatalf("counts: %v %v", counts, err)
			}
			// Purge removes finished rows only.
			if err := s.PurgeMail(ctx, time.Now().Add(time.Minute)); err != nil {
				t.Fatal(err)
			}
			counts, _ = s.MailCounts(ctx)
			if counts[MailSent] != 0 || counts[MailPending] == 0 {
				t.Fatalf("after purge: %v", counts)
			}
			// No address or text is stored in the outbox.
			if rawTables(t, s, u.Email, "mail_outbox") || rawTables(t, s, other.Email, "mail_outbox") {
				t.Fatal("address stored in the outbox")
			}
		})
	}
}

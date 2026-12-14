package server

import (
	"context"
	"sync"
	"testing"

	"github.com/pcmerc/llm-open-harness/internal/mail"
	"github.com/pcmerc/llm-open-harness/internal/store"
)

type recordingSender struct {
	mu   sync.Mutex
	sent []mail.Message
}

func (r *recordingSender) Send(_ context.Context, m mail.Message) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.sent = append(r.sent, m)
	return nil
}

type notifs struct {
	Available bool `json:"available"`
	Events    []struct {
		Kind    string `json:"kind"`
		Enabled bool   `json:"enabled"`
	} `json:"events"`
}

func TestNotificationsAPI(t *testing.T) {
	e := setup(t)

	// Email off: the page says so and the admin test refuses.
	var n notifs
	if c := e.call(t, "alice", "GET", "/v1/me/notifications", nil, &n); c != 200 || n.Available || len(n.Events) != 0 {
		t.Fatalf("off: %d %+v", c, n)
	}
	if c := e.call(t, "admin", "POST", "/v1/admin/mail/test", nil, nil); c != 409 {
		t.Fatalf("test while off: %d", c)
	}
	var created struct {
		ID      string `json:"id"`
		Invited bool   `json:"invited"`
	}
	if c := e.call(t, "admin", "POST", "/v1/admin/users", map[string]any{"email": "carol@example.com", "role": "viewer", "invite": true}, &created); c != 201 || created.Invited {
		t.Fatalf("invite while off: %d %+v", c, created)
	}

	// Turn email on.
	cfg := e.srvCfg
	cfg.Server.PublicURL = "https://h.example.com"
	cfg.Mail.SMTPHost, cfg.Mail.SMTPPort, cfg.Mail.TLS, cfg.Mail.From = "smtp.example.com", 587, "starttls", "h@example.com"
	cfg.Mail.Events, cfg.Mail.MaxPerUserHour = []string{store.MailInvite, store.MailApproval, store.MailShare}, 20
	e.st.Mail = &store.MailPolicy{Kinds: map[string]bool{store.MailInvite: true, store.MailApproval: true, store.MailShare: true}, MaxPerUserHour: 20}
	rs := &recordingSender{}
	e.server.Mailer = rs

	if c := e.call(t, "alice", "GET", "/v1/me/notifications", nil, &n); c != 200 || !n.Available || len(n.Events) != 2 {
		t.Fatalf("on: %d %+v", c, n) // schedule_failed is off on this server
	}
	for _, bad := range []any{map[string]bool{}, map[string]bool{"invite": false}, map[string]bool{"nope": true}, map[string]string{"approval": "no"}} {
		if c := e.call(t, "alice", "PUT", "/v1/me/notifications", bad, nil); c != 400 {
			t.Errorf("PUT %v: %d", bad, c)
		}
	}
	if c := e.call(t, "alice", "PUT", "/v1/me/notifications", map[string]bool{"share": false}, &n); c != 200 {
		t.Fatalf("put: %d", c)
	}
	for _, ev := range n.Events {
		if ev.Enabled != (ev.Kind != store.MailShare) {
			t.Fatalf("after put: %+v", n)
		}
	}
	// Preferences are per user.
	if e.call(t, "bob", "GET", "/v1/me/notifications", nil, &n); !n.Events[0].Enabled || !n.Events[1].Enabled {
		t.Fatalf("bob: %+v", n)
	}

	// Only admins see mail settings or send the test, and only to themselves.
	if c := e.call(t, "alice", "GET", "/v1/admin/mail", nil, nil); c != 403 {
		t.Fatalf("operator status: %d", c)
	}
	if c := e.call(t, "alice", "POST", "/v1/admin/mail/test", nil, nil); c != 403 {
		t.Fatalf("operator test: %d", c)
	}
	var st map[string]any
	if c := e.call(t, "admin", "GET", "/v1/admin/mail", nil, &st); c != 200 || st["enabled"] != true || st["queue"] == nil {
		t.Fatalf("status: %d %v", c, st)
	}
	if _, leaked := st["password_env"]; leaked {
		t.Fatal("status shows the password variable")
	}
	if c := e.call(t, "admin", "POST", "/v1/admin/mail/test", map[string]string{"to": "eve@evil.test"}, nil); c != 400 {
		t.Fatalf("test with a recipient: %d", c)
	}
	if c := e.call(t, "admin", "POST", "/v1/admin/mail/test", nil, nil); c != 200 || len(rs.sent) != 1 || rs.sent[0].To != "admin@example.com" {
		t.Fatalf("test: %d %+v", c, rs.sent)
	}
	if c := e.call(t, "admin", "POST", "/v1/admin/mail/test", nil, nil); c != 429 {
		t.Fatalf("second test: %d", c)
	}

	// Inviting a user queues one invitation.
	if c := e.call(t, "admin", "POST", "/v1/admin/users", map[string]any{"email": "dave@example.com", "role": "viewer", "invite": true}, &created); c != 201 || !created.Invited {
		t.Fatalf("invite: %d %+v", c, created)
	}
	counts, _ := e.st.MailCounts(context.Background())
	if counts[store.MailPending] != 1 {
		t.Fatalf("queued: %v", counts)
	}

	// Sharing with alice queues nothing: she turned shares off.
	var s store.Session
	e.call(t, "bob", "POST", "/v1/sessions", map[string]any{"model": "fake"}, &s)
	if c := e.call(t, "bob", "POST", "/v1/sessions/"+s.ID+"/shares", map[string]string{"email": "alice@example.com"}, nil); c != 201 {
		t.Fatalf("share: %d", c)
	}
	if c := e.call(t, "alice", "POST", "/v1/sessions/"+s.ID+"/shares", nil, nil); c == 201 {
		t.Fatal("non-owner shared")
	}
	counts, _ = e.st.MailCounts(context.Background())
	if counts[store.MailPending] != 1 {
		t.Fatalf("share queued despite opt-out: %v", counts)
	}
}

package server

import (
	"bytes"
	"context"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"slices"
	"sync"
	"time"

	"github.com/pcmerc/llm-open-harness/internal/mail"
	"github.com/pcmerc/llm-open-harness/internal/store"
)

// notificationEvents describes the notifications a user can turn off.
var notificationEvents = map[string]string{
	store.MailApproval:       "A tool call is waiting for my approval",
	store.MailScheduleFailed: "A scheduled task did not run",
	store.MailShare:          "Someone shared a session with me",
	store.MailChatShare:      "Someone shared a chat with me",
}

type notificationPref struct {
	Kind    string `json:"kind"`
	Label   string `json:"label"`
	Enabled bool   `json:"enabled"`
}

// getNotifications lists the email notifications the server sends and
// whether the caller gets each one.
func (s *Server) getNotifications(w http.ResponseWriter, r *http.Request) {
	out := struct {
		Available bool               `json:"available"`
		Events    []notificationPref `json:"events"`
	}{Available: s.Cfg.Mail.Enabled(), Events: []notificationPref{}}
	if out.Available {
		off, err := s.Store.MailOptOuts(r.Context(), principal(r).User.ID)
		if err != nil {
			s.internal(w, r, err)
			return
		}
		for _, k := range store.MailOptional {
			if s.Cfg.Mail.EventEnabled(k) {
				out.Events = append(out.Events, notificationPref{Kind: k, Label: notificationEvents[k], Enabled: !off[k]})
			}
		}
	}
	writeJSON(w, 200, out)
}

// putNotifications turns notifications on or off, e.g. {"approval": false}.
func (s *Server) putNotifications(w http.ResponseWriter, r *http.Request) {
	var in map[string]bool
	if !readJSON(w, r, &in) {
		return
	}
	if len(in) == 0 || len(in) > len(store.MailOptional) {
		writeErr(w, 400, "send the notifications to change, e.g. {\"approval\": false}")
		return
	}
	for k := range in {
		if !slices.Contains(store.MailOptional, k) {
			writeErr(w, 400, "unknown notification "+quoteShort(k))
			return
		}
	}
	uid := principal(r).User.ID
	for _, k := range store.MailOptional {
		on, ok := in[k]
		if !ok {
			continue
		}
		if err := s.Store.SetMailOptOut(r.Context(), uid, k, !on); err != nil {
			s.internal(w, r, err)
			return
		}
	}
	s.audit(r, "notifications.update", uid, in)
	s.getNotifications(w, r)
}

// quoteShort quotes a client-supplied name for an error message, cut short.
func quoteShort(v string) string {
	if len(v) > 40 {
		v = v[:40]
	}
	return `"` + v + `"`
}

// adminMailStatus shows the email settings (never the password) and how
// many notifications are queued, sent, failed or skipped.
func (s *Server) adminMailStatus(w http.ResponseWriter, r *http.Request) {
	m := s.Cfg.Mail
	out := map[string]any{"enabled": m.Enabled()}
	if m.Enabled() {
		counts, err := s.Store.MailCounts(r.Context())
		if err != nil {
			s.internal(w, r, err)
			return
		}
		out["smtp_host"], out["smtp_port"], out["tls"] = m.SMTPHost, m.SMTPPort, m.TLS
		out["from"], out["events"], out["authenticated"] = m.From, m.Events, m.Username != ""
		out["max_per_user_hour"], out["queue"] = m.MaxPerUserHour, counts
	}
	writeJSON(w, 200, out)
}

// mailTestGate allows one test email per server every 30 seconds.
var mailTestGate struct {
	sync.Mutex
	last time.Time
}

// adminMailTest sends a test email to the calling admin's own address, so
// the endpoint cannot be used to send mail to anyone else.
func (s *Server) adminMailTest(w http.ResponseWriter, r *http.Request) {
	// The test always goes to the caller; a body (e.g. a recipient) is
	// refused rather than silently ignored.
	if b, err := io.ReadAll(io.LimitReader(r.Body, 1024)); err != nil || (len(bytes.TrimSpace(b)) > 0 && string(bytes.TrimSpace(b)) != "{}") {
		writeErr(w, 400, "send no body: the test email always goes to your own address")
		return
	}
	if s.Mailer == nil || !s.Cfg.Mail.Enabled() {
		writeErr(w, 409, "email is not configured (mail.smtp_host)")
		return
	}
	mailTestGate.Lock()
	if time.Since(mailTestGate.last) < 30*time.Second {
		mailTestGate.Unlock()
		writeErr(w, 429, "wait 30 seconds between test emails")
		return
	}
	mailTestGate.last = time.Now()
	mailTestGate.Unlock()

	p := principal(r)
	ctx, cancel := context.WithTimeout(r.Context(), 90*time.Second)
	defer cancel()
	err := s.Mailer.Send(ctx, mail.TestMessage(s.Cfg.Server.PublicURL, p.User.Email))
	detail := map[string]any{"ok": err == nil}
	if err != nil {
		detail["error"] = err.Error() // stage and SMTP code only
	}
	s.audit(r, "mail.test", p.User.ID, detail)
	if err != nil {
		slog.Warn("mail: test failed", "err", err.Error())
		msg := "sending failed: " + err.Error()
		if errors.Is(err, mail.ErrBadAddress) {
			msg = "your account's email address cannot receive mail"
		}
		writeErr(w, 502, msg)
		return
	}
	writeJSON(w, 200, map[string]string{"status": "sent", "to": p.User.Email})
}

package mail

import (
	"context"
	"errors"
	"log/slog"
	"net/url"
	"strings"
	"time"

	"github.com/pcmerc/llm-open-harness/internal/metrics"
	"github.com/pcmerc/llm-open-harness/internal/store"
)

// Product is the name used in emails.
const Product = "LLM Open Harness"

// Retry and lease settings.
const (
	MaxAttempts = 8
	lease       = 3 * time.Minute // longer than one Send can take
	keepDone    = 7 * 24 * time.Hour
)

// Compose builds the email for one notification. base is server.public_url.
// Only fixed wording and links are used: no titles, prompts or errors, which
// the server keeps (encrypted) and an email would carry in the clear.
func Compose(base, kind, ref string) (subject, body string, ok bool) {
	base = strings.TrimRight(base, "/")
	ui := base + "/ui/"
	settings := "\n\n--\nYou get this email because notifications are on for your account.\nChange them: " + ui + "#/notifications\n"
	session := ui + "#/s/" + url.PathEscape(ref)
	switch kind {
	case store.MailInvite:
		return "You have been added to " + Product,
			"An administrator gave you access to " + Product + ".\n\nSign in here:\n" + ui +
				"\n\nIf you were not expecting this, you can ignore this email.\n", true
	case store.MailApproval:
		return "A tool call is waiting for your approval",
			"One of your sessions is paused until you approve or deny a tool call.\n\nReview it:\n" + session + settings, true
	case store.MailScheduleFailed:
		return "A scheduled task did not run",
			"One of your scheduled tasks failed to start or was turned off.\n\nSee the details:\n" + ui + "#/scheduled" + settings, true
	case store.MailShare:
		return "A session was shared with you",
			"Someone shared a session with you. You can read it but not change it.\n\nOpen it:\n" + session + settings, true
	case store.MailSecurity:
		return "Your sign-in security changed",
			"The second factors of your " + Product + " account changed: a passkey or authenticator app was added or removed, " +
				"a recovery code was used, or an administrator reset them.\n\nIf this wasn't you, tell your administrator now.\n\n" +
				"See your factors:\n" + ui + "#/security\n", true
	case store.MailChatShare:
		return "A chat was shared with you",
			"Someone shared a chat with you. You can read it but not change it.\n\nOpen it:\n" + ui + "#/chat/c/" + url.PathEscape(ref) + settings, true
	}
	return "", "", false
}

// TestMessage is the email the admin test sends.
func TestMessage(base, to string) Message {
	return Message{To: to, Subject: "Test email from " + Product,
		Body: "Email from " + Product + " is working.\n\nServer: " + strings.TrimRight(base, "/") + "/ui/\n"}
}

// Dispatcher sends queued notifications. Every replica may run one: the
// lease taken in ClaimMail keeps a message to one sender at a time.
type Dispatcher struct {
	Store   *store.Store
	Sender  Sender
	BaseURL string
	Enabled func(kind string) bool // server-wide switch per kind
	Poll    time.Duration
	Now     func() time.Time // tests

	lastPurge time.Time
}

func (d *Dispatcher) now() time.Time {
	if d.Now != nil {
		return d.Now()
	}
	return time.Now()
}

// Run sends until ctx is done.
func (d *Dispatcher) Run(ctx context.Context) {
	poll := d.Poll
	if poll <= 0 {
		poll = 15 * time.Second
	}
	t := time.NewTicker(poll)
	defer t.Stop()
	for {
		d.Tick(ctx)
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		}
	}
}

// Tick sends what is due now.
func (d *Dispatcher) Tick(ctx context.Context) {
	now := d.now()
	if now.Sub(d.lastPurge) > time.Hour {
		if err := d.Store.PurgeMail(ctx, now.Add(-keepDone)); err != nil {
			slog.Warn("mail: purge", "err", err)
		}
		d.lastPurge = now
	}
	due, err := d.Store.ClaimMail(ctx, now, lease, 20)
	if err != nil {
		slog.Warn("mail: claim", "err", err)
	}
	for _, m := range due {
		if ctx.Err() != nil {
			return
		}
		d.deliver(ctx, m)
	}
}

func (d *Dispatcher) finish(ctx context.Context, m store.OutboxMail, status string) {
	metrics.MailSent.Inc(status)
	if err := d.Store.FinishMail(context.WithoutCancel(ctx), m.ID, status); err != nil {
		slog.Warn("mail: record status", "id", m.ID, "err", err)
	}
}

func (d *Dispatcher) deliver(ctx context.Context, m store.OutboxMail) {
	msg, skip, err := d.prepare(ctx, m)
	if err != nil {
		// The database is unavailable: try again later rather than send
		// something the user may have turned off.
		d.retry(ctx, m, err)
		return
	}
	if skip != "" {
		slog.Debug("mail: skipped", "id", m.ID, "kind", m.Kind, "reason", skip)
		d.finish(ctx, m, store.MailSkipped)
		return
	}
	err = d.Sender.Send(ctx, msg)
	if err == nil {
		d.finish(ctx, m, store.MailSent)
		return
	}
	d.retry(ctx, m, err)
}

// retry schedules another attempt with exponential backoff, or gives up
// after MaxAttempts or a permanent failure. Errors are logged by their
// Error() text, which for SMTP failures is only the stage and reply code
// (replies can echo the recipient's address).
func (d *Dispatcher) retry(ctx context.Context, m store.OutboxMail, err error) {
	if Permanent(err) || m.Attempts >= MaxAttempts {
		slog.Warn("mail: giving up", "id", m.ID, "kind", m.Kind, "user_id", m.UserID, "attempts", m.Attempts, "err", err.Error())
		d.finish(ctx, m, store.MailFailed)
		return
	}
	backoff := time.Minute << (m.Attempts - 1)
	if backoff > time.Hour || backoff <= 0 {
		backoff = time.Hour
	}
	slog.Info("mail: will retry", "id", m.ID, "kind", m.Kind, "attempts", m.Attempts, "in", backoff, "err", err.Error())
	if err := d.Store.RetryMail(context.WithoutCancel(ctx), m.ID, d.now().Add(backoff)); err != nil {
		slog.Warn("mail: reschedule", "id", m.ID, "err", err)
	}
}

// prepare checks that the notification still applies and builds it. A
// non-empty skip reason means it should not be sent; an error means the
// check could not be made.
func (d *Dispatcher) prepare(ctx context.Context, m store.OutboxMail) (Message, string, error) {
	if d.Enabled != nil && !d.Enabled(m.Kind) {
		return Message{}, "kind turned off on the server", nil
	}
	u, err := d.Store.GetUser(ctx, m.UserID)
	if errors.Is(err, store.ErrNotFound) {
		return Message{}, "user not found", nil
	}
	if err != nil {
		return Message{}, "", err
	}
	if u.Disabled {
		return Message{}, "user disabled", nil
	}
	if m.Kind != store.MailInvite {
		off, err := d.Store.MailOptOuts(ctx, u.ID)
		if err != nil {
			return Message{}, "", err
		}
		if off[m.Kind] {
			return Message{}, "turned off by the user", nil
		}
	}
	ok, err := d.Store.MailRelevant(ctx, m)
	if err != nil {
		return Message{}, "", err
	}
	if !ok {
		return Message{}, "no longer relevant", nil
	}
	subject, body, ok := Compose(d.BaseURL, m.Kind, m.Ref)
	if !ok {
		return Message{}, "unknown kind", nil
	}
	if _, err := checkAddress(u.Email); err != nil {
		return Message{}, "unusable address", nil
	}
	return Message{To: u.Email, Subject: subject, Body: body}, "", nil
}

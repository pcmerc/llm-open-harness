package store

import (
	"context"
	"log/slog"
	"time"
)

// Kinds of notification email.
const (
	MailInvite         = "invite"
	MailApproval       = "approval"
	MailScheduleFailed = "schedule_failed"
	MailShare          = "share"
	MailChatShare      = "chat_share"
	// MailSecurity tells people that their sign-in factors changed: one
	// was added or removed, a recovery code was used, or an
	// administrator reset them. It can't be turned off by the user.
	MailSecurity = "security"
)

// MailOptional lists the kinds a user can turn off. Invitations go to
// people who have not signed in yet, so they have no preferences.
var MailOptional = []string{MailApproval, MailScheduleFailed, MailShare, MailChatShare}

// Mail outbox statuses.
const (
	MailPending = "pending"
	MailSent    = "sent"
	MailFailed  = "failed"  // gave up after retries or a permanent SMTP error
	MailSkipped = "skipped" // no longer relevant when it was due
)

// MailPolicy turns on the outbox. Nil (the default) queues nothing.
type MailPolicy struct {
	Kinds          map[string]bool // kinds the server sends
	MaxPerUserHour int
}

// mailDelay holds a notification back so a user who is watching does not
// get an email for something they deal with straight away. mailCooldown
// stops repeats about the same thing.
var (
	mailDelay    = map[string]time.Duration{MailApproval: 2 * time.Minute}
	mailCooldown = map[string]time.Duration{MailApproval: 15 * time.Minute, MailScheduleFailed: time.Hour, MailSecurity: 10 * time.Minute}
)

// OutboxMail is one queued notification. It holds no address and no text:
// the sender looks up the user and builds the message when it is due.
type OutboxMail struct {
	ID       string
	UserID   string
	Kind     string
	Ref      string // the session, schedule or user it is about
	Attempts int
	Created  time.Time
}

// EnqueueMail queues a notification for userID about ref, unless the server
// does not send this kind, the user turned it off, the same notification is
// already queued or was sent recently, or the user reached the hourly cap.
// It never fails the caller's operation: errors are logged and dropped.
func (s *Store) EnqueueMail(ctx context.Context, userID, kind, ref string) {
	p := s.Mail
	if p == nil || !p.Kinds[kind] || userID == "" {
		return
	}
	if err := s.enqueueMail(ctx, p, userID, kind, ref); err != nil {
		slog.Warn("mail: not queued", "kind", kind, "user_id", userID, "err", err)
	}
}

func (s *Store) enqueueMail(ctx context.Context, p *MailPolicy, userID, kind, ref string) error {
	ctx = context.WithoutCancel(ctx)
	if kind != MailInvite && kind != MailSecurity {
		var n int
		if err := s.queryRow(ctx, `SELECT COUNT(*) FROM mail_optouts WHERE user_id=? AND kind=?`, userID, kind).Scan(&n); err != nil {
			return err
		}
		if n > 0 {
			return nil
		}
	}
	t := now()
	var dup int
	if err := s.queryRow(ctx, `SELECT COUNT(*) FROM mail_outbox WHERE user_id=? AND kind=? AND ref=? AND (status=? OR (status=? AND updated_at>?))`,
		userID, kind, ref, MailPending, MailSent, t-mailCooldown[kind].Milliseconds()).Scan(&dup); err != nil {
		return err
	}
	if dup > 0 {
		return nil
	}
	var recent int
	if err := s.queryRow(ctx, `SELECT COUNT(*) FROM mail_outbox WHERE user_id=? AND created_at>?`, userID, t-time.Hour.Milliseconds()).Scan(&recent); err != nil {
		return err
	}
	if recent >= p.MaxPerUserHour {
		slog.Info("mail: hourly limit reached, notification dropped", "kind", kind, "user_id", userID)
		return nil
	}
	_, err := s.exec(ctx, `INSERT INTO mail_outbox (id, user_id, kind, ref, status, attempts, next_attempt_at, lease_until, created_at, updated_at) VALUES (?,?,?,?,?,0,?,0,?,?)`,
		NewID(), userID, kind, ref, MailPending, t+mailDelay[kind].Milliseconds(), t, t)
	return err
}

// enqueueMailFor queues a notification for the owner of a row, e.g. the
// user of a session or schedule.
func (s *Store) enqueueMailFor(ctx context.Context, kind, ownerQuery, id, ref string) {
	if s.Mail == nil || !s.Mail.Kinds[kind] {
		return
	}
	var uid string
	if err := s.queryRow(context.WithoutCancel(ctx), ownerQuery, id).Scan(&uid); err != nil {
		slog.Warn("mail: owner lookup failed", "kind", kind, "err", err)
		return
	}
	s.EnqueueMail(ctx, uid, kind, ref)
}

// ClaimMail leases up to limit due notifications for this caller. A lease
// keeps other replicas off a message while it is being sent; if the sender
// dies, the message becomes due again when the lease runs out.
func (s *Store) ClaimMail(ctx context.Context, at time.Time, lease time.Duration, limit int) ([]OutboxMail, error) {
	t := ms(at)
	rows, err := s.query(ctx, `SELECT id, user_id, kind, ref, attempts, created_at FROM mail_outbox
		WHERE status=? AND next_attempt_at<=? AND lease_until<? ORDER BY next_attempt_at LIMIT ?`, MailPending, t, t, limit)
	if err != nil {
		return nil, err
	}
	var due []OutboxMail
	for rows.Next() {
		var m OutboxMail
		var c int64
		if err := rows.Scan(&m.ID, &m.UserID, &m.Kind, &m.Ref, &m.Attempts, &c); err != nil {
			rows.Close()
			return nil, err
		}
		m.Created = fromMS(c)
		due = append(due, m)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return nil, err
	}
	var out []OutboxMail
	for _, m := range due {
		res, err := s.exec(ctx, `UPDATE mail_outbox SET lease_until=?, attempts=attempts+1, updated_at=? WHERE id=? AND status=? AND lease_until<?`,
			t+lease.Milliseconds(), now(), m.ID, MailPending, t)
		if err != nil {
			return out, err
		}
		if n, _ := res.RowsAffected(); n == 1 {
			m.Attempts++
			out = append(out, m)
		}
	}
	return out, nil
}

// FinishMail records a final status (sent, failed or skipped).
func (s *Store) FinishMail(ctx context.Context, id, status string) error {
	_, err := s.exec(ctx, `UPDATE mail_outbox SET status=?, lease_until=0, updated_at=? WHERE id=?`, status, now(), id)
	return err
}

// RetryMail releases a message to be tried again at next.
func (s *Store) RetryMail(ctx context.Context, id string, next time.Time) error {
	_, err := s.exec(ctx, `UPDATE mail_outbox SET lease_until=0, next_attempt_at=?, updated_at=? WHERE id=?`, ms(next), now(), id)
	return err
}

// PurgeMail deletes finished notifications last changed before t.
func (s *Store) PurgeMail(ctx context.Context, before time.Time) error {
	_, err := s.exec(ctx, `DELETE FROM mail_outbox WHERE status<>? AND updated_at<?`, MailPending, ms(before))
	return err
}

// MailCounts counts queued and finished notifications by status.
func (s *Store) MailCounts(ctx context.Context) (map[string]int, error) {
	rows, err := s.query(ctx, `SELECT status, COUNT(*) FROM mail_outbox GROUP BY status`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := map[string]int{MailPending: 0, MailSent: 0, MailFailed: 0, MailSkipped: 0}
	for rows.Next() {
		var st string
		var n int
		if err := rows.Scan(&st, &n); err != nil {
			return nil, err
		}
		out[st] = n
	}
	return out, rows.Err()
}

// MailOptOuts returns the kinds a user turned off.
func (s *Store) MailOptOuts(ctx context.Context, userID string) (map[string]bool, error) {
	rows, err := s.query(ctx, `SELECT kind FROM mail_optouts WHERE user_id=?`, userID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := map[string]bool{}
	for rows.Next() {
		var k string
		if err := rows.Scan(&k); err != nil {
			return nil, err
		}
		out[k] = true
	}
	return out, rows.Err()
}

// SetMailOptOut turns one kind of notification off (or back on) for a user.
func (s *Store) SetMailOptOut(ctx context.Context, userID, kind string, off bool) error {
	if !off {
		_, err := s.exec(ctx, `DELETE FROM mail_optouts WHERE user_id=? AND kind=?`, userID, kind)
		return err
	}
	_, err := s.exec(ctx, `INSERT INTO mail_optouts (user_id, kind) VALUES (?,?)`, userID, kind)
	if isUniqueViolation(err) {
		return nil
	}
	return err
}

// MailRelevant reports whether a queued notification still applies: the
// approval is still pending, the share still exists, the schedule is still
// failed, or the invited user has still not signed in.
func (s *Store) MailRelevant(ctx context.Context, m OutboxMail) (bool, error) {
	var q string
	args := []any{m.Ref, m.UserID}
	switch m.Kind {
	case MailApproval:
		q = `SELECT COUNT(*) FROM approvals a JOIN sessions s ON s.id = a.session_id WHERE a.session_id=? AND s.user_id=? AND a.status='pending'`
	case MailShare:
		q = `SELECT COUNT(*) FROM session_shares WHERE session_id=? AND user_id=?`
	case MailChatShare:
		q = `SELECT COUNT(*) FROM chat_shares WHERE chat_id=? AND user_id=?`
	case MailScheduleFailed:
		q = `SELECT COUNT(*) FROM schedules WHERE id=? AND user_id=? AND last_status IN ('failed', 'disabled')`
	case MailInvite:
		q = `SELECT COUNT(*) FROM users WHERE id=? AND id=? AND last_login_at=0`
	case MailSecurity:
		q = `SELECT COUNT(*) FROM users WHERE id=? AND id=? AND disabled=0`
	default:
		return false, nil
	}
	var n int
	err := s.queryRow(ctx, q, args...).Scan(&n)
	return n > 0, err
}

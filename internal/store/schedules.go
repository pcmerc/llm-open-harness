package store

import (
	"context"
	"time"
)

// Schedule starts an agent run on a cron schedule. With SessionID set it
// sends Prompt to that session; otherwise each run creates a new session
// (inside ProjectID when set).
type Schedule struct {
	ID            string    `json:"id"`
	UserID        string    `json:"user_id"`
	Name          string    `json:"name"`
	Cron          string    `json:"cron"`
	Timezone      string    `json:"timezone"`
	Prompt        string    `json:"prompt"`
	Model         string    `json:"model"`
	ProjectID     string    `json:"project_id"`
	SessionID     string    `json:"session_id"`
	OnApproval    string    `json:"on_approval"` // deny | wait
	Enabled       bool      `json:"enabled"`
	NextRunAt     time.Time `json:"next_run_at"`
	LastRunAt     time.Time `json:"last_run_at"`
	LastStatus    string    `json:"last_status"`
	LastSessionID string    `json:"last_session_id"`
	LastError     string    `json:"last_error"`
	CreatedAt     time.Time `json:"created_at"`
	UpdatedAt     time.Time `json:"updated_at"`
}

const scheduleCols = `id, user_id, name, cron, timezone, prompt, model, project_id, session_id, on_approval, enabled, next_run_at, last_run_at, last_status, last_session_id, last_error, created_at, updated_at`

func (s *Store) scanSchedule(sc interface{ Scan(...any) error }) (*Schedule, error) {
	var x Schedule
	var en, nr, lr, c, u int64
	if err := sc.Scan(&x.ID, &x.UserID, &x.Name, &x.Cron, &x.Timezone, &x.Prompt, &x.Model, &x.ProjectID, &x.SessionID,
		&x.OnApproval, &en, &nr, &lr, &x.LastStatus, &x.LastSessionID, &x.LastError, &c, &u); err != nil {
		return nil, notFound(err)
	}
	if err := s.openCols("schedules", x.ID, field{"name", &x.Name}, field{"prompt", &x.Prompt}, field{"last_error", &x.LastError}); err != nil {
		return nil, err
	}
	x.Enabled = en == 1
	x.NextRunAt, x.LastRunAt, x.CreatedAt, x.UpdatedAt = fromMS(nr), fromMS(lr), fromMS(c), fromMS(u)
	return &x, nil
}

func (s *Store) CreateSchedule(ctx context.Context, x *Schedule) error {
	x.ID = NewID()
	x.CreatedAt = time.Now().UTC()
	x.UpdatedAt = x.CreatedAt
	_, err := s.exec(ctx, `INSERT INTO schedules (`+scheduleCols+`) VALUES (?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?)`,
		x.ID, x.UserID, s.sealCol("schedules", "name", x.ID, x.Name), x.Cron, x.Timezone, s.sealCol("schedules", "prompt", x.ID, x.Prompt),
		x.Model, x.ProjectID, x.SessionID, x.OnApproval, b2i(x.Enabled), ms(x.NextRunAt), ms(x.LastRunAt), x.LastStatus, x.LastSessionID,
		s.sealCol("schedules", "last_error", x.ID, x.LastError), ms(x.CreatedAt), ms(x.UpdatedAt))
	return err
}

func (s *Store) GetSchedule(ctx context.Context, id string) (*Schedule, error) {
	return s.scanSchedule(s.queryRow(ctx, `SELECT `+scheduleCols+` FROM schedules WHERE id=?`, id))
}

// ListSchedules lists a user's schedules ("" = all users).
func (s *Store) ListSchedules(ctx context.Context, userID string) ([]*Schedule, error) {
	q, args := `SELECT `+scheduleCols+` FROM schedules`, []any{}
	if userID != "" {
		q += ` WHERE user_id=?`
		args = append(args, userID)
	}
	return s.schedules(ctx, q+` ORDER BY created_at DESC LIMIT 1000`, args...)
}

func (s *Store) schedules(ctx context.Context, q string, args ...any) ([]*Schedule, error) {
	rows, err := s.query(ctx, q, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []*Schedule{}
	for rows.Next() {
		x, err := s.scanSchedule(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, x)
	}
	return out, rows.Err()
}

func (s *Store) CountSchedules(ctx context.Context, userID string) (int, error) {
	var n int
	err := s.queryRow(ctx, `SELECT COUNT(*) FROM schedules WHERE user_id=?`, userID).Scan(&n)
	return n, err
}

// UpdateSchedule saves the user-editable fields and the next run time.
func (s *Store) UpdateSchedule(ctx context.Context, x *Schedule) error {
	x.UpdatedAt = time.Now().UTC()
	return affected(s.exec(ctx, `UPDATE schedules SET name=?, cron=?, timezone=?, prompt=?, model=?, project_id=?, session_id=?, on_approval=?, enabled=?, next_run_at=?, updated_at=? WHERE id=?`,
		s.sealCol("schedules", "name", x.ID, x.Name), x.Cron, x.Timezone, s.sealCol("schedules", "prompt", x.ID, x.Prompt), x.Model, x.ProjectID, x.SessionID, x.OnApproval, b2i(x.Enabled), ms(x.NextRunAt), ms(x.UpdatedAt), x.ID))
}

func (s *Store) DeleteSchedule(ctx context.Context, id string) error {
	return affected(s.exec(ctx, `DELETE FROM schedules WHERE id=?`, id))
}

// DueSchedules returns enabled schedules whose next run is at or before t.
func (s *Store) DueSchedules(ctx context.Context, t time.Time, limit int) ([]*Schedule, error) {
	return s.schedules(ctx, `SELECT `+scheduleCols+` FROM schedules WHERE enabled=1 AND next_run_at>0 AND next_run_at<=? ORDER BY next_run_at LIMIT ?`, ms(t), limit)
}

// ClaimSchedule atomically advances a due schedule from prevNext to next.
// Exactly one caller (across all replicas) gets true for a given due time.
func (s *Store) ClaimSchedule(ctx context.Context, id string, prevNext, next time.Time) (bool, error) {
	res, err := s.exec(ctx, `UPDATE schedules SET next_run_at=?, last_run_at=?, last_status='starting', last_error='' WHERE id=? AND enabled=1 AND next_run_at=?`,
		ms(next), now(), id, ms(prevNext))
	if err != nil {
		return false, err
	}
	n, err := res.RowsAffected()
	return n == 1, err
}

// RecordScheduleRun stores the outcome of a scheduled run.
func (s *Store) RecordScheduleRun(ctx context.Context, id, status, sessionID, errMsg string) error {
	if len(errMsg) > 2000 {
		errMsg = errMsg[:2000]
	}
	_, err := s.exec(ctx, `UPDATE schedules SET last_status=?, last_session_id=?, last_error=? WHERE id=?`, status, sessionID, s.sealCol("schedules", "last_error", id, errMsg), id)
	if err == nil && status == "failed" {
		s.enqueueMailFor(ctx, MailScheduleFailed, `SELECT user_id FROM schedules WHERE id=?`, id, id)
	}
	return err
}

// DisableSchedule turns a schedule off and records why.
func (s *Store) DisableSchedule(ctx context.Context, id, reason string) error {
	_, err := s.exec(ctx, `UPDATE schedules SET enabled=0, last_status='disabled', last_error=?, updated_at=? WHERE id=?`, s.sealCol("schedules", "last_error", id, reason), now(), id)
	if err == nil {
		s.enqueueMailFor(ctx, MailScheduleFailed, `SELECT user_id FROM schedules WHERE id=?`, id, id)
	}
	return err
}

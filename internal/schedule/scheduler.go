package schedule

import (
	"context"
	"log/slog"
	"time"

	"github.com/pcmerc/llm-open-harness/internal/store"
)

// Launcher starts one scheduled run and returns the session it runs in.
type Launcher func(ctx context.Context, s *store.Schedule) (sessionID string, err error)

// Scheduler polls for due schedules. Every replica may run one; the claim
// in the database guarantees each due time fires once cluster-wide.
type Scheduler struct {
	Store  *store.Store
	Launch Launcher
	Poll   time.Duration
	Now    func() time.Time // for tests
}

// NextRun computes a schedule's next run strictly after t.
func NextRun(cronExpr, tz string, t time.Time) (time.Time, error) {
	c, err := ParseCron(cronExpr)
	if err != nil {
		return time.Time{}, err
	}
	loc, err := time.LoadLocation(tz)
	if err != nil {
		return time.Time{}, err
	}
	return c.Next(t, loc).UTC(), nil
}

// Run polls until ctx is done.
func (s *Scheduler) Run(ctx context.Context) {
	t := time.NewTicker(s.Poll)
	defer t.Stop()
	for {
		s.Tick(ctx)
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		}
	}
}

func (s *Scheduler) now() time.Time {
	if s.Now != nil {
		return s.Now()
	}
	return time.Now()
}

// Tick fires every schedule that is due now. Missed runs (e.g. while the
// server was down) fire once, not once per missed slot.
func (s *Scheduler) Tick(ctx context.Context) {
	now := s.now()
	due, err := s.Store.DueSchedules(ctx, now, 50)
	if err != nil {
		slog.Warn("scheduler: list due", "err", err)
		return
	}
	for _, sc := range due {
		next, err := NextRun(sc.Cron, sc.Timezone, now)
		if err != nil || next.IsZero() {
			_ = s.Store.DisableSchedule(ctx, sc.ID, "invalid schedule: cannot compute the next run")
			continue
		}
		ok, err := s.Store.ClaimSchedule(ctx, sc.ID, sc.NextRunAt, next)
		if err != nil || !ok {
			continue // another replica took it, or it was edited meanwhile
		}
		sid, err := s.Launch(ctx, sc)
		status, msg := "started", ""
		if err != nil {
			status, msg = "failed", err.Error()
			slog.Warn("scheduled run not started", "schedule", sc.ID, "err", err)
		}
		_ = s.Store.RecordScheduleRun(ctx, sc.ID, status, sid, msg)
	}
}

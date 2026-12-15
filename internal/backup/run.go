package backup

import (
	"context"
	"errors"
	"log/slog"
	"time"

	"github.com/pcmerc/llm-open-harness/internal/metrics"
	"github.com/pcmerc/llm-open-harness/internal/schedule"
	"github.com/pcmerc/llm-open-harness/internal/store"
)

// ErrRunning means another backup is in progress (on any replica).
var ErrRunning = errors.New("a backup is already running")

// errDone means a scheduled slot was already taken by another replica.
var errDone = errors.New("backup: slot already taken")

const (
	leaseName = "backup"
	leaseTTL  = 10 * time.Minute
)

type job struct {
	run   *store.BackupRun
	owner string
	stop  context.CancelFunc
}

// begin takes the backup lease (keeping it alive while the backup runs)
// and records the run. With slot set, it does nothing if a backup has
// started since slot: another replica took that scheduled run.
func (s *Service) begin(ctx context.Context, by string, slot time.Time) (*job, error) {
	owner := store.NewID()
	ok, err := s.Store.AcquireJobLease(ctx, leaseName, owner, leaseTTL)
	if err != nil {
		return nil, err
	}
	if !ok {
		return nil, ErrRunning
	}
	release := func() { s.Store.ReleaseJobLease(context.WithoutCancel(ctx), leaseName, owner) }
	if !slot.IsZero() {
		last, err := s.Store.LastBackupStart(ctx)
		if err != nil || !last.Before(slot) {
			release()
			if err == nil {
				err = errDone
			}
			return nil, err
		}
	}
	run, err := s.Store.StartBackupRun(ctx, s.NewName(), s.Target.String(), by)
	if err != nil {
		release()
		return nil, err
	}
	hctx, stop := context.WithCancel(context.WithoutCancel(ctx))
	go func() {
		t := time.NewTicker(leaseTTL / 3)
		defer t.Stop()
		for {
			select {
			case <-hctx.Done():
				release()
				return
			case <-t.C:
				s.Store.AcquireJobLease(hctx, leaseName, owner, leaseTTL)
			}
		}
	}()
	return &job{run: run, owner: owner, stop: stop}, nil
}

// finish writes the backup, records and audits the outcome, prunes old
// backups and releases the lease.
func (s *Service) finish(ctx context.Context, j *job, by, ip string, scheduled bool) (*Result, error) {
	defer j.stop()
	rec := context.WithoutCancel(ctx)
	res, err := s.Create(ctx, j.run.Name)
	if err != nil {
		metrics.Backups.Inc("failed")
		msg := err.Error()
		slog.Error("backup failed", "name", j.run.Name, "err", msg)
		s.Store.FinishBackupRun(rec, j.run.ID, "failed", 0, msg)
		s.Store.Audit(rec, by, "backup.failed", j.run.Name, ip, map[string]any{"target": s.Target.String(), "error": msg, "scheduled": scheduled})
		return nil, err
	}
	metrics.Backups.Inc("ok")
	metrics.BackupLastOK.Set(float64(time.Now().Unix()))
	s.Store.FinishBackupRun(rec, j.run.ID, "ok", res.Bytes, "")
	slog.Info("backup stored", "name", res.Name, "bytes", res.Bytes, "target", s.Target.String(), "skipped_files", res.Manifest.Skipped)
	s.Store.Audit(rec, by, "backup.created", res.Name, ip, map[string]any{"target": s.Target.String(), "bytes": res.Bytes,
		"tables": res.Manifest.Tables, "files": res.Manifest.Files, "skipped_files": res.Manifest.Skipped,
		"workspaces": s.IncludeWorkspaces, "scheduled": scheduled})
	if deleted, err := s.Prune(rec); err != nil {
		slog.Warn("backup: pruning old backups failed", "err", err)
	} else if len(deleted) > 0 {
		s.Store.Audit(rec, "", "backup.pruned", "", "", map[string]any{"target": s.Target.String(), "names": deleted})
	}
	return res, nil
}

// Run takes a backup now and waits for it (the CLI).
func (s *Service) Run(ctx context.Context, by, ip string) (*Result, error) {
	j, err := s.begin(ctx, by, time.Time{})
	if err != nil {
		return nil, err
	}
	return s.finish(ctx, j, by, ip, false)
}

// Start begins a backup in the background (the admin API) and returns
// its record; ctx bounds the backup, so pass the server's lifetime.
func (s *Service) Start(ctx context.Context, by, ip string) (*store.BackupRun, error) {
	j, err := s.begin(ctx, by, time.Time{})
	if err != nil {
		return nil, err
	}
	go s.finish(ctx, j, by, ip, false)
	return j.run, nil
}

// Schedule takes backups on a cron schedule (UTC) until ctx ends. Every
// replica runs it; the lease and the run history give each slot to one.
func (s *Service) Schedule(ctx context.Context, cron *schedule.Cron) {
	for {
		next := cron.Next(s.now(), time.UTC)
		t := time.NewTimer(time.Until(next))
		select {
		case <-ctx.Done():
			t.Stop()
			return
		case <-t.C:
		}
		j, err := s.begin(ctx, "", next)
		switch {
		case errors.Is(err, errDone) || errors.Is(err, ErrRunning):
			continue
		case err != nil:
			slog.Error("backup: can't start the scheduled backup", "err", err)
			continue
		}
		s.finish(ctx, j, "", "", true)
	}
}

// NextRun is when the schedule takes its next backup.
func NextRun(cron *schedule.Cron, now time.Time) time.Time {
	if cron == nil {
		return time.Time{}
	}
	return cron.Next(now, time.UTC)
}

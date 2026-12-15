package server

import (
	"context"
	"errors"
	"net/http"
	"time"

	"github.com/pcmerc/llm-open-harness/internal/auth"
	"github.com/pcmerc/llm-open-harness/internal/backup"
	"github.com/pcmerc/llm-open-harness/internal/schedule"
)

func (s *Server) backupRoutes(a func(method, path string, perm auth.Permission, h http.HandlerFunc) route) []route {
	return []route{
		a("GET", "/v1/admin/backups", auth.PermUsersManage, s.adminBackups),
		a("POST", "/v1/admin/backups", auth.PermUsersManage, s.adminStartBackup),
	}
}

// StartBackups turns on scheduled backups (backup.schedule) and lets the
// admin API start backups that outlive their request but not the server.
func (s *Server) StartBackups(ctx context.Context, cron *schedule.Cron) {
	s.backupCtx, s.backupCron = ctx, cron
	if s.Backups != nil && cron != nil {
		go s.Backups.Schedule(ctx, cron)
	}
}

func (s *Server) adminBackups(w http.ResponseWriter, r *http.Request) {
	b := s.Cfg.Backup
	out := map[string]any{"enabled": s.Backups != nil}
	if s.Backups != nil {
		runs, err := s.Store.BackupRuns(r.Context(), 50)
		if err != nil {
			s.internal(w, r, err)
			return
		}
		out["target"], out["schedule"], out["include_workspaces"] = s.Backups.Target.String(), b.Schedule, b.IncludeWorkspaces
		out["keep_last"], out["keep_days"], out["runs"] = b.KeepLast, b.KeepDays, runs
		if next := backup.NextRun(s.backupCron, time.Now()); !next.IsZero() {
			out["next_run"] = next
		}
	}
	writeJSON(w, 200, out)
}

// adminStartBackup starts a backup now; it runs in the background and
// shows in GET /v1/admin/backups.
func (s *Server) adminStartBackup(w http.ResponseWriter, r *http.Request) {
	if s.Backups == nil {
		writeErr(w, 400, "backups are off: set backup.key_env and backup.dir or backup.s3")
		return
	}
	ctx := s.backupCtx
	if ctx == nil {
		ctx = context.WithoutCancel(r.Context())
	}
	actor := principal(r).User.ID
	run, err := s.Backups.Start(ctx, actor, s.clientIP(r))
	if errors.Is(err, backup.ErrRunning) {
		writeErr(w, 409, "a backup is already running")
		return
	}
	if err != nil {
		s.internal(w, r, err)
		return
	}
	writeJSON(w, 202, run)
}

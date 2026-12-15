package server

import (
	"context"
	"errors"
	"log/slog"
	"net/http"
	"os"
	"strings"
	"time"

	"github.com/pcmerc/llm-open-harness/internal/agent"
	"github.com/pcmerc/llm-open-harness/internal/store"
)

// validID reports whether id is one of our 32-hex-digit ids, the only form
// ever joined into a path.
func validID(id string) bool {
	return len(id) == 32 && strings.Trim(id, "0123456789abcdef") == ""
}

// removeWorkspace deletes a session's workspace and change baselines.
func (s *Server) removeWorkspace(sid string) {
	if !validID(sid) {
		return
	}
	if s.Runner != nil && s.Runner.Changes != nil {
		_ = s.Runner.Changes.Remove(sid)
	}
	root, err := os.OpenRoot(s.Cfg.Sandbox.WorkspaceRoot)
	if err != nil {
		return // no workspaces yet
	}
	defer root.Close()
	if err := root.RemoveAll(sid); err != nil {
		slog.Warn("remove workspace", "session", sid, "err", err)
	}
}

// removeLibrary deletes a user's library files.
func (s *Server) removeLibrary(userID string) {
	if !validID(userID) || s.Cfg.Library.Root == "" {
		return
	}
	root, err := os.OpenRoot(s.Cfg.Library.Root)
	if err != nil {
		return
	}
	defer root.Close()
	if err := root.RemoveAll(userID); err != nil {
		slog.Warn("remove library", "user_id", userID, "err", err)
	}
}

// stopUserWork stops a user's running coding sessions and chat answers.
func (s *Server) stopUserWork(ctx context.Context, userID string) {
	sessions, chats, err := s.Store.ActiveWork(ctx, userID)
	if err != nil {
		slog.Warn("offboard: list active work", "user_id", userID, "err", err)
		return
	}
	for _, id := range sessions {
		if !s.cancelLocal(id) {
			_ = s.Store.SetSessionStatus(ctx, id, agent.StatusCancelling)
		}
	}
	for _, id := range chats {
		_ = s.Store.RequestChatStop(ctx, id) // the answer checks this as it saves
	}
}

// adminDeleteUser disables an account at once, revokes its credentials,
// stops its work and schedules its data for deletion after the grace
// period. An administrator can restore it until then.
func (s *Server) adminDeleteUser(w http.ResponseWriter, r *http.Request) {
	u, err := s.Store.GetUser(r.Context(), r.PathValue("id"))
	if err != nil {
		writeErr(w, 404, "user not found")
		return
	}
	p := principal(r)
	if u.ID == p.User.ID {
		writeErr(w, 400, "admins cannot delete their own account")
		return
	}
	if u.DeleteAfter != nil {
		writeErr(w, 409, "this account is already scheduled for deletion")
		return
	}
	at, err := s.scheduleDeletion(r, u.ID, p.User.ID)
	if err != nil {
		s.internal(w, r, err)
		return
	}
	s.audit(r, "user.delete", u.ID, map[string]any{"delete_after": at.Format(time.RFC3339)})
	u, err = s.Store.GetUser(r.Context(), u.ID)
	if err != nil {
		s.internal(w, r, err)
		return
	}
	writeJSON(w, 200, u)
}

// scheduleDeletion disables a user, signs them out, stops their work and
// schedules their data's purge after the grace period. by is who asked:
// shared skills pass to them at the purge ("" deletes those too).
func (s *Server) scheduleDeletion(r *http.Request, id, by string) (time.Time, error) {
	at := time.Now().UTC().Add(time.Duration(s.Cfg.Retention.DeletionGraceDays) * 24 * time.Hour)
	if err := s.Store.ScheduleUserDeletion(r.Context(), id, by, at); err != nil {
		return at, err
	}
	_ = s.Store.DeleteUserTokens(r.Context(), id)
	s.stopUserWork(context.WithoutCancel(r.Context()), id)
	return at, nil
}

// adminRestoreUser cancels a scheduled deletion and re-enables the account.
func (s *Server) adminRestoreUser(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	if err := s.Store.RestoreUser(r.Context(), id); err != nil {
		if errors.Is(err, store.ErrNotFound) {
			writeErr(w, 404, "no account scheduled for deletion with this id")
			return
		}
		s.internal(w, r, err)
		return
	}
	s.audit(r, "user.restore", id, nil)
	u, err := s.Store.GetUser(r.Context(), id)
	if err != nil {
		s.internal(w, r, err)
		return
	}
	writeJSON(w, 200, u)
}

// purgeUser deletes a user whose grace period has ended, with their
// workspaces and library files.
func (s *Server) purgeUser(ctx context.Context, u *store.User) error {
	sessions, err := s.Store.DeleteUser(ctx, u.ID, u.DeleteRequestedBy)
	if err != nil {
		return err
	}
	for _, sid := range sessions {
		s.removeWorkspace(sid)
	}
	s.removeLibrary(u.ID)
	_ = s.Store.Audit(ctx, "", "user.purged", u.ID, "", map[string]any{"sessions": len(sessions)})
	slog.Info("deleted user", "user_id", u.ID, "sessions", len(sessions))
	return nil
}

// StartJanitor deletes accounts whose grace period has ended and applies
// the retention rules, now and then every retention.interval. Every step
// is idempotent, so replicas running it at once is harmless.
func (s *Server) StartJanitor(ctx context.Context) {
	go func() {
		t := time.NewTimer(30 * time.Second)
		defer t.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-t.C:
			}
			s.Janitor(ctx)
			t.Reset(s.Cfg.Retention.Interval)
		}
	}()
}

// retentionBatch bounds the chats or sessions deleted per pass.
const retentionBatch = 500

// Janitor runs one cleanup pass.
func (s *Server) Janitor(ctx context.Context) {
	now := time.Now().UTC()
	if s.clock != nil {
		now = s.clock()
	}
	users, err := s.Store.UsersDueForDeletion(ctx, now)
	if err != nil {
		slog.Warn("janitor: list users to delete", "err", err)
	}
	for _, u := range users {
		if err := s.purgeUser(ctx, u); err != nil {
			slog.Warn("janitor: delete user", "user_id", u.ID, "err", err)
		}
	}

	r := s.Cfg.Retention
	days := func(n int) time.Time { return now.AddDate(0, 0, -n) }
	done := map[string]int64{}
	if r.ChatDays > 0 {
		ids, err := s.Store.StaleChats(ctx, days(r.ChatDays), retentionBatch)
		if err != nil {
			slog.Warn("janitor: list old chats", "err", err)
		}
		for _, id := range ids {
			if err := s.Store.DeleteChat(ctx, id); err == nil {
				done["chats"]++
			}
		}
	}
	if r.SessionDays > 0 {
		ids, err := s.Store.StaleSessions(ctx, days(r.SessionDays), retentionBatch)
		if err != nil {
			slog.Warn("janitor: list old sessions", "err", err)
		}
		for _, id := range ids {
			if err := s.Store.DeleteSession(ctx, id); err == nil {
				s.removeWorkspace(id)
				done["sessions"]++
			}
		}
	}
	if r.AuditDays > 0 {
		// Entries an audit stream hasn't delivered yet are kept.
		if n, err := s.Store.DeleteAuditBefore(ctx, days(r.AuditDays), s.auditKeepFrom(ctx)); err != nil {
			slog.Warn("janitor: delete old audit entries", "err", err)
		} else if n > 0 {
			done["audit_entries"] = n
		}
	}
	if r.UsageDays > 0 {
		if n, err := s.Store.DeleteUsageBefore(ctx, store.Day(days(r.UsageDays))); err != nil {
			slog.Warn("janitor: delete old usage", "err", err)
		} else if n > 0 {
			done["usage_rows"] = n
		}
	}
	if len(done) > 0 {
		_ = s.Store.Audit(ctx, "", "retention.purge", "", "", done)
		slog.Info("retention: deleted old data", "counts", done)
	}
}

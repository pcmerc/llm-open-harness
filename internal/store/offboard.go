package store

import (
	"context"
	"errors"
	"time"
)

// ErrPendingDeletion means the account is waiting to be deleted: it can
// only be restored, not changed.
var ErrPendingDeletion = errors.New("account is scheduled for deletion")

// ScheduleUserDeletion disables the user at once and marks their data for
// deletion after at. by is the administrator who asked for it.
func (s *Store) ScheduleUserDeletion(ctx context.Context, id, by string, at time.Time) error {
	return affected(s.exec(ctx, `UPDATE users SET disabled=1, delete_after=?, delete_requested_by=? WHERE id=?`, ms(at), by, id))
}

// RestoreUser cancels a scheduled deletion and re-enables the account.
func (s *Store) RestoreUser(ctx context.Context, id string) error {
	return affected(s.exec(ctx, `UPDATE users SET disabled=0, delete_after=0, delete_requested_by='' WHERE id=? AND delete_after>0`, id))
}

// UsersDueForDeletion lists users whose grace period ended before t.
func (s *Store) UsersDueForDeletion(ctx context.Context, t time.Time) ([]*User, error) {
	rows, err := s.query(ctx, `SELECT `+userCols+` FROM users WHERE delete_after>0 AND delete_after<?`, ms(t))
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []*User
	for rows.Next() {
		u, err := scanUser(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, u)
	}
	return out, rows.Err()
}

func (s *Store) ids(ctx context.Context, q string, args ...any) ([]string, error) {
	rows, err := s.query(ctx, q, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []string
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			return nil, err
		}
		out = append(out, id)
	}
	return out, rows.Err()
}

// DeleteUser removes a user and everything they own: sessions, chats,
// projects, library entries, memories, skills, assistants, schedules,
// settings, credentials, shares to and from them, queued mail and usage.
// Skills they shared with everyone and assistants approved for the whole
// organization are handed to keepSharedFor (an administrator) when that
// user exists, so they don't vanish for everyone. The audit
// log is kept. It returns the deleted session ids so their workspaces can
// be removed from disk. Each step is idempotent: a purge interrupted half
// way is finished by the next one.
func (s *Store) DeleteUser(ctx context.Context, id, keepSharedFor string) ([]string, error) {
	sessions, err := s.ids(ctx, `SELECT id FROM sessions WHERE user_id=?`, id)
	if err != nil {
		return nil, err
	}
	for _, sid := range sessions {
		if err := s.DeleteSession(ctx, sid); err != nil && !errors.Is(err, ErrNotFound) {
			return nil, err
		}
	}
	chats, err := s.ids(ctx, `SELECT id FROM chats WHERE user_id=?`, id)
	if err != nil {
		return nil, err
	}
	for _, cid := range chats {
		if err := s.DeleteChat(ctx, cid); err != nil && !errors.Is(err, ErrNotFound) {
			return nil, err
		}
	}
	if keepSharedFor != "" && keepSharedFor != id {
		if u, err := s.GetUser(ctx, keepSharedFor); err == nil && u.DeleteAfter == nil {
			if _, err := s.exec(ctx, `UPDATE skills SET user_id=?, updated_at=? WHERE user_id=? AND shared=1`, keepSharedFor, now(), id); err != nil {
				return nil, err
			}
			// Assistants approved for the whole organization stay too.
			if _, err := s.exec(ctx, `UPDATE assistant_files SET user_id=? WHERE assistant_id IN (SELECT id FROM assistants WHERE user_id=? AND org=1)`, keepSharedFor, id); err != nil {
				return nil, err
			}
			if _, err := s.exec(ctx, `UPDATE assistants SET user_id=?, updated_at=? WHERE user_id=? AND org=1`, keepSharedFor, now(), id); err != nil {
				return nil, err
			}
		}
	}
	assistants, err := s.ids(ctx, `SELECT id FROM assistants WHERE user_id=?`, id)
	if err != nil {
		return nil, err
	}
	for _, aid := range assistants {
		if err := s.DeleteAssistant(ctx, aid); err != nil && !errors.Is(err, ErrNotFound) {
			return nil, err
		}
	}
	for _, q := range []string{
		`DELETE FROM assistant_editors WHERE user_id=?`,
		`DELETE FROM team_shares WHERE kind='` + ShareChatProject + `' AND item_id IN (SELECT id FROM chat_projects WHERE user_id=?)`,
		`DELETE FROM team_shares WHERE kind='` + ShareSkill + `' AND item_id IN (SELECT id FROM skills WHERE user_id=?)`,
		`DELETE FROM team_members WHERE user_id=?`,
		`DELETE FROM scim_group_members WHERE user_id=?`,
		`DELETE FROM git_accounts WHERE user_id=?`,
		`DELETE FROM embeddings WHERE user_id=?`,
		`DELETE FROM git_oauth_states WHERE user_id=?`,
		`DELETE FROM chat_project_files WHERE user_id=?`,
		`DELETE FROM chat_artifact_versions WHERE user_id=?`,
		`DELETE FROM chat_artifacts WHERE user_id=?`,
		`DELETE FROM chat_projects WHERE user_id=?`,
		`DELETE FROM chat_attachments WHERE user_id=?`,
		`DELETE FROM chat_memories WHERE user_id=?`,
		`DELETE FROM chat_settings WHERE user_id=?`,
		`DELETE FROM chat_shares WHERE user_id=?`,
		`DELETE FROM chat_approvals WHERE user_id=?`,
		`DELETE FROM session_shares WHERE user_id=?`,
		`DELETE FROM queued_messages WHERE user_id=?`,
		`DELETE FROM schedules WHERE user_id=?`,
		`DELETE FROM projects WHERE user_id=?`,
		`DELETE FROM library_items WHERE user_id=?`,
		`DELETE FROM skills WHERE user_id=?`,
		`DELETE FROM user_prefs WHERE user_id=?`,
		`DELETE FROM mail_outbox WHERE user_id=?`,
		`DELETE FROM mail_optouts WHERE user_id=?`,
		`DELETE FROM usage_models WHERE user_id=?`,
		`DELETE FROM usage_daily WHERE user_id=?`,
		`DELETE FROM mfa_factors WHERE user_id=?`,
		`DELETE FROM mfa_recovery_codes WHERE user_id=?`,
		`DELETE FROM mfa_challenges WHERE user_id=?`,
		`DELETE FROM mfa_state WHERE user_id=?`,
		`DELETE FROM tokens WHERE user_id=?`,
	} {
		if _, err := s.exec(ctx, q, id); err != nil {
			return nil, err
		}
	}
	if err := affected(s.exec(ctx, `DELETE FROM users WHERE id=?`, id)); err != nil && !errors.Is(err, ErrNotFound) {
		return nil, err
	}
	return sessions, nil
}

// ---------- retention ----------

// StaleChats lists chats not updated since before and not answering now.
func (s *Store) StaleChats(ctx context.Context, before time.Time, limit int) ([]string, error) {
	return s.ids(ctx, `SELECT id FROM chats WHERE updated_at<? AND run_until<? ORDER BY updated_at LIMIT ?`, ms(before), now(), limit)
}

// StaleSessions lists sessions not updated since before that aren't
// running or waiting, have no live lease and aren't continued by a
// schedule.
func (s *Store) StaleSessions(ctx context.Context, before time.Time, limit int) ([]string, error) {
	return s.ids(ctx, `SELECT id FROM sessions WHERE updated_at<? AND status NOT IN ('running','waiting_approval','cancelling')
		AND (lease_owner='' OR lease_expires<?) AND id NOT IN (SELECT session_id FROM schedules WHERE session_id<>'')
		ORDER BY updated_at LIMIT ?`, ms(before), now(), limit)
}

// DeleteUsageBefore deletes usage rows for days before day (YYYY-MM-DD).
func (s *Store) DeleteUsageBefore(ctx context.Context, day string) (int64, error) {
	res, err := s.exec(ctx, `DELETE FROM usage_models WHERE day<?`, day)
	if err != nil {
		return 0, err
	}
	n, _ := res.RowsAffected()
	// Budget totals older than today aren't used for anything else.
	if _, err := s.exec(ctx, `DELETE FROM usage_daily WHERE day<?`, day); err != nil {
		return n, err
	}
	return n, nil
}

// ActiveWork lists a user's coding sessions that are running or waiting,
// and chats answering now, so offboarding can stop them.
func (s *Store) ActiveWork(ctx context.Context, userID string) (sessions, chats []string, err error) {
	sessions, err = s.ids(ctx, `SELECT id FROM sessions WHERE user_id=? AND status IN ('running','waiting_approval','cancelling')`, userID)
	if err != nil {
		return nil, nil, err
	}
	chats, err = s.ids(ctx, `SELECT id FROM chats WHERE user_id=? AND run_until>?`, userID, now())
	return sessions, chats, err
}

// UserSessionIDs lists every coding session a user owns, oldest first.
func (s *Store) UserSessionIDs(ctx context.Context, userID string) ([]string, error) {
	return s.ids(ctx, `SELECT id FROM sessions WHERE user_id=? ORDER BY created_at`, userID)
}

// UserChatIDs lists every chat a user owns, oldest first.
func (s *Store) UserChatIDs(ctx context.Context, userID string) ([]string, error) {
	return s.ids(ctx, `SELECT id FROM chats WHERE user_id=? ORDER BY created_at`, userID)
}

package store

import (
	"context"
	"database/sql"
	"errors"
)

// GetPrefs returns a user's stored UI preferences JSON ("" if none).
func (s *Store) GetPrefs(ctx context.Context, userID string) (string, error) {
	var p string
	err := s.queryRow(ctx, `SELECT prefs FROM user_prefs WHERE user_id=?`, userID).Scan(&p)
	if errors.Is(err, sql.ErrNoRows) {
		return "", nil
	}
	return p, err
}

// PutPrefs stores a user's UI preferences JSON.
func (s *Store) PutPrefs(ctx context.Context, userID, prefs string) error {
	res, err := s.exec(ctx, `UPDATE user_prefs SET prefs=?, updated_at=? WHERE user_id=?`, prefs, now(), userID)
	if err != nil {
		return err
	}
	if n, _ := res.RowsAffected(); n == 1 {
		return nil
	}
	_, err = s.exec(ctx, `INSERT INTO user_prefs (user_id, prefs, updated_at) VALUES (?,?,?)`, userID, prefs, now())
	if isUniqueViolation(err) {
		// The row exists (a concurrent insert, or MySQL reporting 0 changed
		// rows for an identical update): write it again.
		_, err = s.exec(ctx, `UPDATE user_prefs SET prefs=?, updated_at=? WHERE user_id=?`, prefs, now(), userID)
	}
	return err
}

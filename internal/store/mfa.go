package store

import (
	"context"
	"database/sql"
	"errors"
	"time"
)

// ---------- multi-factor authentication ----------
//
// Factors are a person's own second factors: authenticator apps (TOTP)
// and passkeys. Their names and secrets (the TOTP key, the passkey's
// credential) are sealed at rest. Recovery codes are kept only as HMACs.
// Challenges hold a sign-in, re-check or set-up that is waiting for a
// factor; they are keyed by an HMAC of a random token and expire after
// minutes.

// MFA factor kinds.
const (
	FactorTOTP    = "totp"
	FactorPasskey = "passkey"
)

type MFAFactor struct {
	ID         string    `json:"id"`
	UserID     string    `json:"-"`
	Kind       string    `json:"kind"`
	Name       string    `json:"name"`
	Secret     string    `json:"-"` // TOTP key or passkey credential (JSON)
	LastStep   int64     `json:"-"` // last TOTP step used
	CreatedAt  time.Time `json:"created_at"`
	LastUsedAt time.Time `json:"last_used_at"`
}

// AddMFAFactor stores a confirmed factor unless the user has max already.
func (s *Store) AddMFAFactor(ctx context.Context, f *MFAFactor, max int) error {
	n, err := s.CountMFAFactors(ctx, f.UserID)
	if err != nil {
		return err
	}
	if n >= max {
		return ErrLimit
	}
	if f.ID == "" {
		f.ID = NewID()
	}
	f.CreatedAt = time.Now().UTC()
	_, err = s.exec(ctx, `INSERT INTO mfa_factors (id, user_id, kind, name, secret, last_step, created_at, last_used_at) VALUES (?,?,?,?,?,?,?,0)`,
		f.ID, f.UserID, f.Kind, s.sealCol("mfa_factors", "name", f.ID, f.Name), s.sealCol("mfa_factors", "secret", f.ID, f.Secret),
		f.LastStep, ms(f.CreatedAt))
	return err
}

// ListMFAFactors returns a user's factors, oldest first. kind "" = all.
func (s *Store) ListMFAFactors(ctx context.Context, userID, kind string) ([]*MFAFactor, error) {
	q := `SELECT id, user_id, kind, name, secret, last_step, created_at, last_used_at FROM mfa_factors WHERE user_id=?`
	args := []any{userID}
	if kind != "" {
		q += ` AND kind=?`
		args = append(args, kind)
	}
	rows, err := s.query(ctx, q+` ORDER BY created_at`, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []*MFAFactor
	for rows.Next() {
		var f MFAFactor
		var c, l int64
		if err := rows.Scan(&f.ID, &f.UserID, &f.Kind, &f.Name, &f.Secret, &f.LastStep, &c, &l); err != nil {
			return nil, err
		}
		if err := s.openCols("mfa_factors", f.ID, field{"name", &f.Name}, field{"secret", &f.Secret}); err != nil {
			return nil, err
		}
		f.CreatedAt, f.LastUsedAt = fromMS(c), fromMS(l)
		out = append(out, &f)
	}
	return out, rows.Err()
}

// MFAFactorCounts returns how many factors each user has.
func (s *Store) MFAFactorCounts(ctx context.Context) (map[string]int, error) {
	rows, err := s.query(ctx, `SELECT user_id, COUNT(*) FROM mfa_factors GROUP BY user_id`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := map[string]int{}
	for rows.Next() {
		var id string
		var n int
		if err := rows.Scan(&id, &n); err != nil {
			return nil, err
		}
		out[id] = n
	}
	return out, rows.Err()
}

func (s *Store) CountMFAFactors(ctx context.Context, userID string) (int, error) {
	var n int
	err := s.queryRow(ctx, `SELECT COUNT(*) FROM mfa_factors WHERE user_id=?`, userID).Scan(&n)
	return n, err
}

// UseTOTP records that a code of step was used. It fails (ErrNotFound)
// when a code of this or a later step was used meanwhile: each code works
// once, even when two requests race.
func (s *Store) UseTOTP(ctx context.Context, id string, step int64) error {
	return affected(s.exec(ctx, `UPDATE mfa_factors SET last_step=?, last_used_at=? WHERE id=? AND last_step<?`, step, now(), id, step))
}

// UpdatePasskey stores a passkey's credential after a sign-in (its
// signature counter and flags change).
func (s *Store) UpdatePasskey(ctx context.Context, id, secret string) error {
	return affected(s.exec(ctx, `UPDATE mfa_factors SET secret=?, last_used_at=? WHERE id=?`,
		s.sealCol("mfa_factors", "secret", id, secret), now(), id))
}

// DeleteMFAFactor removes one of a user's factors.
func (s *Store) DeleteMFAFactor(ctx context.Context, id, userID string) error {
	return affected(s.exec(ctx, `DELETE FROM mfa_factors WHERE id=? AND user_id=?`, id, userID))
}

// ResetMFA removes every factor and recovery code of a user, and their
// pending challenges and failure count.
func (s *Store) ResetMFA(ctx context.Context, userID string) error {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	for _, q := range []string{`DELETE FROM mfa_factors WHERE user_id=?`, `DELETE FROM mfa_recovery_codes WHERE user_id=?`,
		`DELETE FROM mfa_challenges WHERE user_id=?`, `DELETE FROM mfa_state WHERE user_id=?`} {
		if _, err := tx.ExecContext(ctx, s.rebind(q), userID); err != nil {
			return err
		}
	}
	return tx.Commit()
}

// ReplaceRecoveryCodes swaps a user's recovery codes for new ones (HMACs).
func (s *Store) ReplaceRecoveryCodes(ctx context.Context, userID string, hashes []string) error {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if _, err := tx.ExecContext(ctx, s.rebind(`DELETE FROM mfa_recovery_codes WHERE user_id=?`), userID); err != nil {
		return err
	}
	t := now()
	for _, h := range hashes {
		if _, err := tx.ExecContext(ctx, s.rebind(`INSERT INTO mfa_recovery_codes (hash, user_id, created_at) VALUES (?,?,?)`), h, userID, t); err != nil {
			return err
		}
	}
	return tx.Commit()
}

// UseRecoveryCode spends a recovery code: ErrNotFound when it is not one
// of the user's unused codes.
func (s *Store) UseRecoveryCode(ctx context.Context, userID, hash string) error {
	return affected(s.exec(ctx, `DELETE FROM mfa_recovery_codes WHERE hash=? AND user_id=?`, hash, userID))
}

func (s *Store) CountRecoveryCodes(ctx context.Context, userID string) (int, error) {
	var n int
	err := s.queryRow(ctx, `SELECT COUNT(*) FROM mfa_recovery_codes WHERE user_id=?`, userID).Scan(&n)
	return n, err
}

// MFA challenge purposes.
const (
	ChallengeLogin  = "login"   // a sign-in waiting for a factor
	ChallengeStepUp = "step_up" // a signed-in person re-checking
	ChallengeEnroll = "enroll"  // a signed-in person adding a factor
)

type MFAChallenge struct {
	Hash    string
	ID      string
	UserID  string
	Purpose string
	// SessionHash ties a re-check or set-up to the sign-in that began it.
	SessionHash string
	// Source is how the sign-in began: "sso:<provider>" or "api_key".
	Source string
	// CLIPort is where a CLI sign-in waits (auth.WebLogin: the browser).
	CLIPort int
	// Data is the state of a passkey or authenticator set-up or a passkey
	// check (sealed JSON).
	Data      string
	Attempts  int
	ExpiresAt time.Time
}

// PutMFAChallenge stores a challenge, replacing one with the same hash.
func (s *Store) PutMFAChallenge(ctx context.Context, c *MFAChallenge) error {
	_, _ = s.exec(ctx, `DELETE FROM mfa_challenges WHERE expires_at < ?`, now())
	if c.ID == "" {
		c.ID = NewID()
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if _, err := tx.ExecContext(ctx, s.rebind(`DELETE FROM mfa_challenges WHERE hash=?`), c.Hash); err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, s.rebind(`INSERT INTO mfa_challenges (hash, id, user_id, purpose, session_hash, source, cli_port, data, attempts, expires_at)
		VALUES (?,?,?,?,?,?,?,?,?,?)`), c.Hash, c.ID, c.UserID, c.Purpose, c.SessionHash, c.Source, c.CLIPort,
		s.sealCol("mfa_challenges", "data", c.ID, c.Data), c.Attempts, ms(c.ExpiresAt)); err != nil {
		return err
	}
	return tx.Commit()
}

// GetMFAChallenge returns a challenge that has not expired.
func (s *Store) GetMFAChallenge(ctx context.Context, hash string) (*MFAChallenge, error) {
	var c MFAChallenge
	var exp int64
	err := s.queryRow(ctx, `SELECT hash, id, user_id, purpose, session_hash, source, cli_port, data, attempts, expires_at FROM mfa_challenges WHERE hash=?`, hash).
		Scan(&c.Hash, &c.ID, &c.UserID, &c.Purpose, &c.SessionHash, &c.Source, &c.CLIPort, &c.Data, &c.Attempts, &exp)
	if err != nil {
		return nil, notFound(err)
	}
	c.ExpiresAt = fromMS(exp)
	if time.Now().After(c.ExpiresAt) {
		return nil, ErrNotFound
	}
	if err := s.openCols("mfa_challenges", c.ID, field{"data", &c.Data}); err != nil {
		return nil, err
	}
	return &c, nil
}

// SetMFAChallengeData replaces a challenge's state.
func (s *Store) SetMFAChallengeData(ctx context.Context, c *MFAChallenge) error {
	return affected(s.exec(ctx, `UPDATE mfa_challenges SET data=? WHERE hash=?`, s.sealCol("mfa_challenges", "data", c.ID, c.Data), c.Hash))
}

// FailMFAChallenge counts a wrong answer; at max the challenge is gone.
func (s *Store) FailMFAChallenge(ctx context.Context, hash string, max int) (gone bool, err error) {
	if _, err := s.exec(ctx, `UPDATE mfa_challenges SET attempts=attempts+1 WHERE hash=?`, hash); err != nil {
		return false, err
	}
	res, err := s.exec(ctx, `DELETE FROM mfa_challenges WHERE hash=? AND attempts>=?`, hash, max)
	if err != nil {
		return false, err
	}
	n, _ := res.RowsAffected()
	return n > 0, nil
}

// TakeMFAChallenge deletes a challenge; only one caller gets nil, so a
// challenge completes once.
func (s *Store) TakeMFAChallenge(ctx context.Context, hash string) error {
	return affected(s.exec(ctx, `DELETE FROM mfa_challenges WHERE hash=?`, hash))
}

// MFALockedUntil returns when a user's factor checks unlock (zero: not
// locked).
func (s *Store) MFALockedUntil(ctx context.Context, userID string) (time.Time, error) {
	var t int64
	err := s.queryRow(ctx, `SELECT locked_until FROM mfa_state WHERE user_id=?`, userID).Scan(&t)
	if errors.Is(err, sql.ErrNoRows) {
		return time.Time{}, nil
	}
	if err != nil || t <= now() {
		return time.Time{}, err
	}
	return fromMS(t), nil
}

// MFAFailed counts a failed factor check. After max failures in a row the
// user's checks lock for lock; locked reports that this failure locked
// them.
func (s *Store) MFAFailed(ctx context.Context, userID string, max int, lock time.Duration) (locked bool, err error) {
	res, err := s.exec(ctx, `UPDATE mfa_state SET failures=failures+1 WHERE user_id=?`, userID)
	if err != nil {
		return false, err
	}
	if n, _ := res.RowsAffected(); n == 0 {
		_, err = s.exec(ctx, `INSERT INTO mfa_state (user_id, failures, locked_until) VALUES (?,1,0)`, userID)
		if isUniqueViolation(err) {
			_, err = s.exec(ctx, `UPDATE mfa_state SET failures=failures+1 WHERE user_id=?`, userID)
		}
		if err != nil {
			return false, err
		}
	}
	res, err = s.exec(ctx, `UPDATE mfa_state SET failures=0, locked_until=? WHERE user_id=? AND failures>=?`,
		time.Now().Add(lock).UnixMilli(), userID, max)
	if err != nil {
		return false, err
	}
	n, _ := res.RowsAffected()
	return n > 0, nil
}

// MFASucceeded clears a user's failure count.
func (s *Store) MFASucceeded(ctx context.Context, userID string) error {
	_, err := s.exec(ctx, `UPDATE mfa_state SET failures=0 WHERE user_id=?`, userID)
	return err
}

// SetTokenMFA records that a login session passed a factor check.
func (s *Store) SetTokenMFA(ctx context.Context, hash string, at time.Time, method string) error {
	return affected(s.exec(ctx, `UPDATE tokens SET mfa_at=?, mfa_method=? WHERE hash=?`, ms(at), method, hash))
}

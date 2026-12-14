package store

import (
	"context"
	"math/rand/v2"
	"time"
)

// RateHit increments the fixed-window counter for key and returns the count
// in the current window (including this hit).
func (s *Store) RateHit(ctx context.Context, key string, window time.Duration) (int64, error) {
	win := time.Now().UnixMilli() / window.Milliseconds()
	res, err := s.exec(ctx, `UPDATE rate_windows SET hits=hits+1 WHERE rkey=? AND win=?`, key, win)
	if err != nil {
		return 0, err
	}
	if n, _ := res.RowsAffected(); n == 0 {
		_, err = s.exec(ctx, `INSERT INTO rate_windows (rkey, win, hits) VALUES (?,?,1)`, key, win)
		if isUniqueViolation(err) { // another replica inserted first
			_, err = s.exec(ctx, `UPDATE rate_windows SET hits=hits+1 WHERE rkey=? AND win=?`, key, win)
		}
		if err != nil {
			return 0, err
		}
	}
	// Opportunistic cleanup of stale windows (~1% of hits).
	if rand.IntN(100) == 0 {
		_, _ = s.exec(ctx, `DELETE FROM rate_windows WHERE win < ?`, win-1)
	}
	var hits int64
	err = s.queryRow(ctx, `SELECT hits FROM rate_windows WHERE rkey=? AND win=?`, key, win).Scan(&hits)
	return hits, err
}

// SlotAcquire inserts a concurrency slot and returns how many live slots
// key holds afterwards. Callers exceeding their maximum must SlotRelease.
// Concurrent acquirers may both see an over-limit count and both back off,
// which errs on the safe side.
func (s *Store) SlotAcquire(ctx context.Context, key, id string, ttl time.Duration) (int, error) {
	n := now()
	if _, err := s.exec(ctx, `DELETE FROM rate_slots WHERE rkey=? AND expires_at < ?`, key, n); err != nil {
		return 0, err
	}
	if _, err := s.exec(ctx, `INSERT INTO rate_slots (id, rkey, expires_at) VALUES (?,?,?)`, id, key, n+ttl.Milliseconds()); err != nil {
		return 0, err
	}
	var c int
	err := s.queryRow(ctx, `SELECT COUNT(*) FROM rate_slots WHERE rkey=? AND expires_at >= ?`, key, n).Scan(&c)
	return c, err
}

func (s *Store) SlotRelease(ctx context.Context, id string) error {
	_, err := s.exec(ctx, `DELETE FROM rate_slots WHERE id=?`, id)
	return err
}

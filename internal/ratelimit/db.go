package ratelimit

import (
	"context"
	"fmt"
	"sync"
	"time"
)

// SlotStore is the subset of the harness store the DB limiter needs.
type SlotStore interface {
	RateHit(ctx context.Context, key string, window time.Duration) (int64, error)
	SlotAcquire(ctx context.Context, key, id string, ttl time.Duration) (int, error)
	SlotRelease(ctx context.Context, id string) error
}

// DB is a limiter backed by the shared harness database. It uses one-minute
// fixed windows: simpler than a token bucket in portable SQL, at the cost of
// allowing up to 2× the rate across a window boundary.
type DB struct {
	s SlotStore
	l Limits
}

func NewDB(s SlotStore, l Limits) *DB { return &DB{s: s, l: l} }

func (d *DB) Name() string { return "database" }

func (d *DB) Allow(ctx context.Context, key string) (bool, error) {
	if d.l.RequestsPerMinute <= 0 {
		return true, nil
	}
	hits, err := d.s.RateHit(ctx, key, time.Minute)
	if err != nil {
		return false, fmt.Errorf("ratelimit: %w", err)
	}
	return hits <= int64(d.l.RequestsPerMinute), nil
}

func (d *DB) Acquire(ctx context.Context, key string, ttl time.Duration) (func(), bool, error) {
	if d.l.MaxConcurrent <= 0 {
		return func() {}, true, nil
	}
	if ttl <= 0 {
		ttl = time.Hour
	}
	id := randomID()
	n, err := d.s.SlotAcquire(ctx, key, id, ttl)
	if err != nil {
		return nil, false, fmt.Errorf("ratelimit: %w", err)
	}
	release := func() {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		_ = d.s.SlotRelease(ctx, id) // expiry is the backstop
	}
	if n > d.l.MaxConcurrent {
		release()
		return nil, false, nil
	}
	var once sync.Once
	return func() { once.Do(release) }, true, nil
}

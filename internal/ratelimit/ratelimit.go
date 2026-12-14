// Package ratelimit provides request rate limiting and concurrency caps.
//
// Backends:
//   - Memory: per-process token buckets. Correct for a single replica; with N
//     replicas the effective limit is up to N×.
//   - Redis: shared token buckets and concurrency slots via atomic Lua
//     scripts, using Redis's clock so replicas never disagree about time.
//   - DB: shared fixed-window counters and slot rows in the harness
//     database. No extra infrastructure, but one write per request.
//
// Concurrency slots always carry an expiry so a crashed replica cannot hold
// a user's slots forever.
package ratelimit

import (
	"context"
	"sync"
	"time"

	"golang.org/x/time/rate"
)

// Limiter is implemented by every backend.
type Limiter interface {
	// Allow consumes one request token for key.
	Allow(ctx context.Context, key string) (bool, error)
	// Acquire takes a concurrency slot for key, held at most ttl. release
	// must be called when the work finishes; it is idempotent.
	Acquire(ctx context.Context, key string, ttl time.Duration) (release func(), ok bool, err error)
	Name() string
}

// Limits shared by all backends.
type Limits struct {
	RequestsPerMinute int
	Burst             int
	MaxConcurrent     int // 0 = unlimited
}

type entry struct {
	lim      *rate.Limiter
	inflight int
	seen     time.Time
}

// Memory is an in-process limiter.
type Memory struct {
	mu     sync.Mutex
	m      map[string]*entry
	l      Limits
	lastGC time.Time
}

func NewMemory(l Limits) *Memory {
	return &Memory{m: map[string]*entry{}, l: l}
}

func (m *Memory) Name() string { return "memory" }

func (m *Memory) get(key string) *entry {
	now := time.Now()
	if now.Sub(m.lastGC) > 10*time.Minute {
		for k, e := range m.m {
			if e.inflight == 0 && now.Sub(e.seen) > 30*time.Minute {
				delete(m.m, k)
			}
		}
		m.lastGC = now
	}
	e, ok := m.m[key]
	if !ok {
		e = &entry{lim: rate.NewLimiter(rate.Limit(float64(m.l.RequestsPerMinute)/60.0), m.l.Burst)}
		m.m[key] = e
	}
	e.seen = now
	return e
}

func (m *Memory) Allow(_ context.Context, key string) (bool, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.get(key).lim.Allow(), nil
}

func (m *Memory) Acquire(_ context.Context, key string, _ time.Duration) (func(), bool, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	e := m.get(key)
	if m.l.MaxConcurrent > 0 && e.inflight >= m.l.MaxConcurrent {
		return nil, false, nil
	}
	e.inflight++
	var once sync.Once
	return func() {
		once.Do(func() {
			m.mu.Lock()
			e.inflight--
			m.mu.Unlock()
		})
	}, true, nil
}

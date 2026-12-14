// Package ratelimit provides per-key request rate limiting and concurrency
// caps. State is in-process: with N replicas behind a load balancer the
// effective limit is up to N× unless the LB uses sticky routing by user. The
// Limiter interface allows swapping in a shared (e.g. Redis) implementation.
package ratelimit

import (
	"sync"
	"time"

	"golang.org/x/time/rate"
)

type Limiter interface {
	Allow(key string) bool
	// Acquire takes a concurrency slot; release must be called when done.
	Acquire(key string) (release func(), ok bool)
}

type entry struct {
	lim      *rate.Limiter
	inflight int
	seen     time.Time
}

type Memory struct {
	mu      sync.Mutex
	m       map[string]*entry
	rpm     int
	burst   int
	maxConc int
	lastGC  time.Time
}

func NewMemory(requestsPerMinute, burst, maxConcurrent int) *Memory {
	return &Memory{m: map[string]*entry{}, rpm: requestsPerMinute, burst: burst, maxConc: maxConcurrent}
}

func (l *Memory) get(key string) *entry {
	now := time.Now()
	if now.Sub(l.lastGC) > 10*time.Minute {
		for k, e := range l.m {
			if e.inflight == 0 && now.Sub(e.seen) > 30*time.Minute {
				delete(l.m, k)
			}
		}
		l.lastGC = now
	}
	e, ok := l.m[key]
	if !ok {
		e = &entry{lim: rate.NewLimiter(rate.Limit(float64(l.rpm)/60.0), l.burst)}
		l.m[key] = e
	}
	e.seen = now
	return e
}

func (l *Memory) Allow(key string) bool {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.get(key).lim.Allow()
}

func (l *Memory) Acquire(key string) (func(), bool) {
	l.mu.Lock()
	defer l.mu.Unlock()
	e := l.get(key)
	if l.maxConc > 0 && e.inflight >= l.maxConc {
		return nil, false
	}
	e.inflight++
	var once sync.Once
	return func() {
		once.Do(func() {
			l.mu.Lock()
			e.inflight--
			l.mu.Unlock()
		})
	}, true
}

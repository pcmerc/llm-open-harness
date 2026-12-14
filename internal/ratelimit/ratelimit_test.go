package ratelimit_test

import (
	"context"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/alicebob/miniredis/v2"
	"github.com/redis/go-redis/v9"

	"github.com/pcmerc/llm-open-harness/internal/ratelimit"
	"github.com/pcmerc/llm-open-harness/internal/store"
)

var limits = ratelimit.Limits{RequestsPerMinute: 60, Burst: 5, MaxConcurrent: 2}

// replicas returns two limiter instances that share one backend, simulating
// two server replicas.
func replicas(t *testing.T) map[string][2]ratelimit.Limiter {
	t.Helper()
	out := map[string][2]ratelimit.Limiter{}

	mr := miniredis.RunT(t)
	c1 := redis.NewClient(&redis.Options{Addr: mr.Addr()})
	c2 := redis.NewClient(&redis.Options{Addr: mr.Addr()})
	t.Cleanup(func() { c1.Close(); c2.Close() })
	out["redis(miniredis)"] = [2]ratelimit.Limiter{ratelimit.NewRedisFromClient(c1, limits), ratelimit.NewRedisFromClient(c2, limits)}

	// Real Redis when available (CI service container).
	if url := os.Getenv("HARNESS_TEST_REDIS_URL"); url != "" {
		a, err := ratelimit.NewRedis(context.Background(), url, limits)
		if err != nil {
			t.Fatal(err)
		}
		b, _ := ratelimit.NewRedis(context.Background(), url, limits)
		out["redis(real)"] = [2]ratelimit.Limiter{a, b}
	}

	st, err := store.Open(context.Background(), "sqlite", "file:"+filepath.Join(t.TempDir(), "rl.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { st.Close() })
	out["database"] = [2]ratelimit.Limiter{ratelimit.NewDB(st, limits), ratelimit.NewDB(st, limits)}
	return out
}

func TestSharedRequestLimit(t *testing.T) {
	ctx := context.Background()
	for name, rs := range replicas(t) {
		t.Run(name, func(t *testing.T) {
			key := "user:" + name + time.Now().String()
			allowed := 0
			startWin := time.Now().Unix() / 60
			// Alternate replicas: the limit must hold across them.
			for i := 0; i < 100; i++ {
				ok, err := rs[i%2].Allow(ctx, key)
				if err != nil {
					t.Fatal(err)
				}
				if ok {
					allowed++
				}
			}
			// Token bucket: burst (5) + ~0 refill. Fixed window: rpm (60) per
			// epoch-aligned minute, so a burst that crosses a minute boundary
			// may use two windows (the documented 2x edge of DB limiting).
			max := limits.Burst + 1
			if name == "database" {
				windows := time.Now().Unix()/60 - startWin + 1
				max = limits.RequestsPerMinute * int(windows)
			}
			if allowed == 0 || allowed > max {
				t.Fatalf("allowed %d of 100, want 1..%d", allowed, max)
			}
			// Other keys are independent.
			if ok, _ := rs[0].Allow(ctx, key+"-other"); !ok {
				t.Fatal("independent key was limited")
			}
		})
	}
}

func TestSharedConcurrency(t *testing.T) {
	ctx := context.Background()
	for name, rs := range replicas(t) {
		t.Run(name, func(t *testing.T) {
			key := "runs:" + name + time.Now().String()
			r1, ok1, err1 := rs[0].Acquire(ctx, key, time.Minute)
			r2, ok2, err2 := rs[1].Acquire(ctx, key, time.Minute)
			if err1 != nil || err2 != nil || !ok1 || !ok2 {
				t.Fatalf("first two acquires: %v %v %v %v", ok1, ok2, err1, err2)
			}
			if _, ok, _ := rs[0].Acquire(ctx, key, time.Minute); ok {
				t.Fatal("third slot granted across replicas")
			}
			r1()
			r1() // idempotent: must not free a second slot
			if _, ok, _ := rs[1].Acquire(ctx, key, time.Minute); !ok {
				t.Fatal("slot not freed after release")
			}
			if _, ok, _ := rs[1].Acquire(ctx, key, time.Minute); ok {
				t.Fatal("double release freed two slots")
			}
			r2()
		})
	}
}

func TestSlotExpiryFreesCrashedReplica(t *testing.T) {
	ctx := context.Background()
	mr := miniredis.RunT(t)
	c := redis.NewClient(&redis.Options{Addr: mr.Addr()})
	defer c.Close()
	l := ratelimit.NewRedisFromClient(c, ratelimit.Limits{MaxConcurrent: 1})
	if _, ok, _ := l.Acquire(ctx, "k", time.Second); !ok {
		t.Fatal("acquire")
	}
	// Simulate the holder crashing: never released. Advance Redis's clock.
	mr.SetTime(time.Now().Add(2 * time.Second))
	if _, ok, _ := l.Acquire(ctx, "k", time.Second); !ok {
		t.Fatal("expired slot was not reclaimed")
	}

	st, _ := store.Open(ctx, "sqlite", "file:"+filepath.Join(t.TempDir(), "x.db"))
	defer st.Close()
	d := ratelimit.NewDB(st, ratelimit.Limits{MaxConcurrent: 1})
	d.Acquire(ctx, "k", 10*time.Millisecond)
	time.Sleep(30 * time.Millisecond)
	if _, ok, _ := d.Acquire(ctx, "k", time.Second); !ok {
		t.Fatal("expired DB slot was not reclaimed")
	}
}

func TestRedisUnavailableReturnsError(t *testing.T) {
	mr := miniredis.RunT(t)
	c := redis.NewClient(&redis.Options{Addr: mr.Addr(), MaxRetries: -1})
	defer c.Close()
	l := ratelimit.NewRedisFromClient(c, limits)
	mr.Close()
	if _, err := l.Allow(context.Background(), "k"); err == nil {
		t.Fatal("expected error when redis is down (caller decides fail open/closed)")
	}
}

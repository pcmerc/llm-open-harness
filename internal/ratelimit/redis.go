package ratelimit

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"fmt"
	"sync"
	"time"

	"github.com/redis/go-redis/v9"
)

// Token bucket. Uses the server clock (TIME) so all replicas agree.
// KEYS[1] bucket; ARGV[1] tokens per ms; ARGV[2] burst. Returns 1 if allowed.
var bucketScript = redis.NewScript(`
local t = redis.call('TIME')
local now = tonumber(t[1]) * 1000 + math.floor(tonumber(t[2]) / 1000)
local rate = tonumber(ARGV[1])
local burst = tonumber(ARGV[2])
local v = redis.call('HMGET', KEYS[1], 'tokens', 'ts')
local tokens = tonumber(v[1])
local ts = tonumber(v[2])
if tokens == nil then tokens = burst; ts = now end
local elapsed = now - ts
if elapsed < 0 then elapsed = 0 end
tokens = math.min(burst, tokens + elapsed * rate)
local allowed = 0
if tokens >= 1 then
  tokens = tokens - 1
  allowed = 1
end
redis.call('HSET', KEYS[1], 'tokens', tostring(tokens), 'ts', tostring(now))
redis.call('PEXPIRE', KEYS[1], math.ceil(burst / rate) + 1000)
return allowed
`)

// Concurrency slots as a sorted set scored by expiry time.
// KEYS[1] zset; ARGV[1] max; ARGV[2] member; ARGV[3] ttl ms.
var acquireScript = redis.NewScript(`
local t = redis.call('TIME')
local now = tonumber(t[1]) * 1000 + math.floor(tonumber(t[2]) / 1000)
redis.call('ZREMRANGEBYSCORE', KEYS[1], '-inf', now)
if redis.call('ZCARD', KEYS[1]) >= tonumber(ARGV[1]) then
  return 0
end
redis.call('ZADD', KEYS[1], now + tonumber(ARGV[3]), ARGV[2])
redis.call('PEXPIRE', KEYS[1], tonumber(ARGV[3]) + 60000)
return 1
`)

// Redis is a limiter shared by every replica that uses the same Redis.
type Redis struct {
	c      redis.UniversalClient
	l      Limits
	prefix string
}

// NewRedis connects using a redis:// or rediss:// (TLS) URL.
func NewRedis(ctx context.Context, url string, l Limits) (*Redis, error) {
	opts, err := redis.ParseURL(url)
	if err != nil {
		// Never echo the URL: it may contain a password.
		return nil, fmt.Errorf("ratelimit: invalid redis URL")
	}
	opts.DialTimeout, opts.ReadTimeout, opts.WriteTimeout = 2*time.Second, time.Second, time.Second
	c := redis.NewClient(opts)
	if err := c.Ping(ctx).Err(); err != nil {
		c.Close()
		return nil, fmt.Errorf("ratelimit: redis ping: %w", err)
	}
	return &Redis{c: c, l: l, prefix: "olh:rl:"}, nil
}

// NewRedisFromClient wraps an existing client (tests, shared pools).
func NewRedisFromClient(c redis.UniversalClient, l Limits) *Redis {
	return &Redis{c: c, l: l, prefix: "olh:rl:"}
}

func (r *Redis) Name() string { return "redis" }
func (r *Redis) Close() error { return r.c.Close() }

func (r *Redis) Allow(ctx context.Context, key string) (bool, error) {
	perMS := float64(r.l.RequestsPerMinute) / 60000.0
	if perMS <= 0 {
		return true, nil
	}
	n, err := bucketScript.Run(ctx, r.c, []string{r.prefix + "b:" + key}, perMS, r.l.Burst).Int()
	if err != nil {
		return false, fmt.Errorf("ratelimit: %w", err)
	}
	return n == 1, nil
}

func randomID() string {
	b := make([]byte, 12)
	_, _ = rand.Read(b)
	return hex.EncodeToString(b)
}

func (r *Redis) Acquire(ctx context.Context, key string, ttl time.Duration) (func(), bool, error) {
	if r.l.MaxConcurrent <= 0 {
		return func() {}, true, nil
	}
	if ttl <= 0 {
		ttl = time.Hour
	}
	zkey := r.prefix + "c:" + key
	member := randomID()
	n, err := acquireScript.Run(ctx, r.c, []string{zkey}, r.l.MaxConcurrent, member, ttl.Milliseconds()).Int()
	if err != nil {
		return nil, false, fmt.Errorf("ratelimit: %w", err)
	}
	if n != 1 {
		return nil, false, nil
	}
	var once sync.Once
	return func() {
		once.Do(func() {
			ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
			defer cancel()
			_ = r.c.ZRem(ctx, zkey, member).Err() // expiry is the backstop
		})
	}, true, nil
}

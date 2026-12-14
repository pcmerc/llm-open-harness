package server

import (
	"context"
	"errors"
	"net/http"
	"testing"
	"time"
)

// downLimiter is a shared limiter backend that cannot be reached.
type downLimiter struct{}

func (downLimiter) Name() string { return "down" }
func (downLimiter) Allow(context.Context, string) (bool, error) {
	return false, errors.New("connection refused")
}
func (downLimiter) Acquire(context.Context, string, time.Duration) (func(), bool, error) {
	return nil, false, errors.New("connection refused")
}

func TestLimiterDownFailsClosedByDefault(t *testing.T) {
	e := setup(t)
	if !e.srvCfg.RateLimit.FailsClosed() {
		t.Fatal("fail_closed must default to true")
	}
	e.server.Limiter = downLimiter{}
	if code := e.call(t, "alice", "GET", "/v1/models", nil, nil); code != http.StatusServiceUnavailable {
		t.Fatalf("limiter down, fail closed: got %d, want 503", code)
	}

	open := false
	e.srvCfg.RateLimit.FailClosed = &open
	if code := e.call(t, "alice", "GET", "/v1/models", nil, nil); code != http.StatusOK {
		t.Fatalf("limiter down, fail_closed=false: got %d, want 200", code)
	}
}

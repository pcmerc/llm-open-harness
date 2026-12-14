package llm

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strconv"
	"time"
)

// RetryPolicy configures exponential backoff for transient provider errors.
type RetryPolicy struct {
	MaxAttempts int
	BaseDelay   time.Duration
	MaxDelay    time.Duration
}

// DefaultRetry is used when a provider config does not override it.
var DefaultRetry = RetryPolicy{MaxAttempts: 4, BaseDelay: 500 * time.Millisecond, MaxDelay: 20 * time.Second}

type retrying struct {
	Provider
	policy RetryPolicy
}

// WithRetry wraps a provider with retry/backoff on retryable errors.
func WithRetry(p Provider, policy RetryPolicy) Provider {
	if policy.MaxAttempts <= 0 {
		policy = DefaultRetry
	}
	return &retrying{Provider: p, policy: policy}
}

func (r *retrying) Complete(ctx context.Context, req Request) (*Response, error) {
	var lastErr error
	for attempt := 0; attempt < r.policy.MaxAttempts; attempt++ {
		resp, err := r.Provider.Complete(ctx, req)
		if err == nil {
			return resp, nil
		}
		lastErr = err
		if !IsRetryable(err) || attempt == r.policy.MaxAttempts-1 {
			break
		}
		if err := r.sleep(ctx, attempt, err); err != nil {
			return nil, err
		}
	}
	return nil, lastErr
}

// MaxResponseBytes bounds how much of a provider response we will read.
const MaxResponseBytes = 32 << 20

// HTTPDoer is satisfied by *http.Client; allows request signing wrappers.
type HTTPDoer interface {
	Do(*http.Request) (*http.Response, error)
}

// DoJSON POSTs body as JSON and decodes a JSON response into out. Non-2xx
// responses become *APIError. Headers are never included in errors so
// credentials cannot leak into logs.
func DoJSON(ctx context.Context, c HTTPDoer, provider, url string, headers map[string]string, body, out any) error {
	buf, err := json.Marshal(body)
	if err != nil {
		return fmt.Errorf("%s: encode request: %w", provider, err)
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, url, bytes.NewReader(buf))
	if err != nil {
		return fmt.Errorf("%s: build request: %w", provider, err)
	}
	req.Header.Set("Content-Type", "application/json")
	for k, v := range headers {
		req.Header.Set(k, v)
	}
	resp, err := c.Do(req)
	if err != nil {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		return &APIError{Provider: provider, StatusCode: 0, Message: "transport error: " + err.Error(), Retryable: true}
	}
	defer resp.Body.Close()
	data, err := io.ReadAll(io.LimitReader(resp.Body, MaxResponseBytes))
	if err != nil {
		return &APIError{Provider: provider, StatusCode: resp.StatusCode, Message: "read body: " + err.Error(), Retryable: true}
	}
	if resp.StatusCode < 200 || resp.StatusCode > 299 {
		msg := string(data)
		if len(msg) > 2048 {
			msg = msg[:2048] + "…"
		}
		ae := &APIError{Provider: provider, StatusCode: resp.StatusCode, Message: msg, Retryable: ClassifyStatus(resp.StatusCode)}
		if ra := resp.Header.Get("Retry-After"); ra != "" {
			if secs, err := strconv.Atoi(ra); err == nil {
				ae.RetryAfter = time.Duration(secs) * time.Second
			}
		}
		return ae
	}
	if err := json.Unmarshal(data, out); err != nil {
		return fmt.Errorf("%s: decode response: %w", provider, err)
	}
	return nil
}

// GetJSON performs a GET and decodes a JSON response, with DoJSON's limits.
func GetJSON(ctx context.Context, c HTTPDoer, provider, url string, headers map[string]string, out any) error {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return fmt.Errorf("%s: build request: %w", provider, err)
	}
	for k, v := range headers {
		req.Header.Set(k, v)
	}
	resp, err := c.Do(req)
	if err != nil {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		return &APIError{Provider: provider, Message: "transport error: " + err.Error(), Retryable: true}
	}
	defer resp.Body.Close()
	data, err := io.ReadAll(io.LimitReader(resp.Body, MaxResponseBytes))
	if err != nil {
		return &APIError{Provider: provider, StatusCode: resp.StatusCode, Message: "read body: " + err.Error(), Retryable: true}
	}
	if resp.StatusCode < 200 || resp.StatusCode > 299 {
		msg := string(data)
		if len(msg) > 512 {
			msg = msg[:512] + "…"
		}
		return &APIError{Provider: provider, StatusCode: resp.StatusCode, Message: msg, Retryable: ClassifyStatus(resp.StatusCode)}
	}
	if err := json.Unmarshal(data, out); err != nil {
		return fmt.Errorf("%s: decode response: %w", provider, err)
	}
	return nil
}

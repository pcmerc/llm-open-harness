package llm

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math/rand/v2"
	"net/http"
	"strconv"
	"time"
)

// Delta is an incremental piece of assistant output.
type Delta struct {
	Text string
	// Reasoning is streamed reasoning text (see BlockThought).
	Reasoning string
	// Reset tells the consumer to discard text received so far for this
	// call: the stream failed part-way and is being retried from scratch.
	Reset bool
}

// DeltaFunc receives deltas synchronously, in order.
type DeltaFunc func(Delta)

// Streamer is implemented by providers that can stream output. The final
// *Response is complete and identical in shape to Complete's.
type Streamer interface {
	Stream(ctx context.Context, req Request, fn DeltaFunc) (*Response, error)
}

// StreamOrComplete streams when p supports it and falls back to Complete.
func StreamOrComplete(ctx context.Context, p Provider, req Request, fn DeltaFunc) (*Response, error) {
	if s, ok := p.(Streamer); ok && fn != nil {
		return s.Stream(ctx, req, fn)
	}
	return p.Complete(ctx, req)
}

// Stream retries like Complete. If a failed attempt already emitted text,
// the consumer is told to reset before the next attempt.
func (r *retrying) Stream(ctx context.Context, req Request, fn DeltaFunc) (*Response, error) {
	inner, ok := r.Provider.(Streamer)
	if !ok {
		return r.Complete(ctx, req)
	}
	var lastErr error
	for attempt := 0; attempt < r.policy.MaxAttempts; attempt++ {
		emitted := false
		resp, err := inner.Stream(ctx, req, func(d Delta) { emitted = true; fn(d) })
		if err == nil {
			return resp, nil
		}
		lastErr = err
		if emitted {
			fn(Delta{Reset: true})
		}
		if !IsRetryable(err) || attempt == r.policy.MaxAttempts-1 {
			break
		}
		if err := r.sleep(ctx, attempt, err); err != nil {
			return nil, err
		}
	}
	return nil, lastErr
}

func (r *retrying) sleep(ctx context.Context, attempt int, err error) error {
	delay := r.policy.BaseDelay << attempt
	if delay > r.policy.MaxDelay {
		delay = r.policy.MaxDelay
	}
	delay = time.Duration(rand.Int64N(int64(delay) + 1)) // full jitter
	var ae *APIError
	if errors.As(err, &ae) && ae.RetryAfter > delay && ae.RetryAfter <= r.policy.MaxDelay {
		delay = ae.RetryAfter
	}
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-time.After(delay):
		return nil
	}
}

// StreamFormat selects how a streaming body is framed.
type StreamFormat int

const (
	SSE    StreamFormat = iota // text/event-stream
	NDJSON                     // one JSON object per line
)

// maxStreamLine bounds a single SSE/NDJSON line.
const maxStreamLine = 8 << 20

// DoStream POSTs body as JSON and calls onEvent for each event: (event name,
// data) for SSE, ("", line) for NDJSON. Non-2xx responses become *APIError
// exactly as in DoJSON. The whole stream is capped at MaxResponseBytes.
func DoStream(ctx context.Context, c HTTPDoer, provider, url string, headers map[string]string, body any,
	format StreamFormat, onEvent func(event string, data []byte) error) error {
	buf, err := json.Marshal(body)
	if err != nil {
		return fmt.Errorf("%s: encode request: %w", provider, err)
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, url, bytes.NewReader(buf))
	if err != nil {
		return fmt.Errorf("%s: build request: %w", provider, err)
	}
	req.Header.Set("Content-Type", "application/json")
	if format == SSE {
		req.Header.Set("Accept", "text/event-stream")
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
	if resp.StatusCode < 200 || resp.StatusCode > 299 {
		data, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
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

	sc := bufio.NewScanner(io.LimitReader(resp.Body, MaxResponseBytes))
	sc.Buffer(make([]byte, 64<<10), maxStreamLine)
	var event string
	var data bytes.Buffer
	dispatch := func() error {
		if data.Len() == 0 {
			event = ""
			return nil
		}
		d := bytes.Clone(data.Bytes())
		ev := event
		data.Reset()
		event = ""
		return onEvent(ev, d)
	}
	for sc.Scan() {
		line := sc.Bytes()
		if format == NDJSON {
			if len(bytes.TrimSpace(line)) == 0 {
				continue
			}
			if err := onEvent("", bytes.Clone(line)); err != nil {
				return err
			}
			continue
		}
		switch {
		case len(line) == 0:
			if err := dispatch(); err != nil {
				return err
			}
		case line[0] == ':': // comment / keepalive
		case bytes.HasPrefix(line, []byte("event:")):
			event = string(bytes.TrimSpace(line[6:]))
		case bytes.HasPrefix(line, []byte("data:")):
			if data.Len() > 0 {
				data.WriteByte('\n')
			}
			data.Write(bytes.TrimPrefix(line[5:], []byte(" ")))
		}
	}
	if err := sc.Err(); err != nil {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		return &APIError{Provider: provider, StatusCode: resp.StatusCode, Message: "stream read: " + err.Error(), Retryable: true}
	}
	if format == SSE {
		return dispatch()
	}
	return nil
}

// ErrStreamIncomplete is returned when a stream ends without its terminal event.
var ErrStreamIncomplete = errors.New("stream ended before completion")

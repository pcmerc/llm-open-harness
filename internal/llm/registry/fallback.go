package registry

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"net"
	"slices"
	"syscall"

	"github.com/pcmerc/llm-open-harness/internal/llm"
	"github.com/pcmerc/llm-open-harness/internal/metrics"
)

// ---------- model fallback ----------
//
// A model with fallbacks (models[].fallbacks) is called through fallback:
// when its provider has an outage, after that provider's own retries, the
// request goes to the first fallback that can take it, and so on. Only
// before any answer text was shown: a stream that breaks partway returns
// its error, so people never see two answers spliced together. Fallbacks
// are not chained: a fallback's own fallbacks are not tried.

// FallbackNotice is told when a request moves from one model to another,
// before the fallback is called. reason is short and safe to show.
type FallbackNotice func(from, to, reason string)

type noticeKey struct{}

// WithFallbackNotice makes fallbacks in ctx call fn.
func WithFallbackNotice(ctx context.Context, fn FallbackNotice) context.Context {
	return context.WithValue(ctx, noticeKey{}, fn)
}

func notice(ctx context.Context, from, to, reason string) {
	if fn, ok := ctx.Value(noticeKey{}).(FallbackNotice); ok && fn != nil {
		fn(from, to, reason)
	}
}

// IsOutage reports whether err means the provider couldn't answer for now
// (overloaded, rate-limited, down, unreachable or timed out) rather than
// that the request was wrong or the caller gave up.
func IsOutage(ctx context.Context, err error) bool {
	if err == nil || ctx.Err() != nil {
		return false
	}
	if llm.IsRetryable(err) {
		return true
	}
	var ae *llm.APIError
	if errors.As(err, &ae) {
		return false // the provider answered: 4xx other than 408/409/425/429
	}
	var ne net.Error
	return errors.As(err, &ne) || errors.Is(err, context.DeadlineExceeded) || errors.Is(err, io.ErrUnexpectedEOF) ||
		errors.Is(err, io.EOF) || errors.Is(err, syscall.ECONNREFUSED) || errors.Is(err, syscall.ECONNRESET)
}

type fallback struct {
	from Model
	to   []Model
}

func (f *fallback) Name() string { return f.from.base.Name() }

func (f *fallback) Complete(ctx context.Context, req llm.Request) (*llm.Response, error) {
	return f.run(ctx, req, nil)
}

func (f *fallback) Stream(ctx context.Context, req llm.Request, fn llm.DeltaFunc) (*llm.Response, error) {
	return f.run(ctx, req, fn)
}

func call(ctx context.Context, p llm.Provider, req llm.Request, fn llm.DeltaFunc) (*llm.Response, error) {
	if fn == nil {
		return p.Complete(ctx, req)
	}
	return llm.StreamOrComplete(ctx, p, req, fn)
}

func (f *fallback) run(ctx context.Context, req llm.Request, fn llm.DeltaFunc) (*llm.Response, error) {
	shown := false
	var wrap llm.DeltaFunc
	if fn != nil {
		wrap = func(d llm.Delta) {
			if d.Text != "" || d.Reasoning != "" {
				shown = true
			}
			fn(d)
		}
	}
	resp, err := call(ctx, f.from.base, req, wrap)
	if err == nil || shown || !IsOutage(ctx, err) {
		return resp, err
	}
	first, from := err, f.from.Alias
	for _, m := range f.to {
		if why := m.unfit(req); why != "" {
			slog.Info("model fallback skipped", "model", f.from.Alias, "fallback", m.Alias, "why", why)
			continue
		}
		slog.Warn("model unavailable; using a fallback", "model", from, "fallback", m.Alias, "err", err)
		metrics.LLMFallbacks.Inc(f.from.Alias, m.Alias)
		notice(ctx, from, m.Alias, "unavailable")
		resp, err = call(ctx, m.base, adapt(req, m), wrap)
		if err == nil {
			resp.Fallback = m.Alias
			return resp, nil
		}
		if shown || !IsOutage(ctx, err) {
			return resp, err
		}
		from = m.Alias
	}
	return nil, first
}

// unfit says why m can't take req, or "" when it can.
func (m Model) unfit(req llm.Request) string {
	if len(req.Tools) > 0 && !m.ToolsEnabled() {
		return "it can't call tools"
	}
	chars := len(req.System)
	for _, msg := range req.Messages {
		for _, b := range msg.Content {
			if b.Type == llm.BlockMedia && !slices.Contains(m.Media, llm.MediaKind(b.MediaType)) {
				return "it can't read this kind of file"
			}
			chars += len(b.Text) + len(b.ToolOutput) + len(b.ToolInput)
		}
	}
	for _, t := range req.Tools {
		chars += len(t.Description) + len(t.InputSchema)
	}
	if m.ContextWindow > 0 && chars/4 > m.ContextWindow {
		return "the conversation is too long for it"
	}
	return ""
}

// adapt rewrites req for m: its model id, limits, cache and effort, and
// no reasoning blocks, which only the model that wrote them can read.
func adapt(req llm.Request, m Model) llm.Request {
	req.Model = m.Model
	req.MaxTokens = m.MaxTokens
	req.PromptCache = m.Cache
	req.Effort = m.Effort(req.Effort)
	msgs := make([]llm.Message, len(req.Messages))
	for i, msg := range req.Messages {
		msg.Content = llm.WithoutReasoning(msg.Content)
		msgs[i] = msg
	}
	req.Messages = msgs
	return req
}

// applyFallbacks (re)builds each model's Provider from its base provider:
// wrapped in fallback when it has fallbacks.
func (r *Registry) applyFallbacks() {
	for alias, m := range r.models {
		if m.base == nil {
			m.base = m.Provider
		}
		m.Provider = m.base
		r.models[alias] = m
	}
	for alias, m := range r.models {
		var to []Model
		for _, f := range m.Fallbacks {
			if fm, ok := r.models[f]; ok {
				to = append(to, fm)
			}
		}
		if len(to) > 0 {
			m.Provider = &fallback{from: m, to: to}
			r.models[alias] = m
		}
	}
}

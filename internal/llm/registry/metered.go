package registry

import (
	"context"
	"time"

	"github.com/pcmerc/llm-open-harness/internal/llm"
	"github.com/pcmerc/llm-open-harness/internal/metrics"
)

// metered counts requests, time and tokens for the metrics endpoint. Labels
// are the provider's configured name and the model id from the
// configuration, never anything a user typed.
type metered struct{ llm.Provider }

func (m metered) Complete(ctx context.Context, req llm.Request) (*llm.Response, error) {
	start := time.Now()
	resp, err := m.Provider.Complete(ctx, req)
	m.count(req.Model, start, resp, err)
	return resp, err
}

func (m metered) Stream(ctx context.Context, req llm.Request, fn llm.DeltaFunc) (*llm.Response, error) {
	start := time.Now()
	resp, err := llm.StreamOrComplete(ctx, m.Provider, req, fn)
	m.count(req.Model, start, resp, err)
	return resp, err
}

func (m metered) count(model string, start time.Time, resp *llm.Response, err error) {
	p := m.Name()
	outcome := "ok"
	if err != nil {
		outcome = "error"
	}
	metrics.LLMRequests.Inc(p, model, outcome)
	metrics.LLMDuration.Since(start, p, model)
	if resp == nil {
		return
	}
	u := resp.Usage
	metrics.LLMTokens.Add(float64(u.InputTokens), p, model, "input")
	metrics.LLMTokens.Add(float64(u.OutputTokens), p, model, "output")
	if u.CacheReadTokens > 0 {
		metrics.LLMTokens.Add(float64(u.CacheReadTokens), p, model, "cache_read")
	}
	if u.CacheWriteTokens > 0 {
		metrics.LLMTokens.Add(float64(u.CacheWriteTokens), p, model, "cache_write")
	}
}

// meteredEmbedder counts embedding requests and tokens like model calls.
type meteredEmbedder struct {
	llm.Embedder
	provider string
}

func (m meteredEmbedder) Embed(ctx context.Context, req llm.EmbedRequest) (*llm.EmbedResponse, error) {
	start := time.Now()
	resp, err := m.Embedder.Embed(ctx, req)
	outcome := "ok"
	if err != nil {
		outcome = "error"
	}
	metrics.LLMRequests.Inc(m.provider, req.Model, outcome)
	metrics.LLMDuration.Since(start, m.provider, req.Model)
	if resp != nil {
		metrics.LLMTokens.Add(float64(resp.InputTokens), m.provider, req.Model, "input")
	}
	return resp, err
}

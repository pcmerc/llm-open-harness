package llm

import (
	"context"
	"fmt"
	"math"
)

// EmbedKind says what texts are embedded for: some models encode a search
// query differently from the documents it is matched against.
type EmbedKind string

const (
	EmbedQuery    EmbedKind = "query"
	EmbedDocument EmbedKind = "document"
)

// EmbedRequest asks for one vector per text.
type EmbedRequest struct {
	Model string
	Texts []string
	Kind  EmbedKind
	// Dimensions asks for shorter vectors where the model allows it; 0 =
	// the model's default.
	Dimensions int
}

// EmbedResponse holds the vectors, in the order of the texts.
type EmbedResponse struct {
	Vectors [][]float32
	// InputTokens is what the provider reported, 0 when it doesn't.
	InputTokens int
}

// Embedder turns texts into vectors. Providers with an embeddings API
// implement it.
type Embedder interface {
	Embed(ctx context.Context, req EmbedRequest) (*EmbedResponse, error)
}

// MaxEmbedDims bounds the vectors accepted from a provider.
const MaxEmbedDims = 8192

// CheckVectors validates a provider's answer: one finite, non-empty vector
// per text, all of one length.
func CheckVectors(provider string, want int, vs [][]float32) error {
	if len(vs) != want {
		return fmt.Errorf("%s: %d vectors for %d texts", provider, len(vs), want)
	}
	for i, v := range vs {
		if len(v) == 0 || len(v) > MaxEmbedDims {
			return fmt.Errorf("%s: vector %d has %d dimensions", provider, i, len(v))
		}
		if len(v) != len(vs[0]) {
			return fmt.Errorf("%s: vectors of different lengths", provider)
		}
		for _, x := range v {
			if math.IsNaN(float64(x)) || math.IsInf(float64(x), 0) {
				return fmt.Errorf("%s: vector %d is not finite", provider, i)
			}
		}
	}
	return nil
}

type retryingEmbedder struct {
	Embedder
	r retrying
}

// EmbedWithRetry retries an embedder's retryable errors with backoff.
func EmbedWithRetry(e Embedder, policy RetryPolicy) Embedder {
	if policy.MaxAttempts <= 0 {
		policy = DefaultRetry
	}
	return &retryingEmbedder{Embedder: e, r: retrying{policy: policy}}
}

func (e *retryingEmbedder) Embed(ctx context.Context, req EmbedRequest) (*EmbedResponse, error) {
	var lastErr error
	for attempt := 0; attempt < e.r.policy.MaxAttempts; attempt++ {
		resp, err := e.Embedder.Embed(ctx, req)
		if err == nil {
			return resp, nil
		}
		lastErr = err
		if !IsRetryable(err) || attempt == e.r.policy.MaxAttempts-1 {
			break
		}
		if err := e.r.sleep(ctx, attempt, err); err != nil {
			return nil, err
		}
	}
	return nil, lastErr
}

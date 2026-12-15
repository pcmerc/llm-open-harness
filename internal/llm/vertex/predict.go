package vertex

import (
	"context"
	"fmt"
	"net/http"
	"net/url"
	"strings"

	"golang.org/x/oauth2"

	"github.com/pcmerc/llm-open-harness/internal/llm"
)

// Predictor calls a Google publisher model's :predict method (Imagen and
// other non-chat models) with Application Default Credentials.
type Predictor struct {
	name, project, location string
	ts                      oauth2.TokenSource
	client                  llm.HTTPDoer
}

// NewPredictor uses Application Default Credentials, like the chat backends.
func NewPredictor(ctx context.Context, name, project, location string, client *http.Client) (*Predictor, error) {
	if project == "" || location == "" {
		return nil, fmt.Errorf("vertex %s: project and location are required", name)
	}
	ts, err := tokenSource(ctx)
	if err != nil {
		return nil, err
	}
	var c llm.HTTPDoer = http.DefaultClient
	if client != nil {
		c = client
	}
	return &Predictor{name: name, project: project, location: location, ts: ts, client: c}, nil
}

// NewPredictorWith uses a fixed token source and endpoint client (tests).
func NewPredictorWith(name, project, location string, ts oauth2.TokenSource, client llm.HTTPDoer) *Predictor {
	return &Predictor{name: name, project: project, location: location, ts: ts, client: client}
}

// Predict posts body to the model's :predict method and decodes the answer.
func (p *Predictor) Predict(ctx context.Context, model string, body, out any) error {
	tok, err := p.ts.Token()
	if err != nil {
		return fmt.Errorf("%s: auth: %w", p.name, err)
	}
	model = strings.TrimPrefix(model, "google/")
	endpoint := fmt.Sprintf("%s/v1/projects/%s/locations/%s/publishers/google/models/%s:predict",
		host(p.location), url.PathEscape(p.project), url.PathEscape(p.location), url.PathEscape(model))
	return llm.DoJSON(ctx, p.client, p.name, endpoint, map[string]string{"Authorization": "Bearer " + tok.AccessToken}, body, out)
}

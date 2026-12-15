// Package registry builds providers from config and resolves model aliases.
package registry

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"os"
	"slices"
	"strings"
	"time"
	"unicode"

	"github.com/pcmerc/llm-open-harness/internal/config"
	"github.com/pcmerc/llm-open-harness/internal/guard"
	"github.com/pcmerc/llm-open-harness/internal/llm"
	"github.com/pcmerc/llm-open-harness/internal/llm/anthropic"
	"github.com/pcmerc/llm-open-harness/internal/llm/bedrock"
	"github.com/pcmerc/llm-open-harness/internal/llm/langchain"
	"github.com/pcmerc/llm-open-harness/internal/llm/ollama"
	"github.com/pcmerc/llm-open-harness/internal/llm/openai"
	"github.com/pcmerc/llm-open-harness/internal/llm/vertex"
)

// Model is a resolved model alias.
type Model struct {
	config.ModelConfig
	Provider llm.Provider
	// Cache is the resolved prompt-cache setting.
	Cache bool
	// Media lists the file kinds chat users may attach ("image", "pdf").
	Media []string
	// Local: the provider runs on your own hardware or network.
	Local bool
	// base is the provider without fallbacks: Provider wraps it when the
	// model has fallbacks.
	base llm.Provider
}

// AllowedFor reports whether role may use this model.
func (m Model) AllowedFor(role string) bool {
	return len(m.AllowedRoles) == 0 || slices.Contains(m.AllowedRoles, role)
}

// Effort resolves the effort to send: the session's pick when this model
// offers it, else the model's default (empty = the provider's default).
// A pick made for another model is ignored rather than sent unchecked.
func (m Model) Effort(picked string) string {
	if picked != "" && slices.Contains(m.Efforts, picked) {
		return picked
	}
	return m.DefaultEffort
}

// Embedding is the configured embedding model (embeddings.provider).
type Embedding struct {
	config.Embeddings
	Embedder llm.Embedder
	// Local: the provider runs on your own hardware or network.
	Local bool
	// Key identifies the vectors this model makes: vectors stored under
	// another key are stale and indexed again.
	Key string
}

// AllowedFor reports whether role's content may be embedded.
func (e *Embedding) AllowedFor(role string) bool {
	return e != nil && (len(e.AllowedRoles) == 0 || slices.Contains(e.AllowedRoles, role))
}

// Reads reports whether text that was only sent to a model with locality
// contentLocal may go to the embedding model: a cloud embedding model
// reads local content only with cloud_for_local.
func (e *Embedding) Reads(contentLocal bool) bool {
	return e != nil && (!contentLocal || e.Local || e.CloudForLocal)
}

type Registry struct {
	// guard checks every request for sensitive text; nil in tests built
	// with New.
	guard *guard.Guard
	// embedding is nil when embeddings are off.
	embedding *Embedding
	providers map[string]llm.Provider
	models    map[string]Model
	order     []string
	// listers and configs back model discovery (admins only).
	listers map[string]llm.ModelLister
	configs []config.ProviderConfig
}

// Build constructs all configured providers. A provider whose credentials
// are missing fails the build so misconfiguration is caught at startup.
func Build(ctx context.Context, cfg *config.Config) (*Registry, error) {
	g, err := guard.New(cfg.Guard)
	if err != nil {
		return nil, err
	}
	r := &Registry{guard: g, providers: map[string]llm.Provider{}, models: map[string]Model{}, listers: map[string]llm.ModelLister{}, configs: cfg.Providers}
	for _, pc := range cfg.Providers {
		p, err := buildProvider(ctx, pc)
		if err != nil {
			return nil, err
		}
		if l, ok := p.(llm.ModelLister); ok {
			r.listers[pc.Name] = l
		}
		if pc.InsecureRemote() {
			slog.Warn("provider uses plain http to another host: prompts, code and API keys are not encrypted in transit", "provider", pc.Name, "type", pc.Type)
		}
		// The guard is outermost: retries and metrics see the checked request.
		r.providers[pc.Name] = g.Provider(metered{llm.WithRetry(p, llm.RetryPolicy{MaxAttempts: pc.MaxRetries, BaseDelay: 500 * time.Millisecond, MaxDelay: 20 * time.Second})})
	}
	ptype := map[string]string{}
	local := map[string]bool{}
	for _, pc := range cfg.Providers {
		ptype[pc.Name] = pc.Type
		local[pc.Name] = pc.IsLocal()
	}
	for _, mc := range cfg.Models {
		// Prompt caching is opt-in per model (prompt_cache: true).
		cache := mc.PromptCache != nil && *mc.PromptCache
		media := config.ModelAttachments(mc, ptype[mc.Provider])
		r.models[mc.Alias] = Model{ModelConfig: mc, Provider: r.providers[mc.Provider], Cache: cache, Media: media, Local: local[mc.Provider]}
		r.order = append(r.order, mc.Alias)
	}
	r.applyFallbacks()
	if cfg.Embeddings.On() {
		e, err := buildEmbedding(ctx, cfg)
		if err != nil {
			return nil, err
		}
		e.Embedder = g.Embedder(e.Embedder)
		r.embedding = e
	}
	return r, nil
}

func buildEmbedding(ctx context.Context, cfg *config.Config) (*Embedding, error) {
	ec := cfg.Embeddings
	var pc config.ProviderConfig
	for _, p := range cfg.Providers {
		if p.Name == ec.Provider {
			pc = p
		}
	}
	pc.Timeout = ec.Timeout
	var emb llm.Embedder
	if pc.Type == "vertex" {
		e, err := vertex.NewEmbedder(ctx, pc.Name, pc.Project, pc.Location, &http.Client{Timeout: ec.Timeout})
		if err != nil {
			return nil, err
		}
		emb = e
	} else {
		p, err := buildProvider(ctx, pc)
		if err != nil {
			return nil, err
		}
		e, ok := p.(llm.Embedder)
		if !ok {
			return nil, fmt.Errorf("embeddings: provider %s (%s) has no embeddings API", pc.Name, pc.Type)
		}
		emb = e
	}
	emb = meteredEmbedder{Embedder: llm.EmbedWithRetry(emb, llm.RetryPolicy{MaxAttempts: pc.MaxRetries, BaseDelay: 500 * time.Millisecond, MaxDelay: 20 * time.Second}), provider: pc.Name}
	key := fmt.Sprintf("%s|%s|%s|%d|%s|%s", pc.Type, pc.URL(), ec.Model, ec.Dimensions, ec.QueryPrefix, ec.DocumentPrefix)
	if !pc.IsLocal() && ec.CloudForLocal {
		// Turning cloud_for_local on or off changes what may be indexed:
		// vectors made under the other setting are stale.
		key += "|cloud_for_local"
	}
	return &Embedding{Embeddings: ec, Embedder: emb, Local: pc.IsLocal(), Key: key}, nil
}

// Guard returns the sensitive-data guard, or nil for a registry built with New.
func (r *Registry) Guard() *guard.Guard { return r.guard }

// SetGuard wraps every provider and the embedding model with g; for tests.
func (r *Registry) SetGuard(g *guard.Guard) {
	r.guard = g
	for alias, m := range r.models {
		m.base = g.Provider(m.base)
		r.models[alias] = m
	}
	r.applyFallbacks()
	if r.embedding != nil {
		r.embedding.Embedder = g.Embedder(r.embedding.Embedder)
	}
}

// Embedding returns the embedding model, or nil when embeddings are off.
func (r *Registry) Embedding() *Embedding { return r.embedding }

// SetEmbedding replaces the embedding model (tests).
func (r *Registry) SetEmbedding(e *Embedding) { r.embedding = e }

// New builds a registry from pre-constructed providers (tests, embedding).
func New(models []Model) *Registry {
	r := &Registry{providers: map[string]llm.Provider{}, models: map[string]Model{}}
	for _, m := range models {
		r.models[m.Alias] = m
		r.order = append(r.order, m.Alias)
	}
	r.applyFallbacks()
	return r
}

func (r *Registry) Model(alias string) (Model, bool) {
	m, ok := r.models[alias]
	return m, ok
}

// Models lists models in config order.
func (r *Registry) Models() []Model {
	out := make([]Model, 0, len(r.order))
	for _, a := range r.order {
		out = append(out, r.models[a])
	}
	return out
}

func buildProvider(ctx context.Context, pc config.ProviderConfig) (llm.Provider, error) {
	timeout := pc.Timeout
	if timeout == 0 {
		timeout = 5 * time.Minute
	}
	client := &http.Client{Timeout: timeout}
	key := config.Secret(pc.APIKeyEnv)
	if pc.APIKeyEnv != "" && key == "" {
		return nil, fmt.Errorf("provider %s: the variable named by api_key_env is empty", pc.Name)
	}
	switch pc.Type {
	case "anthropic":
		if key == "" {
			return nil, fmt.Errorf("provider %s: api_key_env is required", pc.Name)
		}
		return anthropic.New(pc.Name, pc.BaseURL, key, client), nil
	case "openai", "vllm", "sglang", "lmstudio", "llamacpp", "localai", "tgi":
		p := openai.New(pc.Name, pc.URL(), openai.StaticToken(key), client, nil)
		p.NoStreamUsage = !pc.StreamsUsage()
		return p, nil
	case "ollama":
		return ollama.New(pc.Name, pc.URL(), client), nil
	case "bedrock":
		return bedrock.New(pc.Name, bedrock.Options{
			Region: pc.Region, Endpoint: pc.BaseURL, Client: client,
			BearerToken: firstNonEmpty(key, os.Getenv("AWS_BEARER_TOKEN_BEDROCK")),
			Credentials: bedrock.Credentials{
				AccessKeyID:     os.Getenv("AWS_ACCESS_KEY_ID"),
				SecretAccessKey: os.Getenv("AWS_SECRET_ACCESS_KEY"),
				SessionToken:    os.Getenv("AWS_SESSION_TOKEN"),
			},
		})
	case "vertex":
		return vertex.NewOpenAICompat(ctx, pc.Name, pc.Project, pc.Location, client)
	case "vertex-claude":
		return vertex.NewClaude(ctx, pc.Name, pc.Project, pc.Location, client)
	case "langchain":
		return langchain.New(pc.Name, pc.BaseURL, pc.ModelProvider, key, client), nil
	default:
		return nil, fmt.Errorf("provider %s: unknown type %q", pc.Name, pc.Type)
	}
}

func firstNonEmpty(vals ...string) string {
	for _, v := range vals {
		if v != "" {
			return v
		}
	}
	return ""
}

// ProviderInfo describes a configured provider for administrators.
type ProviderInfo struct {
	Name     string   `json:"name"`
	Type     string   `json:"type"`
	URL      string   `json:"base_url,omitempty"`
	Insecure bool     `json:"insecure_http,omitempty"`
	CanList  bool     `json:"can_list_models"`
	Models   []string `json:"configured_models"` // model ids configured for it
}

// Providers lists the configured providers in config order.
func (r *Registry) Providers() []ProviderInfo {
	out := []ProviderInfo{}
	for _, pc := range r.configs {
		pi := ProviderInfo{Name: pc.Name, Type: pc.Type, URL: pc.URL(), Insecure: pc.InsecureRemote(), Models: []string{}}
		_, pi.CanList = r.listers[pc.Name]
		for _, a := range r.order {
			if m := r.models[a]; m.ModelConfig.Provider == pc.Name {
				pi.Models = append(pi.Models, m.Model)
			}
		}
		out = append(out, pi)
	}
	return out
}

// ErrNoListing means the provider can't list its models.
var ErrNoListing = errors.New("this provider type can't list its models")

// MaxListedModels bounds a model listing.
const MaxListedModels = 1000

// ListModels asks a configured provider which models it serves. Only the
// configured base URL is contacted. Ids that are empty, very long or contain
// control characters are dropped.
func (r *Registry) ListModels(ctx context.Context, provider string) ([]string, error) {
	l, ok := r.listers[provider]
	if !ok {
		return nil, ErrNoListing
	}
	ids, err := l.ListModels(ctx)
	if err != nil {
		return nil, err
	}
	out := make([]string, 0, min(len(ids), MaxListedModels))
	seen := map[string]bool{}
	for _, id := range ids {
		if id == "" || len(id) > 256 || seen[id] || strings.IndexFunc(id, unicode.IsControl) >= 0 {
			continue
		}
		seen[id] = true
		out = append(out, id)
		if len(out) == MaxListedModels {
			break
		}
	}
	slices.Sort(out)
	return out, nil
}

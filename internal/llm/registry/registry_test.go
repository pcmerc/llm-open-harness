package registry

import (
	"context"
	"testing"

	"github.com/pcmerc/llm-open-harness/internal/config"
)

func TestPromptCacheDefaults(t *testing.T) {
	t.Setenv("TEST_ANTHROPIC_KEY", "k")
	t.Setenv("TEST_BEDROCK_KEY", "k")
	off := false
	on := true
	cfg := &config.Config{
		Providers: []config.ProviderConfig{
			{Name: "a", Type: "anthropic", APIKeyEnv: "TEST_ANTHROPIC_KEY"},
			{Name: "b", Type: "bedrock", Region: "us-east-1", APIKeyEnv: "TEST_BEDROCK_KEY"},
			{Name: "o", Type: "openai", BaseURL: "http://127.0.0.1:1/v1"},
		},
		Models: []config.ModelConfig{
			{Alias: "claude", Provider: "a", Model: "m"},
			{Alias: "claude-nocache", Provider: "a", Model: "m", PromptCache: &off},
			{Alias: "bedrock", Provider: "b", Model: "m"},
			{Alias: "bedrock-cache", Provider: "b", Model: "m", PromptCache: &on},
			{Alias: "gpt", Provider: "o", Model: "m"},
		},
	}
	r, err := Build(context.Background(), cfg)
	if err != nil {
		t.Fatal(err)
	}
	want := map[string]bool{"claude": true, "claude-nocache": false, "bedrock": false, "bedrock-cache": true, "gpt": false}
	for alias, w := range want {
		if m, _ := r.Model(alias); m.Cache != w {
			t.Errorf("%s: cache = %v, want %v", alias, m.Cache, w)
		}
	}
}

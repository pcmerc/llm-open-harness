package chat

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/pcmerc/llm-open-harness/internal/config"
)

func TestImageSpecSchema(t *testing.T) {
	spec := imageSpec(config.Images{Sizes: []string{"1024x1024", "1536x1024"}, MaxImages: 2})
	var s struct {
		Properties map[string]map[string]any `json:"properties"`
		Required   []string                  `json:"required"`
	}
	if err := json.Unmarshal(spec.InputSchema, &s); err != nil {
		t.Fatal(err)
	}
	if len(s.Properties["size"]["enum"].([]any)) != 2 || s.Properties["n"]["maximum"].(float64) != 2 || s.Required[0] != "prompt" {
		t.Fatalf("schema %s", spec.InputSchema)
	}
	if one := imageSpec(config.Images{Sizes: []string{"512x512"}, MaxImages: 1}); strings.Contains(string(one.InputSchema), `"n"`) {
		t.Fatal("n offered with max_images 1")
	}
}

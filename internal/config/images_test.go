package config

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestImagesConfig(t *testing.T) {
	dir := t.TempDir()
	wf := filepath.Join(dir, "wf.json")
	_ = os.WriteFile(wf, []byte(`{"6":{"class_type":"CLIPTextEncode","inputs":{"text":"{{prompt}}"}},"5":{"class_type":"EmptyLatentImage","inputs":{"width":"{{width}}"}}}`), 0o600)
	noPrompt := filepath.Join(dir, "np.json")
	_ = os.WriteFile(noPrompt, []byte(`{"6":{"class_type":"CLIPTextEncode","inputs":{"text":"fixed"}}}`), 0o600)
	unknown := filepath.Join(dir, "unk.json")
	_ = os.WriteFile(unknown, []byte(`{"6":{"class_type":"CLIPTextEncode","inputs":{"text":"{{prompt}} {{secret}}"}}}`), 0o600)
	uiFormat := filepath.Join(dir, "ui.json")
	_ = os.WriteFile(uiFormat, []byte(`{"nodes":[{"widgets_values":["{{prompt}}"]}],"links":[]}`), 0o600)

	base := "sandbox: {mode: local, workspace_root: /tmp/ws}\nproviders:\n  - {name: oa, type: openai, api_key_env: X}\n  - {name: claude, type: anthropic, api_key_env: X}\n  - {name: aws, type: bedrock, region: us-east-1}\n"
	c, err := Parse([]byte(base + "images: {provider: oa, model: gpt-image-1}\n"))
	if err != nil {
		t.Fatal(err)
	}
	i := c.Images
	if !i.On() || i.Sizes[0] != "1024x1024" || i.MaxImages != 1 || i.MaxBytes != 20<<20 || i.Timeout != 2*time.Minute || i.MaxPromptChars != 4000 {
		t.Fatalf("defaults %+v", i)
	}
	if c.ImageProvider().IsLocal() {
		t.Error("openai counted as local")
	}
	if c, _ := Parse([]byte(base)); c.Images.On() {
		t.Error("images on by default")
	}
	for _, ok := range []string{
		"images: {provider: aws, model: amazon.nova-canvas-v1:0, sizes: [1280x720, 1024x1024], max_images: 4}",
		"images: {type: sdwebui, base_url: \"http://127.0.0.1:7860\", steps: 30}",
		"images: {type: sdwebui, base_url: \"http://gpu.lan:7860\", allow_insecure_http: true}",
		"images: {type: comfyui, base_url: \"https://comfy.example.com\", workflow: " + wf + "}",
	} {
		c, err := Parse([]byte(base + ok + "\n"))
		if err != nil {
			t.Errorf("%s: %v", ok, err)
			continue
		}
		if strings.Contains(ok, "127.0.0.1") && !c.ImageProvider().IsLocal() {
			t.Errorf("%s: not local", ok)
		}
	}
	for _, bad := range []string{
		"images: {provider: nope, model: m}",
		"images: {provider: claude, model: m}",
		"images: {provider: oa}",
		"images: {provider: oa, model: m, type: sdwebui}",
		"images: {provider: oa, model: m, base_url: \"http://x\"}",
		"images: {type: dalle}",
		"images: {type: sdwebui}",
		"images: {type: sdwebui, base_url: \"http://gpu.lan:7860\"}",
		"images: {type: sdwebui, base_url: \"https://u:p@gpu.example.com\"}",
		"images: {type: sdwebui, base_url: \"http://127.0.0.1:8080\"}",
		"images: {type: sdwebui, base_url: \"http://127.0.0.1:7860\", workflow: " + wf + "}",
		"images: {type: comfyui, base_url: \"http://127.0.0.1:8188\"}",
		"images: {type: comfyui, base_url: \"http://127.0.0.1:8188\", workflow: " + noPrompt + "}",
		"images: {type: comfyui, base_url: \"http://127.0.0.1:8188\", workflow: " + unknown + "}",
		"images: {type: comfyui, base_url: \"http://127.0.0.1:8188\", workflow: " + uiFormat + "}",
		"images: {type: comfyui, base_url: \"http://127.0.0.1:8188\", workflow: " + filepath.Join(dir, "missing.json") + "}",
		"images: {provider: oa, model: m, sizes: [big]}",
		"images: {provider: oa, model: m, sizes: [10x10]}",
		"images: {provider: oa, model: m, sizes: [01024x1024]}",
		"images: {provider: oa, model: m, max_images: 5}",
		"images: {provider: oa, model: m, steps: 500}",
		"images: {provider: oa, model: m, timeout: 1s}",
		"images: {provider: oa, model: m, max_bytes: 1000}",
		"images: {provider: oa, model: m, allowed_roles: [boss]}",
		"images: {provider: oa, model: m, price: {output: -1}}",
		"images: {provider: oa, model: \"a\\nb\"}",
	} {
		if _, err := Parse([]byte(base + bad + "\n")); err == nil || !strings.Contains(err.Error(), "images") {
			t.Errorf("%s: %v", bad, err)
		}
	}
}

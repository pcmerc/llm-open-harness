package config

import (
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"os"
	"slices"
	"strconv"
	"strings"
	"time"
)

// Images turns on image generation in Chat: a generate_image tool for
// models that call tools, and an Image button that sends a message
// straight to the image model. Off unless provider or type is set.
type Images struct {
	// Provider names a providers[] entry: type openai or a local preset
	// (OpenAI Images API), bedrock (Amazon Titan Image, Nova Canvas or
	// Stability models) or vertex (Imagen).
	Provider string `yaml:"provider"`
	// Type is sdwebui (AUTOMATIC1111, Forge, SD.Next) or comfyui, for an
	// image server that isn't a providers[] entry; set base_url with it.
	Type string `yaml:"type"`
	// BaseURL is the sdwebui or comfyui server, e.g. http://127.0.0.1:7860.
	BaseURL string `yaml:"base_url"`
	// APIKeyEnv names the variable holding the sdwebui or comfyui
	// credential: "user:password" is sent as Basic auth, anything else as
	// a Bearer token.
	APIKeyEnv string `yaml:"api_key_env"`
	// AllowInsecureHTTP allows plain http to an sdwebui or comfyui server
	// that isn't on this machine.
	AllowInsecureHTTP bool `yaml:"allow_insecure_http"`
	// Local overrides whether the sdwebui or comfyui server counts as
	// your own hardware (default: worked out from base_url).
	Local *bool `yaml:"local"`
	// Workflow is the path of a ComfyUI workflow in API format (Save
	// (API) in ComfyUI). Text values may use {{prompt}},
	// {{negative_prompt}}, {{width}}, {{height}}, {{seed}}, {{batch_size}}
	// and {{model}}; {{prompt}} is required.
	Workflow string `yaml:"workflow"`
	// Model is the image model: e.g. gpt-image-1, dall-e-3,
	// amazon.nova-canvas-v1:0, stability.sd3-5-large-v1:0 or
	// imagen-4.0-generate-001. For sdwebui it is the checkpoint to load
	// (empty: the server's current one); for comfyui it fills {{model}}.
	Model string `yaml:"model"`
	// Sizes users and models may ask for, as WIDTHxHEIGHT; the first is
	// the default (default 1024x1024). Bedrock Stability models and
	// Imagen take the nearest aspect ratio.
	Sizes []string `yaml:"sizes"`
	// MaxImages is the most images one request makes (default 1, at most 4).
	MaxImages int `yaml:"max_images"`
	// Steps is the sampling steps for sdwebui (0: the server's default).
	Steps int `yaml:"steps"`
	// MaxPromptChars caps a prompt (default 4000).
	MaxPromptChars int `yaml:"max_prompt_chars"`
	// MaxBytes caps one generated image (default 20 MiB).
	MaxBytes int64 `yaml:"max_bytes"`
	// AllowedRoles may generate images; empty = all roles that can write
	// messages.
	AllowedRoles []string `yaml:"allowed_roles"`
	// CloudForLocal lets a cloud image model take prompts from chats with
	// a local model. Off: image generation is off for those chats.
	CloudForLocal bool `yaml:"cloud_for_local"`
	// Timeout is per request (default 2m).
	Timeout time.Duration `yaml:"timeout"`
	// Price per million tokens, for estimated costs. Models that don't
	// report tokens are counted at 1,000 output tokens per image (so
	// output: 40 means $0.04 an image) plus the prompt as input.
	Price *Price `yaml:"price"`
}

// On reports whether image generation is configured.
func (i Images) On() bool { return i.Provider != "" || i.Type != "" }

// ImageProviderType reports whether a providers[] type can generate images.
func ImageProviderType(t string) bool {
	return OpenAICompatible(t) || t == "bedrock" || t == "vertex"
}

// Size reads a WIDTHxHEIGHT size.
func Size(s string) (w, h int, ok bool) {
	a, b, found := strings.Cut(s, "x")
	if !found {
		return 0, 0, false
	}
	w, err1 := strconv.Atoi(a)
	h, err2 := strconv.Atoi(b)
	if err1 != nil || err2 != nil || w < 64 || h < 64 || w > 4096 || h > 4096 || strconv.Itoa(w)+"x"+strconv.Itoa(h) != s {
		return 0, 0, false
	}
	return w, h, true
}

// ImageProvider returns the providers[] entry image generation uses, or
// one made from images.type and base_url.
func (c *Config) ImageProvider() ProviderConfig {
	i := c.Images
	if i.Provider != "" {
		for _, p := range c.Providers {
			if p.Name == i.Provider {
				return p
			}
		}
		return ProviderConfig{}
	}
	return ProviderConfig{Name: i.Type, Type: i.Type, BaseURL: i.BaseURL, APIKeyEnv: i.APIKeyEnv,
		AllowInsecureHTTP: i.AllowInsecureHTTP, Local: i.Local, Timeout: i.Timeout}
}

func (c *Config) defaultImages() {
	i := &c.Images
	if len(i.Sizes) == 0 {
		i.Sizes = []string{"1024x1024"}
	}
	if i.MaxImages == 0 {
		i.MaxImages = 1
	}
	if i.MaxPromptChars == 0 {
		i.MaxPromptChars = 4000
	}
	if i.MaxBytes == 0 {
		i.MaxBytes = 20 << 20
	}
	if i.Timeout == 0 {
		i.Timeout = 2 * time.Minute
	}
}

func (c *Config) validateImages() error {
	i := c.Images
	if !i.On() {
		return nil
	}
	bad := func(f string, a ...any) error { return fmt.Errorf("config: images."+f, a...) }
	if err := checkPrice("images", i.Price); err != nil {
		return err
	}
	switch {
	case i.Provider != "" && i.Type != "":
		return bad("provider and images.type are exclusive: use provider for a providers[] entry, type for an sdwebui or comfyui server")
	case i.Provider != "":
		pc := c.ImageProvider()
		switch {
		case pc.Name == "":
			return bad("provider %q is not a configured provider", i.Provider)
		case !ImageProviderType(pc.Type):
			return bad("provider %q: type %s can't generate images (use openai, a local preset, bedrock or vertex)", i.Provider, pc.Type)
		case i.BaseURL != "" || i.APIKeyEnv != "" || i.AllowInsecureHTTP || i.Local != nil || i.Workflow != "":
			return bad("base_url, api_key_env, allow_insecure_http, local and workflow are for type sdwebui or comfyui; a provider's own settings apply")
		case strings.TrimSpace(i.Model) == "":
			return bad("model is required with provider")
		}
	case i.Type == "sdwebui" || i.Type == "comfyui":
		if err := checkImageURL(i.BaseURL, i.AllowInsecureHTTP, c.Server.Addr); err != nil {
			return bad("base_url: %v", err)
		}
		if i.Type == "comfyui" {
			if _, err := LoadWorkflow(i.Workflow); err != nil {
				return bad("workflow: %v", err)
			}
		} else if i.Workflow != "" {
			return bad("workflow is for type comfyui")
		}
	default:
		return bad("type must be sdwebui or comfyui")
	}
	if len(i.Model) > 256 || strings.ContainsAny(i.Model, "\n\r") {
		return bad("model: at most 256 characters on one line")
	}
	if len(i.Sizes) > 8 {
		return bad("sizes: at most 8")
	}
	for _, s := range i.Sizes {
		if _, _, ok := Size(s); !ok {
			return bad("sizes: %q is not WIDTHxHEIGHT with sides of 64-4096 pixels", s)
		}
	}
	switch {
	case i.MaxImages < 1 || i.MaxImages > 4:
		return bad("max_images must be 1-4")
	case i.Steps < 0 || i.Steps > 150:
		return bad("steps must be 0-150")
	case i.MaxPromptChars < 100 || i.MaxPromptChars > 32000:
		return bad("max_prompt_chars must be 100-32000")
	case i.MaxBytes < 1<<20 || i.MaxBytes > 50<<20:
		return bad("max_bytes must be 1-50 MiB")
	case i.Timeout < 5*time.Second || i.Timeout > 10*time.Minute:
		return bad("timeout must be 5s-10m")
	}
	for _, r := range i.AllowedRoles {
		if !validRoles[r] {
			return bad("allowed_roles: unknown role %q", r)
		}
	}
	return nil
}

// checkImageURL applies the provider base_url rules to an image server.
func checkImageURL(raw string, insecure bool, addr string) error {
	u, err := url.Parse(raw)
	switch {
	case raw == "":
		return errors.New("is required with type sdwebui or comfyui")
	case err != nil || u.Host == "" || (u.Scheme != "https" && u.Scheme != "http"):
		return errors.New("must be an http(s) URL with a host")
	case u.User != nil:
		return errors.New("must not contain credentials; use api_key_env")
	case u.RawQuery != "" || u.Fragment != "":
		return errors.New("must not have a query or fragment")
	case u.Scheme == "http" && !loopbackHost(u.Hostname()) && !insecure:
		return fmt.Errorf("%s is plain http to another host: prompts and images would cross the network unencrypted. "+
			"Use https, or set images.allow_insecure_http: true for a trusted private network", u.Host)
	case u.Scheme == "https" && insecure:
		return errors.New("allow_insecure_http is set but base_url is https; remove it")
	case loopbackHost(u.Hostname()) && sameLoopbackPort(u, addr):
		return fmt.Errorf("%s points at this harness server (server.addr %s)", u.Host, addr)
	}
	return nil
}

// workflowPlaceholders are what a ComfyUI workflow's text values may use.
var workflowPlaceholders = []string{"prompt", "negative_prompt", "width", "height", "seed", "batch_size", "model"}

// maxWorkflowBytes caps a ComfyUI workflow file.
const maxWorkflowBytes = 1 << 20

// LoadWorkflow reads a ComfyUI workflow in API format: a JSON object of
// nodes, with {{prompt}} in at least one text value and no unknown
// placeholders.
func LoadWorkflow(path string) (map[string]any, error) {
	if path == "" {
		return nil, errors.New("is required with type comfyui (a workflow saved with Save (API))")
	}
	st, err := os.Stat(path)
	if err != nil {
		return nil, errors.New("can't read the file")
	}
	if !st.Mode().IsRegular() || st.Size() > maxWorkflowBytes {
		return nil, errors.New("must be a regular file of at most 1 MiB")
	}
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, errors.New("can't read the file")
	}
	var wf map[string]any
	if err := json.Unmarshal(data, &wf); err != nil || len(wf) == 0 {
		return nil, errors.New("must be a JSON object of nodes (ComfyUI's Save (API) format)")
	}
	for _, n := range wf {
		if node, ok := n.(map[string]any); !ok || node["class_type"] == nil {
			return nil, errors.New("is not in API format: every node needs a class_type (use Save (API) in ComfyUI)")
		}
	}
	found := map[string]bool{}
	var walk func(v any) error
	walk = func(v any) error {
		switch t := v.(type) {
		case map[string]any:
			for _, x := range t {
				if err := walk(x); err != nil {
					return err
				}
			}
		case []any:
			for _, x := range t {
				if err := walk(x); err != nil {
					return err
				}
			}
		case string:
			rest := t
			for {
				i := strings.Index(rest, "{{")
				if i < 0 {
					break
				}
				j := strings.Index(rest[i:], "}}")
				if j < 0 {
					break
				}
				name := rest[i+2 : i+j]
				if !slices.Contains(workflowPlaceholders, name) {
					return fmt.Errorf("unknown placeholder {{%s}} (known: %s)", name, strings.Join(workflowPlaceholders, ", "))
				}
				found[name] = true
				rest = rest[i+j+2:]
			}
		}
		return nil
	}
	if err := walk(wf); err != nil {
		return nil, err
	}
	if !found["prompt"] {
		return nil, errors.New("must use {{prompt}} in the text of a prompt node")
	}
	return wf, nil
}

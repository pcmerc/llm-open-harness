// Package imagegen makes images from text prompts through the OpenAI
// Images API (OpenAI and compatible local servers), Stable Diffusion
// WebUI, ComfyUI, Amazon Bedrock (Titan Image, Nova Canvas, Stability)
// and Vertex AI (Imagen).
//
// Answers are checked before they are used: only PNG, JPEG and WebP data
// within the size limit is returned, redirects are not followed, image
// URLs are never fetched, and errors never carry the provider's response
// body (which can echo the prompt).
package imagegen

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/base64"
	"encoding/binary"
	"errors"
	"fmt"
	"image"
	_ "image/jpeg" // DecodeConfig
	_ "image/png"  // DecodeConfig
	"math"
	"net/http"
	"os"
	"strings"
	"time"

	"github.com/pcmerc/llm-open-harness/internal/config"
	"github.com/pcmerc/llm-open-harness/internal/llm"
	"github.com/pcmerc/llm-open-harness/internal/llm/bedrock"
	"github.com/pcmerc/llm-open-harness/internal/llm/vertex"
)

// Request asks for images.
type Request struct {
	Prompt   string
	Negative string // what to leave out, for models that take it
	Width    int
	Height   int
	N        int
}

// Image is one generated picture.
type Image struct {
	Data      []byte
	MediaType string // image/png, image/jpeg or image/webp
	// RevisedPrompt is the prompt the model actually used, when it says.
	RevisedPrompt string
}

// Result is what a request made.
type Result struct {
	Images []Image
	// InputTokens and OutputTokens are set by models that bill in tokens.
	InputTokens, OutputTokens int
}

// backend is one kind of image API.
type backend interface {
	generate(ctx context.Context, req Request) (*Result, error)
}

// Client generates images with the configured model.
type Client struct {
	// Backend is the API kind: openai, sdwebui, comfyui, bedrock or vertex.
	Backend string
	// Provider is the providers[] name (or the type for sdwebui/comfyui).
	Provider string
	Model    string
	// Local is set when the image model runs on your own hardware or network.
	Local    bool
	maxBytes int64
	b        backend
}

// ErrUnavailable means the image model could not be reached or failed.
// Its message never includes the provider's response body.
var ErrUnavailable = errors.New("the image model is unavailable")

// ErrRejected means the image model refused the request: its content
// rules, or a size or prompt it doesn't take.
var ErrRejected = errors.New("the image model declined this prompt")

// StatusError is an HTTP failure from the image API, without its body.
type StatusError struct {
	Provider string
	Code     int
}

func (e *StatusError) Error() string {
	return fmt.Sprintf("image model %s: HTTP %d", e.Provider, e.Code)
}

// Unwrap reports a 400 or 422 as ErrRejected and anything else as
// ErrUnavailable.
func (e *StatusError) Unwrap() error {
	if e.Code == http.StatusBadRequest || e.Code == http.StatusUnprocessableEntity {
		return ErrRejected
	}
	return ErrUnavailable
}

// sanitize turns an llm.DoJSON error into one without the response body.
func sanitize(provider string, err error) error {
	if err == nil {
		return nil
	}
	var ae *llm.APIError
	if errors.As(err, &ae) {
		if ae.StatusCode == 0 {
			return fmt.Errorf("image model %s: %w", provider, ErrUnavailable)
		}
		return &StatusError{Provider: provider, Code: ae.StatusCode}
	}
	if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
		return err
	}
	return fmt.Errorf("image model %s: %w", provider, ErrUnavailable)
}

// New builds the client for cfg.Images.
func New(ctx context.Context, cfg *config.Config) (*Client, error) {
	ic := cfg.Images
	if !ic.On() {
		return nil, errors.New("imagegen: images are not configured")
	}
	pc := cfg.ImageProvider()
	c := &Client{Backend: pc.Type, Provider: pc.Name, Model: ic.Model, Local: pc.IsLocal(), maxBytes: ic.MaxBytes}
	hc := &http.Client{Timeout: ic.Timeout, CheckRedirect: noRedirect}
	key := config.Secret(pc.APIKeyEnv)
	if pc.APIKeyEnv != "" && key == "" {
		return nil, fmt.Errorf("imagegen: %s: the variable named by api_key_env is empty", pc.Name)
	}
	switch {
	case config.OpenAICompatible(pc.Type):
		c.Backend = "openai"
		base := pc.URL()
		if base == "" {
			base = "https://api.openai.com/v1"
		}
		c.b = &openAI{name: pc.Name, base: strings.TrimRight(base, "/"), key: key, model: ic.Model, http: hc, maxBytes: ic.MaxBytes}
	case pc.Type == "sdwebui":
		c.b = &sdWebUI{name: pc.Name, base: strings.TrimRight(pc.URL(), "/"), auth: authHeader(key), model: ic.Model, steps: ic.Steps, http: hc, maxBytes: ic.MaxBytes}
	case pc.Type == "comfyui":
		wf, err := config.LoadWorkflow(ic.Workflow)
		if err != nil {
			return nil, fmt.Errorf("imagegen: comfyui workflow %v", err)
		}
		c.b = &comfyUI{name: pc.Name, base: strings.TrimRight(pc.URL(), "/"), auth: authHeader(key), model: ic.Model, workflow: wf, http: hc, maxBytes: ic.MaxBytes}
	case pc.Type == "bedrock":
		p, err := bedrock.New(pc.Name, bedrock.Options{
			Region: pc.Region, Endpoint: pc.BaseURL, Client: hc,
			BearerToken: firstNonEmpty(key, os.Getenv("AWS_BEARER_TOKEN_BEDROCK")),
			Credentials: bedrock.Credentials{
				AccessKeyID:     os.Getenv("AWS_ACCESS_KEY_ID"),
				SecretAccessKey: os.Getenv("AWS_SECRET_ACCESS_KEY"),
				SessionToken:    os.Getenv("AWS_SESSION_TOKEN"),
			},
		})
		if err != nil {
			return nil, err
		}
		c.b = &bedrockImages{name: pc.Name, model: ic.Model, inv: p}
	case pc.Type == "vertex":
		p, err := vertex.NewPredictor(ctx, pc.Name, pc.Project, pc.Location, hc)
		if err != nil {
			return nil, err
		}
		c.b = &imagen{name: pc.Name, model: ic.Model, pred: p}
	default:
		return nil, fmt.Errorf("imagegen: provider %s: type %s can't generate images", pc.Name, pc.Type)
	}
	return c, nil
}

// Generate makes req.N images (at least one) and checks each one.
func (c *Client) Generate(ctx context.Context, req Request) (*Result, error) {
	if req.N < 1 {
		req.N = 1
	}
	res, err := c.b.generate(ctx, req)
	if err != nil {
		return nil, err
	}
	out := &Result{InputTokens: res.InputTokens, OutputTokens: res.OutputTokens}
	for _, im := range res.Images {
		if len(out.Images) == req.N {
			break
		}
		mt, err := Check(im.Data, c.maxBytes)
		if err != nil {
			return nil, fmt.Errorf("image model %s: %w", c.Provider, err)
		}
		im.MediaType = mt
		im.RevisedPrompt = strings.TrimSpace(im.RevisedPrompt)
		out.Images = append(out.Images, im)
	}
	if len(out.Images) == 0 {
		// Imagen and some others answer with nothing when a filter hit.
		return nil, fmt.Errorf("image model %s returned no image: %w", c.Provider, ErrRejected)
	}
	return out, nil
}

// maxSide is the largest width or height accepted from a model.
const maxSide = 8192

// errBadImage means the model's answer wasn't a usable image.
var errBadImage = fmt.Errorf("the answer was not a PNG, JPEG or WebP image within the limits: %w", ErrUnavailable)

// Check returns the media type of a PNG, JPEG or WebP image no larger
// than maxBytes and maxSide pixels a side, or an error.
func Check(data []byte, maxBytes int64) (string, error) {
	if len(data) == 0 || int64(len(data)) > maxBytes {
		return "", errBadImage
	}
	var mt string
	switch {
	case bytes.HasPrefix(data, []byte("\x89PNG\r\n\x1a\n")):
		mt = "image/png"
	case bytes.HasPrefix(data, []byte{0xFF, 0xD8, 0xFF}):
		mt = "image/jpeg"
	case len(data) >= 30 && string(data[:4]) == "RIFF" && string(data[8:12]) == "WEBP":
		w, h, ok := webpSize(data)
		if !ok || w > maxSide || h > maxSide {
			return "", errBadImage
		}
		return "image/webp", nil
	default:
		return "", errBadImage
	}
	cfg, _, err := image.DecodeConfig(bytes.NewReader(data))
	if err != nil || cfg.Width < 1 || cfg.Height < 1 || cfg.Width > maxSide || cfg.Height > maxSide {
		return "", errBadImage
	}
	return mt, nil
}

// webpSize reads a WebP image's size from its first chunk.
func webpSize(d []byte) (int, int, bool) {
	switch string(d[12:16]) {
	case "VP8 ":
		// Frame tag (3 bytes), start code 9d 01 2a, then 14-bit sizes.
		if d[23] != 0x9d || d[24] != 0x01 || d[25] != 0x2a {
			return 0, 0, false
		}
		return int(binary.LittleEndian.Uint16(d[26:28]) & 0x3fff), int(binary.LittleEndian.Uint16(d[28:30]) & 0x3fff), true
	case "VP8L":
		if d[20] != 0x2f {
			return 0, 0, false
		}
		b := binary.LittleEndian.Uint32(d[21:25])
		return int(b&0x3fff) + 1, int((b>>14)&0x3fff) + 1, true
	case "VP8X":
		w := int(d[24]) | int(d[25])<<8 | int(d[26])<<16
		h := int(d[27]) | int(d[28])<<8 | int(d[29])<<16
		return w + 1, h + 1, true
	}
	return 0, 0, false
}

// decodeB64 decodes base64 image data, which some servers send as a data URL.
func decodeB64(s string, maxBytes int64) ([]byte, error) {
	if strings.HasPrefix(s, "data:") {
		if _, after, ok := strings.Cut(s, ","); ok {
			s = after
		}
	}
	if int64(base64.StdEncoding.DecodedLen(len(s))) > maxBytes+3 {
		return nil, errBadImage
	}
	b, err := base64.StdEncoding.DecodeString(s)
	if err != nil {
		return nil, errBadImage
	}
	return b, nil
}

// A redirect could carry the credential or the prompt somewhere else.
func noRedirect(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }

// authHeader is the Authorization value for an sdwebui or comfyui key:
// "user:password" is Basic auth, anything else a Bearer token.
func authHeader(key string) string {
	switch {
	case key == "":
		return ""
	case strings.Contains(key, ":"):
		return "Basic " + base64.StdEncoding.EncodeToString([]byte(key))
	default:
		return "Bearer " + key
	}
}

// seed is a random seed for models that take one.
func seed() int64 {
	var b [4]byte
	_, _ = rand.Read(b[:])
	return int64(binary.BigEndian.Uint32(b[:]) & math.MaxInt32)
}

// aspect is the ratio from ratios ("W:H") nearest to width/height.
func aspect(width, height int, ratios []string) string {
	want := math.Log(float64(width) / float64(height))
	best, bestD := ratios[0], math.Inf(1)
	for _, r := range ratios {
		var a, b float64
		if _, err := fmt.Sscanf(r, "%g:%g", &a, &b); err != nil || b == 0 {
			continue
		}
		if d := math.Abs(math.Log(a/b) - want); d < bestD {
			best, bestD = r, d
		}
	}
	return best
}

// truncate cuts s to at most n runes.
func truncate(s string, n int) string {
	if r := []rune(s); len(r) > n {
		return string(r[:n])
	}
	return s
}

func firstNonEmpty(vals ...string) string {
	for _, v := range vals {
		if v != "" {
			return v
		}
	}
	return ""
}

// pollInterval is how often ComfyUI is asked whether a prompt finished.
var pollInterval = time.Second

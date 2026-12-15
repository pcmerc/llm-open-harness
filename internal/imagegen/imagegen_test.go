package imagegen

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"image"
	"image/color"
	"image/png"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/pcmerc/llm-open-harness/internal/config"
	"github.com/pcmerc/llm-open-harness/internal/llm"
)

func pngBytes(t *testing.T, w, h int) []byte {
	t.Helper()
	img := image.NewRGBA(image.Rect(0, 0, w, h))
	img.Set(0, 0, color.RGBA{R: 255, A: 255})
	var b bytes.Buffer
	if err := png.Encode(&b, img); err != nil {
		t.Fatal(err)
	}
	return b.Bytes()
}

func cfgFor(t *testing.T, ic config.Images, providers ...config.ProviderConfig) *config.Config {
	t.Helper()
	if ic.MaxBytes == 0 {
		ic.MaxBytes = 20 << 20
	}
	if ic.Timeout == 0 {
		ic.Timeout = 10 * time.Second
	}
	return &config.Config{Providers: providers, Images: ic}
}

func TestCheck(t *testing.T) {
	p := pngBytes(t, 8, 8)
	if mt, err := Check(p, 1<<20); err != nil || mt != "image/png" {
		t.Fatalf("png: %q %v", mt, err)
	}
	if _, err := Check(p, 10); err == nil {
		t.Fatal("too large accepted")
	}
	for _, bad := range [][]byte{nil, []byte("<svg xmlns='http://www.w3.org/2000/svg'/>"), []byte("GIF89a......"), []byte("\x89PNG\r\n\x1a\nnot really")} {
		if _, err := Check(bad, 1<<20); !errors.Is(err, ErrUnavailable) {
			t.Fatalf("%q accepted: %v", bad, err)
		}
	}
	// A WebP (VP8X) header claiming 20000 pixels is refused.
	webp := []byte("RIFF\x00\x00\x00\x00WEBPVP8X\x0a\x00\x00\x00\x00\x00\x00\x00")
	webp = append(webp, 0x1f, 0x4e, 0x00, 0x1f, 0x4e, 0x00)
	if _, err := Check(webp, 1<<20); err == nil {
		t.Fatal("huge webp accepted")
	}
	small := []byte("RIFF\x00\x00\x00\x00WEBPVP8X\x0a\x00\x00\x00\x00\x00\x00\x00")
	small = append(small, 0xff, 0x03, 0x00, 0xff, 0x03, 0x00)
	if mt, err := Check(small, 1<<20); err != nil || mt != "image/webp" {
		t.Fatalf("webp: %q %v", mt, err)
	}
}

func TestOpenAI(t *testing.T) {
	img := pngBytes(t, 16, 16)
	var got map[string]any
	var auth string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1/images/generations" {
			http.NotFound(w, r)
			return
		}
		auth = r.Header.Get("Authorization")
		_ = json.NewDecoder(r.Body).Decode(&got)
		if strings.Contains(got["prompt"].(string), "forbidden") {
			w.WriteHeader(400)
			_, _ = w.Write([]byte(`{"error":{"message":"secret prompt echoed: forbidden"}}`))
			return
		}
		if strings.Contains(got["prompt"].(string), "link") {
			_, _ = w.Write([]byte(`{"data":[{"url":"http://169.254.169.254/latest"}]}`))
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]any{
			"data":  []map[string]any{{"b64_json": base64.StdEncoding.EncodeToString(img), "revised_prompt": "a red dot"}},
			"usage": map[string]any{"input_tokens": 12, "output_tokens": 1056},
		})
	}))
	defer srv.Close()
	t.Setenv("IMG_TEST_KEY", "sk-"+"test")
	c := cfgFor(t, config.Images{Provider: "oa", Model: "dall-e-3", Sizes: []string{"1024x1024", "1792x1024"}},
		config.ProviderConfig{Name: "oa", Type: "openai", BaseURL: srv.URL + "/v1", APIKeyEnv: "IMG_TEST_KEY"})
	cl, err := New(context.Background(), c)
	if err != nil {
		t.Fatal(err)
	}
	if !cl.Local || cl.Backend != "openai" {
		t.Fatalf("client: %+v", cl)
	}
	res, err := cl.Generate(context.Background(), Request{Prompt: "a dot", Width: 1792, Height: 1024, N: 1})
	if err != nil {
		t.Fatal(err)
	}
	if got["size"] != "1792x1024" || got["response_format"] != "b64_json" || got["model"] != "dall-e-3" || auth != "Bearer sk-test" {
		t.Fatalf("request: %v %q", got, auth)
	}
	if len(res.Images) != 1 || res.Images[0].MediaType != "image/png" || res.Images[0].RevisedPrompt != "a red dot" || res.OutputTokens != 1056 {
		t.Fatalf("result: %+v", res)
	}
	_, err = cl.Generate(context.Background(), Request{Prompt: "forbidden", Width: 1024, Height: 1024})
	if !errors.Is(err, ErrRejected) || strings.Contains(err.Error(), "echoed") {
		t.Fatalf("rejected: %v", err)
	}
	if _, err = cl.Generate(context.Background(), Request{Prompt: "link", Width: 1024, Height: 1024}); !errors.Is(err, ErrUnavailable) {
		t.Fatalf("url answer: %v", err)
	}
}

func TestOpenAINoRedirect(t *testing.T) {
	var hits atomic.Int32
	target := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { hits.Add(1) }))
	defer target.Close()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, target.URL, http.StatusTemporaryRedirect)
	}))
	defer srv.Close()
	c := cfgFor(t, config.Images{Provider: "oa", Model: "gpt-image-1"}, config.ProviderConfig{Name: "oa", Type: "localai", BaseURL: srv.URL + "/v1"})
	cl, err := New(context.Background(), c)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := cl.Generate(context.Background(), Request{Prompt: "x", Width: 1024, Height: 1024}); !errors.Is(err, ErrUnavailable) {
		t.Fatalf("redirect: %v", err)
	}
	if hits.Load() != 0 {
		t.Fatal("redirect followed")
	}
}

func TestSDWebUI(t *testing.T) {
	img := pngBytes(t, 8, 8)
	var got map[string]any
	var auth string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		auth = r.Header.Get("Authorization")
		_ = json.NewDecoder(r.Body).Decode(&got)
		b := base64.StdEncoding.EncodeToString(img)
		_ = json.NewEncoder(w).Encode(map[string]any{"images": []string{b, b, b}})
	}))
	defer srv.Close()
	t.Setenv("SD_TEST_AUTH", "me:"+"pw")
	c := cfgFor(t, config.Images{Type: "sdwebui", BaseURL: srv.URL, APIKeyEnv: "SD_TEST_AUTH", Model: "sdxl.safetensors", Steps: 20, MaxImages: 2,
		Sizes: []string{"768x512"}})
	cl, err := New(context.Background(), c)
	if err != nil {
		t.Fatal(err)
	}
	res, err := cl.Generate(context.Background(), Request{Prompt: "cat", Negative: "dog", Width: 768, Height: 512, N: 2})
	if err != nil {
		t.Fatal(err)
	}
	if len(res.Images) != 2 || got["negative_prompt"] != "dog" || got["width"].(float64) != 768 || got["steps"].(float64) != 20 ||
		got["override_settings"].(map[string]any)["sd_model_checkpoint"] != "sdxl.safetensors" || got["save_images"] != false {
		t.Fatalf("request %v result %d", got, len(res.Images))
	}
	if auth != "Basic "+base64.StdEncoding.EncodeToString([]byte("me:pw")) {
		t.Fatalf("auth %q", auth)
	}
}

func TestComfyUI(t *testing.T) {
	old := pollInterval
	pollInterval = 10 * time.Millisecond
	defer func() { pollInterval = old }()
	img := pngBytes(t, 8, 8)
	dir := t.TempDir()
	wf := `{"3":{"class_type":"KSampler","inputs":{"seed":"{{seed}}","steps":20}},
		"5":{"class_type":"EmptyLatentImage","inputs":{"width":"{{width}}","height":"{{height}}","batch_size":"{{batch_size}}"}},
		"6":{"class_type":"CLIPTextEncode","inputs":{"text":"masterpiece, {{prompt}}"}},
		"7":{"class_type":"CLIPTextEncode","inputs":{"text":"{{negative_prompt}}"}},
		"9":{"class_type":"SaveImage","inputs":{"filename_prefix":"h"}}}`
	path := filepath.Join(dir, "wf.json")
	if err := os.WriteFile(path, []byte(wf), 0o600); err != nil {
		t.Fatal(err)
	}
	var sent map[string]any
	var polls atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.URL.Path == "/prompt":
			_ = json.NewDecoder(r.Body).Decode(&sent)
			_, _ = w.Write([]byte(`{"prompt_id":"p1"}`))
		case r.URL.Path == "/history/p1":
			if polls.Add(1) < 2 {
				_, _ = w.Write([]byte(`{}`))
				return
			}
			_, _ = w.Write([]byte(`{"p1":{"status":{"status_str":"success","completed":true},"outputs":{"9":{"images":[
				{"filename":"../../etc/passwd","subfolder":"","type":"output"},
				{"filename":"h_0001.png","subfolder":"","type":"output"}]}}}}`))
		case r.URL.Path == "/view":
			if r.URL.Query().Get("filename") != "h_0001.png" || r.URL.Query().Get("type") != "output" {
				http.Error(w, "no", 404)
				return
			}
			_, _ = w.Write(img)
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()
	c := cfgFor(t, config.Images{Type: "comfyui", BaseURL: srv.URL, Workflow: path, Sizes: []string{"512x768"}})
	cl, err := New(context.Background(), c)
	if err != nil {
		t.Fatal(err)
	}
	// A prompt that tries to break out of the JSON string stays text.
	evil := `cat", "class_type": "Evil {{seed}}`
	res, err := cl.Generate(context.Background(), Request{Prompt: evil, Negative: "blurry", Width: 512, Height: 768, N: 1})
	if err != nil {
		t.Fatal(err)
	}
	if len(res.Images) != 1 {
		t.Fatalf("images %d", len(res.Images))
	}
	nodes := sent["prompt"].(map[string]any)
	text := nodes["6"].(map[string]any)["inputs"].(map[string]any)["text"]
	if text != "masterpiece, "+evil {
		t.Fatalf("prompt text %q", text)
	}
	lat := nodes["5"].(map[string]any)["inputs"].(map[string]any)
	if lat["width"].(float64) != 512 || lat["height"].(float64) != 768 || lat["batch_size"].(float64) != 1 {
		t.Fatalf("latent %v", lat)
	}
	if _, ok := nodes["3"].(map[string]any)["inputs"].(map[string]any)["seed"].(float64); !ok {
		t.Fatal("seed not a number")
	}
}

type fakeInvoker struct {
	body map[string]any
	resp string
	err  error
}

func (f *fakeInvoker) Invoke(_ context.Context, _ string, body, out any) error {
	b, _ := json.Marshal(body)
	_ = json.Unmarshal(b, &f.body)
	if f.err != nil {
		return f.err
	}
	return json.Unmarshal([]byte(f.resp), out)
}

func (f *fakeInvoker) Predict(ctx context.Context, model string, body, out any) error {
	return f.Invoke(ctx, model, body, out)
}

func TestBedrockAndImagen(t *testing.T) {
	b64 := base64.StdEncoding.EncodeToString(pngBytes(t, 8, 8))
	inv := &fakeInvoker{resp: `{"images":["` + b64 + `"]}`}
	cl := &Client{Provider: "aws", maxBytes: 1 << 20, b: &bedrockImages{name: "aws", model: "amazon.nova-canvas-v1:0", inv: inv}}
	if _, err := cl.Generate(context.Background(), Request{Prompt: "p", Negative: "n", Width: 1280, Height: 720, N: 1}); err != nil {
		t.Fatal(err)
	}
	gc := inv.body["imageGenerationConfig"].(map[string]any)
	if inv.body["taskType"] != "TEXT_IMAGE" || gc["width"].(float64) != 1280 || inv.body["textToImageParams"].(map[string]any)["negativeText"] != "n" {
		t.Fatalf("nova body %v", inv.body)
	}
	// Stability: aspect ratio, and a filtered image is a refusal.
	inv.resp = `{"images":["` + b64 + `"],"finish_reasons":[null]}`
	cl.b = &bedrockImages{name: "aws", model: "stability.sd3-5-large-v1:0", inv: inv}
	if _, err := cl.Generate(context.Background(), Request{Prompt: "p", Width: 1792, Height: 1024}); err != nil {
		t.Fatal(err)
	}
	if inv.body["aspect_ratio"] != "16:9" || inv.body["output_format"] != "png" {
		t.Fatalf("stability body %v", inv.body)
	}
	inv.resp = `{"images":["` + b64 + `"],"finish_reasons":["Filter reason: prompt"]}`
	if _, err := cl.Generate(context.Background(), Request{Prompt: "p", Width: 1024, Height: 1024}); !errors.Is(err, ErrRejected) {
		t.Fatalf("filtered: %v", err)
	}
	// Provider errors lose their body.
	inv.err = &llm.APIError{Provider: "aws", StatusCode: 400, Message: "ValidationException: prompt 'secret' blocked"}
	_, err := cl.Generate(context.Background(), Request{Prompt: "p", Width: 1024, Height: 1024})
	if !errors.Is(err, ErrRejected) || strings.Contains(err.Error(), "secret") {
		t.Fatalf("api error: %v", err)
	}
	inv.err = &llm.APIError{Provider: "aws", StatusCode: 503, Message: "secret"}
	if _, err = cl.Generate(context.Background(), Request{Prompt: "p", Width: 1024, Height: 1024}); !errors.Is(err, ErrUnavailable) || strings.Contains(err.Error(), "secret") {
		t.Fatalf("503: %v", err)
	}
	// Imagen: nearest ratio, and an all-filtered answer is a refusal.
	inv.err = nil
	inv.resp = `{"predictions":[{"bytesBase64Encoded":"` + b64 + `","mimeType":"image/png"}]}`
	cl.b = &imagen{name: "gcp", model: "imagen-3.0-generate-002", pred: inv}
	if _, err := cl.Generate(context.Background(), Request{Prompt: "p", Negative: "n", Width: 768, Height: 1024, N: 1}); err != nil {
		t.Fatal(err)
	}
	params := inv.body["parameters"].(map[string]any)
	if params["aspectRatio"] != "3:4" || params["negativePrompt"] != "n" || params["sampleCount"].(float64) != 1 {
		t.Fatalf("imagen body %v", inv.body)
	}
	inv.resp = `{"predictions":[{"raiFilteredReason":"x"}]}`
	if _, err := cl.Generate(context.Background(), Request{Prompt: "p", Width: 1024, Height: 1024}); !errors.Is(err, ErrRejected) {
		t.Fatalf("imagen filtered: %v", err)
	}
}

func TestUserMessage(t *testing.T) {
	for _, err := range []error{&StatusError{Provider: "x", Code: 400}, &StatusError{Provider: "x", Code: 500}, context.DeadlineExceeded} {
		if m := UserMessage(err); m == "" || strings.Contains(m, "HTTP") {
			t.Fatalf("%v: %q", err, m)
		}
	}
}

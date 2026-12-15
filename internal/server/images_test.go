package server

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"image"
	"image/png"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/pcmerc/llm-open-harness/internal/chat"
	"github.com/pcmerc/llm-open-harness/internal/config"
	"github.com/pcmerc/llm-open-harness/internal/imagegen"
	"github.com/pcmerc/llm-open-harness/internal/llm"
	"github.com/pcmerc/llm-open-harness/internal/llm/registry"
	"github.com/pcmerc/llm-open-harness/internal/store"
)

// imageMock is an OpenAI-compatible image server that records prompts.
type imageMock struct {
	mu      sync.Mutex
	prompts []string
	sizes   []string
}

// withImages points e at a cloud image model (an httptest server marked
// local: false) and adds a local chat model.
func withImages(t *testing.T, e *env, roles ...string) *imageMock {
	t.Helper()
	var b bytes.Buffer
	_ = png.Encode(&b, image.NewGray(image.Rect(0, 0, 4, 4)))
	pic := base64.StdEncoding.EncodeToString(b.Bytes())
	m := &imageMock{}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var in map[string]any
		_ = json.NewDecoder(r.Body).Decode(&in)
		m.mu.Lock()
		m.prompts = append(m.prompts, in["prompt"].(string))
		m.sizes = append(m.sizes, in["size"].(string))
		m.mu.Unlock()
		if strings.Contains(in["prompt"].(string), "forbidden") {
			w.WriteHeader(400)
			_, _ = w.Write([]byte(`{"error":{"message":"your prompt forbidden thing violates"}}`))
			return
		}
		n := int(in["n"].(float64))
		data := []map[string]string{}
		for range n {
			data = append(data, map[string]string{"b64_json": pic, "revised_prompt": "A calm grey square."})
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"data": data})
	}))
	t.Cleanup(srv.Close)
	cloud := false
	cfg := *e.srvCfg
	cfg.Providers = append(cfg.Providers, config.ProviderConfig{Name: "img", Type: "openai", BaseURL: srv.URL + "/v1", Local: &cloud})
	cfg.Images = config.Images{Provider: "img", Model: "dall-e-3", Sizes: []string{"1024x1024", "1792x1024"}, MaxImages: 2,
		MaxPromptChars: 500, MaxBytes: 1 << 20, Timeout: 5 * time.Second, AllowedRoles: roles}
	c, err := imagegen.New(context.Background(), &cfg)
	if err != nil {
		t.Fatal(err)
	}
	e.server.Chat.Images = chat.NewImageGen(c, cfg.Images, nil)
	models := e.server.Models.Models()
	models = append(models, registry.Model{ModelConfig: config.ModelConfig{Alias: "local", Provider: "fake", Model: "l", MaxTokens: 100, ContextWindow: 8000}, Provider: e.model, Local: true})
	e.server.Models = registry.New(models)
	return m
}

func TestImagesOff(t *testing.T) {
	e := setup(t)
	var set struct {
		Images map[string]any `json:"images"`
	}
	e.call(t, "alice", "GET", "/v1/chat/settings", nil, &set)
	if set.Images["enabled"] != false {
		t.Fatalf("settings %v", set.Images)
	}
	var c store.Chat
	e.call(t, "alice", "POST", "/v1/chats", map[string]any{"model": "fake"}, &c)
	if code, _ := e.stream(t, "alice", "/v1/chats/"+c.ID+"/messages", map[string]any{"text": "a cat", "image": true}); code != 403 {
		t.Fatalf("image without images configured: %d", code)
	}
	// The tool isn't offered either.
	var specs []llm.ToolSpec
	e.model.route = func(_ context.Context, req llm.Request) (llm.Message, bool) {
		specs = req.Tools
		return llm.TextMessage(llm.RoleAssistant, "ok"), true
	}
	e.stream(t, "alice", "/v1/chats/"+c.ID+"/messages", map[string]any{"text": "hi"})
	for _, s := range specs {
		if s.Name == chat.ToolGenerateImage {
			t.Fatal("generate_image offered without images")
		}
	}
}

func TestImageButton(t *testing.T) {
	e := setup(t)
	m := withImages(t, e)
	var set struct {
		Images map[string]any `json:"images"`
	}
	e.call(t, "alice", "GET", "/v1/chat/settings", nil, &set)
	if set.Images["enabled"] != true || set.Images["not_for_local"] != true || set.Images["max_images"].(float64) != 2 {
		t.Fatalf("settings %v", set.Images)
	}
	e.model.route = func(context.Context, llm.Request) (llm.Message, bool) {
		t.Error("the chat model was called for an image message")
		return llm.TextMessage(llm.RoleAssistant, "no"), true
	}
	var c store.Chat
	e.call(t, "alice", "POST", "/v1/chats", map[string]any{"model": "fake"}, &c)
	base := "/v1/chats/" + c.ID
	before, _ := e.st.UsageToday(context.Background(), userID(t, e, "alice"))
	code, evs := e.stream(t, "alice", base+"/messages", map[string]any{"text": "a grey square", "image": true, "image_size": "1792x1024", "image_count": 2})
	if code != 200 || !strings.Contains(eventNames(evs), "attachments") {
		t.Fatalf("image message: %d %s", code, eventNames(evs))
	}
	if len(m.prompts) != 1 || m.prompts[0] != "a grey square" || m.sizes[0] != "1792x1024" {
		t.Fatalf("sent %v %v", m.prompts, m.sizes)
	}
	var d artifactDetail
	e.call(t, "alice", "GET", base, nil, &d)
	ans := d.Messages[1]
	if ans.Status != "done" || len(ans.Attachments) != 2 || ans.Attachments[0].MediaType != "image/png" || ans.Model != "dall-e-3" {
		t.Fatalf("answer %+v", ans)
	}
	if p := ans.Parts[len(ans.Parts)-1]; p.Type != "image" || p.Text != "A calm grey square." {
		t.Fatalf("parts %+v", ans.Parts)
	}
	after, _ := e.st.UsageToday(context.Background(), userID(t, e, "alice"))
	if after-before < 2000 {
		t.Fatalf("usage %d -> %d", before, after)
	}
	// The picture downloads like an upload, and only for the chat's readers.
	req, _ := http.NewRequest("GET", e.srv.URL+"/v1/chat/attachments/"+ans.Attachments[0].ID, nil)
	req.Header.Set("Authorization", "Bearer "+e.toks["alice"])
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	body, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if resp.StatusCode != 200 || resp.Header.Get("Content-Type") != "image/png" || !bytes.HasPrefix(body, []byte("\x89PNG")) {
		t.Fatalf("download %d %s", resp.StatusCode, resp.Header.Get("Content-Type"))
	}
	if code := e.call(t, "bob", "GET", "/v1/chat/attachments/"+ans.Attachments[0].ID, nil, nil); code != 404 && code != 403 {
		t.Fatalf("other user download: %d", code)
	}

	// A later chat message sees a note, not the pictures.
	var later []llm.Message
	e.model.route = func(_ context.Context, req llm.Request) (llm.Message, bool) {
		later = req.Messages
		return llm.TextMessage(llm.RoleAssistant, "Nice."), true
	}
	e.stream(t, "alice", base+"/messages", map[string]any{"text": "thanks", "parent_id": ans.ID})
	if len(later) < 3 || !strings.Contains(later[1].Text(), "image model made 2 images") {
		t.Fatalf("history %+v", later)
	}
	for _, msg := range later {
		for _, b := range msg.Content {
			if b.Type == llm.BlockMedia {
				t.Fatal("generated image sent to the chat model")
			}
		}
	}

	// A declined prompt fails the answer with a plain message.
	code, _ = e.stream(t, "alice", base+"/messages", map[string]any{"text": "forbidden", "image": true})
	e.call(t, "alice", "GET", base, nil, &d)
	last := d.Messages[len(d.Messages)-1]
	if code != 200 || last.Status != "error" || !strings.Contains(last.Error, "declined") || strings.Contains(last.Error, "violates") {
		t.Fatalf("declined: %d %+v", code, last)
	}

	// Checks before anything is sent.
	for _, bad := range []map[string]any{
		{"text": "x", "image": true, "image_size": "512x512"},
		{"text": "x", "image": true, "image_count": 3},
		{"text": "   ", "image": true},
		{"text": strings.Repeat("x", 501), "image": true},
		{"text": "x", "image_size": "1024x1024"},
	} {
		if code, _ := e.stream(t, "alice", base+"/messages", bad); code != 400 {
			t.Errorf("%v: %d", bad, code)
		}
	}
	// A local chat model's messages don't go to a cloud image model.
	var lc store.Chat
	e.call(t, "alice", "POST", "/v1/chats", map[string]any{"model": "local"}, &lc)
	if code, _ := e.stream(t, "alice", "/v1/chats/"+lc.ID+"/messages", map[string]any{"text": "a cat", "image": true}); code != 403 {
		t.Fatalf("local model: %d", code)
	}
	n := len(m.prompts)
	// Regenerating with the Image button makes new pictures.
	if code, _ := e.stream(t, "alice", base+"/regenerate", map[string]any{"message_id": d.Messages[0].ID, "image": true}); code != 200 || len(m.prompts) != n+1 {
		t.Fatalf("regenerate: %d %d", code, len(m.prompts))
	}
	// Deleting the chat deletes its pictures.
	if code := e.call(t, "alice", "DELETE", base, nil, nil); code != 204 {
		t.Fatalf("delete %d", code)
	}
	if _, err := e.st.GetChatAttachment(context.Background(), ans.Attachments[0].ID); err == nil {
		t.Fatal("picture outlived its chat")
	}
}

func TestImageTool(t *testing.T) {
	e := setup(t)
	m := withImages(t, e, "operator")
	var specs []llm.ToolSpec
	var results []string
	e.model.route = func(_ context.Context, req llm.Request) (llm.Message, bool) {
		specs = req.Tools
		if text, tr := lastUserText(req); tr {
			for _, b := range req.Messages[len(req.Messages)-1].Content {
				results = append(results, b.ToolOutput)
			}
			return llm.TextMessage(llm.RoleAssistant, "Here it is."), true
		} else if strings.Contains(text, "draw") {
			return toolUse("t1", chat.ToolGenerateImage, `{"prompt":"a lighthouse at dusk","size":"1792x1024"}`), true
		}
		return llm.TextMessage(llm.RoleAssistant, "ok"), true
	}
	var c store.Chat
	e.call(t, "alice", "POST", "/v1/chats", map[string]any{"model": "fake"}, &c)
	base := "/v1/chats/" + c.ID
	if code, _ := e.stream(t, "alice", base+"/messages", map[string]any{"text": "draw a lighthouse"}); code != 200 {
		t.Fatalf("message %d", code)
	}
	offered := false
	for _, s := range specs {
		if s.Name == chat.ToolGenerateImage {
			offered = strings.Contains(string(s.InputSchema), "1792x1024")
		}
	}
	if !offered || len(m.prompts) != 1 || m.prompts[0] != "a lighthouse at dusk" || len(results) != 1 || !strings.HasPrefix(results[0], "Made 1 image") ||
		!strings.Contains(results[0], "A calm grey square.") {
		t.Fatalf("offered %v prompts %v results %v", offered, m.prompts, results)
	}
	var d artifactDetail
	e.call(t, "alice", "GET", base, nil, &d)
	ans := d.Messages[1]
	if len(ans.Attachments) != 1 || ans.Parts[0].Type != "tool" || ans.Parts[0].Name != chat.ToolGenerateImage ||
		ans.Parts[0].Content != "a lighthouse at dusk" || ans.Parts[0].Detail != "Made 1 image" || ans.Model != "fake" {
		t.Fatalf("answer %+v", ans)
	}
	var audit []store.AuditEntry
	e.call(t, "admin", "GET", "/v1/admin/audit?action=chat.image.generate", nil, &audit)
	if len(audit) == 0 {
		t.Error("no audit entry")
	}

	// The admin role isn't allowed: no tool for them, and the button is refused.
	e.call(t, "admin", "POST", "/v1/chats", map[string]any{"model": "fake"}, &c)
	e.stream(t, "admin", "/v1/chats/"+c.ID+"/messages", map[string]any{"text": "hello"})
	for _, s := range specs {
		if s.Name == chat.ToolGenerateImage {
			t.Fatal("tool offered to a role that may not use it")
		}
	}
	if code, _ := e.stream(t, "admin", "/v1/chats/"+c.ID+"/messages", map[string]any{"text": "a cat", "image": true}); code != 403 {
		t.Fatalf("admin image: %d", code)
	}
}

func userID(t *testing.T, e *env, who string) string {
	t.Helper()
	var me struct {
		User struct {
			ID string `json:"id"`
		} `json:"user"`
	}
	e.call(t, who, "GET", "/v1/me", nil, &me)
	return me.User.ID
}

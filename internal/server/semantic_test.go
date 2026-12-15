package server

import (
	"context"
	"fmt"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/pcmerc/llm-open-harness/internal/config"
	"github.com/pcmerc/llm-open-harness/internal/docs"
	"github.com/pcmerc/llm-open-harness/internal/llm"
	"github.com/pcmerc/llm-open-harness/internal/llm/registry"
	"github.com/pcmerc/llm-open-harness/internal/store"
)

// carEmbedder scores texts by how much they are about cars: words for a car
// share one dimension, every other word adds a little to a second.
type carEmbedder struct {
	mu    sync.Mutex
	texts []string
}

func (f *carEmbedder) Embed(_ context.Context, req llm.EmbedRequest) (*llm.EmbedResponse, error) {
	f.mu.Lock()
	f.texts = append(f.texts, req.Texts...)
	f.mu.Unlock()
	out := &llm.EmbedResponse{}
	for _, t := range req.Texts {
		v := []float32{0, 0.2}
		for _, w := range docs.Tokenize(t) {
			switch w {
			case "car", "automobile", "vehicle":
				v[0] += 5
			}
		}
		out.Vectors = append(out.Vectors, v)
	}
	return out, nil
}

func (f *carEmbedder) sent() string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return strings.Join(f.texts, "\n")
}

func withEmbeddings(e *env) *carEmbedder {
	fe := &carEmbedder{}
	e.server.Semantic.Emb = &registry.Embedding{Embeddings: config.Embeddings{Model: "cars", AllowedRoles: []string{"admin", "operator"},
		BatchSize: 8, MaxChunks: 400, Timeout: 5 * time.Second, IndexInterval: time.Minute}, Embedder: fe, Local: true, Key: "cars"}
	return fe
}

func TestSearchByMeaning(t *testing.T) {
	e := setup(t)
	ctx := context.Background()
	userOf := func(name string) *store.User {
		u, err := e.st.GetUserByEmail(ctx, name+"@example.com")
		if err != nil {
			t.Fatal(err)
		}
		return u
	}
	mk := func(who, title, text string) store.Chat {
		var c store.Chat
		if code := e.call(t, who, "POST", "/v1/chats", map[string]any{"title": title}, &c); code != 201 {
			t.Fatalf("chat: %d", code)
		}
		e.stream(t, who, "/v1/chats/"+c.ID+"/messages", map[string]any{"text": text, "model": "fake"})
		return c
	}
	cars := mk("alice", "Buying advice", "which automobile should I get")
	mk("alice", "Garden", "when to plant tomatoes")
	bobs := mk("bob", "Bob's", "my automobile broke")

	type result struct {
		Hits    []store.SearchHit  `json:"hits"`
		Related *[]store.SearchHit `json:"related"`
		Meaning bool               `json:"meaning"`
	}
	var res result
	// Off: keyword search only.
	if code := e.call(t, "alice", "GET", "/v1/search?q=vehicle&meaning=true", nil, &res); code != 200 || res.Meaning || len(*res.Related) != 0 {
		t.Fatalf("off: %d %+v", code, res)
	}

	fe := withEmbeddings(e)
	for _, c := range []store.Chat{cars, bobs} {
		u := userOf("alice")
		if c.ID == bobs.ID {
			u = userOf("bob")
		}
		if err := e.server.Semantic.IndexItem(ctx, u, store.EmbedChat, c.ID); err != nil {
			t.Fatal(err)
		}
	}
	res = result{}
	if code := e.call(t, "alice", "GET", "/v1/search?q=vehicle", nil, &res); code != 200 || !res.Meaning || res.Related != nil {
		t.Fatalf("without meaning=true: %d %+v", code, res)
	}
	if strings.Contains(fe.sent(), "q: vehicle") || strings.HasSuffix(fe.sent(), "vehicle") {
		t.Fatal("query embedded without meaning=true")
	}
	res = result{}
	if code := e.call(t, "alice", "GET", "/v1/search?q=vehicle&meaning=true", nil, &res); code != 200 || len(res.Hits) != 0 {
		t.Fatalf("search: %d %+v", code, res)
	}
	rel := *res.Related
	if len(rel) != 1 || rel[0].ChatID != cars.ID || rel[0].Match != "meaning" || rel[0].Title != "Buying advice" {
		t.Fatalf("related: %+v", rel)
	}
	// A keyword hit isn't repeated under related.
	res = result{}
	e.call(t, "alice", "GET", "/v1/search?q=automobile&meaning=true", nil, &res)
	if len(res.Hits) == 0 || len(*res.Related) != 0 {
		t.Fatalf("dedupe: %+v", res)
	}
	// The viewer's role may not use embeddings: nothing is sent.
	before := fe.sent()
	res = result{}
	if code := e.call(t, "viewer", "GET", "/v1/search?q=vehicle&meaning=true", nil, &res); code != 200 || res.Meaning || len(*res.Related) != 0 || fe.sent() != before {
		t.Fatalf("viewer: %d %+v", code, res)
	}
	// Admin status; operators may not read it.
	var st map[string]any
	if code := e.call(t, "admin", "GET", "/v1/admin/embeddings", nil, &st); code != 200 || st["on"] != true {
		t.Fatalf("status: %d %v", code, st)
	}
	if code := e.call(t, "alice", "GET", "/v1/admin/embeddings", nil, nil); code != 403 {
		t.Fatalf("operator status: %d", code)
	}
}

func TestProjectFilesByExcerpt(t *testing.T) {
	e := setup(t)
	fe := withEmbeddings(e)
	var p store.ChatProject
	if code := e.call(t, "alice", "POST", "/v1/chat/projects", map[string]any{"name": "Fleet"}, &p); code != 201 {
		t.Fatalf("project: %d", code)
	}
	// Too big for the prompt of fake-2 (50,000 tokens): excerpts instead.
	var b strings.Builder
	for i := 0; i < 1500; i++ {
		if i == 900 {
			b.WriteString("The automobile is parked in garage seven.\n\n")
			continue
		}
		fmt.Fprintf(&b, "Section %d of the handbook lists office supplies and their storage rules for staff.\n\n", i)
	}
	if code, _ := e.upload(t, "alice", "/v1/chat/projects/"+p.ID+"/files?name=handbook.md", []byte(b.String())); code != 201 {
		t.Fatalf("upload: %d", code)
	}
	var c store.Chat
	e.call(t, "alice", "POST", "/v1/chats", map[string]any{"project_id": p.ID, "model": "fake-2"}, &c)
	var toolOut, firstAsk, system string
	e.model.route = func(_ context.Context, req llm.Request) (llm.Message, bool) {
		last := req.Messages[len(req.Messages)-1]
		for _, bl := range last.Content {
			if bl.Type == llm.BlockToolResult {
				toolOut = bl.ToolOutput
				return llm.TextMessage(llm.RoleAssistant, "Garage seven."), true
			}
		}
		for _, bl := range last.Content {
			firstAsk += bl.Text
		}
		system = req.System
		return toolUse("t1", "search_project_files", `{"query":"vehicle location"}`), true
	}
	e.stream(t, "alice", "/v1/chats/"+c.ID+"/messages", map[string]any{"text": "where is the vehicle?"})
	if !strings.Contains(firstAsk, "<project_excerpts") || !strings.Contains(firstAsk, "garage seven") || strings.Contains(system, "Section 600 ") ||
		!strings.Contains(system, "search_project_files") {
		t.Fatalf("excerpts not given with the message:\n%.300s", firstAsk)
	}
	if !strings.Contains(fe.sent(), "garage seven") {
		t.Fatal("project file not embedded")
	}
	// The passage found by meaning comes back; the rest of the room holds
	// other passages in reading order, never the whole file.
	if !strings.Contains(toolOut, "garage seven") || strings.Contains(toolOut, "Section 600 ") {
		t.Fatalf("tool output:\n%.500s", toolOut)
	}
}

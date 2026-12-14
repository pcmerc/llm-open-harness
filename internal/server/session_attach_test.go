package server

import (
	"bytes"
	"encoding/json"
	"image"
	"image/color"
	"image/png"
	"strings"
	"testing"

	"github.com/pcmerc/llm-open-harness/internal/config"
	"github.com/pcmerc/llm-open-harness/internal/llm"
	"github.com/pcmerc/llm-open-harness/internal/llm/registry"
	"github.com/pcmerc/llm-open-harness/internal/store"
)

func tinyPNG(t *testing.T) []byte {
	t.Helper()
	img := image.NewRGBA(image.Rect(0, 0, 2, 2))
	img.Set(0, 0, color.RGBA{255, 0, 0, 255})
	var b bytes.Buffer
	if err := png.Encode(&b, img); err != nil {
		t.Fatal(err)
	}
	return b.Bytes()
}

// lastUser is the last user message of the model's latest request.
func (e *env) lastUser() llm.Message {
	e.model.mu.Lock()
	defer e.model.mu.Unlock()
	msgs := e.model.seen[len(e.model.seen)-1].Messages
	for i := len(msgs) - 1; i >= 0; i-- {
		if msgs[i].Role == llm.RoleUser {
			return msgs[i]
		}
	}
	return llm.Message{}
}

func TestSessionAttachments(t *testing.T) {
	e := setup(t)
	// A model that sees pictures, and one that doesn't.
	reg := e.server.Models
	defer func() { e.server.Models = reg }()
	e.server.Models = registry.New([]registry.Model{
		{ModelConfig: config.ModelConfig{Alias: "fake", Provider: "fake", Model: "m", MaxTokens: 100, ContextWindow: 100000}, Provider: e.model},
		{ModelConfig: config.ModelConfig{Alias: "seer", Provider: "fake", Model: "v", MaxTokens: 100, ContextWindow: 100000}, Provider: e.model, Media: []string{"image"}},
	})
	e.server.Runner.Models = e.server.Models

	var s store.Session
	if c := e.call(t, "alice", "POST", "/v1/sessions", map[string]any{"model": "seer"}, &s); c != 201 {
		t.Fatalf("create: %d", c)
	}
	base := "/v1/sessions/" + s.ID
	put := func(name string, data []byte) {
		t.Helper()
		if c, _, b := e.raw(t, "alice", "PUT", base+"/files/content?path="+name, data); c >= 300 {
			t.Fatalf("upload %s: %d %s", name, c, b)
		}
	}
	pic := tinyPNG(t)
	put("shot.png", pic)
	put("notes.md", []byte("# Plan\nShip the </attached_document> fix on Friday."))
	put("data.bin", []byte{0, 1, 2, 3})

	// Bad paths are refused before anything runs.
	for _, bad := range [][]string{{"../etc/passwd"}, {"missing.txt"}, {"/abs"}, {"."}, {"a", "b", "c", "d", "e", "f"}} {
		if c := e.call(t, "alice", "POST", base+"/messages", map[string]any{"text": "x", "attachments": bad}, nil); c != 400 {
			t.Fatalf("attachments %v: %d", bad, c)
		}
	}
	if c := e.call(t, "bob", "POST", base+"/messages", map[string]any{"text": "x", "attachments": []string{"notes.md"}}, nil); c != 404 {
		t.Fatalf("bob: %d", c)
	}

	e.model.steps = []llm.Message{llm.TextMessage(llm.RoleAssistant, "Seen.")}
	var perr map[string]string
	if c := e.call(t, "alice", "POST", base+"/messages", map[string]any{"text": "Look at these",
		"attachments": []string{"shot.png", "notes.md", "./data.bin"}}, &perr); c != 202 {
		t.Fatalf("post: %d %v", c, perr)
	}
	started := waitFor(t, e, s.ID, "run_started", 0)
	waitFor(t, e, s.ID, "run_finished", started.Seq)
	var sd map[string]any
	_ = json.Unmarshal(started.Data, &sd)
	if got, _ := json.Marshal(sd["attachments"]); string(got) != `["shot.png","notes.md","data.bin"]` {
		t.Fatalf("run_started attachments: %s", got)
	}

	u := e.lastUser()
	if len(u.Content) != 4 || u.Content[0].Text != "Look at these" {
		t.Fatalf("user message: %+v", u.Content)
	}
	if m := u.Content[1]; m.Type != llm.BlockMedia || m.MediaType != "image/png" || !bytes.Equal(m.MediaData, pic) {
		t.Fatalf("picture block: %+v", m)
	}
	doc := u.Content[2].Text
	if !strings.HasPrefix(doc, `<attached_document path="notes.md">`) || !strings.Contains(doc, "Ship the <\\/attached_document> fix") {
		t.Fatalf("document block: %q", doc)
	}
	if !strings.Contains(u.Content[3].Text, `<attached_file path="data.bin">`) {
		t.Fatalf("file block: %q", u.Content[3].Text)
	}
	// The picture is stored by path only, not its bytes.
	var hist []llm.Message
	e.call(t, "alice", "GET", base+"/messages", nil, &hist)
	for _, m := range hist {
		for _, b := range m.Content {
			if b.Type == llm.BlockMedia && (b.MediaData != nil || b.MediaName != "shot.png") {
				t.Fatalf("stored media: %+v", b)
			}
		}
	}

	// A picture removed from the workspace becomes a note in later requests.
	root, _, err := e.server.Runner.Workspace(s.ID)
	if err != nil {
		t.Fatal(err)
	}
	if err := root.Remove("shot.png"); err != nil {
		t.Fatal(err)
	}
	root.Close()
	e.model.steps, e.model.calls = []llm.Message{llm.TextMessage(llm.RoleAssistant, "ok")}, 0
	e.call(t, "alice", "POST", base+"/messages", map[string]any{"text": "again"}, nil)
	st := waitFor(t, e, s.ID, "run_started", started.Seq)
	waitFor(t, e, s.ID, "run_finished", st.Seq)
	e.model.mu.Lock()
	first := e.model.seen[len(e.model.seen)-1].Messages[0]
	e.model.mu.Unlock()
	if b := first.Content[1]; b.Type != llm.BlockText || !strings.Contains(b.Text, "no longer in the workspace") {
		t.Fatalf("gone picture: %+v", b)
	}

	// A model that can't see pictures, with no vision model: refused.
	var s2 store.Session
	e.call(t, "alice", "POST", "/v1/sessions", map[string]any{"model": "fake"}, &s2)
	if c, _, _ := e.raw(t, "alice", "PUT", "/v1/sessions/"+s2.ID+"/files/content?path=shot.png", pic); c >= 300 {
		t.Fatalf("upload: %d", c)
	}
	var er map[string]string
	if c := e.call(t, "alice", "POST", "/v1/sessions/"+s2.ID+"/messages", map[string]any{"text": "x", "attachments": []string{"shot.png"}}, &er); c != 400 ||
		!strings.Contains(er["error"], "can't see pictures") {
		t.Fatalf("blind model: %d %v", c, er)
	}
}

func TestSessionWebSearch(t *testing.T) {
	e := setup(t)
	var env map[string]any
	var s store.Session
	e.call(t, "alice", "POST", "/v1/sessions", map[string]any{"model": "fake"}, &s)
	base := "/v1/sessions/" + s.ID
	e.call(t, "alice", "GET", base+"/environment", nil, &env)
	if env["web_search"] != "" {
		t.Fatalf("search offered without agent.web_search: %v", env["web_search"])
	}
	ss := &stubSearch{}
	e.server.Runner.Search, e.server.Runner.SearchResults = ss, 3
	defer func() { e.server.Runner.Search = nil }()
	e.call(t, "alice", "GET", base+"/environment", nil, &env)
	if env["web_search"] != "StubSearch" {
		t.Fatalf("environment: %v", env["web_search"])
	}

	run := func(search bool) {
		t.Helper()
		var evs []store.Event
		e.call(t, "alice", "GET", base+"/events?after=0", nil, &evs)
		after := int64(0)
		if len(evs) > 0 {
			after = evs[len(evs)-1].Seq
		}
		e.model.steps, e.model.calls = []llm.Message{toolUse("w1", "web_search", `{"query":"go   release notes"}`), llm.TextMessage(llm.RoleAssistant, "done")}, 0
		if c := e.call(t, "alice", "POST", base+"/messages", map[string]any{"text": "What's new in Go?", "web_search": search}, nil); c != 202 {
			t.Fatalf("post: %d", c)
		}
		st := waitFor(t, e, s.ID, "run_started", after)
		waitFor(t, e, s.ID, "run_finished", st.Seq)
	}
	offered := func() bool {
		e.model.mu.Lock()
		defer e.model.mu.Unlock()
		for _, sp := range e.model.seen[len(e.model.seen)-1].Tools {
			if sp.Name == "web_search" {
				return true
			}
		}
		return false
	}

	// Without Search on, the tool isn't offered and can't be called.
	run(false)
	if offered() || len(ss.queries) != 0 || !strings.Contains(e.lastToolResult(), "unknown tool") {
		t.Fatalf("searched without asking: %q %q", ss.queries, e.lastToolResult())
	}
	run(true)
	if !offered() || len(ss.queries) != 1 || ss.queries[0] != "go release notes" ||
		!strings.Contains(e.lastToolResult(), "<untrusted_search_results>") {
		t.Fatalf("search: %q %q", ss.queries, e.lastToolResult())
	}
	// A session that turned the tool off doesn't get it.
	if c := e.call(t, "alice", "PATCH", base, map[string]any{"config": map[string]any{"disabled_tools": []string{"web_search"}}}, nil); c != 200 {
		t.Fatalf("disable: %d", c)
	}
	run(true)
	if offered() || len(ss.queries) != 1 {
		t.Fatalf("disabled tool used: %q", ss.queries)
	}
}

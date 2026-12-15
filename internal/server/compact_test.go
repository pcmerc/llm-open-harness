package server

import (
	"context"
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/pcmerc/llm-open-harness/internal/llm"
	"github.com/pcmerc/llm-open-harness/internal/store"
)

type contextResp struct {
	Window          int     `json:"window"`
	Tokens          int     `json:"tokens"`
	CompactAt       float64 `json:"compact_at"`
	ServerCompactAt float64 `json:"server_compact_at"`
	CompactedBefore bool    `json:"compacted_before"`
	CanCompact      bool    `json:"can_compact"`
	Items           struct {
		Tools []struct {
			Name string `json:"name"`
		} `json:"tools"`
	} `json:"items"`
}

func TestSessionCompactAndThreshold(t *testing.T) {
	e := setup(t)
	ctx := context.Background()
	s, _ := newSession(t, e, "alice")
	base := "/v1/sessions/" + s.ID
	for _, c := range []struct {
		v    float64
		code int
	}{{0.5, 200}, {0.95, 400}, {0.1, 400}, {0, 200}, {0.3, 200}} {
		if code := e.call(t, "alice", "PATCH", base, map[string]any{"config": map[string]any{"compact_at": c.v}}, nil); code != c.code {
			t.Errorf("compact_at %v: %d, want %d", c.v, code, c.code)
		}
	}
	var cu contextResp
	e.call(t, "alice", "GET", base+"/context", nil, &cu)
	if cu.CompactAt != 0.3 || cu.ServerCompactAt != 0.75 || cu.CanCompact {
		t.Fatalf("context %+v", cu)
	}
	if code := e.call(t, "alice", "POST", base+"/compact", nil, nil); code != 400 {
		t.Fatalf("nothing to compact: %d", code)
	}
	for i := range 14 {
		role := llm.RoleUser
		if i%2 == 1 {
			role = llm.RoleAssistant
		}
		raw, _ := json.Marshal([]llm.ContentBlock{{Type: llm.BlockText, Text: "message " + string(rune('a'+i))}})
		if _, err := e.st.AppendMessage(ctx, s.ID, string(role), raw); err != nil {
			t.Fatal(err)
		}
	}
	for _, who := range []string{"bob", "viewer"} {
		if code := e.call(t, who, "POST", base+"/compact", nil, nil); code != 403 && code != 404 {
			t.Errorf("%s compact: %d", who, code)
		}
	}
	e.model.steps = []llm.Message{llm.TextMessage(llm.RoleAssistant, "SESSION SUMMARY")}
	if code := e.call(t, "alice", "POST", base+"/compact", nil, &cu); code != 200 || !cu.CompactedBefore {
		t.Fatalf("compact: %d %+v", code, cu)
	}
	if len(e.audits(t, "session.compact")) != 1 {
		t.Error("no session.compact audit")
	}
}

func TestChatContextAndCompact(t *testing.T) {
	e := setup(t)
	ctx := context.Background()
	var c store.Chat
	e.call(t, "alice", "POST", "/v1/chats", map[string]any{"model": "fake"}, &c)
	base := "/v1/chats/" + c.ID
	leaf := ""
	say := func(q string) {
		t.Helper()
		e.model.steps = append(e.model.steps, llm.TextMessage(llm.RoleAssistant, "answer "+q))
		code, evs := e.stream(t, "alice", base+"/messages", map[string]any{"text": q, "parent_id": leaf})
		if code != 200 || evs[len(evs)-1].name != "done" {
			t.Fatalf("post: %d %s", code, eventNames(evs))
		}
		var done struct {
			ID string `json:"id"`
		}
		_ = json.Unmarshal([]byte(evs[len(evs)-1].data), &done)
		leaf = done.ID
	}
	for _, q := range []string{"one", "two", "three"} {
		say(q)
	}
	var cu contextResp
	if code := e.call(t, "alice", "GET", base+"/context", nil, &cu); code != 200 || !cu.CanCompact || cu.Tokens == 0 || cu.Window != 100000 {
		t.Fatalf("context: %d %+v", code, cu)
	}
	if code := e.call(t, "alice", "GET", base+"/context?model=nope", nil, nil); code != 400 {
		t.Errorf("unknown model: %d", code)
	}
	for _, who := range []string{"bob", "admin"} {
		if code := e.call(t, who, "GET", base+"/context", nil, nil); code != 404 {
			t.Errorf("%s context: %d", who, code)
		}
		if code := e.call(t, who, "POST", base+"/compact", nil, nil); code != 404 {
			t.Errorf("%s compact: %d", who, code)
		}
	}
	for _, v := range []struct {
		v    float64
		code int
	}{{0.5, 200}, {0.9, 400}, {0.2, 400}, {0, 200}} {
		if code := e.call(t, "alice", "PATCH", base, map[string]any{"compact_at": v.v}, nil); code != v.code {
			t.Errorf("compact_at %v: %d", v.v, code)
		}
	}
	// Never alongside an answer.
	if err := e.st.StartChatRun(ctx, c.ID, time.Now().Add(time.Minute)); err != nil {
		t.Fatal(err)
	}
	if code := e.call(t, "alice", "POST", base+"/compact", nil, nil); code != 409 {
		t.Errorf("busy: %d", code)
	}
	_ = e.st.EndChatRun(ctx, c.ID)
	e.model.steps = append(e.model.steps, llm.TextMessage(llm.RoleAssistant, "CHAT SUMMARY"))
	if code := e.call(t, "alice", "POST", base+"/compact", nil, &cu); code != 200 || !cu.CompactedBefore || cu.CanCompact {
		t.Fatalf("compact: %d %+v", code, cu)
	}
	if len(e.audits(t, "chat.compact")) != 1 {
		t.Error("no chat.compact audit")
	}
	if code := e.call(t, "alice", "POST", base+"/compact", nil, nil); code != 400 {
		t.Errorf("again: %d", code)
	}
	// The next answer is sent the summary instead of the first exchange.
	say("four")
	e.model.mu.Lock()
	last := e.model.seen[len(e.model.seen)-1]
	e.model.mu.Unlock()
	if first := last.Messages[0].Text(); !strings.Contains(first, "CHAT SUMMARY") || strings.Contains(first, "answer one") {
		t.Errorf("first message sent: %q", first)
	}
}

package server

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/pcmerc/llm-open-harness/internal/agent"
	"github.com/pcmerc/llm-open-harness/internal/llm"
	"github.com/pcmerc/llm-open-harness/internal/store"
)

func multiToolUse(blocks ...llm.ContentBlock) llm.Message {
	return llm.Message{Role: llm.RoleAssistant, Content: blocks}
}

func subCall(id, agentName, task string, extra ...string) llm.ContentBlock {
	in := map[string]string{"agent": agentName, "description": "check " + agentName, "task": task}
	for i := 0; i+1 < len(extra); i += 2 {
		in[extra[i]] = extra[i+1]
	}
	raw, _ := json.Marshal(in)
	return llm.ContentBlock{Type: llm.BlockToolUse, ToolUseID: id, ToolName: agent.SubagentToolName, ToolInput: raw}
}

// subagentTask returns the task of a subagent request ("" for the main
// agent) and how many tool results it has seen.
func subagentTask(req llm.Request) (string, []llm.ContentBlock) {
	if !strings.Contains(req.System, "You are a subagent") || len(req.Messages) == 0 {
		return "", nil
	}
	var results []llm.ContentBlock
	for _, m := range req.Messages {
		for _, b := range m.Content {
			if b.Type == llm.BlockToolResult {
				results = append(results, b)
			}
		}
	}
	return req.Messages[0].Text(), results
}

func sessionEvents(t *testing.T, e *env, sid string) []store.Event {
	var evs []store.Event
	e.call(t, "alice", "GET", "/v1/sessions/"+sid+"/events?after=0", nil, &evs)
	return evs
}

func evData(ev store.Event) map[string]any {
	var d map[string]any
	_ = json.Unmarshal(ev.Data, &d)
	return d
}

func TestSubagentsExploreInParallel(t *testing.T) {
	e := setup(t)
	var s store.Session
	e.call(t, "alice", "POST", "/v1/sessions", map[string]any{"model": "fake"}, &s)
	ws := filepath.Join(e.ws, s.ID)
	_ = os.MkdirAll(ws, 0o755)
	_ = os.WriteFile(filepath.Join(ws, "a.txt"), []byte("alpha"), 0o644)
	_ = os.WriteFile(filepath.Join(ws, "b.txt"), []byte("beta"), 0o644)

	// Both explore subagents must be in a model call at the same time.
	var mu sync.Mutex
	arrived, both := 0, make(chan struct{})
	var models []string
	e.model.route = func(ctx context.Context, req llm.Request) (llm.Message, bool) {
		task, results := subagentTask(req)
		if task == "" {
			return llm.Message{}, false
		}
		mu.Lock()
		models = append(models, req.Model)
		mu.Unlock()
		file := "a.txt"
		if strings.Contains(task, "B") {
			file = "b.txt"
		}
		switch len(results) {
		case 0:
			mu.Lock()
			arrived++
			if arrived == 2 {
				close(both)
			}
			mu.Unlock()
			select {
			case <-both:
			case <-time.After(5 * time.Second):
				return llm.TextMessage(llm.RoleAssistant, "NOT PARALLEL"), true
			}
			return toolUse("r-"+file, "read_file", `{"path":"`+file+`"}`), true
		case 1:
			// Read-only: writing must not be possible, nor nesting.
			return multiToolUse(
				llm.ContentBlock{Type: llm.BlockToolUse, ToolUseID: "w-" + file, ToolName: "write_file", ToolInput: json.RawMessage(`{"path":"x.txt","content":"x"}`)},
				subCall("n-"+file, "explore", "nested")), true
		default:
			return llm.TextMessage(llm.RoleAssistant, file+" contains "+results[0].ToolOutput), true
		}
	}
	e.model.steps = []llm.Message{
		multiToolUse(subCall("s1", "explore", "find A"), subCall("s2", "explore", "find B", "model", "fake-2")),
		llm.TextMessage(llm.RoleAssistant, "both done"),
	}
	if c := e.call(t, "alice", "POST", "/v1/sessions/"+s.ID+"/messages", map[string]string{"text": "look"}, nil); c != 202 {
		t.Fatalf("post: %d", c)
	}
	waitFor(t, e, s.ID, "run_finished", 0)

	var msgs []store.StoredMessage
	e.call(t, "alice", "GET", "/v1/sessions/"+s.ID+"/messages", nil, &msgs)
	var results []llm.ContentBlock
	for _, m := range msgs {
		var blocks []llm.ContentBlock
		_ = json.Unmarshal(m.Content, &blocks)
		for _, b := range blocks {
			if b.Type == llm.BlockToolResult {
				results = append(results, b)
			}
		}
	}
	if len(results) != 2 || results[0].ToolUseID != "s1" || results[1].ToolUseID != "s2" {
		t.Fatalf("results: %+v", results)
	}
	if !strings.Contains(results[0].ToolOutput, "alpha") || !strings.Contains(results[1].ToolOutput, "beta") || results[0].IsError {
		t.Fatalf("reports: %q / %q", results[0].ToolOutput, results[1].ToolOutput)
	}
	if strings.Contains(results[0].ToolOutput+results[1].ToolOutput, "NOT PARALLEL") {
		t.Fatal("explore subagents didn't run at the same time")
	}
	if _, err := os.Stat(filepath.Join(ws, "x.txt")); err == nil {
		t.Fatal("a read-only subagent wrote a file")
	}
	// The second subagent ran on the model it asked for.
	if !strings.Contains(strings.Join(models, ","), "m2") {
		t.Fatalf("models: %v", models)
	}
	started, finished, nested := 0, 0, 0
	for _, ev := range sessionEvents(t, e, s.ID) {
		d := evData(ev)
		switch ev.Type {
		case agent.EvSubagentStarted:
			started++
			if d["read_only"] != true {
				t.Fatalf("started: %v", d)
			}
		case agent.EvSubagentFinished:
			finished++
		case "tool_result":
			if d["agent_id"] == nil {
				continue
			}
			nested++
			if tool := d["tool"]; (tool == "write_file" || tool == agent.SubagentToolName) && (d["is_error"] != true || !strings.Contains(d["output"].(string), "unknown tool")) {
				t.Fatalf("subagent used %v: %v", tool, d)
			}
		}
	}
	if started != 2 || finished != 2 || nested != 6 {
		t.Fatalf("events: started %d finished %d nested results %d", started, finished, nested)
	}
}

func TestSubagentGeneralAsksAndLimits(t *testing.T) {
	e := setup(t)
	e.model.route = func(ctx context.Context, req llm.Request) (llm.Message, bool) {
		task, results := subagentTask(req)
		if task == "" {
			return llm.Message{}, false
		}
		if len(results) == 0 {
			return toolUse("w1", "write_file", `{"path":"made.txt","content":"by subagent"}`), true
		}
		return llm.TextMessage(llm.RoleAssistant, "wrote made.txt"), true
	}
	e.model.steps = []llm.Message{
		subCallMsg(subCall("g1", "general", "write a file")),
		subCallMsg(subCall("g2", "general", "again")),
		subCallMsg(subCall("g3", "explore", "one too many")),
		llm.TextMessage(llm.RoleAssistant, "done"),
	}
	e.runner.Cfg.Subagents.MaxPerRun = 2
	var s store.Session
	e.call(t, "alice", "POST", "/v1/sessions", map[string]any{"model": "fake"}, &s)
	e.call(t, "alice", "POST", "/v1/sessions/"+s.ID+"/messages", map[string]string{"text": "go"}, nil)

	// The subagent's write asks the user, and the request names it.
	ev := waitFor(t, e, s.ID, "approval_requested", 0)
	d := evData(ev)
	if d["agent_id"] != "g1" || d["tool"] != "write_file" {
		t.Fatalf("approval: %v", d)
	}
	if c := e.call(t, "alice", "POST", "/v1/approvals/"+d["approval_id"].(string), map[string]string{"decision": "approve"}, nil); c != 200 {
		t.Fatalf("approve: %d", c)
	}
	ev2 := waitFor(t, e, s.ID, "approval_requested", ev.Seq)
	e.call(t, "alice", "POST", "/v1/approvals/"+evData(ev2)["approval_id"].(string), map[string]string{"decision": "deny"}, nil)
	waitFor(t, e, s.ID, "run_finished", 0)
	if b, err := os.ReadFile(filepath.Join(e.ws, s.ID, "made.txt")); err != nil || string(b) != "by subagent" {
		t.Fatalf("made.txt: %q %v", b, err)
	}
	var outs []string
	for _, ev := range sessionEvents(t, e, s.ID) {
		if d := evData(ev); ev.Type == "tool_result" && d["agent_id"] == nil {
			outs = append(outs, d["output"].(string))
		}
	}
	if len(outs) != 3 || !strings.Contains(outs[0], "wrote made.txt") || !strings.Contains(outs[2], "max_per_run") {
		t.Fatalf("outputs: %q", outs)
	}
	e.runner.Cfg.Subagents.MaxPerRun = 20
}

func subCallMsg(b llm.ContentBlock) llm.Message { return multiToolUse(b) }

func TestSubagentModelAndProjectDefinitions(t *testing.T) {
	e := setup(t)
	var seen []llm.Request
	var mu sync.Mutex
	e.model.route = func(ctx context.Context, req llm.Request) (llm.Message, bool) {
		task, _ := subagentTask(req)
		if task == "" {
			return llm.Message{}, false
		}
		mu.Lock()
		seen = append(seen, req)
		mu.Unlock()
		return llm.TextMessage(llm.RoleAssistant, "reviewed"), true
	}
	// Project subagents are validated.
	var p store.Project
	e.call(t, "alice", "POST", "/v1/projects", map[string]any{"name": "P"}, &p)
	bad := []map[string]any{
		{"name": "Bad Name", "description": "x"},
		{"name": "explore", "description": "x"},
		{"name": "rev", "description": ""},
		{"name": "rev", "description": "x", "tools": []string{"no_such_tool"}},
		{"name": "rev", "description": "x", "tools": []string{agent.SubagentToolName}},
		{"name": "rev", "description": "x", "model": "fake-admin"},
		{"name": "rev", "description": "x", "model": "nope"},
	}
	for _, d := range bad {
		if c := e.call(t, "alice", "PATCH", "/v1/projects/"+p.ID, map[string]any{"config": map[string]any{"subagents": []any{d}}}, nil); c != 400 {
			t.Errorf("subagent %v: %d", d, c)
		}
	}
	if c := e.call(t, "alice", "PATCH", "/v1/projects/"+p.ID, map[string]any{"config": map[string]any{"subagents": []any{
		map[string]any{"name": "rev", "description": "x"}, map[string]any{"name": "rev", "description": "y"}}}}, nil); c != 400 {
		t.Errorf("duplicate: %d", c)
	}
	good := map[string]any{"name": "reviewer", "description": "Reviews diffs for bugs", "instructions": "Focus on SQL injection.",
		"tools": []string{"read_file", "search_files"}, "model": "fake-2"}
	if c := e.call(t, "alice", "PATCH", "/v1/projects/"+p.ID, map[string]any{"config": map[string]any{"subagents": []any{good}}}, nil); c != 200 {
		t.Fatalf("good: %d", c)
	}
	var s store.Session
	e.call(t, "alice", "POST", "/v1/sessions", map[string]any{"model": "fake", "project_id": p.ID}, &s)
	e.model.steps = []llm.Message{
		subCallMsg(subCall("c1", "reviewer", "review the diff")),
		subCallMsg(subCall("c2", "explore", "x", "model", "fake-admin")), // alice may not use it
		subCallMsg(subCall("c3", "nobody", "x")),
		llm.TextMessage(llm.RoleAssistant, "done"),
	}
	e.call(t, "alice", "POST", "/v1/sessions/"+s.ID+"/messages", map[string]string{"text": "go"}, nil)
	waitFor(t, e, s.ID, "run_finished", 0)

	// The main agent was offered the project's subagent.
	first := e.model.seen[0]
	var spec *llm.ToolSpec
	for i := range first.Tools {
		if first.Tools[i].Name == agent.SubagentToolName {
			spec = &first.Tools[i]
		}
	}
	if spec == nil || !strings.Contains(spec.Description, "reviewer: Reviews diffs for bugs") || !strings.Contains(string(spec.InputSchema), `"reviewer"`) {
		t.Fatalf("spec: %+v", spec)
	}
	if len(seen) != 1 {
		t.Fatalf("subagent calls: %d", len(seen))
	}
	r := seen[0]
	var names []string
	for _, t := range r.Tools {
		names = append(names, t.Name)
	}
	if r.Model != "m2" || !strings.Contains(r.System, "Focus on SQL injection.") || strings.Join(names, ",") != "read_file,search_files" {
		t.Fatalf("subagent request: model %s tools %v", r.Model, names)
	}
	var outs []string
	for _, ev := range sessionEvents(t, e, s.ID) {
		if d := evData(ev); ev.Type == "tool_result" && d["agent_id"] == nil {
			outs = append(outs, d["output"].(string))
		}
	}
	if len(outs) != 3 || !strings.Contains(outs[0], "reviewed") || !strings.Contains(outs[1], "may not use") || !strings.Contains(outs[2], "unknown subagent") {
		t.Fatalf("outputs: %q", outs)
	}

	// Turning run_subagent off for a session hides it.
	var s2 store.Session
	e.call(t, "alice", "POST", "/v1/sessions", map[string]any{"model": "fake", "config": map[string]any{"disabled_tools": []string{agent.SubagentToolName}}}, &s2)
	n := len(e.model.seen)
	e.call(t, "alice", "POST", "/v1/sessions/"+s2.ID+"/messages", map[string]string{"text": "hi"}, nil)
	waitFor(t, e, s2.ID, "run_finished", 0)
	for _, tl := range e.model.seen[n].Tools {
		if tl.Name == agent.SubagentToolName {
			t.Fatal("run_subagent offered while turned off")
		}
	}
}

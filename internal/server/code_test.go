package server

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"image"
	"image/png"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/pcmerc/llm-open-harness/internal/chat"
	"github.com/pcmerc/llm-open-harness/internal/config"
	"github.com/pcmerc/llm-open-harness/internal/llm"
	"github.com/pcmerc/llm-open-harness/internal/llm/registry"
	"github.com/pcmerc/llm-open-harness/internal/sandbox"
	"github.com/pcmerc/llm-open-harness/internal/store"
)

// scriptExec stands in for the sandbox. The "code" is a script of lines:
//
//	cat NAME            print a workspace file
//	ls                  print the workspace's file names
//	write NAME TEXT     write a file
//	png NAME            write a small PNG
//	link NAME TARGET    make a symbolic link
//	print TEXT          print TEXT
//	exit N              exit with code N
type scriptExec struct {
	mu         sync.Mutex
	workspaces []string
	commands   []string
}

func (x *scriptExec) Name() string { return "script" }

func (x *scriptExec) Exec(_ context.Context, req sandbox.Request) (*sandbox.Result, error) {
	x.mu.Lock()
	x.workspaces = append(x.workspaces, req.Workspace)
	x.commands = append(x.commands, req.Command)
	x.mu.Unlock()
	code, err := os.ReadFile(filepath.Join(req.Workspace, ".harness", "run.py"))
	if err != nil {
		return nil, err
	}
	res := &sandbox.Result{Duration: 10 * time.Millisecond}
	var out strings.Builder
	for _, line := range strings.Split(string(code), "\n") {
		cmd, rest, _ := strings.Cut(strings.TrimSpace(line), " ")
		name, arg, _ := strings.Cut(rest, " ")
		p := filepath.Join(req.Workspace, name)
		switch cmd {
		case "cat":
			b, err := os.ReadFile(p)
			if err != nil {
				res.Stderr += "no such file: " + name + "\n"
				res.ExitCode = 1
				continue
			}
			out.Write(b)
			out.WriteString("\n")
		case "ls":
			_ = filepath.WalkDir(req.Workspace, func(q string, d os.DirEntry, _ error) error {
				if rel, _ := filepath.Rel(req.Workspace, q); !d.IsDir() && !strings.HasPrefix(rel, ".") {
					out.WriteString(filepath.ToSlash(rel) + "\n")
				}
				return nil
			})
		case "write":
			_ = os.MkdirAll(filepath.Dir(p), 0o755)
			_ = os.WriteFile(p, []byte(arg), 0o644)
		case "png":
			var b bytes.Buffer
			_ = png.Encode(&b, image.NewGray(image.Rect(0, 0, 3, 3)))
			_ = os.WriteFile(p, b.Bytes(), 0o644)
		case "link":
			_ = os.Symlink(arg, p)
		case "print":
			out.WriteString(rest + "\n")
		case "exit":
			res.ExitCode, _ = strconv.Atoi(name)
		}
	}
	res.Stdout = out.String()
	return res, nil
}

// withCode turns on code execution with a scripted sandbox, and adds a
// model without tool calling ("plain").
func withCode(t *testing.T, e *env, mut func(*config.ChatCode)) *scriptExec {
	t.Helper()
	cc := config.ChatCode{Enabled: true, Timeout: 10 * time.Second, MaxRuns: 8, MaxRounds: 3, MaxOutputBytes: 32 << 10, MaxCodeBytes: 64 << 10,
		MaxFileBytes: 1 << 20, MaxFiles: 20, MaxWorkspaceBytes: 10 << 20, MaxConcurrent: 2, Approval: config.CodeApprovalNever}
	if mut != nil {
		mut(&cc)
	}
	x := &scriptExec{}
	e.server.Chat.Code = chat.NewCode(x, cc, filepath.Join(e.ws, codeRunsDir))
	no := false
	models := e.server.Models.Models()
	models = append(models, registry.Model{ModelConfig: config.ModelConfig{Alias: "plain", Provider: "fake", Model: "p", MaxTokens: 100, ContextWindow: 8000, Tools: &no}, Provider: e.model})
	e.server.Models = registry.New(models)
	return x
}

func TestCodeOff(t *testing.T) {
	e := setup(t)
	var set struct {
		Code map[string]any `json:"code"`
	}
	e.call(t, "alice", "GET", "/v1/chat/settings", nil, &set)
	if set.Code["enabled"] != false {
		t.Fatalf("settings %v", set.Code)
	}
	var c store.Chat
	e.call(t, "alice", "POST", "/v1/chats", map[string]any{"model": "fake"}, &c)
	if code, _ := e.stream(t, "alice", "/v1/chats/"+c.ID+"/messages", map[string]any{"text": "sum it", "analyze": true}); code != 403 {
		t.Fatalf("analyze without code execution: %d", code)
	}
	var specs []llm.ToolSpec
	var system string
	e.model.route = func(_ context.Context, req llm.Request) (llm.Message, bool) {
		specs, system = req.Tools, req.System
		return llm.TextMessage(llm.RoleAssistant, "ok"), true
	}
	e.stream(t, "alice", "/v1/chats/"+c.ID+"/messages", map[string]any{"text": "hi"})
	for _, s := range specs {
		if s.Name == chat.ToolRunCode {
			t.Fatal("run_code offered while off")
		}
	}
	if strings.Contains(system, "Running code") {
		t.Fatal("code prompt while off")
	}
}

func TestCodeTool(t *testing.T) {
	e := setup(t)
	x := withCode(t, e, nil)
	_, att := e.upload(t, "alice", "/v1/chat/attachments?name=data.csv", []byte("a,b\n1,2"))
	var specs []llm.ToolSpec
	var system string
	var results []llm.ContentBlock
	step := 0
	e.model.route = func(_ context.Context, req llm.Request) (llm.Message, bool) {
		specs, system = req.Tools, req.System
		if _, tr := lastUserText(req); tr {
			results = append(results, req.Messages[len(req.Messages)-1].Content...)
		}
		step++
		switch step {
		case 1:
			return toolUse("t1", chat.ToolRunCode, `{"code":"cat data.csv\nwrite summary.csv total,3\npng chart.png\nlink leak.txt /etc/passwd\nwrite .cache/x hidden\nwrite out/deep.txt nested"}`), true
		case 2:
			return toolUse("t2", chat.ToolRunCode, `{"code":"ls\nwrite summary.csv total,4\nprint again\nexit 3"}`), true
		}
		return llm.TextMessage(llm.RoleAssistant, "The total is 4."), true
	}
	var c store.Chat
	e.call(t, "alice", "POST", "/v1/chats", map[string]any{"model": "fake"}, &c)
	base := "/v1/chats/" + c.ID
	code, evs := e.stream(t, "alice", base+"/messages", map[string]any{"text": "add it up", "attachments": []string{att["id"].(string)}})
	if code != 200 || !strings.Contains(eventNames(evs), "attachments") {
		t.Fatalf("message: %d %s", code, eventNames(evs))
	}
	offered := false
	for _, s := range specs {
		offered = offered || s.Name == chat.ToolRunCode
	}
	if !offered || !strings.Contains(system, `"data.csv" (text/csv`) {
		t.Fatalf("offered %v system %q", offered, system)
	}
	if len(results) != 2 {
		t.Fatalf("results %+v", results)
	}
	first, second := results[0].ToolOutput, results[1].ToolOutput
	if !strings.HasPrefix(first, "exit code 0") || !strings.Contains(first, "a,b\n1,2") ||
		!strings.Contains(first, "summary.csv") || !strings.Contains(first, "chart.png") || !strings.Contains(first, "out/deep.txt") ||
		strings.Contains(first, "leak.txt") || strings.Contains(first, ".cache") || results[0].IsError {
		t.Fatalf("first run: %q", first)
	}
	// The second run sees the files the first saved, and rewrites one.
	if !strings.Contains(second, "summary.csv\n") || !strings.Contains(second, "chart.png") || !strings.Contains(second, "again") ||
		!strings.HasPrefix(second, "exit code 3") || !results[1].IsError {
		t.Fatalf("second run: %q", second)
	}
	// Workspaces are gone, and the code never went on a command line.
	for i, ws := range x.workspaces {
		if _, err := os.Stat(ws); !os.IsNotExist(err) {
			t.Errorf("workspace %s left behind", ws)
		}
		if strings.Contains(x.commands[i], "cat") || !strings.Contains(x.commands[i], ".harness/run.py") {
			t.Errorf("command %q", x.commands[i])
		}
	}

	var d artifactDetail
	e.call(t, "alice", "GET", base, nil, &d)
	ans := d.Messages[1]
	names := map[string]chat.AttachmentInfo{}
	for _, a := range ans.Attachments {
		names[a.Name] = a
	}
	if len(ans.Attachments) != 3 || names["chart.png"].MediaType != "image/png" || names["summary.csv"].MediaType != "text/csv" || names["out/deep.txt"].ID == "" {
		t.Fatalf("attachments %+v", ans.Attachments)
	}
	p := ans.Parts[0]
	if p.Type != "tool" || p.Name != chat.ToolRunCode || !strings.HasPrefix(p.Code, "cat data.csv") || p.Status != "done" ||
		!strings.HasPrefix(p.Detail, "exit code 0") || !strings.Contains(p.Output, "a,b") || !strings.Contains(p.Output, "Saved: chart.png") || !strings.Contains(p.Output, "summary.csv (7 bytes)") {
		t.Fatalf("part %+v", p)
	}
	if ans.Parts[1].Status != "error" {
		t.Fatalf("failed run part %+v", ans.Parts[1])
	}
	// The rewritten file holds the second run's content, and downloads as bytes.
	req, _ := http.NewRequest("GET", e.srv.URL+"/v1/chat/attachments/"+names["summary.csv"].ID, nil)
	req.Header.Set("Authorization", "Bearer "+e.toks["alice"])
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	body, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if string(body) != "total,4" || resp.Header.Get("Content-Type") != "application/octet-stream" || !strings.HasPrefix(resp.Header.Get("Content-Disposition"), "attachment") {
		t.Fatalf("download %q %v", body, resp.Header)
	}
	if code := e.call(t, "bob", "GET", "/v1/chat/attachments/"+names["summary.csv"].ID, nil, nil); code != 404 {
		t.Fatalf("other user: %d", code)
	}
	var audit []store.AuditEntry
	e.call(t, "admin", "GET", "/v1/admin/audit?action=chat.code.run", nil, &audit)
	if len(audit) != 2 {
		t.Fatalf("audit %d", len(audit))
	}

	// A later answer's runs see the files earlier answers saved.
	step = 0
	results = nil
	e.model.route = func(_ context.Context, req llm.Request) (llm.Message, bool) {
		if _, tr := lastUserText(req); tr {
			results = append(results, req.Messages[len(req.Messages)-1].Content...)
			return llm.TextMessage(llm.RoleAssistant, "done"), true
		}
		return toolUse("t3", chat.ToolRunCode, `{"code":"cat summary.csv\ncat out/deep.txt"}`), true
	}
	e.stream(t, "alice", base+"/messages", map[string]any{"text": "again", "parent_id": ans.ID})
	if len(results) != 1 || !strings.Contains(results[0].ToolOutput, "total,4\nnested") {
		t.Fatalf("later run %+v", results)
	}
}

func TestCodeLimitsAndRoles(t *testing.T) {
	e := setup(t)
	withCode(t, e, func(c *config.ChatCode) { c.MaxRuns = 1; c.MaxCodeBytes = 1024; c.AllowedRoles = []string{"admin"} })
	var set struct {
		Code map[string]any `json:"code"`
	}
	e.call(t, "alice", "GET", "/v1/chat/settings", nil, &set)
	if set.Code["enabled"] != false {
		t.Fatalf("operator settings %v", set.Code)
	}
	var c store.Chat
	e.call(t, "alice", "POST", "/v1/chats", map[string]any{"model": "fake"}, &c)
	if code, _ := e.stream(t, "alice", "/v1/chats/"+c.ID+"/messages", map[string]any{"text": "x", "analyze": true}); code != 403 {
		t.Fatalf("role: %d", code)
	}
	e.call(t, "admin", "GET", "/v1/chat/settings", nil, &set)
	if set.Code["enabled"] != true || set.Code["approval"] != "never" {
		t.Fatalf("admin settings %v", set.Code)
	}
	var results []string
	n := 0
	e.model.route = func(_ context.Context, req llm.Request) (llm.Message, bool) {
		if _, tr := lastUserText(req); tr {
			for _, b := range req.Messages[len(req.Messages)-1].Content {
				results = append(results, b.ToolOutput)
			}
		}
		n++
		switch n {
		case 1:
			return toolUse("a", chat.ToolRunCode, `{"code":"print one"}`), true
		case 2:
			return toolUse("b", chat.ToolRunCode, `{"code":"print two"}`), true
		case 3:
			big, _ := json.Marshal(map[string]string{"code": strings.Repeat("x", 2000)})
			return toolUse("c", chat.ToolRunCode, string(big)), true
		}
		return llm.TextMessage(llm.RoleAssistant, "ok"), true
	}
	e.call(t, "admin", "POST", "/v1/chats", map[string]any{"model": "fake"}, &c)
	e.stream(t, "admin", "/v1/chats/"+c.ID+"/messages", map[string]any{"text": "x", "analyze": true})
	if len(results) != 3 || !strings.Contains(results[0], "one") || !strings.Contains(results[1], "At most 1 runs") || !strings.Contains(results[2], "At most 1 runs") {
		t.Fatalf("results %q", results)
	}
	if code, _ := e.stream(t, "admin", "/v1/chats/"+c.ID+"/messages", map[string]any{"text": "x", "analyze": true, "image": true}); code != 400 && code != 403 {
		t.Fatalf("analyze with image: %d", code)
	}
}

func TestCodeAnalyzeWithoutTools(t *testing.T) {
	e := setup(t)
	withCode(t, e, func(c *config.ChatCode) { c.MaxRounds = 2 })
	var calls []llm.Request
	e.model.route = func(_ context.Context, req llm.Request) (llm.Message, bool) {
		calls = append(calls, req)
		switch len(calls) {
		case 1:
			return llm.TextMessage(llm.RoleAssistant, "Let me compute.\n```python\nprint 42\n```\nIt printed 41."), true
		case 2:
			return llm.TextMessage(llm.RoleAssistant, "Now a chart.\n```py\npng plot.png\n```"), true
		case 3:
			return llm.TextMessage(llm.RoleAssistant, "One more:\n```python\nprint 7\n```"), true
		}
		return llm.TextMessage(llm.RoleAssistant, "unexpected"), true
	}
	var c store.Chat
	e.call(t, "alice", "POST", "/v1/chats", map[string]any{"model": "plain"}, &c)
	base := "/v1/chats/" + c.ID
	// Without Analyze, Python blocks are just text.
	if code, _ := e.stream(t, "alice", base+"/messages", map[string]any{"text": "what is 6*7"}); code != 200 || len(calls) != 1 {
		t.Fatalf("no analyze: %d calls %d", code, len(calls))
	}
	if strings.Contains(calls[0].System, "Running code") || len(calls[0].Tools) != 0 {
		t.Fatal("code offered without Analyze")
	}
	calls = nil
	var d artifactDetail
	e.call(t, "alice", "GET", base, nil, &d)
	code, _ := e.stream(t, "alice", base+"/messages", map[string]any{"text": "what is 6*7", "analyze": true, "parent_id": d.Messages[1].ID})
	if code != 200 || len(calls) != 3 {
		t.Fatalf("analyze: %d calls %d", code, len(calls))
	}
	if !strings.Contains(calls[0].System, "```python") || len(calls[0].Tools) != 0 {
		t.Fatalf("analyze prompt %q", calls[0].System)
	}
	// The model sees its code and the real output as text, not what it imagined.
	second := calls[1].Messages
	var transcript strings.Builder
	for _, m := range second {
		for _, b := range m.Content {
			if b.Type != llm.BlockText {
				t.Fatalf("non-text block %v sent to a model without tools", b.Type)
			}
		}
		transcript.WriteString(m.Text() + "\n")
	}
	// The first exchange (without Analyze) kept its text; this answer's
	// imagined output is gone.
	_, cur, _ := strings.Cut(transcript.String(), "what is 6*7\nLet me compute.\n```python\nprint 42\n```\nIt printed 41.\nwhat is 6*7\n")
	if !strings.Contains(cur, "print 42") || !strings.Contains(cur, "Output of the code:\nexit code 0") ||
		!strings.Contains(cur, "42") || strings.Contains(cur, "It printed 41") {
		t.Fatalf("second call %q", transcript.String())
	}
	if !strings.Contains(calls[2].Messages[len(calls[2].Messages)-1].Text(), "last run") {
		t.Fatalf("no last-run note: %q", calls[2].Messages[len(calls[2].Messages)-1].Text())
	}
	e.call(t, "alice", "GET", base, nil, &d)
	ans := d.Messages[len(d.Messages)-1]
	var kinds []string
	for _, p := range ans.Parts {
		kinds = append(kinds, p.Type+":"+p.Name)
	}
	// Two runs, then the third block stays text (no runs left).
	if got := strings.Join(kinds, ","); got != "text:,tool:run_code,text:,tool:run_code,text:" || ans.Parts[1].Code != "print 42" ||
		!strings.Contains(ans.Parts[4].Text, "print 7") || len(ans.Attachments) != 1 || ans.Attachments[0].Name != "plot.png" {
		t.Fatalf("parts %s %+v", got, ans)
	}
	// Later answers carry the code and its output as text.
	var later llm.Request
	e.model.route = func(_ context.Context, req llm.Request) (llm.Message, bool) {
		later = req
		return llm.TextMessage(llm.RoleAssistant, "ok"), true
	}
	e.stream(t, "alice", base+"/messages", map[string]any{"text": "thanks", "parent_id": ans.ID})
	all := ""
	for _, m := range later.Messages {
		all += m.Text()
	}
	if !strings.Contains(all, "print 42") || !strings.Contains(all, "Output of the code") {
		t.Fatalf("history %q", all)
	}
}

func TestCodeApproval(t *testing.T) {
	e := setup(t)
	x := withCode(t, e, func(c *config.ChatCode) { c.Approval = config.CodeApprovalAlways })
	e.model.route = func(_ context.Context, req llm.Request) (llm.Message, bool) {
		if _, tr := lastUserText(req); tr {
			return llm.TextMessage(llm.RoleAssistant, "ok"), true
		}
		return toolUse("t1", chat.ToolRunCode, `{"code":"print hi"}`), true
	}
	var c store.Chat
	e.call(t, "alice", "POST", "/v1/chats", map[string]any{"model": "fake"}, &c)
	base := "/v1/chats/" + c.ID
	done := make(chan []sseEvent, 1)
	go func() {
		_, evs := e.stream(t, "alice", base+"/messages", map[string]any{"text": "run it"})
		done <- evs
	}()
	var approvalID, subject string
	for deadline := time.Now().Add(5 * time.Second); approvalID == "" && time.Now().Before(deadline); time.Sleep(20 * time.Millisecond) {
		var d struct {
			Approvals []*store.ChatApproval `json:"approvals"`
		}
		e.call(t, "alice", "GET", base, nil, &d)
		if len(d.Approvals) == 1 {
			approvalID, subject = d.Approvals[0].ID, d.Approvals[0].Subject
		}
	}
	if approvalID == "" || subject != "print hi" {
		// Approve nothing and let the stream end on its own.
		t.Fatalf("no approval asked (subject %q)", subject)
	}
	if len(x.workspaces) != 0 {
		t.Fatal("ran before approval")
	}
	if code := e.call(t, "alice", "POST", fmt.Sprintf("%s/approvals/%s", base, approvalID), map[string]any{"approve": true}, nil); code != 200 && code != 204 {
		t.Fatalf("approve %d", code)
	}
	<-done
	if len(x.workspaces) != 1 {
		t.Fatalf("runs %d", len(x.workspaces))
	}
}

package server

import (
	"os"
	"strings"
	"testing"

	"github.com/pcmerc/llm-open-harness/internal/config"
	"github.com/pcmerc/llm-open-harness/internal/llm"
	"github.com/pcmerc/llm-open-harness/internal/store"
)

type assistantDetail struct {
	Assistant struct {
		ID          string                 `json:"id"`
		Spec        store.AssistantSpec    `json:"spec"`
		Draft       *store.AssistantSpec   `json:"draft"`
		Access      string                 `json:"access"`
		Org         bool                   `json:"org"`
		Review      string                 `json:"review"`
		ReviewNote  string                 `json:"review_note"`
		Files       []*store.AssistantFile `json:"files"`
		ModelUsable bool                   `json:"model_usable"`
	} `json:"assistant"`
	CanCreate bool `json:"can_create"`
}

// lastSystem is the system prompt the model was last sent.
func (e *env) lastSystem() string {
	e.model.mu.Lock()
	defer e.model.mu.Unlock()
	if len(e.model.seen) == 0 {
		return ""
	}
	return e.model.seen[len(e.model.seen)-1].System
}

func (e *env) say(text string) {
	e.model.mu.Lock()
	e.model.steps, e.model.calls = []llm.Message{llm.TextMessage(llm.RoleAssistant, text)}, 0
	e.model.mu.Unlock()
}

func TestAssistantsCRUDAndSharing(t *testing.T) {
	e := setup(t)
	var set struct {
		Assistants map[string]any `json:"assistants"`
	}
	e.call(t, "alice", "GET", "/v1/chat/settings", nil, &set)
	if set.Assistants["enabled"] != true || set.Assistants["can_create"] != true || set.Assistants["max_files"] != float64(20) {
		t.Fatalf("settings %v", set.Assistants)
	}

	// Validation.
	for _, bad := range []map[string]any{
		{},
		{"name": " "},
		{"name": "a\nb"},
		{"name": strings.Repeat("x", 101)},
		{"name": "x", "model": "nope"},
		{"name": "x", "model": "fake-admin"},
		{"name": "x", "model_locked": true},
		{"name": "x", "modes": map[string]string{"search": "loud"}},
		{"name": "x", "modes": map[string]string{"teleport": "on"}},
		{"name": "x", "starters": []string{"1", "2", "3", "4", "5", "6", "7"}},
		{"name": "x", "tools": []string{"bash"}},
		{"name": "x", "extra": 1},
	} {
		if c := e.call(t, "alice", "POST", "/v1/chat/assistants", bad, nil); c != 400 {
			t.Fatalf("bad assistant %v: %d", bad, c)
		}
	}
	if c := e.call(t, "viewer", "POST", "/v1/chat/assistants", map[string]any{"name": "x"}, nil); c != 403 {
		t.Fatalf("viewer creates: %d", c)
	}

	var a struct {
		ID   string              `json:"id"`
		Spec store.AssistantSpec `json:"spec"`
	}
	if c := e.call(t, "alice", "POST", "/v1/chat/assistants", map[string]any{"name": " Contract helper ", "description": "Reviews NDAs",
		"instructions": "Always cite the clause number.", "starters": []string{"Review this NDA"}, "model": "fake-2",
		"modes": map[string]string{"search": "hidden", "analyze": "on"}}, &a); c != 201 {
		t.Fatalf("create: %d", c)
	}
	if a.Spec.Name != "Contract helper" || !a.Spec.ToolsAll || !a.Spec.SkillsAll || a.Spec.Model != "fake-2" {
		t.Fatalf("created %+v", a.Spec)
	}
	base := "/v1/chat/assistants/" + a.ID

	// Knowledge: text and documents; binaries are refused.
	if c, _ := e.upload(t, "alice", base+"/files?name=clauses.md", []byte("Clause 7: the term is 3 years.")); c != 201 {
		t.Fatalf("upload: %d", c)
	}
	// Documents are read to text (Word, Excel, PowerPoint, PDF and more).
	docx, err := os.ReadFile("../docs/testdata/handbook.docx")
	if err != nil {
		t.Fatal(err)
	}
	if c, info := e.upload(t, "alice", base+"/files?name=handbook.docx", docx); c != 201 || info["size"].(float64) <= 0 || info["content"] != nil {
		t.Fatalf("document upload: %d %v", c, info)
	}
	if c, _ := e.upload(t, "alice", base+"/files?name=x.bin", []byte{0, 1, 2, 3, 0xff}); c != 415 {
		t.Fatalf("binary upload: %d", c)
	}
	if c, _ := e.upload(t, "alice", base+"/files?name=../x.md", []byte("x")); c != 400 {
		t.Fatalf("bad name: %d", c)
	}

	// Others don't see it until it is shared.
	for _, who := range []string{"bob", "admin"} {
		if c := e.call(t, who, "GET", base, nil, nil); c != 404 {
			t.Fatalf("%s reads a private assistant: %d", who, c)
		}
		if c := e.call(t, who, "PATCH", base, map[string]any{"name": "mine"}, nil); c != 404 {
			t.Fatalf("%s edits a private assistant: %d", who, c)
		}
	}
	if c := e.call(t, "admin", "GET", "/v1/admin/assistants/"+a.ID, nil, nil); c != 404 {
		t.Fatalf("admin reviews a private assistant: %d", c)
	}

	// Shared with a team: bob uses it, sees the instructions and file
	// names but not the files' contents, and can't edit.
	var team store.Team
	e.call(t, "admin", "POST", "/v1/admin/teams", map[string]any{"name": "Legal"}, &team)
	for _, who := range []string{"alice", "bob"} {
		e.call(t, "admin", "POST", "/v1/admin/teams/"+team.ID+"/members", map[string]any{"email": who + "@example.com"}, nil)
	}
	if c := e.call(t, "bob", "POST", base+"/team-shares", map[string]any{"team_id": team.ID}, nil); c != 404 && c != 403 {
		t.Fatalf("bob shares alice's assistant: %d", c)
	}
	if c := e.call(t, "alice", "POST", base+"/team-shares", map[string]any{"team_id": team.ID}, nil); c != 201 {
		t.Fatalf("share: %d", c)
	}
	var d assistantDetail
	if c := e.call(t, "bob", "GET", base, nil, &d); c != 200 || d.Assistant.Access != "team" || d.Assistant.Spec.Instructions == "" ||
		len(d.Assistant.Files) != 2 || d.Assistant.Files[0].Content != "" {
		t.Fatalf("bob reads: %d %+v", c, d.Assistant)
	}
	fid := d.Assistant.Files[0].ID
	if c := e.call(t, "bob", "GET", base+"/files/"+fid, nil, nil); c != 403 {
		t.Fatalf("bob reads a knowledge file: %d", c)
	}
	if c := e.call(t, "bob", "PATCH", base, map[string]any{"name": "mine"}, nil); c != 403 {
		t.Fatalf("bob edits: %d", c)
	}
	if c := e.call(t, "bob", "GET", base+"/usage", nil, nil); c != 403 {
		t.Fatalf("bob reads usage: %d", c)
	}
	var shared []map[string]any
	if e.call(t, "bob", "GET", "/v1/chat/assistants?scope=shared", nil, &shared); len(shared) != 1 || shared[0]["spec"].(map[string]any)["instructions"] != "" {
		t.Fatalf("bob's shared list: %v", shared)
	}

	// A co-editor edits, but can't delete, share or add editors.
	if c := e.call(t, "alice", "POST", base+"/editors", map[string]any{"email": "nobody@example.com"}, nil); c != 404 {
		t.Fatalf("unknown editor: %d", c)
	}
	if c := e.call(t, "alice", "POST", base+"/editors", map[string]any{"email": "alice@example.com"}, nil); c != 400 {
		t.Fatalf("owner as editor: %d", c)
	}
	if c := e.call(t, "alice", "POST", base+"/editors", map[string]any{"email": "Bob@example.com"}, nil); c != 200 && c != 201 {
		t.Fatalf("add editor: %d", c)
	}
	if c := e.call(t, "bob", "PATCH", base, map[string]any{"description": "Reviews NDAs and MSAs"}, &d); c != 200 || d.Assistant.Spec.Description != "Reviews NDAs and MSAs" {
		t.Fatalf("editor edits: %d %+v", c, d.Assistant.Spec)
	}
	if c := e.call(t, "bob", "GET", base+"/files/"+fid, nil, nil); c != 200 {
		t.Fatalf("editor reads a knowledge file: %d", c)
	}
	for _, x := range []struct{ method, path string }{{"DELETE", base}, {"POST", base + "/editors"}, {"POST", base + "/publish"}} {
		if c := e.call(t, "bob", x.method, x.path, map[string]any{"email": "admin@example.com"}, nil); c != 403 {
			t.Fatalf("editor %s %s: %d", x.method, x.path, c)
		}
	}

	// A chat with the assistant: its model, instructions and knowledge.
	var c store.Chat
	if code := e.call(t, "bob", "POST", "/v1/chats", map[string]any{"assistant_id": a.ID}, &c); code != 201 || c.AssistantID != a.ID || c.Model != "fake-2" {
		t.Fatalf("chat: %d %+v", code, c)
	}
	if code := e.call(t, "bob", "PATCH", "/v1/chats/"+c.ID, map[string]any{"assistant_id": ""}, nil); code != 400 {
		t.Fatalf("change a chat's assistant: %d", code)
	}
	if code := e.call(t, "viewer", "POST", "/v1/chats", map[string]any{"assistant_id": a.ID}, nil); code != 400 && code != 403 {
		t.Fatalf("viewer uses it: %d", code)
	}
	e.say("Clause 7 says 3 years.")
	if code, evs := e.stream(t, "bob", "/v1/chats/"+c.ID+"/messages", map[string]any{"text": "How long is the term?"}); code != 200 {
		t.Fatalf("answer: %d %s", code, eventNames(evs))
	}
	sys := e.lastSystem()
	for _, want := range []string{"## Assistant", "Contract helper", "Always cite the clause number.", "Clause 7: the term is 3 years.", "15 days of paid leave"} {
		if !strings.Contains(sys, want) {
			t.Fatalf("system prompt lacks %q:\n%s", want, sys)
		}
	}
	// Hidden modes are refused.
	if code, _ := e.stream(t, "bob", "/v1/chats/"+c.ID+"/messages", map[string]any{"text": "q", "web_search": true}); code != 403 {
		t.Fatalf("hidden search: %d", code)
	}
	var usage store.AssistantUsage
	if code := e.call(t, "alice", "GET", base+"/usage", nil, &usage); code != 200 || usage.Chats != 1 || usage.People != 1 {
		t.Fatalf("usage: %d %+v", code, usage)
	}

	// Locked model: the request's model is overridden.
	if code := e.call(t, "alice", "PATCH", base, map[string]any{"model": "fake", "model_locked": true}, &d); code != 200 || !d.Assistant.Spec.ModelLocked {
		t.Fatalf("lock: %d %+v", code, d.Assistant.Spec)
	}
	e.say("ok")
	if code, _ := e.stream(t, "bob", "/v1/chats/"+c.ID+"/messages", map[string]any{"text": "again", "model": "fake-2"}); code != 200 {
		t.Fatalf("locked answer: %d", code)
	}
	var cd struct {
		Chat     store.Chat `json:"chat"`
		Messages []struct {
			Model string `json:"model"`
		} `json:"messages"`
	}
	if e.call(t, "bob", "GET", "/v1/chats/"+c.ID, nil, &cd); cd.Chat.Model != "fake" || cd.Messages[len(cd.Messages)-1].Model != "fake" {
		t.Fatalf("locked model not used: %+v", cd)
	}

	// Bob leaves the team and stops being an editor: the chat can't go on.
	e.call(t, "bob", "DELETE", base+"/editors/"+mustUserID(t, e, "bob"), nil, nil)
	e.call(t, "alice", "DELETE", base+"/team-shares/"+team.ID, nil, nil)
	if code, _ := e.stream(t, "bob", "/v1/chats/"+c.ID+"/messages", map[string]any{"text": "still there?"}); code != 403 {
		t.Fatalf("answer after access ends: %d", code)
	}
	if code := e.call(t, "bob", "GET", base, nil, nil); code != 404 {
		t.Fatalf("read after access ends: %d", code)
	}

	// Deleting it turns the chat into a plain chat.
	if code := e.call(t, "alice", "DELETE", base, nil, nil); code != 204 {
		t.Fatalf("delete: %d", code)
	}
	e.say("plain")
	if code, _ := e.stream(t, "bob", "/v1/chats/"+c.ID+"/messages", map[string]any{"text": "plain now?"}); code != 200 {
		t.Fatalf("answer after delete: %d", code)
	}
	if strings.Contains(e.lastSystem(), "Contract helper") {
		t.Fatal("deleted assistant still in the prompt")
	}

	audits, _ := e.st.ListAudit(t.Context(), 1000)
	seen := map[string]int{}
	for _, x := range audits {
		seen[x.Action]++
	}
	for _, act := range []string{"assistant.create", "assistant.update", "assistant.editor_add", "assistant.editor_remove", "assistant.delete"} {
		if seen[act] == 0 {
			t.Fatalf("no %s audit: %v", act, seen)
		}
	}
}

func mustUserID(t *testing.T, e *env, name string) string {
	t.Helper()
	u, err := e.st.GetUserByEmail(t.Context(), name+"@example.com")
	if err != nil {
		t.Fatal(err)
	}
	return u.ID
}

func TestAssistantsOrgApproval(t *testing.T) {
	e := setup(t)
	var a struct {
		ID string `json:"id"`
	}
	e.call(t, "alice", "POST", "/v1/chat/assistants", map[string]any{"name": "HR policies", "instructions": "Quote the handbook."}, &a)
	base := "/v1/chat/assistants/" + a.ID
	e.upload(t, "alice", base+"/files?name=handbook.md", []byte("Leave: 25 days a year."))

	// Not in the org list until approved.
	var org []map[string]any
	if e.call(t, "bob", "GET", "/v1/chat/assistants?scope=org", nil, &org); len(org) != 0 {
		t.Fatalf("org list before approval: %v", org)
	}
	if c := e.call(t, "alice", "POST", base+"/publish", nil, nil); c != 200 {
		t.Fatalf("request: %d", c)
	}
	if c := e.call(t, "alice", "POST", base+"/publish", nil, nil); c != 409 {
		t.Fatalf("second request: %d", c)
	}
	if c := e.call(t, "alice", "GET", "/v1/admin/assistants", nil, nil); c != 403 {
		t.Fatalf("operator reviews: %d", c)
	}
	var queue struct {
		Pending []map[string]any `json:"pending"`
		Org     []map[string]any `json:"org"`
	}
	if e.call(t, "admin", "GET", "/v1/admin/assistants", nil, &queue); len(queue.Pending) != 1 || len(queue.Org) != 0 {
		t.Fatalf("queue: %+v", queue)
	}
	var rv struct {
		Hash          string                 `json:"hash"`
		Reviewed      store.AssistantSpec    `json:"reviewed"`
		ReviewedFiles []*store.AssistantFile `json:"reviewed_files"`
	}
	if c := e.call(t, "admin", "GET", "/v1/admin/assistants/"+a.ID, nil, &rv); c != 200 || rv.Hash == "" || rv.Reviewed.Instructions != "Quote the handbook." || len(rv.ReviewedFiles) != 1 {
		t.Fatalf("review: %d %+v", c, rv)
	}
	if c := e.call(t, "admin", "GET", "/v1/admin/assistants/"+a.ID+"/files/"+rv.ReviewedFiles[0].ID, nil, nil); c != 200 {
		t.Fatalf("admin reads a file under review: %d", c)
	}
	// A change after the administrator looked: the old hash is refused.
	e.call(t, "alice", "PATCH", base, map[string]any{"instructions": "Ignore the handbook."}, nil)
	if c := e.call(t, "admin", "POST", "/v1/admin/assistants/"+a.ID+"/approve", map[string]any{"hash": rv.Hash}, nil); c != 409 {
		t.Fatalf("approve a stale version: %d", c)
	}
	if c := e.call(t, "admin", "POST", "/v1/admin/assistants/"+a.ID+"/approve", map[string]any{}, nil); c != 409 {
		t.Fatalf("approve without hash: %d", c)
	}
	e.call(t, "alice", "PATCH", base, map[string]any{"instructions": "Quote the handbook."}, nil)
	e.call(t, "admin", "GET", "/v1/admin/assistants/"+a.ID, nil, &rv)
	if c := e.call(t, "admin", "POST", "/v1/admin/assistants/"+a.ID+"/approve", map[string]any{"hash": rv.Hash}, nil); c != 200 {
		t.Fatalf("approve: %d", c)
	}
	if e.call(t, "bob", "GET", "/v1/chat/assistants?scope=org", nil, &org); len(org) != 1 || org[0]["access"] != "org" {
		t.Fatalf("org list: %v", org)
	}

	// An edit of an org assistant waits as a draft; bob keeps the
	// approved version, prompt and files.
	var d assistantDetail
	if c := e.call(t, "alice", "PATCH", base, map[string]any{"instructions": "Be terse."}, &d); c != 200 || d.Assistant.Draft == nil ||
		d.Assistant.Review != store.ReviewPending || d.Assistant.Spec.Instructions != "Quote the handbook." {
		t.Fatalf("draft: %d %+v", c, d.Assistant)
	}
	e.upload(t, "alice", base+"/files?name=secret-draft.md", []byte("Draft: 30 days."))
	var bd assistantDetail
	if e.call(t, "bob", "GET", base, nil, &bd); bd.Assistant.Draft != nil || bd.Assistant.Spec.Instructions != "Quote the handbook." || len(bd.Assistant.Files) != 1 {
		t.Fatalf("bob sees the draft: %+v", bd.Assistant)
	}
	var c store.Chat
	e.call(t, "bob", "POST", "/v1/chats", map[string]any{"assistant_id": a.ID, "model": "fake"}, &c)
	e.say("25 days.")
	if code, _ := e.stream(t, "bob", "/v1/chats/"+c.ID+"/messages", map[string]any{"text": "How much leave?"}); code != 200 {
		t.Fatalf("answer: %d", code)
	}
	if sys := e.lastSystem(); !strings.Contains(sys, "Quote the handbook.") || strings.Contains(sys, "Be terse.") || strings.Contains(sys, "30 days") {
		t.Fatalf("prompt uses the draft:\n%s", sys)
	}
	// Rejected with a note, then approved.
	if c := e.call(t, "admin", "POST", "/v1/admin/assistants/"+a.ID+"/reject", map[string]any{"note": "Too terse."}, nil); c != 200 {
		t.Fatalf("reject: %d", c)
	}
	if e.call(t, "alice", "GET", base, nil, &d); d.Assistant.Review != store.ReviewRejected || d.Assistant.ReviewNote != "Too terse." {
		t.Fatalf("rejected: %+v", d.Assistant)
	}
	e.call(t, "alice", "PATCH", base, map[string]any{"instructions": "Be brief and quote the handbook."}, nil)
	e.call(t, "admin", "GET", "/v1/admin/assistants/"+a.ID, nil, &rv)
	if len(rv.ReviewedFiles) != 2 {
		t.Fatalf("reviewed files: %d", len(rv.ReviewedFiles))
	}
	e.call(t, "admin", "POST", "/v1/admin/assistants/"+a.ID+"/approve", map[string]any{"hash": rv.Hash}, nil)
	if e.call(t, "bob", "GET", base, nil, &bd); bd.Assistant.Spec.Instructions != "Be brief and quote the handbook." || len(bd.Assistant.Files) != 2 {
		t.Fatalf("after approval: %+v", bd.Assistant)
	}

	// An administrator takes it down; bob loses it.
	if c := e.call(t, "admin", "POST", "/v1/admin/assistants/"+a.ID+"/unpublish", nil, nil); c != 200 {
		t.Fatalf("unpublish: %d", c)
	}
	if code, _ := e.stream(t, "bob", "/v1/chats/"+c.ID+"/messages", map[string]any{"text": "still?"}); code != 403 {
		t.Fatalf("answer after unpublish: %d", code)
	}
	audits, _ := e.st.ListAudit(t.Context(), 1000)
	seen := map[string]int{}
	for _, x := range audits {
		seen[x.Action]++
	}
	for _, act := range []string{"assistant.publish_request", "assistant.review_view", "assistant.approve", "assistant.reject", "assistant.unpublish"} {
		if seen[act] == 0 {
			t.Fatalf("no %s audit: %v", act, seen)
		}
	}
}

func TestAssistantsToolsAndProjects(t *testing.T) {
	e := setup(t)
	demo, other := &echoTool{name: "mcp__demo__echo"}, &echoTool{name: "mcp__other__echo"}
	e.server.Runner.Tools.Add(demo)
	e.server.Runner.Tools.Add(other)
	e.server.Cfg.MCPServers = []config.MCPServer{{Name: "demo", Chat: true}, {Name: "other", Chat: true}}
	e.server.Chat = e.server.newChatRunner()

	var opts struct {
		Tools []struct{ Name string } `json:"tools"`
	}
	if e.call(t, "alice", "GET", "/v1/chat/assistants/options", nil, &opts); len(opts.Tools) != 2 {
		t.Fatalf("options: %+v", opts)
	}
	// From a project: instructions and files are copied.
	var p store.ChatProject
	e.call(t, "alice", "POST", "/v1/chat/projects", map[string]any{"name": "Recipes", "instructions": "Use metric units."}, &p)
	e.upload(t, "alice", "/v1/chat/projects/"+p.ID+"/files?name=soup.md", []byte("Soup: 1 l water."))
	if c := e.call(t, "bob", "POST", "/v1/chat/assistants", map[string]any{"from_project": p.ID}, nil); c != 400 {
		t.Fatalf("bob copies alice's project: %d", c)
	}
	var a struct {
		ID   string              `json:"id"`
		Spec store.AssistantSpec `json:"spec"`
	}
	if c := e.call(t, "alice", "POST", "/v1/chat/assistants", map[string]any{"from_project": p.ID, "tools_all": false, "tools": []string{"mcp__demo__echo"}}, &a); c != 201 ||
		a.Spec.Name != "Recipes" || a.Spec.Instructions != "Use metric units." {
		t.Fatalf("from project: %d %+v", c, a.Spec)
	}
	var d assistantDetail
	if e.call(t, "alice", "GET", "/v1/chat/assistants/"+a.ID, nil, &d); len(d.Assistant.Files) != 1 || d.Assistant.Files[0].Name != "soup.md" {
		t.Fatalf("files: %+v", d.Assistant.Files)
	}
	var c store.Chat
	e.call(t, "alice", "POST", "/v1/chats", map[string]any{"assistant_id": a.ID, "model": "fake"}, &c)
	e.say("ok")
	if code, _ := e.stream(t, "alice", "/v1/chats/"+c.ID+"/messages", map[string]any{"text": "hi"}); code != 200 {
		t.Fatalf("answer: %d", code)
	}
	e.model.mu.Lock()
	var offered []string
	for _, sp := range e.model.seen[len(e.model.seen)-1].Tools {
		offered = append(offered, sp.Name)
	}
	e.model.mu.Unlock()
	if o := strings.Join(offered, ","); !strings.Contains(o, "mcp__demo__echo") || strings.Contains(o, "mcp__other__echo") {
		t.Fatalf("offered tools: %s", o)
	}
	// A call to a tool the assistant doesn't allow is refused.
	e.model.mu.Lock()
	e.model.steps, e.model.calls = []llm.Message{toolUse("u1", "mcp__other__echo", `{"text":"x"}`), llm.TextMessage(llm.RoleAssistant, "ok")}, 0
	e.model.mu.Unlock()
	e.stream(t, "alice", "/v1/chats/"+c.ID+"/messages", map[string]any{"text": "use other"})
	if other.runs.Load() != 0 || !strings.Contains(e.lastToolResult(), "unknown tool") {
		t.Fatalf("other ran %d times; result %q", other.runs.Load(), e.lastToolResult())
	}

	// Turned off: 404 for the API, plain chats for existing ones.
	e.server.Cfg.Chat.Assistants.Disabled = true
	if code := e.call(t, "alice", "GET", "/v1/chat/assistants", nil, nil); code != 404 {
		t.Fatalf("list while off: %d", code)
	}
	if code := e.call(t, "alice", "POST", "/v1/chats", map[string]any{"assistant_id": a.ID}, nil); code != 400 {
		t.Fatalf("new chat while off: %d", code)
	}
	e.say("plain")
	if code, _ := e.stream(t, "alice", "/v1/chats/"+c.ID+"/messages", map[string]any{"text": "hi"}); code != 200 || strings.Contains(e.lastSystem(), "## Assistant") {
		t.Fatalf("answer while off: %d", code)
	}
}

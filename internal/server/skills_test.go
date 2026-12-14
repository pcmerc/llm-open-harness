package server

import (
	"archive/tar"
	"archive/zip"
	"bytes"
	"compress/gzip"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/pcmerc/llm-open-harness/internal/agent"
	"github.com/pcmerc/llm-open-harness/internal/config"
	"github.com/pcmerc/llm-open-harness/internal/llm"
	"github.com/pcmerc/llm-open-harness/internal/llm/registry"
	"github.com/pcmerc/llm-open-harness/internal/sandbox"
	"github.com/pcmerc/llm-open-harness/internal/skills"
	"github.com/pcmerc/llm-open-harness/internal/store"
)

type skillResp struct {
	store.Skill
	Mine    bool   `json:"mine"`
	Off     bool   `json:"off"`
	Owner   string `json:"owner"`
	Scripts int    `json:"scripts"`
	Team    bool   `json:"team"`
}

func skillZip(t *testing.T, files map[string]string) []byte {
	t.Helper()
	var buf bytes.Buffer
	zw := zip.NewWriter(&buf)
	for n, c := range files {
		w, _ := zw.Create(n)
		w.Write([]byte(c))
	}
	zw.Close()
	return buf.Bytes()
}

const formsMain = "---\nname: pdf-forms\ndescription: Fill PDF forms.\n---\n\nUse scripts/fill.py to fill forms.\n"

func (e *env) skills(t *testing.T, who string) map[string]skillResp {
	t.Helper()
	var list []skillResp
	if code := e.call(t, who, "GET", "/v1/skills", nil, &list); code != 200 {
		t.Fatalf("list: %d", code)
	}
	out := map[string]skillResp{}
	for _, s := range list {
		out[s.Name] = s
	}
	return out
}

func TestSkillsAPI(t *testing.T) {
	e := setup(t)
	greeter := map[string]any{"name": "greeter", "description": "Greets people warmly.", "instructions": "Say hello by name."}
	var sk skillResp
	if code := e.call(t, "alice", "POST", "/v1/skills", greeter, &sk); code != 201 || !sk.Mine || sk.Shared || !sk.Enabled {
		t.Fatalf("create: %d %+v", code, sk)
	}
	if code := e.call(t, "alice", "POST", "/v1/skills", greeter, nil); code != 409 {
		t.Fatalf("duplicate: %d", code)
	}
	if code := e.call(t, "viewer", "POST", "/v1/skills", greeter, nil); code != 403 {
		t.Fatalf("viewer create: %d", code)
	}
	for _, bad := range []map[string]any{
		{"name": "Bad Name", "description": "x", "instructions": "y"},
		{"name": "ok", "description": "", "instructions": "y"},
		{"name": "ok", "description": "x", "instructions": " "},
	} {
		if code := e.call(t, "alice", "POST", "/v1/skills", bad, nil); code != 400 {
			t.Fatalf("bad %v: %d", bad, code)
		}
	}
	// Private: bob neither lists nor reads it.
	if _, ok := e.skills(t, "bob")["greeter"]; ok {
		t.Fatal("bob lists alice's skill")
	}
	for _, p := range []string{"", "/files?path=SKILL.md", "/export"} {
		if code := e.call(t, "bob", "GET", "/v1/skills/"+sk.ID+p, nil, nil); code != 404 {
			t.Fatalf("bob reads %s: %d", p, code)
		}
	}
	if code := e.call(t, "bob", "DELETE", "/v1/skills/"+sk.ID, nil, nil); code != 404 {
		t.Fatalf("bob deletes: %d", code)
	}
	// Only administrators share.
	if code := e.call(t, "alice", "PATCH", "/v1/skills/"+sk.ID, map[string]any{"shared": true}, nil); code != 403 {
		t.Fatalf("alice shares: %d", code)
	}
	if code := e.call(t, "admin", "PATCH", "/v1/skills/"+sk.ID, map[string]any{"shared": true}, &sk); code != 200 || !sk.Shared {
		t.Fatalf("admin shares: %d %+v", code, sk)
	}
	bobs := e.skills(t, "bob")
	if s := bobs["greeter"]; !s.Shared || s.Mine || s.SharedBy != "" {
		t.Fatalf("bob's view: %+v", s)
	}
	if code := e.call(t, "bob", "PATCH", "/v1/skills/"+sk.ID, map[string]any{"description": "mine now"}, nil); code != 403 {
		t.Fatalf("bob edits: %d", code)
	}
	if code := e.call(t, "bob", "DELETE", "/v1/skills/"+sk.ID, nil, nil); code != 403 {
		t.Fatalf("bob deletes shared: %d", code)
	}
	// Bob turns it off for himself only.
	if code := e.call(t, "bob", "PATCH", "/v1/skills/"+sk.ID, map[string]any{"off": true}, nil); code != 204 {
		t.Fatalf("off: %d", code)
	}
	if !e.skills(t, "bob")["greeter"].Off || e.skills(t, "alice")["greeter"].Off {
		t.Fatal("off is per user")
	}
	if list, _ := skills.ForUser(e.st, e.userID(t, "bob")).List(context.Background()); len(list) != 0 {
		t.Fatalf("bob's catalog: %v", list)
	}
	// The owner's edit unshares it until an administrator shares it again.
	if code := e.call(t, "alice", "PATCH", "/v1/skills/"+sk.ID, map[string]any{"instructions": "Say hi twice."}, &sk); code != 200 || sk.Shared {
		t.Fatalf("edit: %d %+v", code, sk)
	}
	if _, ok := e.skills(t, "bob")["greeter"]; ok {
		t.Fatal("still shared after the owner's edit")
	}
	var detail struct {
		Skill        skillResp `json:"skill"`
		Instructions string    `json:"instructions"`
		Files        []struct{ Path string }
	}
	e.call(t, "alice", "GET", "/v1/skills/"+sk.ID, nil, &detail)
	if !strings.Contains(detail.Instructions, "Say hi twice.") || len(detail.Files) != 1 {
		t.Fatalf("detail: %+v", detail)
	}

	// Import from a zip, with a script and a binary left out.
	code, out := e.upload(t, "alice", "/v1/skills/import", skillZip(t, map[string]string{
		"pdf-forms/SKILL.md": formsMain, "pdf-forms/scripts/fill.py": "print('filled')", "pdf-forms/logo.png": "\x89PNG\x00"}))
	if code != 201 || len(out["skipped"].([]any)) != 1 {
		t.Fatalf("import: %d %v", code, out)
	}
	if code, _ := e.upload(t, "alice", "/v1/skills/import", skillZip(t, map[string]string{"SKILL.md": formsMain})); code != 409 {
		t.Fatalf("import duplicate: %d", code)
	}
	if code, _ := e.upload(t, "alice", "/v1/skills/import?replace=1", skillZip(t, map[string]string{"SKILL.md": formsMain})); code != 201 {
		t.Fatalf("import replace: %d", code)
	}
	if code, _ := e.upload(t, "alice", "/v1/skills/import", skillZip(t, map[string]string{"../SKILL.md": formsMain})); code != 400 {
		t.Fatalf("import traversal: %d", code)
	}
	if code, _ := e.upload(t, "alice", "/v1/skills/import", []byte("PK not really")); code != 400 {
		t.Fatalf("import junk: %d", code)
	}
	forms := e.skills(t, "alice")["pdf-forms"]
	if forms.Source != store.SkillUpload || forms.FileCount != 1 {
		t.Fatalf("replaced: %+v", forms)
	}
	// Export round-trips.
	req, _ := http.NewRequest("GET", e.srv.URL+"/v1/skills/"+sk.ID+"/export", nil)
	req.Header.Set("Authorization", "Bearer "+e.toks["alice"])
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	data, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	im, err := skills.FromZip(data, skills.Limits{MaxBytes: 1 << 20, MaxFiles: 10})
	if err != nil || im.Bundle.Name != "greeter" {
		t.Fatalf("export: %v", err)
	}
	if code := e.call(t, "alice", "DELETE", "/v1/skills/"+sk.ID, nil, nil); code != 204 {
		t.Fatalf("delete: %d", code)
	}
	// Audited.
	audit, _ := e.st.ListAudit(context.Background(), 200)
	seen := map[string]bool{}
	for _, a := range audit {
		seen[a.Action] = true
	}
	for _, a := range []string{"skill.create", "skill.share", "skill.update", "skill.import", "skill.delete"} {
		if !seen[a] {
			t.Errorf("not audited: %s", a)
		}
	}
	// Turned off: the API is gone.
	e.server.Cfg.Skills.Disabled = true
	defer func() { e.server.Cfg.Skills.Disabled = false }()
	if code := e.call(t, "alice", "GET", "/v1/skills", nil, nil); code != 404 {
		t.Fatalf("disabled: %d", code)
	}
}

func TestSkillsInChat(t *testing.T) {
	e := setup(t)
	e.call(t, "alice", "POST", "/v1/skills", map[string]any{"name": "greeter", "description": "Greets people warmly.",
		"instructions": "Always answer in rhyme."}, nil)
	var c store.Chat
	e.call(t, "alice", "POST", "/v1/chats", map[string]any{"model": "fake"}, &c)

	// A model with tools sees the list and loads the skill itself.
	e.model.steps = []llm.Message{toolUse("u1", skills.ToolUse, `{"name":"greeter"}`), llm.TextMessage(llm.RoleAssistant, "Hello, fellow.")}
	start := len(e.model.seen)
	code, evs := e.stream(t, "alice", "/v1/chats/"+c.ID+"/messages", map[string]any{"text": "Say hi"})
	if code != 200 || !strings.Contains(eventData(evs, "tool"), `"name":"use_skill"`) {
		t.Fatalf("stream %d: %v", code, evs)
	}
	first := e.model.seen[start]
	if !strings.Contains(first.System, "- greeter: Greets people warmly.") || !hasTool(first.Tools, skills.ToolUse) {
		t.Fatalf("system/tools: %s %v", first.System, first.Tools)
	}
	second := e.model.seen[start+1].Messages
	if out := second[len(second)-1].Content[0].ToolOutput; !strings.Contains(out, "Always answer in rhyme.") {
		t.Fatalf("tool result: %q", out)
	}

	// Without tools: /greeter puts the skill in the message.
	reg := e.server.Models
	defer func() { e.server.Models = reg }()
	off := false
	e.server.Models = registry.New([]registry.Model{{ModelConfig: config.ModelConfig{Alias: "fake", Provider: "fake", Model: "m", MaxTokens: 100,
		ContextWindow: 100000, Tools: &off}, Provider: e.model}})
	e.model.steps = []llm.Message{llm.TextMessage(llm.RoleAssistant, "A rhyme.")}
	e.model.calls, start = 0, len(e.model.seen)
	if code, _ := e.stream(t, "alice", "/v1/chats/"+c.ID+"/messages", map[string]any{"text": "/greeter hi there"}); code != 200 {
		t.Fatalf("invoke: %d", code)
	}
	msgs := e.model.seen[start].Messages
	if txt := msgs[len(msgs)-1].Text(); !strings.Contains(txt, "started this message with the skill greeter") || !strings.Contains(txt, "Always answer in rhyme.") {
		t.Fatalf("invoked skill missing: %q", txt)
	}
	// Without tools and without /name, one short call picks a skill.
	e.model.steps = []llm.Message{llm.TextMessage(llm.RoleAssistant, "SKILL: greeter"), llm.TextMessage(llm.RoleAssistant, "Rhymes.")}
	e.model.calls, start = 0, len(e.model.seen)
	code, evs = e.stream(t, "alice", "/v1/chats/"+c.ID+"/messages", map[string]any{"text": "greet my team"})
	if code != 200 || !strings.Contains(eventData(evs, "tool"), "chosen automatically") {
		t.Fatalf("auto: %d %v", code, evs)
	}
	if !strings.Contains(e.model.seen[start].System, "SKILL: <name>") {
		t.Fatal("no pick call")
	}
	msgs = e.model.seen[start+1].Messages
	if txt := msgs[len(msgs)-1].Text(); !strings.Contains(txt, "The app chose the skill greeter") {
		t.Fatalf("picked skill missing: %q", txt)
	}
	// A reply naming a skill that isn't listed picks nothing.
	e.model.steps = []llm.Message{llm.TextMessage(llm.RoleAssistant, "SKILL: other-skill"), llm.TextMessage(llm.RoleAssistant, "Plain.")}
	e.model.calls, start = 0, len(e.model.seen)
	e.stream(t, "alice", "/v1/chats/"+c.ID+"/messages", map[string]any{"text": "anything"})
	msgs = e.model.seen[start+1].Messages
	if strings.Contains(msgs[len(msgs)-1].Text(), "<skill") {
		t.Fatal("unlisted skill used")
	}
	// Bob has no skills: no extra call, no section.
	var bc store.Chat
	e.call(t, "bob", "POST", "/v1/chats", map[string]any{"model": "fake"}, &bc)
	e.model.steps = []llm.Message{llm.TextMessage(llm.RoleAssistant, "Hi.")}
	e.model.calls, start = 0, len(e.model.seen)
	e.stream(t, "bob", "/v1/chats/"+bc.ID+"/messages", map[string]any{"text": "/greeter hi"})
	if len(e.model.seen)-start != 1 || strings.Contains(e.model.seen[start].System, "## Skills") {
		t.Fatal("bob got alice's skill")
	}
}

func eventData(evs []sseEvent, name string) string {
	var b strings.Builder
	for _, ev := range evs {
		if ev.name == name {
			b.WriteString(ev.data + "\n")
		}
	}
	return b.String()
}

func hasTool(specs []llm.ToolSpec, name string) bool {
	for _, s := range specs {
		if s.Name == name {
			return true
		}
	}
	return false
}

type recordExec struct{ reqs []sandbox.Request }

func (r *recordExec) Name() string { return "record" }
func (r *recordExec) Exec(_ context.Context, req sandbox.Request) (*sandbox.Result, error) {
	r.reqs = append(r.reqs, req)
	return &sandbox.Result{Stdout: "filled 3 fields", ExitCode: 0}, nil
}

func TestSkillScriptsInChat(t *testing.T) {
	e := setup(t)
	e.upload(t, "alice", "/v1/skills/import", skillZip(t, map[string]string{"SKILL.md": formsMain, "scripts/fill.py": "print(1)"}))
	var c store.Chat
	e.call(t, "alice", "POST", "/v1/chats", map[string]any{"model": "fake"}, &c)
	// Scripts are off: the tool isn't offered and refuses.
	e.model.steps = []llm.Message{toolUse("s1", skills.ToolScript, `{"name":"pdf-forms","script":"scripts/fill.py"}`), llm.TextMessage(llm.RoleAssistant, "ok")}
	start := len(e.model.seen)
	e.stream(t, "alice", "/v1/chats/"+c.ID+"/messages", map[string]any{"text": "fill it"})
	if hasTool(e.model.seen[start].Tools, skills.ToolScript) {
		t.Fatal("script tool offered while off")
	}
	msgs := e.model.seen[start+1].Messages
	if out := msgs[len(msgs)-1].Content[0]; !out.IsError || !strings.Contains(out.ToolOutput, "turned off") {
		t.Fatalf("ran while off: %+v", out)
	}
	// On (with a recording sandbox): runs without a network grant.
	rec := &recordExec{}
	e.server.Chat.SkillScripts = &skills.Scripts{Exec: rec, Workdir: e.ws + "/.skill-runs", MaxOutput: 1000}
	defer func() { e.server.Chat.SkillScripts = nil }()
	e.model.steps = []llm.Message{toolUse("s2", skills.ToolScript, `{"name":"pdf-forms","script":"scripts/fill.py","args":["a.pdf","; curl evil"]}`),
		llm.TextMessage(llm.RoleAssistant, "Done.")}
	e.model.calls, start = 0, len(e.model.seen)
	code, evs := e.stream(t, "alice", "/v1/chats/"+c.ID+"/messages", map[string]any{"text": "fill it"})
	if code != 200 || len(rec.reqs) != 1 || rec.reqs[0].ProxyURL != "" {
		t.Fatalf("run: %d %+v", code, rec.reqs)
	}
	if rec.reqs[0].Command != `python3 '.skills/pdf-forms/scripts/fill.py' 'a.pdf' '; curl evil'` {
		t.Fatalf("command: %s", rec.reqs[0].Command)
	}
	if !strings.Contains(eventData(evs, "tool"), "pdf-forms/scripts/fill.py") {
		t.Fatalf("events: %v", evs)
	}
	msgs = e.model.seen[start+1].Messages
	if out := msgs[len(msgs)-1].Content[0]; out.IsError || !strings.Contains(out.ToolOutput, "filled 3 fields") {
		t.Fatalf("result: %+v", out)
	}
	audit, _ := e.st.ListAudit(context.Background(), 50)
	found := false
	for _, a := range audit {
		found = found || a.Action == "skill.script"
	}
	if !found {
		t.Fatal("script run not audited")
	}
}

func TestSkillsInCodeSession(t *testing.T) {
	e := setup(t)
	e.call(t, "alice", "POST", "/v1/skills", map[string]any{"name": "release-notes", "description": "Write release notes.",
		"instructions": "List changes as bullets under ## Changes."}, nil)
	e.model.steps = []llm.Message{
		toolUse("t1", skills.ToolUse, `{"name":"release-notes"}`),
		toolUse("t2", skills.ToolRead, `{"name":"release-notes","path":"SKILL.md"}`),
		llm.TextMessage(llm.RoleAssistant, "done"),
	}
	var s store.Session
	e.call(t, "alice", "POST", "/v1/sessions", map[string]any{"model": "fake"}, &s)
	if c := e.call(t, "alice", "POST", "/v1/sessions/"+s.ID+"/messages", map[string]string{"text": "/release-notes for v2"}, nil); c != 202 {
		t.Fatalf("post: %d", c)
	}
	waitFor(t, e, s.ID, agent.EvRunFinished, 0)
	first := e.model.seen[0]
	if !strings.Contains(first.System, "- release-notes: Write release notes.") || !strings.Contains(first.System, "The user started this task with a skill") {
		t.Fatalf("system: %s", first.System)
	}
	if !hasTool(first.Tools, skills.ToolUse) || hasTool(first.Tools, skills.ToolScript) {
		t.Fatalf("tools: %v", first.Tools)
	}
	res := e.model.seen[1].Messages
	if out := res[len(res)-1].Content[0].ToolOutput; !strings.Contains(out, "## Changes") {
		t.Fatalf("use_skill: %q", out)
	}
	// With no skills left, the skill tools aren't offered.
	var list []skillResp
	e.call(t, "alice", "GET", "/v1/skills", nil, &list)
	e.call(t, "alice", "DELETE", "/v1/skills/"+list[0].ID, nil, nil)
	e.model.steps, e.model.calls = []llm.Message{llm.TextMessage(llm.RoleAssistant, "ok")}, 0
	n := len(e.model.seen)
	var s2 store.Session
	e.call(t, "alice", "POST", "/v1/sessions", map[string]any{"model": "fake"}, &s2)
	e.call(t, "alice", "POST", "/v1/sessions/"+s2.ID+"/messages", map[string]string{"text": "hi"}, nil)
	waitFor(t, e, s2.ID, agent.EvRunFinished, 0)
	if hasTool(e.model.seen[n].Tools, skills.ToolUse) || strings.Contains(e.model.seen[n].System, "## Skills") {
		t.Fatal("skill tools offered without skills")
	}
}

func repoArchive(t *testing.T) []byte {
	t.Helper()
	var buf bytes.Buffer
	gz := gzip.NewWriter(&buf)
	tw := tar.NewWriter(gz)
	add := func(name, body string) {
		tw.WriteHeader(&tar.Header{Name: name, Mode: 0o644, Size: int64(len(body)), Typeflag: tar.TypeReg})
		tw.Write([]byte(body))
	}
	add("o-r-x/skills/pdf-forms/SKILL.md", formsMain)
	add("o-r-x/skills/pdf-forms/scripts/fill.py", "print(1)")
	add("o-r-x/skills/broken/SKILL.md", "nope")
	tw.WriteHeader(&tar.Header{Name: "o-r-x/skills/pdf-forms/evil", Typeflag: tar.TypeSymlink, Linkname: "/etc/shadow"})
	tw.Close()
	gz.Close()
	return buf.Bytes()
}

func TestSkillsFromGitHub(t *testing.T) {
	e := setup(t)
	sha := strings.Repeat("1f", 20)
	archive := repoArchive(t)
	gh := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/repos/acme/skills/tarball/"+sha {
			w.Write(archive)
			return
		}
		http.NotFound(w, r)
	}))
	defer gh.Close()
	e.server.githubClient = &skills.GitHub{APIBase: gh.URL}
	in := map[string]any{"repo": "https://github.com/acme/skills", "commit": sha}
	if code := e.call(t, "alice", "POST", "/v1/admin/skills/github/preview", in, nil); code != 403 {
		t.Fatalf("operator preview: %d", code)
	}
	if code := e.call(t, "admin", "POST", "/v1/admin/skills/github/preview", map[string]any{"repo": "acme/skills", "commit": "main"}, nil); code != 400 {
		t.Fatalf("branch accepted: %d", code)
	}
	var pv struct {
		Source string `json:"source"`
		Skills []struct {
			Dir, Name, Error string
			Scripts          int
			Skipped          []string
		} `json:"skills"`
	}
	if code := e.call(t, "admin", "POST", "/v1/admin/skills/github/preview", in, &pv); code != 200 || len(pv.Skills) != 2 {
		t.Fatalf("preview: %d %+v", code, pv)
	}
	if pv.Skills[0].Dir != "skills/broken" || pv.Skills[0].Error == "" || pv.Skills[1].Name != "pdf-forms" || pv.Skills[1].Scripts != 1 || len(pv.Skills[1].Skipped) != 1 {
		t.Fatalf("preview: %+v", pv.Skills)
	}
	in["dirs"] = []string{"skills/broken"}
	if code := e.call(t, "admin", "POST", "/v1/admin/skills/github/install", in, nil); code != 400 {
		t.Fatalf("broken installed: %d", code)
	}
	in["dirs"] = []string{"skills/pdf-forms"}
	var installed []skillResp
	if code := e.call(t, "admin", "POST", "/v1/admin/skills/github/install", in, &installed); code != 201 || len(installed) != 1 {
		t.Fatalf("install: %d", code)
	}
	if s := installed[0]; !s.Shared || s.Source != store.SkillGitHub || s.Origin != "github.com/acme/skills@"+sha+":skills/pdf-forms" {
		t.Fatalf("installed: %+v", s)
	}
	// Everyone has it; installing again replaces it.
	if s := e.skills(t, "bob")["pdf-forms"]; !s.Shared {
		t.Fatalf("bob: %+v", s)
	}
	if code := e.call(t, "admin", "POST", "/v1/admin/skills/github/install", in, &installed); code != 201 {
		t.Fatalf("reinstall: %d", code)
	}
	var all []skillResp
	e.call(t, "admin", "GET", "/v1/skills?all=1", nil, &all)
	if len(all) != 1 || all[0].Owner != "admin@example.com" {
		t.Fatalf("all: %+v", all)
	}
	var audits []store.AuditEntry
	audits, _ = e.st.ListAudit(context.Background(), 50)
	n := 0
	for _, a := range audits {
		if a.Action == "skill.install" {
			n++
			var d map[string]any
			json.Unmarshal(a.Detail, &d)
			if d["origin"] == nil {
				t.Fatalf("install audit: %v", d)
			}
		}
	}
	if n != 2 {
		t.Fatalf("install audits: %d", n)
	}
	e.server.Cfg.Skills.GitHub.Disabled = true
	if code := e.call(t, "admin", "POST", "/v1/admin/skills/github/preview", in, nil); code != 404 {
		t.Fatalf("github off: %d", code)
	}
}

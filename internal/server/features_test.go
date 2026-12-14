package server

import (
	"context"
	"encoding/json"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/pcmerc/llm-open-harness/internal/agent"
	"github.com/pcmerc/llm-open-harness/internal/changes"
	"github.com/pcmerc/llm-open-harness/internal/llm"
	"github.com/pcmerc/llm-open-harness/internal/schedule"
	"github.com/pcmerc/llm-open-harness/internal/store"
)

func TestProjectsDefaultsAndPrompt(t *testing.T) {
	e := setup(t)
	var p store.Project
	if c := e.call(t, "alice", "POST", "/v1/projects", map[string]any{"name": "Billing", "instructions": "Always use decimal math.",
		"memory": "Invoices live in ./invoices", "default_model": "fake",
		"config": map[string]any{"verify_commands": []string{"true"}, "disabled_tools": []string{"search_files"}}}, &p); c != 201 {
		t.Fatalf("create project: %d", c)
	}
	for _, bad := range []map[string]any{{"name": ""}, {"name": "x", "default_model": "nope"}, {"name": "x", "config": map[string]any{"auto_approve": []string{"nope"}}},
		{"name": strings.Repeat("x", 121)}, {"name": "x", "instructions": strings.Repeat("x", 20001)}} {
		if c := e.call(t, "alice", "POST", "/v1/projects", bad, nil); c != 400 {
			t.Errorf("bad project %v: %d", bad, c)
		}
	}
	// Other users can't see, edit or use it.
	if c := e.call(t, "bob", "GET", "/v1/projects/"+p.ID, nil, nil); c != 404 {
		t.Fatalf("bob read: %d", c)
	}
	if c := e.call(t, "bob", "PATCH", "/v1/projects/"+p.ID, map[string]any{"name": "mine"}, nil); c != 404 {
		t.Fatalf("bob update: %d", c)
	}
	if c := e.call(t, "bob", "POST", "/v1/sessions", map[string]any{"project_id": p.ID, "model": "fake"}, nil); c != 400 {
		t.Fatalf("bob session in alice's project: %d", c)
	}
	if c := e.call(t, "viewer", "POST", "/v1/projects", map[string]any{"name": "v"}, nil); c != 403 {
		t.Fatalf("viewer create project: %d", c)
	}

	// A session in the project inherits its defaults; no model needed.
	var s store.Session
	if c := e.call(t, "alice", "POST", "/v1/sessions", map[string]any{"project_id": p.ID, "title": "Fix rounding"}, &s); c != 201 {
		t.Fatalf("session in project: %d", c)
	}
	if s.Model != "fake" || len(s.Config.VerifyCommands) != 1 || s.ProjectID != p.ID {
		t.Fatalf("defaults not applied: %+v", s)
	}
	e.model.steps = []llm.Message{llm.TextMessage(llm.RoleAssistant, "done")}
	e.call(t, "alice", "POST", "/v1/sessions/"+s.ID+"/messages", map[string]string{"text": "go"}, nil)
	waitFor(t, e, s.ID, agent.EvRunFinished, 0)
	e.model.mu.Lock()
	req := e.model.seen[0]
	e.model.mu.Unlock()
	if !strings.Contains(req.System, "Always use decimal math.") || !strings.Contains(req.System, "Invoices live in ./invoices") {
		t.Fatalf("project instructions/memory missing from system prompt: %s", req.System)
	}
	for _, tl := range req.Tools {
		if tl.Name == "search_files" {
			t.Fatal("project-disabled tool offered to the model")
		}
	}

	// Editing the session: rename, disable a tool, move out of the project.
	var upd store.Session
	if c := e.call(t, "alice", "PATCH", "/v1/sessions/"+s.ID, map[string]any{"title": "Renamed", "config": map[string]any{"disabled_tools": []string{"bash"}}}, &upd); c != 200 {
		t.Fatalf("patch session: %d", c)
	}
	if upd.Title != "Renamed" || upd.Config.DisabledTools[0] != "bash" || len(upd.Config.VerifyCommands) != 1 {
		t.Fatalf("patched: %+v", upd)
	}
	if c := e.call(t, "alice", "PATCH", "/v1/sessions/"+s.ID, map[string]any{"config": map[string]any{"disabled_tools": []string{"rm_rf"}}}, nil); c != 400 {
		t.Fatalf("unknown tool: %d", c)
	}
	if c := e.call(t, "bob", "PATCH", "/v1/sessions/"+s.ID, map[string]any{"title": "x"}, nil); c != 404 {
		t.Fatalf("bob patch session: %d", c)
	}
	var env map[string]any
	if c := e.call(t, "alice", "GET", "/v1/sessions/"+s.ID+"/environment", nil, &env); c != 200 {
		t.Fatalf("environment: %d", c)
	}
	if env["project"].(map[string]any)["memory"] != "Invoices live in ./invoices" || env["sandbox"].(map[string]any)["mode"] != "local" {
		t.Fatalf("environment: %v", env)
	}
	disabled := map[string]bool{}
	for _, tl := range env["tools"].([]any) {
		m := tl.(map[string]any)
		if m["enabled"] == false {
			disabled[m["name"].(string)] = true
		}
	}
	if !disabled["bash"] || !disabled["search_files"] {
		t.Fatalf("tool states: %v", disabled)
	}
	if strings.Contains(mustJSON(env), e.ws) {
		t.Fatal("environment leaks the server's workspace path")
	}
	var cu agent.ContextUsage
	if c := e.call(t, "alice", "GET", "/v1/sessions/"+s.ID+"/context", nil, &cu); c != 200 || cu.Window != 100000 || cu.Tokens == 0 || len(cu.Categories) == 0 {
		t.Fatalf("context: %d %+v", c, cu)
	}
	// Deleting the project keeps the session.
	if c := e.call(t, "alice", "DELETE", "/v1/projects/"+p.ID, nil, nil); c != 204 {
		t.Fatalf("delete project: %d", c)
	}
	var after store.Session
	if c := e.call(t, "alice", "GET", "/v1/sessions/"+s.ID, nil, &after); c != 200 || after.ProjectID != "" {
		t.Fatalf("session after project delete: %d %+v", c, after)
	}
}

func mustJSON(v any) string { b, _ := json.Marshal(v); return string(b) }

func TestChangesAfterAgentEdits(t *testing.T) {
	e := setup(t)
	s, ws := newSession(t, e, "alice")
	_ = os.WriteFile(filepath.Join(ws, "main.go"), []byte("package main\n\nfunc main() {}\n"), 0o644)
	var ch map[string]any
	e.call(t, "alice", "GET", "/v1/sessions/"+s.ID+"/changes", nil, &ch)
	if ch["baseline"] != false {
		t.Fatalf("before first run: %v", ch)
	}
	e.call(t, "alice", "PATCH", "/v1/sessions/"+s.ID, map[string]any{"config": map[string]any{"auto_approve": []string{"write_file"}}}, nil)
	e.model.steps = []llm.Message{
		toolUse("t1", "write_file", `{"path":"main.go","content":"package main\n\nfunc main() {\n\tprintln(\"hi\")\n}\n"}`),
		toolUse("t2", "write_file", `{"path":"docs/NOTES.md","content":"notes\n"}`),
		llm.TextMessage(llm.RoleAssistant, "done"),
	}
	e.call(t, "alice", "POST", "/v1/sessions/"+s.ID+"/messages", map[string]string{"text": "edit"}, nil)
	waitFor(t, e, s.ID, agent.EvRunFinished, 0)

	var sum struct {
		Baseline bool                 `json:"baseline"`
		Files    []changes.FileChange `json:"files"`
		Added    int                  `json:"added"`
	}
	if c := e.call(t, "alice", "GET", "/v1/sessions/"+s.ID+"/changes", nil, &sum); c != 200 || !sum.Baseline || len(sum.Files) != 2 {
		t.Fatalf("changes: %d %+v", c, sum)
	}
	// The user's own upload is not an agent change.
	e.raw(t, "alice", "PUT", fileURL(s.ID, "mine.txt"), []byte("mine"))
	e.call(t, "alice", "GET", "/v1/sessions/"+s.ID+"/changes", nil, &sum)
	if len(sum.Files) != 2 {
		t.Fatalf("upload counted as a change: %+v", sum.Files)
	}
	var d changes.FileDiff
	if c := e.call(t, "alice", "GET", "/v1/sessions/"+s.ID+"/changes/diff?path=main.go", nil, &d); c != 200 || d.Added != 3 || d.Removed != 1 {
		t.Fatalf("diff: %d %+v", c, d)
	}
	for _, bad := range []string{"../x", "/etc/passwd"} {
		if c := e.call(t, "alice", "GET", "/v1/sessions/"+s.ID+"/changes/diff?path="+url.QueryEscape(bad), nil, nil); c != 400 {
			t.Errorf("diff %q: %d", bad, c)
		}
	}
	if c := e.call(t, "bob", "GET", "/v1/sessions/"+s.ID+"/changes", nil, nil); c != 404 {
		t.Fatalf("bob changes: %d", c)
	}
	if c := e.call(t, "alice", "POST", "/v1/sessions/"+s.ID+"/changes/reset", nil, nil); c != 204 {
		t.Fatalf("reset: %d", c)
	}
	e.call(t, "alice", "GET", "/v1/sessions/"+s.ID+"/changes", nil, &sum)
	if len(sum.Files) != 0 {
		t.Fatalf("after review: %+v", sum.Files)
	}
	// The baseline is outside every workspace and goes with the session.
	if _, err := os.Stat(filepath.Join(e.ws, ".baselines", s.ID)); err != nil {
		t.Fatal(err)
	}
	e.call(t, "alice", "DELETE", "/v1/sessions/"+s.ID, nil, nil)
	if _, err := os.Stat(filepath.Join(e.ws, ".baselines", s.ID)); err == nil {
		t.Fatal("baseline kept after session delete")
	}
}

func TestLibrary(t *testing.T) {
	e := setup(t)
	var pr store.LibraryItem
	if c := e.call(t, "alice", "POST", "/v1/library/prompts", map[string]any{"name": "Review", "content": "Review this code"}, &pr); c != 201 {
		t.Fatalf("create prompt: %d", c)
	}
	if c := e.call(t, "alice", "PATCH", "/v1/library/"+pr.ID, map[string]any{"content": "Review this code carefully"}, nil); c != 200 {
		t.Fatalf("edit prompt: %d", c)
	}
	if c := e.call(t, "bob", "PATCH", "/v1/library/"+pr.ID, map[string]any{"content": "x"}, nil); c != 404 {
		t.Fatalf("bob edit: %d", c)
	}
	if c := e.call(t, "admin", "GET", "/v1/library/"+pr.ID+"/content", nil, nil); c != 404 {
		t.Fatalf("library is private even to admins: %d", c)
	}

	// Files: upload, list, download as attachment.
	c, _, body := e.raw(t, "alice", "PUT", "/v1/library/files?name=report.html", []byte("<script>alert(1)</script>"))
	if c != 201 {
		t.Fatalf("upload: %d %s", c, body)
	}
	var f store.LibraryItem
	_ = json.Unmarshal(body, &f)
	if f.Size != 25 || f.SHA256 == "" {
		t.Fatalf("file item: %+v", f)
	}
	for _, bad := range []string{"../x", "a/b", "", ".."} {
		if c, _, _ := e.raw(t, "alice", "PUT", "/v1/library/files?name="+url.QueryEscape(bad), []byte("x")); c != 400 {
			t.Errorf("name %q: %d", bad, c)
		}
	}
	c, h, body := e.raw(t, "alice", "GET", "/v1/library/"+f.ID+"/content", nil)
	if c != 200 || string(body) != "<script>alert(1)</script>" || !strings.HasPrefix(h.Get("Content-Disposition"), "attachment") ||
		!strings.Contains(h.Get("Content-Security-Policy"), "sandbox") {
		t.Fatalf("download: %d %v", c, h)
	}
	if c, _, _ := e.raw(t, "bob", "GET", "/v1/library/"+f.ID+"/content", nil); c != 404 {
		t.Fatalf("bob download: %d", c)
	}
	e.srvCfg.Library.MaxFileBytes = 10
	if c, _, _ := e.raw(t, "alice", "PUT", "/v1/library/files?name=big.bin", []byte(strings.Repeat("x", 11))); c != 413 {
		t.Fatalf("over limit: %d", c)
	}
	e.srvCfg.Library.MaxFileBytes = 1 << 20

	// Save from a session and copy into another.
	s1, ws1 := newSession(t, e, "alice")
	_ = os.WriteFile(filepath.Join(ws1, "out.csv"), []byte("a,b\n1,2\n"), 0o644)
	var saved store.LibraryItem
	if c := e.call(t, "alice", "POST", "/v1/library/files/from-session", map[string]any{"session_id": s1.ID, "path": "out.csv"}, &saved); c != 201 || saved.Name != "out.csv" {
		t.Fatalf("save from session: %d %+v", c, saved)
	}
	if c := e.call(t, "bob", "POST", "/v1/library/files/from-session", map[string]any{"session_id": s1.ID, "path": "out.csv"}, nil); c != 404 {
		t.Fatalf("bob saves alice's file: %d", c)
	}
	if c := e.call(t, "alice", "POST", "/v1/library/files/from-session", map[string]any{"session_id": s1.ID, "path": "../../etc/passwd"}, nil); c != 400 {
		t.Fatalf("traversal: %d", c)
	}
	s2, ws2 := newSession(t, e, "alice")
	if c := e.call(t, "alice", "POST", "/v1/library/"+saved.ID+"/copy-to-session", map[string]any{"session_id": s2.ID, "path": "data/in.csv"}, nil); c != 201 {
		t.Fatalf("copy to session: %d", c)
	}
	if b, _ := os.ReadFile(filepath.Join(ws2, "data/in.csv")); string(b) != "a,b\n1,2\n" {
		t.Fatalf("copied: %q", b)
	}
	sb, _ := newSession(t, e, "bob")
	if c := e.call(t, "alice", "POST", "/v1/library/"+saved.ID+"/copy-to-session", map[string]any{"session_id": sb.ID}, nil); c != 404 {
		t.Fatalf("copy into bob's session: %d", c)
	}
	var items []store.LibraryItem
	e.call(t, "alice", "GET", "/v1/library", nil, &items)
	if len(items) != 3 {
		t.Fatalf("library: %d items", len(items))
	}
	if c := e.call(t, "alice", "DELETE", "/v1/library/"+f.ID, nil, nil); c != 204 {
		t.Fatalf("delete: %d", c)
	}
	if ents, _ := os.ReadDir(filepath.Join(e.srvCfg.Library.Root, f.UserID)); len(ents) != 1 {
		t.Fatalf("file not removed from disk: %d entries", len(ents))
	}
}

func TestSearchPrefsPluginsExplore(t *testing.T) {
	e := setup(t)
	var s store.Session
	e.call(t, "alice", "POST", "/v1/sessions", map[string]any{"model": "fake", "title": "Quarterly invoice export"}, &s)
	e.call(t, "bob", "POST", "/v1/sessions", map[string]any{"model": "fake", "title": "Bob's invoice"}, nil)
	var res struct {
		Hits []store.SearchHit `json:"hits"`
	}
	if c := e.call(t, "alice", "GET", "/v1/search?q=invoice", nil, &res); c != 200 || len(res.Hits) != 1 || res.Hits[0].ID != s.ID {
		t.Fatalf("search: %d %+v", c, res)
	}
	if c := e.call(t, "alice", "GET", "/v1/search?q=invoice&all=true", nil, &res); c != 200 || len(res.Hits) != 1 {
		t.Fatalf("operator all=true must not widen: %+v", res)
	}
	if c := e.call(t, "admin", "GET", "/v1/search?q=invoice&all=true", nil, &res); c != 200 || len(res.Hits) != 2 {
		t.Fatalf("admin all: %+v", res)
	}
	if c := e.call(t, "alice", "GET", "/v1/search?q=x", nil, nil); c != 400 {
		t.Fatalf("short query: %d", c)
	}

	if c, _, b := e.raw(t, "alice", "GET", "/v1/me/prefs", nil); c != 200 || string(b) != "{}" {
		t.Fatalf("empty prefs: %d %s", c, b)
	}
	if c := e.call(t, "alice", "PUT", "/v1/me/prefs", map[string]any{"left_collapsed": true, "sidebar": map[string]any{"hidden": []string{"explore"}}}, nil); c != 204 {
		t.Fatalf("put prefs: %d", c)
	}
	var prefs map[string]any
	e.call(t, "alice", "GET", "/v1/me/prefs", nil, &prefs)
	if prefs["left_collapsed"] != true {
		t.Fatalf("prefs: %v", prefs)
	}
	for _, bad := range [][]byte{[]byte(`[1]`), []byte(`"x"`), []byte(`{"a":1} trailing`), []byte(`{"a":"` + strings.Repeat("x", 17<<10) + `"}`)} {
		if c, _, _ := e.raw(t, "alice", "PUT", "/v1/me/prefs", bad); c != 400 {
			t.Errorf("bad prefs %.20s: %d", bad, c)
		}
	}
	var bobPrefs map[string]any
	e.call(t, "bob", "GET", "/v1/me/prefs", nil, &bobPrefs)
	if len(bobPrefs) != 0 {
		t.Fatal("prefs leaked across users")
	}

	var pl struct {
		Tools []toolInfo `json:"tools"`
	}
	if c := e.call(t, "viewer", "GET", "/v1/plugins", nil, &pl); c != 200 || len(pl.Tools) == 0 {
		t.Fatalf("plugins: %d", c)
	}
	dec := map[string]string{}
	for _, tl := range pl.Tools {
		dec[tl.Name] = tl.Decision
	}
	if dec["read_file"] != "allow" || dec["bash"] != "ask" {
		t.Fatalf("decisions: %v", dec)
	}
	var ex struct {
		Models    []map[string]any `json:"models"`
		Templates []map[string]any `json:"templates"`
	}
	// Operators don't see the admin-only model; admins do.
	if c := e.call(t, "alice", "GET", "/v1/explore", nil, &ex); c != 200 || len(ex.Models) != 2 || len(ex.Templates) < 3 {
		t.Fatalf("explore: %d %+v", c, ex)
	}
	if c := e.call(t, "admin", "GET", "/v1/explore", nil, &ex); c != 200 || len(ex.Models) != 3 {
		t.Fatalf("admin explore: %d %d models", c, len(ex.Models))
	}
}

func TestSchedules(t *testing.T) {
	e := setup(t)
	var p store.Project
	e.call(t, "alice", "POST", "/v1/projects", map[string]any{"name": "Nightly", "default_model": "fake"}, &p)
	var bobProj store.Project
	e.call(t, "bob", "POST", "/v1/projects", map[string]any{"name": "Bob's"}, &bobProj)

	base := map[string]any{"name": "Nightly tests", "cron": "0 2 * * *", "timezone": "America/New_York", "prompt": "Run the tests", "project_id": p.ID}
	with := func(k string, v any) map[string]any {
		m := map[string]any{}
		for kk, vv := range base {
			m[kk] = vv
		}
		m[k] = v
		return m
	}
	for name, bad := range map[string]map[string]any{
		"too frequent": with("cron", "*/5 * * * *"), "bad cron": with("cron", "every day"), "bad tz": with("timezone", "Mars/Olympus"),
		"no prompt": with("prompt", " "), "other's project": with("project_id", bobProj.ID), "bad approval": with("on_approval", "allow"),
		"never runs": with("cron", "0 0 30 2 *"),
	} {
		if c := e.call(t, "alice", "POST", "/v1/schedules", bad, nil); c != 400 {
			t.Errorf("%s: %d", name, c)
		}
	}
	if c := e.call(t, "viewer", "POST", "/v1/schedules", base, nil); c != 403 {
		t.Fatalf("viewer schedule: %d", c)
	}
	var sc store.Schedule
	if c := e.call(t, "alice", "POST", "/v1/schedules", base, &sc); c != 201 {
		t.Fatalf("create: %d", c)
	}
	if sc.NextRunAt.IsZero() || sc.Model != "fake" || sc.OnApproval != "deny" {
		t.Fatalf("schedule: %+v", sc)
	}
	if loc, _ := time.LoadLocation("America/New_York"); sc.NextRunAt.In(loc).Hour() != 2 {
		t.Fatalf("next run not 02:00 New York: %s", sc.NextRunAt)
	}
	if c := e.call(t, "bob", "PATCH", "/v1/schedules/"+sc.ID, map[string]any{"prompt": "x"}, nil); c != 404 {
		t.Fatalf("bob edit: %d", c)
	}

	// The scheduler fires it once; the tool call that needs approval is
	// denied automatically because nobody is watching.
	e.model.steps = []llm.Message{toolUse("t1", "bash", `{"command":"go test ./..."}`), llm.TextMessage(llm.RoleAssistant, "could not run tests")}
	ticker := &schedule.Scheduler{Store: e.st, Launch: e.server.launchScheduled, Now: func() time.Time { return sc.NextRunAt.Add(time.Second) }}
	ticker.Tick(context.Background())
	ticker.Tick(context.Background()) // already claimed: no second run
	var got store.Schedule
	var list []store.Schedule
	e.call(t, "alice", "GET", "/v1/schedules", nil, &list)
	got = list[0]
	if got.LastStatus != "started" || got.LastSessionID == "" || !got.NextRunAt.After(sc.NextRunAt) {
		t.Fatalf("after tick: %+v", got)
	}
	waitFor(t, e, got.LastSessionID, agent.EvRunFinished, 0)
	var evs []store.Event
	e.call(t, "alice", "GET", "/v1/sessions/"+got.LastSessionID+"/events?after=0", nil, &evs)
	denied := false
	for _, ev := range evs {
		if ev.Type == agent.EvToolResult && strings.Contains(string(ev.Data), "unattended scheduled run") {
			denied = true
		}
		if ev.Type == agent.EvApprovalRequest {
			t.Fatal("unattended run waited for approval")
		}
	}
	if !denied {
		t.Fatal("approval-needing tool call was not auto-denied")
	}
	var ss []store.Session
	e.call(t, "alice", "GET", "/v1/sessions", nil, &ss)
	if len(ss) != 1 || ss[0].ProjectID != p.ID {
		t.Fatalf("scheduled sessions: %+v", ss)
	}

	// Run now works; disabling the owner disables the schedule.
	var now map[string]string
	if c := e.call(t, "alice", "POST", "/v1/schedules/"+sc.ID+"/run", nil, &now); c != 202 {
		t.Fatalf("run now: %d", c)
	}
	waitFor(t, e, now["session_id"], agent.EvRunFinished, 0)
	var users []store.User
	e.call(t, "admin", "GET", "/v1/admin/users", nil, &users)
	for _, u := range users {
		if u.Email == "alice@example.com" {
			e.call(t, "admin", "PATCH", "/v1/admin/users/"+u.ID, map[string]any{"disabled": true}, nil)
		}
	}
	if _, err := e.server.launchScheduled(context.Background(), &got); err == nil {
		t.Fatal("disabled owner's schedule ran")
	}
	x, _ := e.st.GetSchedule(context.Background(), sc.ID)
	if x.Enabled {
		t.Fatal("schedule still enabled after its owner was disabled")
	}
}

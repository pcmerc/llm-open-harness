package server

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"

	"github.com/pcmerc/llm-open-harness/internal/config"
	"github.com/pcmerc/llm-open-harness/internal/guard"
	"github.com/pcmerc/llm-open-harness/internal/llm"
	"github.com/pcmerc/llm-open-harness/internal/store"
)

// A GitHub-shaped token, built in pieces so it never appears whole in the
// source.
var guardToken = "gh" + "p_" + strings.Repeat("Zq9X", 9)

// withGuard gives e's models a guard with two administrator patterns:
// “Falcon” (keywords, blocked) and “Ticket” (regex, warn).
func withGuard(t *testing.T, e *env) *guard.Guard {
	t.Helper()
	g, err := guard.New(config.Guard{Patterns: []config.GuardPattern{
		{Name: "Falcon", Keywords: []string{"Project Falcon"}, Action: "block"},
		{Name: "Ticket", Regex: `TCK-\d{4}`, Action: "warn"},
	}})
	if err != nil {
		t.Fatal(err)
	}
	g.SetKey([]byte("test-pepper-0123456789abcdef0123456789"))
	e.server.Models.SetGuard(g)
	e.server.setupGuard()
	return g
}

func (e *env) audits(t *testing.T, action string) []store.AuditEntry {
	t.Helper()
	all, err := e.st.ListAudit(context.Background(), 500)
	if err != nil {
		t.Fatal(err)
	}
	var out []store.AuditEntry
	for _, a := range all {
		if a.Action == action {
			out = append(out, a)
		}
	}
	return out
}

func (e *env) sawText(s string) bool {
	e.model.mu.Lock()
	defer e.model.mu.Unlock()
	for _, req := range e.model.seen {
		b, _ := json.Marshal(req)
		if strings.Contains(string(b), s) || strings.Contains(req.System, s) {
			return true
		}
	}
	return false
}

func TestGuardChat(t *testing.T) {
	e := setup(t)
	withGuard(t, e)

	var mine policyView
	if c := e.call(t, "alice", "GET", "/v1/me/guard", nil, &mine); c != 200 || mine.Secrets != guard.Mask || len(mine.Patterns) != 2 ||
		mine.Patterns[0] != (patternView{"Falcon", guard.Block}) || mine.Patterns[1] != (patternView{"Ticket", guard.Warn}) || !mine.RestoreInFiles {
		t.Fatalf("me/guard: %d %+v", c, mine)
	}

	var ch store.Chat
	e.call(t, "alice", "POST", "/v1/chats", map[string]any{}, &ch)
	msgs := "/v1/chats/" + ch.ID + "/messages"

	// A secret is masked: the model sees a placeholder and the client is told.
	e.model.steps = []llm.Message{llm.TextMessage(llm.RoleAssistant, "Noted.")}
	code, evs := e.stream(t, "alice", msgs, map[string]any{"text": "deploy with " + guardToken, "model": "fake"})
	if code != 200 || !strings.HasPrefix(eventNames(evs), "user,guard,") {
		t.Fatalf("masked send: %d %s", code, eventNames(evs))
	}
	if !strings.Contains(evs[1].data, `"GitHub token"`) || strings.Contains(evs[1].data, guardToken) {
		t.Fatalf("guard event: %s", evs[1].data)
	}
	if e.sawText(guardToken) || !e.sawText("[secret ") {
		t.Fatal("the model saw the token, or no placeholder")
	}
	if a := e.audits(t, "guard.mask"); len(a) != 1 || strings.Contains(string(a[0].Detail), guardToken) || !strings.Contains(string(a[0].Detail), "GitHub token") {
		t.Fatalf("mask audit: %+v", a)
	}
	// The stored message keeps what the user typed; only the model is spared.
	var d chatDetailResp
	e.call(t, "alice", "GET", "/v1/chats/"+ch.ID, nil, &d)
	if !strings.Contains(d.Messages[0].Parts[0].Text, guardToken) {
		t.Fatal("stored message changed")
	}

	// Blocked content is refused before anything is stored or sent.
	var ref guardRefusal
	if c := e.call(t, "alice", "POST", msgs, map[string]any{"text": "status of project falcon?"}, &ref); c != 422 ||
		ref.Guard.Action != guard.Block || len(ref.Guard.Found) != 1 || ref.Guard.Found[0].Label != "Falcon" || !strings.Contains(ref.Error, "doesn't send") {
		t.Fatalf("block: %d %+v", c, ref)
	}
	if c := e.call(t, "alice", "POST", msgs, map[string]any{"text": "Project Falcon", "allow_sensitive": true}, nil); c != 422 {
		t.Fatalf("allow_sensitive can't override a block: %d", c)
	}
	if len(e.audits(t, "guard.refused")) != 2 {
		t.Fatal("refusals not audited")
	}

	// Warned content needs the user's say-so.
	ref = guardRefusal{}
	if c := e.call(t, "alice", "POST", msgs, map[string]any{"text": "see TCK-1234"}, &ref); c != 422 || ref.Guard.Action != guard.Warn || ref.Guard.Found[0].Label != "Ticket" {
		t.Fatalf("warn: %d %+v", c, ref)
	}
	e.model.steps = append(e.model.steps, llm.TextMessage(llm.RoleAssistant, "Looked."))
	if c, _ := e.stream(t, "alice", msgs, map[string]any{"text": "see TCK-1234", "allow_sensitive": true}); c != 200 {
		t.Fatalf("warn allowed: %d", c)
	}
	if !e.sawText("TCK-1234") || len(e.audits(t, "guard.warn")) != 1 {
		t.Fatal("warned text not sent or not audited")
	}
	d = chatDetailResp{}
	e.call(t, "alice", "GET", "/v1/chats/"+ch.ID, nil, &d)
	if len(d.Messages) != 4 {
		t.Fatalf("refused messages were stored: %d", len(d.Messages))
	}

	// Memories and uploads are checked when saved.
	if c := e.call(t, "alice", "POST", "/v1/chat/memories", map[string]any{"content": "Works on Project Falcon"}, nil); c != 422 {
		t.Fatalf("memory: %d", c)
	}
	if c := e.call(t, "alice", "POST", "/v1/chat/memories", map[string]any{"content": "Ticket TCK-9999"}, nil); c != 201 {
		t.Fatalf("a warned memory is saved: %d", c)
	}
	if c, body := e.upload(t, "alice", "/v1/chat/attachments?name=notes.txt", []byte("Notes on Project Falcon.")); c != 422 {
		t.Fatalf("upload: %d %v", c, body)
	}
}

func TestGuardTeamOverride(t *testing.T) {
	e := setup(t)
	withGuard(t, e)
	var team store.Team
	e.call(t, "admin", "POST", "/v1/admin/teams", map[string]any{"name": "Security"}, &team)
	e.call(t, "admin", "POST", "/v1/admin/teams/"+team.ID+"/members", map[string]any{"email": "alice@example.com"}, nil)
	path := "/v1/admin/teams/" + team.ID + "/guard"

	if c := e.call(t, "alice", "PUT", path, map[string]any{"secrets": "off"}, nil); c != 403 {
		t.Fatalf("operator put: %d", c)
	}
	if c := e.call(t, "alice", "GET", path, nil, nil); c != 403 {
		t.Fatalf("operator get: %d", c)
	}
	for _, bad := range []map[string]any{{"secrets": "bogus"}, {"patterns": map[string]any{"Nope": "block"}}, {"patterns": map[string]any{"Falcon": "maybe"}}} {
		if c := e.call(t, "admin", "PUT", path, bad, nil); c != 400 {
			t.Fatalf("bad override %v: %d", bad, c)
		}
	}
	if c := e.call(t, "admin", "PUT", "/v1/admin/teams/nope/guard", map[string]any{"secrets": "block"}, nil); c != 404 {
		t.Fatalf("unknown team: %d", c)
	}

	var got struct {
		TeamID   string         `json:"team_id"`
		Override guard.Override `json:"override"`
		Server   policyView     `json:"server"`
	}
	if c := e.call(t, "admin", "PUT", path, map[string]any{"secrets": "block", "patterns": map[string]any{"Ticket": "off"}}, &got); c != 200 ||
		got.Override.Secrets != guard.Block || got.Override.Patterns["Ticket"] != guard.Off || got.Server.Secrets != guard.Mask {
		t.Fatalf("put: %d %+v", c, got)
	}
	if len(e.audits(t, "team.guard")) != 1 {
		t.Fatal("override change not audited")
	}
	got.Override = guard.Override{}
	if c := e.call(t, "admin", "GET", path, nil, &got); c != 200 || got.Override.Secrets != guard.Block {
		t.Fatalf("get: %d %+v", c, got)
	}

	var pol policyView
	e.call(t, "alice", "GET", "/v1/me/guard", nil, &pol)
	if pol.Secrets != guard.Block || pol.Patterns[0].Action != guard.Block || pol.Patterns[1].Action != guard.Off {
		t.Fatalf("alice's policy: %+v", pol)
	}
	e.call(t, "bob", "GET", "/v1/me/guard", nil, &pol)
	if pol.Secrets != guard.Mask || pol.Patterns[1].Action != guard.Warn {
		t.Fatalf("bob's policy: %+v", pol)
	}

	var ch store.Chat
	e.call(t, "alice", "POST", "/v1/chats", map[string]any{}, &ch)
	if c := e.call(t, "alice", "POST", "/v1/chats/"+ch.ID+"/messages", map[string]any{"text": guardToken}, nil); c != 422 {
		t.Fatalf("alice's team blocks secrets: %d", c)
	}

	// An empty override removes it.
	if c := e.call(t, "admin", "PUT", path, map[string]any{}, nil); c != 200 {
		t.Fatalf("clear: %d", c)
	}
	e.call(t, "alice", "GET", "/v1/me/guard", nil, &pol)
	if pol.Secrets != guard.Mask {
		t.Fatalf("after clear: %+v", pol)
	}
}

// In a Code session the model writes files with the placeholders it was
// shown; the sandbox gets the real values back.
func TestGuardSessionRestore(t *testing.T) {
	e := setup(t)
	withGuard(t, e)
	place := regexp.MustCompile(`\[secret [0-9a-f]{8}: GitHub token\]`)
	var shown string
	e.model.route = func(_ context.Context, req llm.Request) (llm.Message, bool) {
		text, result := lastUserText(req)
		if result {
			return llm.TextMessage(llm.RoleAssistant, "written"), true
		}
		shown = place.FindString(text)
		in, _ := json.Marshal(map[string]string{"path": ".env", "content": "TOKEN=" + shown + "\n"})
		return toolUse("w1", "write_file", string(in)), true
	}

	var s store.Session
	e.call(t, "alice", "POST", "/v1/sessions", map[string]any{"model": "fake", "config": map[string]any{"auto_approve": []string{"write_file"}}}, &s)
	if c := e.call(t, "alice", "POST", "/v1/sessions/"+s.ID+"/messages", map[string]any{"text": "Project Falcon"}, nil); c != 422 {
		t.Fatalf("blocked session message: %d", c)
	}
	var out struct {
		Guard struct {
			Masked []guard.Summary `json:"masked"`
		} `json:"guard"`
	}
	if c := e.call(t, "alice", "POST", "/v1/sessions/"+s.ID+"/messages", map[string]any{"text": "save " + guardToken + " to .env"}, &out); c != 202 ||
		len(out.Guard.Masked) != 1 || out.Guard.Masked[0].Label != "GitHub token" {
		t.Fatalf("post: %d %+v", c, out)
	}
	waitFor(t, e, s.ID, "run_finished", 0)
	if shown == "" {
		t.Fatal("the model wasn't shown a placeholder")
	}
	b, err := os.ReadFile(filepath.Join(e.ws, s.ID, ".env"))
	if err != nil || string(b) != "TOKEN="+guardToken+"\n" {
		t.Fatalf(".env: %q %v", b, err)
	}

	// With restore off, the placeholder is what gets written.
	e.server.Models.Guard().RestoreInFiles = false
	if c := e.call(t, "alice", "POST", "/v1/sessions/"+s.ID+"/messages", map[string]any{"text": "again " + guardToken}, nil); c != 202 {
		t.Fatalf("post 2: %d", c)
	}
	waitFor(t, e, s.ID, "run_finished", lastSeq(t, e, s.ID, "run_finished"))
	b, _ = os.ReadFile(filepath.Join(e.ws, s.ID, ".env"))
	if !place.Match(b) {
		t.Fatalf(".env without restore: %q", b)
	}
}

func lastSeq(t *testing.T, e *env, sid, typ string) int64 {
	t.Helper()
	var evs []store.Event
	e.call(t, "alice", "GET", "/v1/sessions/"+sid+"/events?after=0", nil, &evs)
	var seq int64
	for _, ev := range evs {
		if ev.Type == typ {
			seq = ev.Seq
		}
	}
	return seq
}

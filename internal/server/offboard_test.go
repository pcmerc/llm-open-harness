package server

import (
	"archive/zip"
	"bytes"
	"context"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/pcmerc/llm-open-harness/internal/llm"
	"github.com/pcmerc/llm-open-harness/internal/store"
)

func TestOffboarding(t *testing.T) {
	e := setup(t)
	ctx := context.Background()
	alice, bob := e.userID(t, "alice"), e.userID(t, "bob")

	// Alice has a session with a workspace file and a library file.
	e.model.steps = []llm.Message{llm.TextMessage(llm.RoleAssistant, "ok")}
	var s store.Session
	if c := e.call(t, "alice", "POST", "/v1/sessions", map[string]any{"model": "fake"}, &s); c != 201 {
		t.Fatalf("create: %d", c)
	}
	if c, _, _ := e.raw(t, "alice", "PUT", fileURL(s.ID, "notes.txt"), []byte("hello")); c != 201 && c != 200 {
		t.Fatalf("upload: %d", c)
	}
	if c, _, _ := e.raw(t, "alice", "PUT", "/v1/library/files?name=doc.txt", []byte("library file")); c != 201 {
		t.Fatalf("library upload: %d", c)
	}
	ws := filepath.Join(e.ws, s.ID)
	lib := filepath.Join(e.srvCfg.Library.Root, alice)
	for _, p := range []string{ws, lib} {
		if _, err := os.Stat(p); err != nil {
			t.Fatal(err)
		}
	}

	if c := e.call(t, "alice", "DELETE", "/v1/admin/users/"+bob, nil, nil); c != 403 {
		t.Fatalf("operator deletes: %d", c)
	}
	if c := e.call(t, "admin", "DELETE", "/v1/admin/users/"+e.userID(t, "admin"), nil, nil); c != 400 {
		t.Fatalf("self delete: %d", c)
	}
	var u store.User
	if c := e.call(t, "admin", "DELETE", "/v1/admin/users/"+alice, nil, &u); c != 200 || !u.Disabled || u.DeleteAfter == nil {
		t.Fatalf("delete: %d %+v", c, u)
	}
	if d := time.Until(*u.DeleteAfter); d < 29*24*time.Hour || d > 31*24*time.Hour {
		t.Fatalf("grace period: %v", d)
	}
	// Signed out at once, and nothing can change until restored.
	if c := e.call(t, "alice", "GET", "/v1/me", nil, nil); c != 401 {
		t.Fatalf("deleted user still signed in: %d", c)
	}
	if c := e.call(t, "admin", "PATCH", "/v1/admin/users/"+alice, map[string]any{"disabled": false}, nil); c != 409 {
		t.Fatalf("re-enable while pending: %d", c)
	}
	if c := e.call(t, "admin", "DELETE", "/v1/admin/users/"+alice, nil, nil); c != 409 {
		t.Fatalf("delete twice: %d", c)
	}
	if c := e.call(t, "admin", "POST", "/v1/admin/users/"+bob+"/restore", nil, nil); c != 404 {
		t.Fatalf("restore an active user: %d", c)
	}
	var restored store.User
	if c := e.call(t, "admin", "POST", "/v1/admin/users/"+alice+"/restore", nil, &restored); c != 200 || restored.Disabled || restored.DeleteAfter != nil {
		t.Fatalf("restore: %d %+v", c, restored)
	}

	// Deleted for real once the grace period is over.
	if c := e.call(t, "admin", "DELETE", "/v1/admin/users/"+alice, nil, nil); c != 200 {
		t.Fatalf("delete again: %d", c)
	}
	e.server.Janitor(ctx)
	if _, err := e.st.GetUser(ctx, alice); err != nil {
		t.Fatal("deleted before the grace period ended")
	}
	e.server.clock = func() time.Time { return time.Now().Add(31 * 24 * time.Hour) }
	e.server.Janitor(ctx)
	if _, err := e.st.GetUser(ctx, alice); err == nil {
		t.Fatal("user not purged")
	}
	if _, err := e.st.GetSession(ctx, s.ID); err == nil {
		t.Fatal("session not purged")
	}
	for _, p := range []string{ws, lib} {
		if _, err := os.Stat(p); !os.IsNotExist(err) {
			t.Fatalf("%s still on disk: %v", p, err)
		}
	}
	seen := map[string]bool{}
	es, _ := e.st.ListAudit(ctx, 100)
	for _, a := range es {
		seen[a.Action] = true
	}
	for _, a := range []string{"user.delete", "user.restore", "user.purged"} {
		if !seen[a] {
			t.Errorf("audit %s missing", a)
		}
	}
}

func TestRetentionJanitor(t *testing.T) {
	e := setup(t)
	ctx := context.Background()
	bob := e.userID(t, "bob")
	c := &store.Chat{UserID: bob, Title: "old"}
	if err := e.st.CreateChat(ctx, c); err != nil {
		t.Fatal(err)
	}
	var s store.Session
	if code := e.call(t, "bob", "POST", "/v1/sessions", map[string]any{"model": "fake"}, &s); code != 201 {
		t.Fatal(code)
	}
	if code, _, _ := e.raw(t, "bob", "PUT", fileURL(s.ID, "a.txt"), []byte("x")); code != 201 && code != 200 {
		t.Fatal(code)
	}
	// Off by default: nothing is deleted however old.
	e.server.clock = func() time.Time { return time.Now().AddDate(1, 0, 0) }
	e.server.Janitor(ctx)
	if _, err := e.st.GetChat(ctx, c.ID); err != nil {
		t.Fatal("chat deleted with retention off")
	}
	e.srvCfg.Retention.ChatDays, e.srvCfg.Retention.SessionDays = 30, 30
	e.server.clock = func() time.Time { return time.Now().AddDate(0, 0, 10) }
	e.server.Janitor(ctx)
	if _, err := e.st.GetChat(ctx, c.ID); err != nil {
		t.Fatal("chat deleted too early")
	}
	e.server.clock = func() time.Time { return time.Now().AddDate(0, 0, 31) }
	e.server.Janitor(ctx)
	if _, err := e.st.GetChat(ctx, c.ID); err == nil {
		t.Fatal("old chat kept")
	}
	if _, err := e.st.GetSession(ctx, s.ID); err == nil {
		t.Fatal("old session kept")
	}
	if _, err := os.Stat(filepath.Join(e.ws, s.ID)); !os.IsNotExist(err) {
		t.Fatalf("workspace kept: %v", err)
	}
}

func TestExport(t *testing.T) {
	e := setup(t)
	ctx := context.Background()
	alice := e.userID(t, "alice")
	e.model.steps = []llm.Message{llm.TextMessage(llm.RoleAssistant, "the agent answer")}
	var s store.Session
	if c := e.call(t, "alice", "POST", "/v1/sessions", map[string]any{"model": "fake", "title": "My session"}, &s); c != 201 {
		t.Fatal(c)
	}
	if c := e.call(t, "alice", "POST", "/v1/sessions/"+s.ID+"/messages", map[string]string{"text": "please help"}, nil); c != 202 {
		t.Fatal(c)
	}
	waitFor(t, e, s.ID, "run_finished", 0)
	ch := &store.Chat{UserID: alice, Title: "Trip plans"}
	if err := e.st.CreateChat(ctx, ch); err != nil {
		t.Fatal(err)
	}
	a := &store.ChatAttachment{UserID: alice, ChatID: ch.ID, Name: "../../evil\n.txt", MediaType: "text/plain", Data: []byte("attached bytes")}
	if err := e.st.CreateChatAttachment(ctx, a); err != nil {
		t.Fatal(err)
	}
	m := &store.ChatMessage{ChatID: ch.ID, Role: store.ChatUser, Content: `{"text":"where to go?"}`, Status: store.ChatDone, Attachments: []string{a.ID}}
	if err := e.st.AddChatMessage(ctx, alice, m); err != nil {
		t.Fatal(err)
	}
	if c, _, _ := e.raw(t, "alice", "PUT", "/v1/library/files?name=doc.txt", []byte("library bytes")); c != 201 {
		t.Fatal(c)
	}
	if err := e.st.CreateSkill(ctx, &store.Skill{UserID: alice, Name: "notes", Files: map[string]string{"SKILL.md": "skill body", "ref/x.md": "ref"}, Enabled: true}); err != nil {
		t.Fatal(err)
	}
	// Bob's chat must not appear in Alice's export.
	other := &store.Chat{UserID: e.userID(t, "bob"), Title: "Bob private"}
	if err := e.st.CreateChat(ctx, other); err != nil {
		t.Fatal(err)
	}

	code, h, body := e.raw(t, "alice", "GET", "/v1/me/export", nil)
	if code != 200 || h.Get("Content-Type") != "application/zip" || !strings.Contains(h.Get("Content-Disposition"), "attachment") {
		t.Fatalf("export: %d %v", code, h)
	}
	zr, err := zip.NewReader(bytes.NewReader(body), int64(len(body)))
	if err != nil {
		t.Fatal(err)
	}
	files := map[string]string{}
	for _, f := range zr.File {
		if strings.Contains(f.Name, "..") || strings.HasPrefix(f.Name, "/") || strings.ContainsAny(f.Name, "\n\\") {
			t.Fatalf("unsafe name in zip: %q", f.Name)
		}
		rc, _ := f.Open()
		b, _ := io.ReadAll(rc)
		rc.Close()
		files[f.Name] = string(b)
	}
	want := map[string]string{
		"README.txt":                 "Not included",
		"account.json":               "alice@example.com",
		"chats/" + ch.ID + ".json":   "where to go?",
		"chats/" + ch.ID + ".md":     "# Trip plans",
		"sessions/" + s.ID + ".json": "please help",
		"sessions/" + s.ID + ".md":   "the agent answer",
		"library/library.json":       "doc.txt",
		"usage.csv":                  "fake",
	}
	for name, part := range want {
		if !strings.Contains(files[name], part) {
			t.Errorf("%s: want %q in %q", name, part, files[name])
		}
	}
	found := map[string]bool{}
	for name, b := range files {
		switch {
		case strings.HasPrefix(name, "chats/"+ch.ID+"/files/"):
			found["attachment"] = b == "attached bytes"
		case strings.HasPrefix(name, "library/files/") && strings.HasSuffix(name, "-doc.txt"):
			found["library"] = b == "library bytes"
		case strings.HasPrefix(name, "skills/notes-") && strings.HasSuffix(name, "/ref/x.md"):
			found["skill"] = b == "ref"
		}
		if strings.Contains(b, "Bob private") || strings.Contains(name, other.ID) {
			t.Fatalf("another user's chat in the export: %s", name)
		}
	}
	for _, k := range []string{"attachment", "library", "skill"} {
		if !found[k] {
			t.Errorf("%s missing from export: %v", k, keys(files))
		}
	}
	if code, h, _ := e.raw(t, "alice", "GET", "/v1/me/export", nil); code != 429 || h.Get("Retry-After") == "" {
		t.Fatalf("second export: %d", code)
	}
	es, _ := e.st.ListAudit(ctx, 50)
	ok := false
	for _, x := range es {
		ok = ok || (x.Action == "user.export" && x.ActorID == alice)
	}
	if !ok {
		t.Fatal("export not audited")
	}
}

func keys(m map[string]string) []string {
	var out []string
	for k := range m {
		out = append(out, k)
	}
	return out
}

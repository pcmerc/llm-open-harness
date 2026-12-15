package server

import (
	"compress/gzip"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"io"
	"net/http"
	"os"
	"strings"
	"sync"
	"testing"

	"github.com/pcmerc/llm-open-harness/internal/chat"
	"github.com/pcmerc/llm-open-harness/internal/docs"
	"github.com/pcmerc/llm-open-harness/internal/llm"
	"github.com/pcmerc/llm-open-harness/internal/store"
)

type artifactDetail struct {
	Chat      store.Chat  `json:"chat"`
	Messages  []chat.View `json:"messages"`
	Artifacts []struct {
		store.ChatArtifact
		VersionList []store.ArtifactVersion `json:"version_list"`
	} `json:"artifacts"`
}

func lastUserText(req llm.Request) (text string, toolResult bool) {
	last := req.Messages[len(req.Messages)-1]
	for _, b := range last.Content {
		if b.Type == llm.BlockToolResult {
			return "", true
		}
		text += b.Text
	}
	return text, false
}

func TestChatArtifacts(t *testing.T) {
	e := setup(t)
	var c store.Chat
	e.call(t, "alice", "POST", "/v1/chats", map[string]any{"model": "fake"}, &c)
	base := "/v1/chats/" + c.ID

	// A model with tools creates an artifact.
	var mu sync.Mutex
	var asked, system string
	reply := func(req llm.Request) llm.Message { return llm.TextMessage(llm.RoleAssistant, "Done.") }
	e.model.route = func(_ context.Context, req llm.Request) (llm.Message, bool) {
		mu.Lock()
		defer mu.Unlock()
		text, tr := lastUserText(req)
		if tr {
			return llm.TextMessage(llm.RoleAssistant, "Done."), true
		}
		asked, system = text, req.System
		return reply(req), true
	}
	reply = func(llm.Request) llm.Message {
		return toolUse("t1", chat.ToolCreateArtifact, `{"title":"Trip  plan","type":"markdown","content":"# Plan\nStep one"}`)
	}
	if code, _ := e.stream(t, "alice", base+"/messages", map[string]any{"text": "plan a trip"}); code != 200 {
		t.Fatalf("message: %d", code)
	}
	if !strings.Contains(system, "create_artifact") {
		t.Fatal("prompt doesn't offer artifacts")
	}
	var d artifactDetail
	e.call(t, "alice", "GET", base, nil, &d)
	if len(d.Artifacts) != 1 || d.Artifacts[0].Title != "Trip plan" || len(d.Artifacts[0].VersionList) != 1 ||
		d.Artifacts[0].VersionList[0].Source != store.ArtifactByModel || d.Artifacts[0].VersionList[0].Content != "" {
		t.Fatalf("artifacts: %+v", d.Artifacts)
	}
	aid := d.Artifacts[0].ID
	a1 := d.Messages[1]
	if p := a1.Parts[0]; p.Type != "tool" || p.ArtifactID != aid || p.Version != 1 || p.Content != "Trip plan" || p.Kind != "markdown" {
		t.Fatalf("tool part: %+v", p)
	}

	// The next answer sees it and edits it.
	reply = func(llm.Request) llm.Message {
		return toolUse("t2", chat.ToolUpdateArtifact, `{"id":"`+aid+`","edits":[{"old_text":"Step one","new_text":"Step two"}]}`)
	}
	e.stream(t, "alice", base+"/messages", map[string]any{"text": "change it", "parent_id": a1.ID})
	if !strings.Contains(asked, `<artifact id="`+aid+`"`) || !strings.Contains(asked, "Step one") {
		t.Fatalf("artifact not in the prompt:\n%s", asked)
	}
	var v store.ArtifactVersion
	if code := e.call(t, "alice", "GET", base+"/artifacts/"+aid+"/versions/2", nil, &v); code != 200 || v.Content != "# Plan\nStep two" {
		t.Fatalf("version 2: %d %+v", code, v)
	}

	// Regenerating that answer starts a branch where version 2 doesn't exist.
	e.call(t, "alice", "GET", base, nil, &d)
	q2 := d.Messages[2]
	reply = func(llm.Request) llm.Message { return llm.TextMessage(llm.RoleAssistant, "Other take.") }
	e.stream(t, "alice", base+"/regenerate", map[string]any{"message_id": q2.ID})
	if !strings.Contains(asked, "Step one") || strings.Contains(asked, "Step two") {
		t.Fatalf("branch sees another branch's version:\n%s", asked)
	}

	// Models without tools (or any model) write fenced blocks; SVG is kept
	// as written but cleaned when downloaded.
	reply = func(llm.Request) llm.Message {
		return llm.TextMessage(llm.RoleAssistant, "Here it is:\n\n````artifact type=\"svg\" title=\"Logo\"\n"+
			`<svg xmlns="http://www.w3.org/2000/svg" onload="alert(1)"><script>alert(2)</script><rect width="4" height="4"/></svg>`+"\n````\n\nEnjoy.")
	}
	e.call(t, "alice", "GET", base, nil, &d)
	e.stream(t, "alice", base+"/messages", map[string]any{"text": "draw a logo", "parent_id": d.Chat.CurrentLeaf})
	e.call(t, "alice", "GET", base, nil, &d)
	if len(d.Artifacts) != 2 {
		t.Fatalf("fenced block not saved: %+v", d.Artifacts)
	}
	logo := d.Artifacts[0]
	if logo.Kind != "svg" {
		logo = d.Artifacts[1]
	}
	last := d.Messages[len(d.Messages)-1]
	var kinds []string
	for _, p := range last.Parts {
		kinds = append(kinds, p.Type)
		if p.Type == "text" && strings.Contains(p.Text, "<svg") {
			t.Fatal("fenced block left in the text")
		}
	}
	if strings.Join(kinds, ",") != "text,artifact,text" || last.Parts[1].ArtifactID != logo.ID {
		t.Fatalf("parts: %+v", last.Parts)
	}
	code, h, body := e.raw(t, "alice", "GET", base+"/artifacts/"+logo.ID+"/versions/1/download", nil)
	if code != 200 || strings.Contains(string(body), "alert") || !strings.Contains(string(body), "<rect") ||
		h.Get("Content-Type") != "image/svg+xml" || !strings.Contains(h.Get("Content-Disposition"), `filename=Logo.svg`) ||
		!strings.Contains(h.Get("Content-Security-Policy"), "sandbox") {
		t.Fatalf("download: %d %v %s", code, h, body)
	}
	if code, h, body := e.raw(t, "alice", "GET", base+"/artifacts/"+aid+"/versions/2/download", nil); code != 200 ||
		string(body) != "# Plan\nStep two" || !strings.Contains(h.Get("Content-Disposition"), "Trip plan.md") {
		t.Fatalf("markdown download: %d %v %s", code, h, body)
	}

	// The owner edits; the edit is checked by the model's rules.
	if code := e.call(t, "alice", "POST", base+"/artifacts/"+aid+"/versions", map[string]any{"content": "# Plan\nStep three"}, &v); code != 201 ||
		v.Source != store.ArtifactByUser || v.Title != "Trip plan" || v.MessageID == "" {
		t.Fatalf("edit: %d %+v", code, v)
	}
	for _, bad := range []map[string]any{{"content": " "}, {"content": "a\x00b"}} {
		if code := e.call(t, "alice", "POST", base+"/artifacts/"+aid+"/versions", bad, nil); code != 400 {
			t.Fatalf("bad edit %v: %d", bad, code)
		}
	}
	if code := e.call(t, "alice", "POST", base+"/artifacts/"+logo.ID+"/versions", map[string]any{"content": "<svg><g></svg>"}, nil); code != 400 {
		t.Fatalf("broken svg edit: %d", code)
	}

	// Other users see nothing; a reader of a shared chat reads but can't
	// change or save.
	for _, who := range []string{"bob", "admin"} {
		if code := e.call(t, who, "GET", base+"/artifacts/"+aid+"/versions/1", nil, nil); code != 404 {
			t.Fatalf("%s reads: %d", who, code)
		}
		if code := e.call(t, who, "GET", "/v1/artifacts", nil, nil); code != 200 {
			t.Fatalf("%s list: %d", who, code)
		}
	}
	if code := e.call(t, "alice", "POST", base+"/shares", map[string]string{"email": "bob@example.com"}, nil); code != 201 {
		t.Fatalf("share: %d", code)
	}
	var bd artifactDetail
	if code := e.call(t, "bob", "GET", base, nil, &bd); code != 200 || len(bd.Artifacts) != 2 {
		t.Fatalf("shared chat: %d %d", code, len(bd.Artifacts))
	}
	if code := e.call(t, "bob", "GET", base+"/artifacts/"+aid+"/versions/3", nil, &v); code != 200 || v.Content != "# Plan\nStep three" {
		t.Fatalf("shared read: %d", code)
	}
	if code := e.call(t, "bob", "POST", base+"/artifacts/"+aid+"/versions", map[string]any{"content": "mine"}, nil); code != 404 {
		t.Fatalf("shared edit: %d", code)
	}
	if code := e.call(t, "bob", "POST", base+"/artifacts/"+aid+"/save", map[string]any{"target": "library"}, nil); code != 404 {
		t.Fatalf("shared save: %d", code)
	}
	var bl []map[string]any
	if e.call(t, "bob", "GET", "/v1/artifacts", nil, &bl); len(bl) != 0 {
		t.Fatal("bob lists alice's artifacts")
	}

	// An artifact is only reachable through its own chat.
	var other store.Chat
	e.call(t, "alice", "POST", "/v1/chats", map[string]any{}, &other)
	if code := e.call(t, "alice", "GET", "/v1/chats/"+other.ID+"/artifacts/"+aid+"/versions/1", nil, nil); code != 404 {
		t.Fatalf("other chat: %d", code)
	}
	if code := e.call(t, "alice", "GET", base+"/artifacts/"+aid+"/versions/x", nil, nil); code != 400 {
		t.Fatalf("bad version: %d", code)
	}

	// Save to the library and to a project.
	var saved struct {
		Item store.LibraryItem     `json:"item"`
		File store.ChatProjectFile `json:"file"`
	}
	if code := e.call(t, "alice", "POST", base+"/artifacts/"+aid+"/save", map[string]any{"target": "library"}, &saved); code != 201 || saved.Item.Name != "Trip plan.md" {
		t.Fatalf("save to library: %d %+v", code, saved)
	}
	if code, _, body := e.raw(t, "alice", "GET", "/v1/library/"+saved.Item.ID+"/content", nil); code != 200 || string(body) != "# Plan\nStep three" {
		t.Fatalf("library content: %d %s", code, body)
	}
	if code := e.call(t, "alice", "POST", base+"/artifacts/"+logo.ID+"/save", map[string]any{"target": "library", "name": "logo.svg"}, &saved); code != 201 {
		t.Fatalf("save svg: %d", code)
	}
	if _, _, body := e.raw(t, "alice", "GET", "/v1/library/"+saved.Item.ID+"/content", nil); strings.Contains(string(body), "alert") {
		t.Fatal("saved svg not cleaned")
	}
	var p store.ChatProject
	e.call(t, "alice", "POST", "/v1/chat/projects", map[string]any{"name": "Trips"}, &p)
	if code := e.call(t, "alice", "POST", base+"/artifacts/"+aid+"/save", map[string]any{"target": "project", "project_id": p.ID, "version": 1}, &saved); code != 201 || saved.File.Name != "Trip plan.md" {
		t.Fatalf("save to project: %d", code)
	}
	var f store.ChatProjectFile
	if e.call(t, "alice", "GET", "/v1/chat/projects/"+p.ID+"/files/"+saved.File.ID, nil, &f); f.Content != "# Plan\nStep one" {
		t.Fatalf("project file: %q", f.Content)
	}
	var bp store.ChatProject
	e.call(t, "bob", "POST", "/v1/chat/projects", map[string]any{"name": "Bob's"}, &bp)
	for _, in := range []map[string]any{{"target": "project", "project_id": bp.ID}, {"target": "elsewhere"}, {"target": "library", "name": "../x"}, {"target": "library", "version": 99}} {
		if code := e.call(t, "alice", "POST", base+"/artifacts/"+aid+"/save", in, nil); code != 404 && code != 400 {
			t.Fatalf("save %v: %d", in, code)
		}
	}

	// The artifacts page lists the caller's own, with their chats.
	var list []struct {
		store.ChatArtifact
		ChatTitle string `json:"chat_title"`
	}
	if e.call(t, "alice", "GET", "/v1/artifacts", nil, &list); len(list) != 2 {
		t.Fatalf("list: %+v", list)
	}
	if e.call(t, "alice", "GET", "/v1/artifacts?q=LOGO", nil, &list); len(list) != 1 || list[0].ID != logo.ID {
		t.Fatalf("search: %+v", list)
	}

	// Deleting the chat deletes its artifacts.
	if code := e.call(t, "alice", "DELETE", base, nil, nil); code != 204 {
		t.Fatalf("delete: %d", code)
	}
	if e.call(t, "alice", "GET", "/v1/artifacts", nil, &list); len(list) != 0 {
		t.Fatal("artifacts outlive their chat")
	}
}

func TestChatArtifactsOff(t *testing.T) {
	e := setup(t)
	e.server.Chat.Cfg.Artifacts.Disabled = true
	var c store.Chat
	e.call(t, "alice", "POST", "/v1/chats", map[string]any{"model": "fake"}, &c)
	var system string
	e.model.route = func(_ context.Context, req llm.Request) (llm.Message, bool) {
		system = req.System
		return llm.TextMessage(llm.RoleAssistant, "````artifact type=\"markdown\" title=\"x\"\nhi\n````"), true
	}
	e.stream(t, "alice", "/v1/chats/"+c.ID+"/messages", map[string]any{"text": "hi"})
	var d artifactDetail
	e.call(t, "alice", "GET", "/v1/chats/"+c.ID, nil, &d)
	if strings.Contains(system, "artifact") || len(d.Artifacts) != 0 || d.Messages[1].Parts[0].Type != "text" {
		t.Fatalf("artifacts made while turned off: %+v", d.Artifacts)
	}
}

// The diagram frame runs vendored Mermaid in a sandbox with no network; the
// vendored file must match the checksum recorded in its README.
func TestDiagramFrame(t *testing.T) {
	e := setup(t)
	resp, err := http.Get(e.srv.URL + "/ui/frame/diagram.html")
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	h := resp.Header
	if resp.StatusCode != 200 || !strings.Contains(h.Get("Content-Security-Policy"), "sandbox allow-scripts") ||
		!strings.Contains(h.Get("Content-Security-Policy"), "default-src 'none'") ||
		strings.Contains(h.Get("Content-Security-Policy"), "allow-same-origin") || h.Get("X-Frame-Options") != "SAMEORIGIN" {
		t.Fatalf("frame: %d %v", resp.StatusCode, h)
	}
	if resp, err := http.Get(e.srv.URL + "/ui/"); err == nil {
		resp.Body.Close()
		if resp.Header.Get("X-Frame-Options") != "DENY" {
			t.Fatal("the app itself can be framed")
		}
	}
	for _, gz := range []bool{true, false} {
		req, _ := http.NewRequest("GET", e.srv.URL+"/ui/vendor/"+mermaidDir+"/mermaid.min.js", nil)
		if gz {
			req.Header.Set("Accept-Encoding", "gzip")
		} else {
			req.Header.Set("Accept-Encoding", "identity")
		}
		resp, err := http.DefaultTransport.RoundTrip(req)
		if err != nil {
			t.Fatal(err)
		}
		var rd io.Reader = resp.Body
		if resp.Header.Get("Content-Encoding") == "gzip" {
			if !gz {
				t.Fatal("gzip sent to a client that didn't accept it")
			}
			zr, err := gzip.NewReader(resp.Body)
			if err != nil {
				t.Fatal(err)
			}
			rd = zr
		} else if gz {
			t.Fatal("not sent gzipped")
		}
		hs := sha256.New()
		_, _ = io.Copy(hs, rd)
		resp.Body.Close()
		if resp.StatusCode != 200 || !strings.HasPrefix(resp.Header.Get("Content-Type"), "text/javascript") ||
			hex.EncodeToString(hs.Sum(nil)) != mermaidSHA256 {
			t.Fatalf("mermaid (gzip %v): %d %v", gz, resp.StatusCode, resp.Header)
		}
	}
	readme, err := os.ReadFile("ui/vendor/" + mermaidDir + "/README.md")
	if err != nil || !strings.Contains(string(readme), mermaidSHA256) {
		t.Fatal("vendor README doesn't record the checksum")
	}
}

// The vendored Mermaid release and the SHA-256 of its mermaid.min.js.
const (
	mermaidDir    = "mermaid-12.4.1"
	mermaidSHA256 = "9b5293fd4b93ee841010d1089147c585d2a29a7f9605070d2a0d8d3c32f90820"
)

func TestArtifactFormats(t *testing.T) {
	e := setup(t)
	var c store.Chat
	e.call(t, "alice", "POST", "/v1/chats", map[string]any{"model": "fake"}, &c)
	base := "/v1/chats/" + c.ID
	answer := "Made these.\n\n````artifact type=\"markdown\" title=\"Q3 report\"\n# Q3 report\n\nRevenue **grew**. [Site](https://example.com)\n\n| A | B |\n|---|---|\n| 1 | 2 |\n````\n\n" +
		"````artifact type=\"sheet\" title=\"Budget\"\n" + `{"sheets":[{"name":"Plan","formats":{"B":"currency"},"rows":[["Item","Cost"],["Rent",1200],["Total","=SUM(B2:B2)"]]},{"name":"Notes","rows":[["note"],["+cmd|' /C calc'!A0"]]}]}` + "\n````\n\n" +
		"````artifact type=\"sheet\" title=\"Raw\"\nname,value\n@SUM(1),-2\nx,=A1\n````\n\n" +
		"````artifact type=\"slides\" title=\"Deck\"\n# Deck\nIntro\n\n---\n\n## Point\n\n- one\n\nNotes: say it\n````\n\n" +
		"````artifact type=\"code\" language=\"go\" title=\"main\"\npackage main\n````\n"
	e.model.route = func(_ context.Context, req llm.Request) (llm.Message, bool) {
		return llm.TextMessage(llm.RoleAssistant, answer), true
	}
	e.stream(t, "alice", base+"/messages", map[string]any{"text": "make files"})
	var d artifactDetail
	e.call(t, "alice", "GET", base, nil, &d)
	ids := map[string]string{}
	for _, a := range d.Artifacts {
		ids[a.Title] = a.ID
	}
	if len(ids) != 5 {
		t.Fatalf("artifacts: %+v", d.Artifacts)
	}
	dl := func(who, title, query string) (int, http.Header, []byte) {
		return e.raw(t, who, "GET", base+"/artifacts/"+ids[title]+"/versions/1/download"+query, nil)
	}
	text := func(name string, body []byte) string {
		r, err := docs.Extract(context.Background(), name, body)
		if err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		return r.Text
	}
	for _, c := range []struct{ title, query, ctype, name, magic, want string }{
		{"Q3 report", "?format=docx", "wordprocessingml", "Q3 report.docx", "PK", "Revenue grew"},
		{"Q3 report", "?format=pdf", "application/pdf", "Q3 report.pdf", "%PDF", "Revenue grew"},
		{"Budget", "?format=xlsx", "spreadsheetml", "Budget.xlsx", "PK", "Rent"},
		{"Deck", "?format=pptx", "presentationml", "Deck.pptx", "PK", "Point"},
		{"Deck", "?format=pdf", "application/pdf", "Deck.pdf", "%PDF", "Point"},
	} {
		code, h, body := dl("alice", c.title, c.query)
		if code != 200 || !strings.Contains(h.Get("Content-Type"), c.ctype) || !strings.Contains(h.Get("Content-Disposition"), c.name) ||
			!strings.HasPrefix(string(body), c.magic) || h.Get("Content-Security-Policy") == "" {
			t.Fatalf("%s %s: %d %v", c.title, c.query, code, h)
		}
		if got := text(c.name, body); !strings.Contains(got, c.want) {
			t.Errorf("%s %s: text %q lacks %q", c.title, c.query, got, c.want)
		}
	}
	// CSV: one sheet at a time; text that reads as a formula is guarded.
	if code, h, body := dl("alice", "Budget", "?format=csv&sheet=1"); code != 200 || string(body) != "note\n'+cmd|' /C calc'!A0\n" ||
		!strings.Contains(h.Get("Content-Disposition"), "Budget - Notes.csv") {
		t.Errorf("csv: %d %v %q", code, h, body)
	}
	if code, _, body := dl("alice", "Raw", ""); code != 200 || string(body) != "name,value\n'@SUM(1),-2\nx,=A1\n" {
		t.Errorf("csv source: %d %q", code, body)
	}
	if code, _, body := dl("alice", "Budget", ""); code != 200 || !strings.HasPrefix(string(body), `{"sheets"`) {
		t.Errorf("json source: %d %q", code, body)
	}
	for _, c := range []struct {
		title, query string
		code         int
	}{
		{"Budget", "?format=csv&sheet=2", 422}, {"Budget", "?format=csv&sheet=x", 400}, {"main", "?format=pdf", 422},
		{"Q3 report", "?format=exe", 422}, {"Deck", "?format=xlsx", 422},
	} {
		if code, _, body := dl("alice", c.title, c.query); code != c.code {
			t.Errorf("%s %s: %d %s", c.title, c.query, code, body)
		}
	}
	if code, _, _ := dl("bob", "Q3 report", "?format=pdf"); code != 404 {
		t.Errorf("bob downloaded alice's artifact: %d", code)
	}

	// Saving to the library in a format; projects keep the source.
	var saved struct {
		Item store.LibraryItem `json:"item"`
	}
	if code := e.call(t, "alice", "POST", base+"/artifacts/"+ids["Q3 report"]+"/save", map[string]any{"target": "library", "format": "docx"}, &saved); code != 201 || saved.Item.Name != "Q3 report.docx" {
		t.Fatalf("save docx: %d %+v", code, saved)
	}
	var p store.ChatProject
	e.call(t, "alice", "POST", "/v1/chat/projects", map[string]any{"name": "P"}, &p)
	if code := e.call(t, "alice", "POST", base+"/artifacts/"+ids["Q3 report"]+"/save", map[string]any{"target": "project", "project_id": p.ID, "format": "pdf"}, nil); code != 400 {
		t.Errorf("project save in a format: %d", code)
	}
	if code := e.call(t, "alice", "POST", base+"/artifacts/"+ids["Q3 report"]+"/save", map[string]any{"target": "elsewhere", "format": "pdf"}, nil); code != 400 {
		t.Errorf("bad target: %d", code)
	}

	// A busy server says so rather than queueing forever.
	for i := 0; i < cap(e.server.converters); i++ {
		e.server.converters <- struct{}{}
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := e.server.converting(ctx); err == nil {
		t.Error("converting with every converter busy and a cancelled context succeeded")
	}
	for i := 0; i < cap(e.server.converters); i++ {
		<-e.server.converters
	}
}

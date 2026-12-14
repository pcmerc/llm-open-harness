package server

import (
	"context"
	"testing"

	"github.com/pcmerc/llm-open-harness/internal/llm"
	"github.com/pcmerc/llm-open-harness/internal/store"
)

func TestChatSharing(t *testing.T) {
	e := setup(t)
	var c store.Chat
	e.call(t, "alice", "POST", "/v1/chats", map[string]any{"model": "fake"}, &c)
	base := "/v1/chats/" + c.ID

	// An attached text file, so the share covers attachments.
	code, att := e.upload(t, "alice", "/v1/chat/attachments?name=notes.txt", []byte("pelican notes"))
	if code != 201 {
		t.Fatalf("upload: %d", code)
	}
	attID := att["id"].(string)
	e.model.steps = []llm.Message{llm.TextMessage(llm.RoleAssistant, "Pelicans are large water birds.")}
	if code, _ := e.stream(t, "alice", base+"/messages", map[string]any{"text": "Tell me about pelicans", "attachments": []string{attID}}); code != 200 {
		t.Fatalf("send: %d", code)
	}
	// An unsent upload stays private even after sharing.
	_, draft := e.upload(t, "alice", "/v1/chat/attachments?name=draft.txt", []byte("draft"))
	draftID := draft["id"].(string)

	// Before sharing: nobody else, administrators included, can read it.
	for _, who := range []string{"bob", "admin", "viewer"} {
		if code := e.call(t, who, "GET", base, nil, nil); code != 404 {
			t.Fatalf("%s reads unshared chat: %d", who, code)
		}
		if code := e.call(t, who, "GET", "/v1/chat/attachments/"+attID, nil, nil); code != 404 {
			t.Fatalf("%s downloads unshared attachment: %d", who, code)
		}
	}
	// Only the owner manages sharing.
	if code := e.call(t, "bob", "POST", base+"/shares", map[string]string{"email": "bob@example.com"}, nil); code != 404 {
		t.Fatalf("bob shares alice's chat: %d", code)
	}
	if code := e.call(t, "admin", "POST", base+"/shares", map[string]string{"email": "admin@example.com"}, nil); code != 404 {
		t.Fatalf("admin shares alice's chat with themselves: %d", code)
	}
	for email, want := range map[string]int{"nobody@example.com": 404, "alice@example.com": 400, "": 400} {
		if code := e.call(t, "alice", "POST", base+"/shares", map[string]string{"email": email}, nil); code != want {
			t.Errorf("share with %q: %d, want %d", email, code, want)
		}
	}
	var shares []store.Share
	if code := e.call(t, "alice", "POST", base+"/shares", map[string]string{"email": " Viewer@example.com "}, &shares); code != 201 || len(shares) != 1 || shares[0].Email != "viewer@example.com" {
		t.Fatalf("share: %d %+v", code, shares)
	}

	// The viewer (a read-only role) can read the chat and its attachment.
	var d struct {
		chatDetailResp
		Access string            `json:"access"`
		Owner  map[string]string `json:"owner"`
	}
	if code := e.call(t, "viewer", "GET", base, nil, &d); code != 200 || d.Access != "shared" || len(d.Messages) != 2 || d.Owner["email"] != "alice@example.com" {
		t.Fatalf("viewer read: %d %+v", code, d)
	}
	if code := e.call(t, "viewer", "GET", "/v1/chat/attachments/"+attID, nil, nil); code != 200 {
		t.Fatalf("viewer download: %d", code)
	}
	if code := e.call(t, "viewer", "GET", "/v1/chat/attachments/"+draftID, nil, nil); code != 404 {
		t.Fatalf("unsent upload readable through a share: %d", code)
	}
	var owner struct {
		Access string `json:"access"`
	}
	e.call(t, "alice", "GET", base, nil, &owner)
	if owner.Access != "owner" {
		t.Fatalf("owner access %q", owner.Access)
	}
	var list []store.Chat
	e.call(t, "viewer", "GET", "/v1/chats?scope=shared", nil, &list)
	if len(list) != 1 || list[0].ID != c.ID {
		t.Fatalf("shared list: %+v", list)
	}
	e.call(t, "viewer", "GET", "/v1/chats", nil, &list)
	if len(list) != 0 {
		t.Fatalf("shared chat listed as the viewer's own: %+v", list)
	}

	// Shared users can't write, branch, stop, rename, delete or manage shares.
	for _, req := range []struct{ m, p string }{
		{"POST", "/regenerate"}, {"POST", "/leaf"}, {"POST", "/stop"}, {"PATCH", ""}, {"DELETE", ""},
		{"GET", "/shares"}, {"POST", "/shares"}, {"DELETE", "/shares/" + e.userID(t, "bob")},
	} {
		if code := e.call(t, "viewer", req.m, base+req.p, map[string]any{"message_id": d.Messages[0].ID, "title": "x", "email": "bob@example.com"}, nil); code != 404 && code != 403 {
			t.Errorf("viewer %s %s: %d", req.m, req.p, code)
		}
	}
	// bob, an operator with the share, can't post either.
	e.call(t, "alice", "POST", base+"/shares", map[string]string{"email": "bob@example.com"}, nil)
	if code, _ := e.stream(t, "bob", base+"/messages", map[string]any{"text": "hi"}); code != 404 {
		t.Fatalf("shared user posts: %d", code)
	}

	// Search: alice finds her chat by message text; shared users and an
	// administrator searching every user don't.
	type hits struct {
		Hits []store.SearchHit `json:"hits"`
	}
	var h hits
	e.call(t, "alice", "GET", "/v1/search?q=water+birds", nil, &h)
	if len(h.Hits) != 1 || h.Hits[0].Kind != "chat_message" || h.Hits[0].ChatID != c.ID {
		t.Fatalf("alice search: %+v", h.Hits)
	}
	e.call(t, "alice", "GET", "/v1/search?q=pelican&scope=chats", nil, &h)
	for _, x := range h.Hits {
		if x.Kind != "chat" && x.Kind != "chat_message" {
			t.Fatalf("scope=chats returned %s", x.Kind)
		}
	}
	if len(h.Hits) < 2 { // the title and the message
		t.Fatalf("scope=chats: %+v", h.Hits)
	}
	for _, who := range []string{"bob", "admin"} {
		e.call(t, who, "GET", "/v1/search?q=water+birds&all=true", nil, &h)
		if len(h.Hits) != 0 {
			t.Fatalf("%s finds alice's chat: %+v", who, h.Hits)
		}
	}

	// The viewer leaves; the owner removes bob.
	if code := e.call(t, "viewer", "DELETE", base+"/shares/"+e.userID(t, "viewer"), nil, nil); code != 204 {
		t.Fatalf("leave: %d", code)
	}
	if code := e.call(t, "viewer", "GET", base, nil, nil); code != 404 {
		t.Fatalf("read after leaving: %d", code)
	}
	if code := e.call(t, "alice", "DELETE", base+"/shares/"+e.userID(t, "bob"), nil, nil); code != 204 {
		t.Fatalf("unshare: %d", code)
	}
	if code := e.call(t, "bob", "GET", "/v1/chat/attachments/"+attID, nil, nil); code != 404 {
		t.Fatalf("download after unshare: %d", code)
	}

	audits, _ := e.st.ListAudit(context.Background(), 100)
	seen := map[string]int{}
	for _, a := range audits {
		if a.Target == c.ID {
			seen[a.Action]++
		}
	}
	if seen["chat.share"] != 2 || seen["chat.unshare"] != 2 {
		t.Fatalf("audit: %v", seen)
	}
}

package store

import (
	"context"
	"encoding/json"
	"errors"
	"testing"
)

func TestChatSharesAndSearch(t *testing.T) {
	for driver, dsn := range dialects(t) {
		for _, sealed := range []bool{false, true} {
			name := driver + "/plain"
			if sealed {
				name = driver + "/sealed"
			}
			t.Run(name, func(t *testing.T) {
				ctx := context.Background()
				s, err := Open(ctx, driver, dsn)
				if err != nil {
					t.Fatal(err)
				}
				defer s.Close()
				if sealed {
					s.Keys = keyring(t, 1)
				}
				owner := &User{Email: NewID() + "@example.com", Role: "operator"}
				reader := &User{Email: NewID() + "@example.com", Role: "viewer"}
				for _, x := range []*User{owner, reader} {
					if err := s.CreateUser(ctx, x); err != nil {
						t.Fatal(err)
					}
				}
				word := "zebra" + NewID()[:8]

				c := &Chat{UserID: owner.ID, Title: "Plans about " + word}
				if err := s.CreateChat(ctx, c); err != nil {
					t.Fatal(err)
				}
				// Stored the way the chat runner writes it (encoding/json, so & is \u0026).
				ut, _ := json.Marshal(map[string]string{"text": "Tell me about the " + word + ` & co. "deal"`})
				u := &ChatMessage{ChatID: c.ID, Role: ChatUser, Status: ChatDone, Content: string(ut)}
				if err := s.AddChatMessage(ctx, owner.ID, u); err != nil {
					t.Fatal(err)
				}
				a := &ChatMessage{ChatID: c.ID, ParentID: u.ID, Role: ChatAssistant, Status: ChatDone,
					Content: `{"turn":[{"role":"assistant","content":[{"type":"text","text":"The answer mentions ` + word + ` twice: ` + word + `. Ask R&D."}]},` +
						`{"role":"user","content":[{"type":"tool_result","tool_output":"page text only-in-tool-output"}]}]}`}
				if err := s.AddChatMessage(ctx, owner.ID, a); err != nil {
					t.Fatal(err)
				}
				// The reader has a chat of their own with the same word.
				rc := &Chat{UserID: reader.ID, Title: "Reader " + word}
				if err := s.CreateChat(ctx, rc); err != nil {
					t.Fatal(err)
				}

				hits, err := s.SearchChats(ctx, owner.ID, word, 20)
				if err != nil {
					t.Fatal(err)
				}
				kinds := map[string]int{}
				for _, h := range hits {
					kinds[h.Kind]++
					if h.ChatID != c.ID {
						t.Errorf("hit from another chat: %+v", h)
					}
					if h.Kind == "chat_message" && h.Title != c.Title {
						t.Errorf("message hit title %q", h.Title)
					}
				}
				if kinds["chat"] != 1 || kinds["chat_message"] != 2 {
					t.Errorf("hits %v: %+v", kinds, hits)
				}
				// Characters JSON escapes still match; tool output doesn't.
				if hits, _ := s.SearchChats(ctx, owner.ID, `& co. "deal"`, 20); len(hits) != 1 {
					t.Errorf("escaped text: %+v", hits)
				}
				if hits, _ := s.SearchChats(ctx, owner.ID, "r&d", 20); len(hits) != 1 { // written unescaped
					t.Errorf("unescaped text: %+v", hits)
				}
				if hits, _ := s.SearchChats(ctx, owner.ID, "only-in-tool-output", 20); len(hits) != 0 {
					t.Errorf("tool output searched: %+v", hits)
				}
				if _, err := s.SearchChats(ctx, "", word, 20); err == nil {
					t.Error("search without a user allowed")
				}

				// Sharing.
				if ok, _ := s.IsChatSharedWith(ctx, c.ID, reader.ID); ok {
					t.Fatal("shared before sharing")
				}
				for range 2 { // twice is a no-op
					if err := s.AddChatShare(ctx, c.ID, reader.ID, owner.ID); err != nil {
						t.Fatal(err)
					}
				}
				if ok, _ := s.IsChatSharedWith(ctx, c.ID, reader.ID); !ok {
					t.Fatal("not shared")
				}
				sh, err := s.ListChatShares(ctx, c.ID)
				if err != nil || len(sh) != 1 || sh[0].UserID != reader.ID || sh[0].Email != reader.Email {
					t.Fatalf("shares %+v %v", sh, err)
				}
				list, err := s.ListChatsSharedWith(ctx, reader.ID, 10)
				if err != nil || len(list) != 1 || list[0].ID != c.ID || list[0].Title != c.Title {
					t.Fatalf("shared with reader %+v %v", list, err)
				}
				// A shared chat isn't the reader's: it isn't in their search.
				hits, _ = s.SearchChats(ctx, reader.ID, word, 20)
				for _, h := range hits {
					if h.ChatID == c.ID {
						t.Errorf("shared chat in reader's search: %+v", h)
					}
				}
				if err := s.RemoveChatShare(ctx, c.ID, reader.ID); err != nil {
					t.Fatal(err)
				}
				if err := s.RemoveChatShare(ctx, c.ID, reader.ID); !errors.Is(err, ErrNotFound) {
					t.Errorf("second remove: %v", err)
				}

				// Deleting the chat removes its shares.
				if err := s.AddChatShare(ctx, c.ID, reader.ID, owner.ID); err != nil {
					t.Fatal(err)
				}
				if err := s.DeleteChat(ctx, c.ID); err != nil {
					t.Fatal(err)
				}
				var n int
				if err := s.queryRow(ctx, `SELECT COUNT(*) FROM chat_shares WHERE chat_id=?`, c.ID).Scan(&n); err != nil || n != 0 {
					t.Errorf("shares left after delete: %d %v", n, err)
				}
			})
		}
	}
}

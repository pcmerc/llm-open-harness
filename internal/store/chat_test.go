package store

import (
	"bytes"
	"context"
	"errors"
	"testing"
	"time"
)

var chatTables = []string{"chats", "chat_messages", "chat_attachments", "chat_projects", "chat_project_files", "chat_memories"}

func TestChatStore(t *testing.T) {
	for driver, dsn := range dialects(t) {
		t.Run(driver, func(t *testing.T) {
			ctx := context.Background()
			s, err := Open(ctx, driver, dsn)
			if err != nil {
				t.Fatal(err)
			}
			defer s.Close()
			s.Keys = keyring(t, 1)
			u := &User{Email: NewID() + "@example.com", Role: "operator"}
			other := &User{Email: NewID() + "@example.com", Role: "operator"}
			for _, x := range []*User{u, other} {
				if err := s.CreateUser(ctx, x); err != nil {
					t.Fatal(err)
				}
			}
			secret := "HUSH-" + NewID()[:10]

			// Project with a knowledge file.
			p := &ChatProject{UserID: u.ID, Name: "proj " + secret, Description: "desc " + secret, Instructions: "instr " + secret}
			if err := s.CreateChatProject(ctx, p); err != nil {
				t.Fatal(err)
			}
			f := &ChatProjectFile{ProjectID: p.ID, UserID: u.ID, Name: "notes " + secret, Content: "know " + secret}
			if err := s.CreateChatProjectFile(ctx, f); err != nil {
				t.Fatal(err)
			}
			if n, size, err := s.ChatProjectFilesSize(ctx, p.ID); err != nil || n != 1 || size != int64(len(f.Content)) {
				t.Fatalf("files size %d %d %v", n, size, err)
			}
			files, err := s.ListChatProjectFiles(ctx, p.ID, false)
			if err != nil || len(files) != 1 || files[0].Name != f.Name || files[0].Content != "" {
				t.Fatalf("files: %+v %v", files, err)
			}
			if files, _ = s.ListChatProjectFiles(ctx, p.ID, true); files[0].Content != f.Content {
				t.Fatalf("file content: %+v", files[0])
			}

			c := &Chat{UserID: u.ID, ProjectID: p.ID, Title: "title " + secret, Model: "m"}
			if err := s.CreateChat(ctx, c); err != nil {
				t.Fatal(err)
			}

			// Attachments: only the uploader's own unsent files bind.
			att := &ChatAttachment{UserID: u.ID, Name: "pic " + secret + ".png", MediaType: "image/png", Data: []byte("img " + secret)}
			if err := s.CreateChatAttachment(ctx, att); err != nil {
				t.Fatal(err)
			}
			foreign := &ChatAttachment{UserID: other.ID, Name: "x.png", MediaType: "image/png", Data: []byte("x")}
			if err := s.CreateChatAttachment(ctx, foreign); err != nil {
				t.Fatal(err)
			}
			// Text read from attachments is kept (sealed) and can be set later.
			doc := &ChatAttachment{UserID: u.ID, Name: "d.docx", MediaType: "application/zip", Data: []byte("PK"),
				Text: "doc text " + secret, Pages: 2, TextSource: TextFromDocument}
			if err := s.CreateChatAttachment(ctx, doc); err != nil {
				t.Fatal(err)
			}
			if got, err := s.GetChatAttachment(ctx, doc.ID); err != nil || got.Text != doc.Text || got.Pages != 2 || got.TextSource != TextFromDocument {
				t.Fatalf("document text: %+v %v", got, err)
			}
			if err := s.SetChatAttachmentText(ctx, att.ID, "a picture of "+secret, TextFromVision, 0); err != nil {
				t.Fatal(err)
			}
			if got, _ := s.GetChatAttachment(ctx, att.ID); got.Text != "a picture of "+secret || got.TextSource != TextFromVision {
				t.Fatalf("vision text: %+v", got)
			}
			if err := s.DeleteUnboundChatAttachment(ctx, u.ID, doc.ID); err != nil {
				t.Fatal(err)
			}
			bad := &ChatMessage{ChatID: c.ID, Role: ChatUser, Content: "q", Status: ChatDone, Attachments: []string{att.ID, foreign.ID}}
			if err := s.AddChatMessage(ctx, u.ID, bad); !errors.Is(err, ErrNotFound) {
				t.Fatalf("foreign attachment bound: %v", err)
			}
			if n, _ := s.CountUnboundChatAttachments(ctx, u.ID); n != 1 {
				t.Fatalf("failed message bound an attachment: %d", n)
			}

			// A tree: q1 -> a1, a1' (regenerated); q1' (edited) -> a2.
			q1 := &ChatMessage{ChatID: c.ID, Role: ChatUser, Content: "question " + secret, Status: ChatDone, Attachments: []string{att.ID}}
			if err := s.AddChatMessage(ctx, u.ID, q1); err != nil {
				t.Fatal(err)
			}
			again := &ChatMessage{ChatID: c.ID, Role: ChatUser, Content: "q", Status: ChatDone, Attachments: []string{att.ID}}
			if err := s.AddChatMessage(ctx, u.ID, again); !errors.Is(err, ErrNotFound) {
				t.Fatalf("attachment bound twice: %v", err)
			}
			a1 := &ChatMessage{ChatID: c.ID, ParentID: q1.ID, Role: ChatAssistant, Content: "", Status: ChatStreaming, Model: "m"}
			if err := s.AddChatMessage(ctx, u.ID, a1); err != nil {
				t.Fatal(err)
			}
			a1.Content, a1.Status, a1.Error, a1.InputTokens, a1.OutputTokens = "answer "+secret, ChatError, "boom "+secret, 5, 7
			if err := s.UpdateChatMessage(ctx, a1); err != nil {
				t.Fatal(err)
			}
			a1b := &ChatMessage{ChatID: c.ID, ParentID: q1.ID, Role: ChatAssistant, Content: "again", Status: ChatStreaming}
			if err := s.AddChatMessage(ctx, u.ID, a1b); err != nil {
				t.Fatal(err)
			}
			if err := s.FailStreamingChatMessages(ctx, c.ID); err != nil {
				t.Fatal(err)
			}
			q1e := &ChatMessage{ChatID: c.ID, Role: ChatUser, Content: "edited", Status: ChatDone}
			if err := s.AddChatMessage(ctx, u.ID, q1e); err != nil {
				t.Fatal(err)
			}
			gc, err := s.GetChat(ctx, c.ID)
			if err != nil || gc.CurrentLeaf != q1e.ID || gc.Title != c.Title || gc.Running {
				t.Fatalf("chat: %+v %v", gc, err)
			}
			if err := s.SetChatLeaf(ctx, c.ID, a1.ID); err != nil {
				t.Fatal(err)
			}
			msgs, err := s.ListChatMessages(ctx, c.ID)
			if err != nil || len(msgs) != 4 {
				t.Fatalf("messages: %d %v", len(msgs), err)
			}
			byID := map[string]*ChatMessage{}
			for _, m := range msgs {
				byID[m.ID] = m
			}
			g := byID[a1.ID]
			if g.Content != a1.Content || g.Error != a1.Error || g.Status != ChatError || g.InputTokens != 5 || g.ParentID != q1.ID {
				t.Fatalf("a1: %+v", g)
			}
			if byID[a1b.ID].Status != ChatStopped {
				t.Fatalf("streaming answer not marked stopped: %+v", byID[a1b.ID])
			}
			if gq := byID[q1.ID]; len(gq.Attachments) != 1 || gq.Attachments[0] != att.ID {
				t.Fatalf("q1 attachments: %+v", gq)
			}
			ga, err := s.GetChatAttachment(ctx, att.ID)
			if err != nil || !bytes.Equal(ga.Data, att.Data) || ga.Name != att.Name || ga.MessageID != q1.ID || ga.ChatID != c.ID {
				t.Fatalf("attachment: %+v %v", ga, err)
			}
			if l, _ := s.ListChatAttachments(ctx, c.ID); len(l) != 1 || l[0].Data != nil {
				t.Fatalf("attachment list: %+v", l)
			}
			if err := s.DeleteUnboundChatAttachment(ctx, u.ID, att.ID); !errors.Is(err, ErrNotFound) {
				t.Fatalf("deleted a sent attachment: %v", err)
			}

			// Run lease: one answer at a time; stop is seen by the runner.
			until := time.Now().Add(time.Minute)
			if err := s.StartChatRun(ctx, c.ID, until); err != nil {
				t.Fatal(err)
			}
			if err := s.StartChatRun(ctx, c.ID, until); !errors.Is(err, ErrChatBusy) {
				t.Fatalf("second run: %v", err)
			}
			if err := s.StartChatRun(ctx, "nope", until); !errors.Is(err, ErrNotFound) {
				t.Fatalf("missing chat: %v", err)
			}
			if gc, _ := s.GetChat(ctx, c.ID); !gc.Running {
				t.Fatal("chat not running")
			}
			if stop, err := s.ExtendChatRun(ctx, c.ID, until); err != nil || stop {
				t.Fatalf("extend: %v %v", stop, err)
			}
			if err := s.RequestChatStop(ctx, c.ID); err != nil {
				t.Fatal(err)
			}
			if stop, _ := s.ExtendChatRun(ctx, c.ID, until); !stop {
				t.Fatal("stop not seen")
			}
			if err := s.EndChatRun(ctx, c.ID); err != nil {
				t.Fatal(err)
			}
			if err := s.StartChatRun(ctx, c.ID, until); err != nil {
				t.Fatalf("run after end: %v", err)
			}
			_ = s.EndChatRun(ctx, c.ID)

			// Memories and the per-user switch.
			if on, err := s.ChatMemoryEnabled(ctx, u.ID); err != nil || !on {
				t.Fatalf("memory default: %v %v", on, err)
			}
			for _, on := range []bool{false, false, true} {
				if err := s.SetChatMemoryEnabled(ctx, u.ID, on); err != nil {
					t.Fatal(err)
				}
				if got, _ := s.ChatMemoryEnabled(ctx, u.ID); got != on {
					t.Fatalf("memory enabled %v, want %v", got, on)
				}
			}
			mem := &ChatMemory{UserID: u.ID, Content: "likes " + secret, ChatID: c.ID}
			if err := s.CreateChatMemory(ctx, mem); err != nil {
				t.Fatal(err)
			}
			if err := s.UpdateChatMemory(ctx, other.ID, mem.ID, "hijack"); !errors.Is(err, ErrNotFound) {
				t.Fatalf("other user edited a memory: %v", err)
			}
			if err := s.UpdateChatMemory(ctx, u.ID, mem.ID, "prefers "+secret); err != nil {
				t.Fatal(err)
			}
			if ms, err := s.ListChatMemories(ctx, u.ID); err != nil || len(ms) != 1 || ms[0].Content != "prefers "+secret {
				t.Fatalf("memories: %+v %v", ms, err)
			}
			if ms, _ := s.ListChatMemories(ctx, other.ID); len(ms) != 0 {
				t.Fatal("memories leak between users")
			}

			// Nothing user-written is readable in the database.
			for _, leak := range []string{secret, "edited", "again"} {
				if rawTables(t, s, leak, chatTables...) {
					t.Fatalf("%q stored in clear", leak)
				}
			}

			// Re-encrypt with a new key, then read with only the new key.
			s.Keys = keyring(t, 2, 1)
			if _, err := s.Reencrypt(ctx, nil); err != nil {
				t.Fatal(err)
			}
			s.Keys = keyring(t, 2)
			if gc, err := s.GetChat(ctx, c.ID); err != nil || gc.Title != c.Title {
				t.Fatalf("after reencrypt: %+v %v", gc, err)
			}
			if ga, err := s.GetChatAttachment(ctx, att.ID); err != nil || !bytes.Equal(ga.Data, att.Data) {
				t.Fatalf("attachment after reencrypt: %v", err)
			}
			if _, err := s.ListChatMessages(ctx, c.ID); err != nil {
				t.Fatal(err)
			}
			if files, err := s.ListChatProjectFiles(ctx, p.ID, true); err != nil || files[0].Content != f.Content {
				t.Fatalf("files after reencrypt: %v", err)
			}
			if _, err := s.ListChatMemories(ctx, u.ID); err != nil {
				t.Fatal(err)
			}

			// Pruning removes only old unsent uploads.
			if n, err := s.PruneChatAttachments(ctx, time.Now().Add(time.Hour)); err != nil || n != 1 {
				t.Fatalf("prune: %d %v", n, err)
			}
			if _, err := s.GetChatAttachment(ctx, att.ID); err != nil {
				t.Fatal("pruned a sent attachment")
			}

			// Deleting the project keeps its chats; deleting a chat removes
			// its messages and attachments.
			if err := s.DeleteChatProject(ctx, p.ID); err != nil {
				t.Fatal(err)
			}
			if gc, _ := s.GetChat(ctx, c.ID); gc.ProjectID != "" {
				t.Fatal("chat still in deleted project")
			}
			if err := s.DeleteChat(ctx, c.ID); err != nil {
				t.Fatal(err)
			}
			if _, err := s.GetChatAttachment(ctx, att.ID); !errors.Is(err, ErrNotFound) {
				t.Fatal("attachment survived its chat")
			}
			if msgs, _ := s.ListChatMessages(ctx, c.ID); len(msgs) != 0 {
				t.Fatal("messages survived their chat")
			}
		})
	}
}

// Messages added within one millisecond still list in the order added.
func TestChatMessageOrder(t *testing.T) {
	for driver, dsn := range dialects(t) {
		t.Run(driver, func(t *testing.T) {
			ctx := context.Background()
			s, err := Open(ctx, driver, dsn)
			if err != nil {
				t.Fatal(err)
			}
			defer s.Close()
			u := &User{Email: NewID() + "@example.com", Role: "operator"}
			if err := s.CreateUser(ctx, u); err != nil {
				t.Fatal(err)
			}
			c := &Chat{UserID: u.ID, Model: "m"}
			if err := s.CreateChat(ctx, c); err != nil {
				t.Fatal(err)
			}
			var ids []string
			parent := ""
			for range 20 {
				m := &ChatMessage{ChatID: c.ID, ParentID: parent, Role: ChatUser, Content: "{}", Status: ChatDone}
				if err := s.AddChatMessage(ctx, u.ID, m); err != nil {
					t.Fatal(err)
				}
				ids = append(ids, m.ID)
			}
			all, err := s.ListChatMessages(ctx, c.ID)
			if err != nil || len(all) != len(ids) {
				t.Fatalf("%d messages: %v", len(all), err)
			}
			for i, m := range all {
				if m.ID != ids[i] {
					t.Fatalf("message %d out of order", i)
				}
			}
		})
	}
}

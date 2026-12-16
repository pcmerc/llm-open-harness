package store

import (
	"context"
	"errors"
	"strings"
	"testing"
)

func TestAssistants(t *testing.T) {
	for driver, dsn := range dialects(t) {
		t.Run(driver, func(t *testing.T) {
			ctx := context.Background()
			s, err := Open(ctx, driver, dsn)
			if err != nil {
				t.Fatal(err)
			}
			defer s.Close()
			s.Keys = keyring(t, 1)
			must := func(err error) {
				t.Helper()
				if err != nil {
					t.Fatal(err)
				}
			}
			mk := func() *User {
				u := &User{Email: NewID() + "@example.com", Role: "operator"}
				must(s.CreateUser(ctx, u))
				return u
			}
			owner, editor, member, other, admin := mk(), mk(), mk(), mk(), mk()

			a := &Assistant{UserID: owner.ID, Spec: AssistantSpec{Name: "Contract helper", Instructions: "Be precise.",
				Starters: []string{"Review this NDA"}, Modes: map[string]string{"search": ModeOn, "image": ModeHidden}, ToolsAll: true}}
			must(s.CreateAssistant(ctx, a))
			got, err := s.GetAssistant(ctx, a.ID)
			must(err)
			if got.Spec.Name != "Contract helper" || got.Spec.Mode("search") != ModeOn || got.Spec.Mode("image") != ModeHidden ||
				got.Spec.Mode("research") != ModeOff || got.Draft != nil || got.Org || !got.Spec.AllowsTool("mcp__x__y") || got.Spec.AllowsSkill("s") {
				t.Fatalf("got %+v", got)
			}
			// The spec is sealed at rest.
			var raw string
			must(s.queryRow(ctx, `SELECT spec FROM assistants WHERE id=?`, a.ID).Scan(&raw))
			if strings.Contains(raw, "Contract") || strings.Contains(raw, "precise") {
				t.Fatalf("spec stored in clear: %q", raw)
			}

			access := func(u *User) AssistantAccess {
				t.Helper()
				a, err := s.GetAssistant(ctx, a.ID)
				must(err)
				x, err := s.AssistantAccessFor(ctx, a, u.ID)
				must(err)
				return x
			}
			must(s.AddAssistantEditor(ctx, a.ID, editor.ID, owner.ID))
			must(s.AddAssistantEditor(ctx, a.ID, editor.ID, owner.ID)) // no-op
			team := &Team{Name: "Legal " + NewID()[:6]}
			must(s.CreateTeam(ctx, team))
			must(s.AddTeamMember(ctx, team.ID, member.ID, TeamSourceManual))
			must(s.AddTeamShare(ctx, ShareAssistant, a.ID, team.ID, owner.ID))
			if access(owner) != AssistantOwner || access(editor) != AssistantEditor || access(member) != AssistantTeam || access(other) != AssistantNone {
				t.Fatal("access before org")
			}
			if !access(editor).CanEdit() || access(member).CanEdit() {
				t.Fatal("CanEdit")
			}
			if l, _ := s.ListAssistantsEditable(ctx, editor.ID); len(l) != 1 {
				t.Fatalf("editable: %d", len(l))
			}
			if l, _ := s.ListAssistantsSharedWith(ctx, member.ID); len(l) != 1 {
				t.Fatalf("shared: %d", len(l))
			}
			if l, _ := s.ListAssistantsSharedWith(ctx, editor.ID); len(l) != 0 {
				t.Fatalf("an editor's assistants aren't listed as shared: %d", len(l))
			}
			if eds, _ := s.ListAssistantEditors(ctx, a.ID); len(eds) != 1 || eds[0].Email != editor.Email {
				t.Fatalf("editors: %+v", eds)
			}

			// Files, then publishing with a draft.
			f1 := &AssistantFile{AssistantID: a.ID, UserID: owner.ID, Name: "nda.md", Content: "Mutual NDA template"}
			must(s.CreateAssistantFile(ctx, f1))
			a.Review = ReviewPending
			must(s.UpdateAssistant(ctx, a))
			if l, _ := s.ListAssistantsInReview(ctx); len(l) != 1 {
				t.Fatal("review queue")
			}
			files, err := s.ListAssistantFiles(ctx, a.ID, false)
			must(err)
			hash := AssistantReviewHash(a.Spec, LiveFiles(files))
			a.Org, a.Review, a.ReviewedBy = true, ReviewNone, admin.ID
			must(s.UpdateAssistant(ctx, a))
			if access(other) != AssistantOrg {
				t.Fatal("org access")
			}
			if l, _ := s.ListOrgAssistants(ctx); len(l) != 1 {
				t.Fatal("org list")
			}

			d := a.Spec
			d.Instructions = "Be precise and brief."
			a.Draft, a.Review = &d, ReviewPending
			must(s.UpdateAssistant(ctx, a))
			f2 := &AssistantFile{AssistantID: a.ID, UserID: owner.ID, Name: "msa.md", Content: "MSA", State: AssistantFileAdded}
			must(s.CreateAssistantFile(ctx, f2))
			must(s.SetAssistantFileState(ctx, a.ID, f1.ID, AssistantFileRemoved))
			files, err = s.ListAssistantFiles(ctx, a.ID, true)
			must(err)
			if live, draft := LiveFiles(files), DraftFiles(files); len(live) != 1 || live[0].ID != f1.ID || len(draft) != 1 || draft[0].ID != f2.ID {
				t.Fatalf("live %v draft %v", live, draft)
			}
			if AssistantReviewHash(*a.Draft, DraftFiles(files)) == hash {
				t.Fatal("the review hash must change with the draft")
			}
			got, _ = s.GetAssistant(ctx, a.ID)
			if got.Draft == nil || got.Draft.Instructions != "Be precise and brief." || got.Spec.Instructions != "Be precise." || got.Editing().Instructions != got.Draft.Instructions {
				t.Fatalf("draft: %+v", got)
			}

			// Discarding restores the live files; applying keeps the draft's.
			must(s.DiscardAssistantFileDraft(ctx, a.ID))
			files, _ = s.ListAssistantFiles(ctx, a.ID, false)
			if len(files) != 1 || files[0].ID != f1.ID || files[0].State != AssistantFileLive {
				t.Fatalf("discarded: %+v", files)
			}
			f3 := &AssistantFile{AssistantID: a.ID, UserID: owner.ID, Name: "sow.md", Content: "SOW", State: AssistantFileAdded}
			must(s.CreateAssistantFile(ctx, f3))
			must(s.SetAssistantFileState(ctx, a.ID, f1.ID, AssistantFileRemoved))
			must(s.ApplyAssistantFileDraft(ctx, a.ID))
			files, _ = s.ListAssistantFiles(ctx, a.ID, false)
			if len(files) != 1 || files[0].ID != f3.ID || files[0].State != AssistantFileLive {
				t.Fatalf("applied: %+v", files)
			}
			if f, err := s.GetAssistantFile(ctx, f3.ID); err != nil || f.Content != "SOW" || f.Name != "sow.md" {
				t.Fatalf("file: %+v %v", f, err)
			}

			// Usage counts chats started with it.
			c := &Chat{UserID: member.ID, Title: "t", AssistantID: a.ID}
			must(s.CreateChat(ctx, c))
			must(s.AddChatMessage(ctx, member.ID, &ChatMessage{ChatID: c.ID, Role: ChatUser, Content: "{}", Status: ChatDone}))
			if u, err := s.GetAssistantUsage(ctx, a.ID); err != nil || u.Chats != 1 || u.People != 1 || u.Messages30 != 1 || u.LastUsed.IsZero() {
				t.Fatalf("usage %+v %v", u, err)
			}
			if c2, _ := s.GetChat(ctx, c.ID); c2.AssistantID != a.ID {
				t.Fatal("chat assistant_id")
			}

			// Deleting the owner hands an organization assistant to the
			// administrator; a private one goes with its owner.
			priv := &Assistant{UserID: owner.ID, Spec: AssistantSpec{Name: "Mine"}}
			must(s.CreateAssistant(ctx, priv))
			if _, err := s.DeleteUser(ctx, owner.ID, admin.ID); err != nil {
				t.Fatal(err)
			}
			if got, err := s.GetAssistant(ctx, a.ID); err != nil || got.UserID != admin.ID {
				t.Fatalf("org assistant after owner deleted: %+v %v", got, err)
			}
			if _, err := s.GetAssistant(ctx, priv.ID); !errors.Is(err, ErrNotFound) {
				t.Fatalf("private assistant kept: %v", err)
			}
			must(s.RemoveAssistantEditor(ctx, a.ID, editor.ID))
			if err := s.RemoveAssistantEditor(ctx, a.ID, editor.ID); !errors.Is(err, ErrNotFound) {
				t.Fatal("remove twice")
			}

			must(s.DeleteAssistant(ctx, a.ID))
			if c2, _ := s.GetChat(ctx, c.ID); c2.AssistantID != "" {
				t.Fatal("chat keeps a deleted assistant")
			}
			if files, _ := s.ListAssistantFiles(ctx, a.ID, false); len(files) != 0 {
				t.Fatal("files kept")
			}
			if ok, _ := s.IsTeamShared(ctx, ShareAssistant, a.ID, member.ID); ok {
				t.Fatal("team share kept")
			}
		})
	}
}

package store

import (
	"context"
	"errors"
	"testing"
)

func TestChatApprovals(t *testing.T) {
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
				u := &User{Email: NewID() + "@example.com", Role: "operator"}
				if err := s.CreateUser(ctx, u); err != nil {
					t.Fatal(err)
				}
				c := &Chat{UserID: u.ID, Title: "t"}
				if err := s.CreateChat(ctx, c); err != nil {
					t.Fatal(err)
				}
				a := &ChatApproval{ChatID: c.ID, MessageID: "m", UserID: u.ID, ToolUseID: "u1", Tool: "mcp__x__y", Subject: `{"q":"secret"}`}
				b := &ChatApproval{ChatID: c.ID, MessageID: "m", UserID: u.ID, ToolUseID: "u2", Tool: "mcp__x__y", Subject: "2"}
				for _, x := range []*ChatApproval{a, b} {
					if err := s.CreateChatApproval(ctx, x); err != nil {
						t.Fatal(err)
					}
				}
				if sealed {
					var raw string
					if err := s.queryRow(ctx, `SELECT subject FROM chat_approvals WHERE id=?`, a.ID).Scan(&raw); err != nil || raw == a.Subject {
						t.Fatalf("subject not sealed: %q %v", raw, err)
					}
				}
				// Both were created in the same millisecond, so their order
				// isn't defined: find a by ID and check its subject unsealed.
				p, err := s.ListPendingChatApprovals(ctx, c.ID)
				if err != nil || len(p) != 2 {
					t.Fatalf("pending: %v %+v", err, p)
				}
				var gotA *ChatApproval
				for _, x := range p {
					if x.ID == a.ID {
						gotA = x
					}
				}
				if gotA == nil || gotA.Subject != a.Subject {
					t.Fatalf("pending a: %+v", gotA)
				}
				if err := s.DecideChatApproval(ctx, c.ID, a.ID, ApprovalApproved); err != nil {
					t.Fatal(err)
				}
				// Only a pending approval can be decided, and only in its own chat.
				if err := s.DecideChatApproval(ctx, c.ID, a.ID, ApprovalDenied); !errors.Is(err, ErrNotFound) {
					t.Fatalf("second decision: %v", err)
				}
				if err := s.DecideChatApproval(ctx, "other", b.ID, ApprovalDenied); !errors.Is(err, ErrNotFound) {
					t.Fatalf("other chat: %v", err)
				}
				if err := s.ExpireChatApprovals(ctx, c.ID); err != nil {
					t.Fatal(err)
				}
				if got, _ := s.GetChatApproval(ctx, b.ID); got.Status != ApprovalExpired {
					t.Fatalf("expire: %+v", got)
				}
				if got, _ := s.GetChatApproval(ctx, a.ID); got.Status != ApprovalApproved {
					t.Fatalf("expire changed a decision: %+v", got)
				}
				if err := s.DeleteChat(ctx, c.ID); err != nil {
					t.Fatal(err)
				}
				if _, err := s.GetChatApproval(ctx, a.ID); !errors.Is(err, ErrNotFound) {
					t.Fatalf("after delete: %v", err)
				}
			})
		}
	}
}

package store

import (
	"context"
	"strings"
	"testing"
)

func TestArtifacts(t *testing.T) {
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
				c := &Chat{UserID: u.ID, Title: "art"}
				if err := s.CreateChat(ctx, c); err != nil {
					t.Fatal(err)
				}
				secret := "SECRET-" + NewID()[:8]
				a := &ChatArtifact{ChatID: c.ID, UserID: u.ID}
				if err := s.CreateArtifact(ctx, a, &ArtifactVersion{MessageID: "m1", Source: ArtifactByModel, Kind: "code", Language: "go",
					Title: "main.go " + secret, Content: "package main // " + secret}); err != nil {
					t.Fatal(err)
				}
				if sealed {
					var raw string
					if err := s.queryRow(ctx, `SELECT content FROM chat_artifact_versions WHERE artifact_id=?`, a.ID).Scan(&raw); err != nil || strings.Contains(raw, secret) {
						t.Fatalf("content not sealed: %q %v", raw, err)
					}
					if err := s.queryRow(ctx, `SELECT title FROM chat_artifacts WHERE id=?`, a.ID).Scan(&raw); err != nil || strings.Contains(raw, secret) {
						t.Fatalf("title not sealed: %q %v", raw, err)
					}
				}
				for i := 2; i <= 4; i++ {
					v := &ArtifactVersion{MessageID: "m2", Source: ArtifactByUser, Kind: "code", Language: "go", Title: "main.go", Content: strings.Repeat("x", i)}
					if err := s.AddArtifactVersion(ctx, a, v, 3); err != nil || v.Version != i {
						t.Fatalf("version %d: %d %v", i, v.Version, err)
					}
				}
				got, err := s.GetArtifact(ctx, a.ID)
				if err != nil || got.Versions != 4 || got.Title != "main.go" || got.ChatID != c.ID {
					t.Fatalf("artifact: %+v %v", got, err)
				}
				vs, err := s.ListArtifactVersions(ctx, c.ID, false)
				if err != nil || len(vs) != 3 || vs[0].Version != 2 || vs[0].Content != "" || vs[2].Size != 4 {
					t.Fatalf("versions (keep 3): %+v %v", vs, err)
				}
				v, err := s.GetArtifactVersion(ctx, a.ID, 4)
				if err != nil || v.Content != "xxxx" || v.Source != ArtifactByUser {
					t.Fatalf("version 4: %+v %v", v, err)
				}
				if _, err := s.GetArtifactVersion(ctx, a.ID, 1); err != ErrNotFound {
					t.Fatalf("pruned version: %v", err)
				}
				if l, err := s.ListUserArtifacts(ctx, u.ID, 10); err != nil || len(l) != 1 {
					t.Fatalf("user artifacts: %v %v", l, err)
				}
				if n, err := s.CountChatArtifacts(ctx, c.ID); err != nil || n != 1 {
					t.Fatalf("count: %d %v", n, err)
				}
				if err := s.DeleteChat(ctx, c.ID); err != nil {
					t.Fatal(err)
				}
				if _, err := s.GetArtifact(ctx, a.ID); err != ErrNotFound {
					t.Fatalf("artifact after chat delete: %v", err)
				}
				if vs, _ := s.ListArtifactVersions(ctx, c.ID, true); len(vs) != 0 {
					t.Fatal("versions after chat delete")
				}
			})
		}
	}
}

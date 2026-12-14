package store

import (
	"context"
	"errors"
	"strings"
	"testing"
)

func TestSkillsStore(t *testing.T) {
	for driver, dsn := range dialects(t) {
		t.Run(driver, func(t *testing.T) {
			ctx := context.Background()
			s, err := Open(ctx, driver, dsn)
			if err != nil {
				t.Fatal(err)
			}
			defer s.Close()
			s.Keys = keyring(t, 1)
			a := &User{Email: NewID() + "@example.com", Role: "operator"}
			b := &User{Email: NewID() + "@example.com", Role: "operator"}
			for _, u := range []*User{a, b} {
				if err := s.CreateUser(ctx, u); err != nil {
					t.Fatal(err)
				}
			}
			secret := "HUSH-" + NewID()[:10]
			big := strings.Repeat("x", 300<<10) // larger than a MySQL TEXT
			sk := &Skill{UserID: a.ID, Name: "greeter", Description: "Greets " + secret, Source: SkillCreated, Enabled: true,
				Files: map[string]string{"SKILL.md": "body " + secret, "ref/big.md": big}, Size: int64(len(big)), FileCount: 2}
			if err := s.CreateSkill(ctx, sk); err != nil {
				t.Fatal(err)
			}
			var name, desc, files string
			if err := s.db.QueryRow(s.rebind(`SELECT name, description, files FROM skills WHERE id=?`), sk.ID).Scan(&name, &desc, &files); err != nil {
				t.Fatal(err)
			}
			if strings.Contains(name, "greeter") || strings.Contains(desc, secret) || strings.Contains(files, secret) {
				t.Fatal("skill stored in plaintext")
			}
			got, err := s.GetSkill(ctx, sk.ID, true)
			if err != nil || got.Name != "greeter" || got.Files["ref/big.md"] != big || !got.Enabled || got.Shared {
				t.Fatalf("get: %v %+v", err, got)
			}
			if list, _ := s.ListSkills(ctx, b.ID, SkillsOwnAndShared); len(list) != 0 {
				t.Fatal("b sees a's private skill")
			}
			got.Shared, got.SharedBy, got.Files = true, a.ID, nil
			if err := s.UpdateSkill(ctx, got); err != nil {
				t.Fatal(err)
			}
			list, err := s.ListSkills(ctx, b.ID, SkillsOwnAndShared)
			if err != nil || len(list) != 1 || list[0].Files != nil || !list[0].Shared {
				t.Fatalf("shared: %v %+v", err, list)
			}
			// Files untouched by an update without them.
			if again, _ := s.GetSkill(ctx, sk.ID, true); again.Files["SKILL.md"] != "body "+secret {
				t.Fatal("files lost on update")
			}
			if n, _ := s.CountSkills(ctx, a.ID); n != 1 {
				t.Fatalf("count %d", n)
			}
			if err := s.DeleteSkill(ctx, sk.ID); err != nil {
				t.Fatal(err)
			}
			if _, err := s.GetSkill(ctx, sk.ID, false); !errors.Is(err, ErrNotFound) {
				t.Fatalf("after delete: %v", err)
			}
		})
	}
}

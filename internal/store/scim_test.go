package store

import (
	"context"
	"errors"
	"slices"
	"testing"
	"time"
)

func TestSCIMStore(t *testing.T) {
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
			tag := NewID()[:8]
			a := &User{Email: "a-" + tag + "@example.com", Role: "viewer", SCIM: true, ExternalID: "ext-" + tag}
			b := &User{Email: "b-" + tag + "@example.com", Role: "viewer"}
			must(s.CreateUser(ctx, a))
			must(s.CreateUser(ctx, b))
			if got, _ := s.GetUser(ctx, a.ID); !got.SCIM || got.ExternalID != "ext-"+tag {
				t.Fatalf("scim fields: %+v", got)
			}

			// Find by email (any case), external id and id.
			for _, f := range []UserFilter{{Email: "A-" + tag + "@EXAMPLE.com"}, {ExternalID: "ext-" + tag}, {ID: a.ID}} {
				us, n, err := s.FindUsers(ctx, f, 0, 10)
				must(err)
				if n != 1 || len(us) != 1 || us[0].ID != a.ID {
					t.Fatalf("%+v: %d %+v", f, n, us)
				}
			}
			// Live leaves out accounts waiting to be deleted.
			must(s.ScheduleUserDeletion(ctx, b.ID, "", time.Now().Add(time.Hour)))
			if _, n, _ := s.FindUsers(ctx, UserFilter{Email: b.Email, Live: true}, 0, 10); n != 0 {
				t.Fatal("pending user found")
			}
			if _, n, _ := s.FindUsers(ctx, UserFilter{Email: b.Email}, 0, 10); n != 1 {
				t.Fatal("pending user missing without Live")
			}
			must(s.RestoreUser(ctx, b.ID))

			// Identity changes keep emails unique.
			if err := s.SetUserIdentity(ctx, b.ID, a.Email, "", true); !errors.Is(err, ErrConflict) {
				t.Fatalf("email clash: %v", err)
			}
			must(s.SetUserIdentity(ctx, b.ID, "b2-"+tag+"@example.com", "x-"+tag, true))
			if got, _ := s.GetUser(ctx, b.ID); got.Email != "b2-"+tag+"@example.com" || !got.SCIM || got.ExternalID != "x-"+tag {
				t.Fatalf("identity: %+v", got)
			}
			if err := s.SetUserIdentity(ctx, "nope", "c@example.com", "", true); !errors.Is(err, ErrNotFound) {
				t.Fatalf("unknown user: %v", err)
			}

			// Groups.
			g := &SCIMGroup{DisplayName: "Eng " + tag, ExternalID: "gid-" + tag}
			must(s.CreateSCIMGroup(ctx, g))
			if err := s.CreateSCIMGroup(ctx, &SCIMGroup{DisplayName: g.DisplayName}); !errors.Is(err, ErrConflict) {
				t.Fatalf("duplicate group: %v", err)
			}
			added, err := s.AddSCIMGroupMembers(ctx, g.ID, []string{a.ID, "nobody", a.ID, b.ID})
			must(err)
			if len(added) != 2 {
				t.Fatalf("added: %v", added)
			}
			got, err := s.GetSCIMGroup(ctx, g.ID, true)
			must(err)
			if len(got.Members) != 2 {
				t.Fatalf("members: %+v", got.Members)
			}
			if gs, n, _ := s.FindSCIMGroups(ctx, "", "gid-"+tag, 0, 10); n != 1 || gs[0].ID != g.ID {
				t.Fatalf("find by external id: %d", n)
			}
			keys, err := s.UserSCIMGroupKeys(ctx, a.ID)
			must(err)
			if !slices.Contains(keys, g.DisplayName) || !slices.Contains(keys, "gid-"+tag) {
				t.Fatalf("keys: %v", keys)
			}
			for _, k := range []string{g.DisplayName, "gid-" + tag} {
				us, err := s.SCIMGroupUsers(ctx, k)
				must(err)
				if len(us) != 2 {
					t.Fatalf("users of %s: %v", k, us)
				}
			}
			if us, _ := s.SCIMGroupUsers(ctx, ""); len(us) != 0 {
				t.Fatalf("empty key matched: %v", us)
			}
			removed, err := s.RemoveSCIMGroupMembers(ctx, g.ID, []string{b.ID, "nobody"})
			must(err)
			if len(removed) != 1 || removed[0] != b.ID {
				t.Fatalf("removed: %v", removed)
			}
			g.DisplayName = "Platform " + tag
			must(s.UpdateSCIMGroup(ctx, g))
			g2 := &SCIMGroup{DisplayName: "Other " + tag}
			must(s.CreateSCIMGroup(ctx, g2))
			g2.DisplayName = g.DisplayName
			if err := s.UpdateSCIMGroup(ctx, g2); !errors.Is(err, ErrConflict) {
				t.Fatalf("rename clash: %v", err)
			}

			// Purging a user drops their memberships.
			_, err = s.DeleteUser(ctx, a.ID, "")
			must(err)
			if ms, _ := s.SCIMGroupMembers(ctx, g.ID); len(ms) != 0 {
				t.Fatalf("purged user still a member: %+v", ms)
			}
			_, err = s.AddSCIMGroupMembers(ctx, g.ID, []string{b.ID})
			must(err)
			users, err := s.DeleteSCIMGroup(ctx, g.ID)
			must(err)
			if len(users) != 1 || users[0] != b.ID {
				t.Fatalf("deleted group members: %v", users)
			}
			if _, err := s.GetSCIMGroup(ctx, g.ID, false); !errors.Is(err, ErrNotFound) {
				t.Fatalf("group not deleted: %v", err)
			}
			_, err = s.DeleteSCIMGroup(ctx, g2.ID)
			must(err)
			_, err = s.DeleteUser(ctx, b.ID, "")
			must(err)
		})
	}
}

package store

import (
	"context"
	"errors"
	"testing"
)

func TestTeams(t *testing.T) {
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
			owner, member, outsider := mk(), mk(), mk()
			yes := func(ok bool, err error) bool {
				t.Helper()
				must(err)
				return ok
			}

			team := &Team{Name: "Legal " + NewID()[:6], Description: "contracts"}
			must(s.CreateTeam(ctx, team))
			if err := s.CreateTeam(ctx, &Team{Name: team.Name}); !errors.Is(err, ErrConflict) {
				t.Fatalf("duplicate name: %v", err)
			}
			must(s.AddTeamMember(ctx, team.ID, member.ID, TeamSourceManual))
			must(s.AddTeamMember(ctx, team.ID, member.ID, TeamSourceManual)) // no-op
			must(s.AddTeamMember(ctx, team.ID, owner.ID, TeamSourceManual))
			if got, _ := s.GetTeam(ctx, team.ID); got == nil || got.Members != 2 {
				t.Fatalf("members: %+v", got)
			}
			if mine, _ := s.ListUserTeams(ctx, member.ID); len(mine) != 1 || mine[0].ID != team.ID {
				t.Fatalf("user teams: %+v", mine)
			}
			if !yes(s.IsTeamMember(ctx, team.ID, member.ID)) || yes(s.IsTeamMember(ctx, team.ID, outsider.ID)) {
				t.Fatal("IsTeamMember")
			}

			// Items shared with the team are readable by its members only,
			// and listed as shared for everyone but their owner.
			sess := &Session{UserID: owner.ID, Model: "m", Status: "idle"}
			must(s.CreateSession(ctx, sess))
			c := &Chat{UserID: owner.ID, Title: "t"}
			must(s.CreateChat(ctx, c))
			p := &ChatProject{UserID: owner.ID, Name: "proj"}
			must(s.CreateChatProject(ctx, p))
			sk := &Skill{UserID: owner.ID, Name: "team-skill-" + NewID()[:6], Files: map[string]string{"SKILL.md": "x"}, Enabled: true}
			must(s.CreateSkill(ctx, sk))
			for _, x := range [][2]string{{ShareSession, sess.ID}, {ShareChat, c.ID}, {ShareChatProject, p.ID}, {ShareSkill, sk.ID}} {
				must(s.AddTeamShare(ctx, x[0], x[1], team.ID, owner.ID))
				must(s.AddTeamShare(ctx, x[0], x[1], team.ID, owner.ID)) // no-op
				if sh, _ := s.ListTeamShares(ctx, x[0], x[1]); len(sh) != 1 || sh[0].TeamName != team.Name || sh[0].Members != 2 {
					t.Fatalf("%s shares: %+v", x[0], sh)
				}
			}
			if !yes(s.IsSharedWith(ctx, sess.ID, member.ID)) || yes(s.IsSharedWith(ctx, sess.ID, outsider.ID)) {
				t.Fatal("session team share")
			}
			if yes(s.IsSharedWithUser(ctx, sess.ID, member.ID)) {
				t.Fatal("a team share is not a share by name")
			}
			if !yes(s.IsChatSharedWith(ctx, c.ID, member.ID)) || yes(s.IsChatSharedWith(ctx, c.ID, outsider.ID)) {
				t.Fatal("chat team share")
			}
			if !yes(s.IsChatProjectSharedWith(ctx, p.ID, member.ID)) || yes(s.IsChatProjectSharedWith(ctx, p.ID, outsider.ID)) {
				t.Fatal("chat project team share")
			}
			if l, _ := s.ListSharedWith(ctx, member.ID, 50); len(l) != 1 || l[0].ID != sess.ID {
				t.Fatalf("sessions shared with member: %+v", l)
			}
			if l, _ := s.ListSharedWith(ctx, owner.ID, 50); len(l) != 0 {
				t.Fatalf("owner's own session listed as shared: %+v", l)
			}
			// A session shared both by name and with a team is listed once.
			must(s.AddShare(ctx, sess.ID, member.ID, owner.ID))
			if l, _ := s.ListSharedWith(ctx, member.ID, 50); len(l) != 1 {
				t.Fatalf("duplicate: %d", len(l))
			}
			if l, _ := s.ListChatsSharedWith(ctx, member.ID, 50); len(l) != 1 || l[0].ID != c.ID {
				t.Fatalf("chats shared with member: %+v", l)
			}
			if l, _ := s.ListChatsSharedWith(ctx, outsider.ID, 50); len(l) != 0 {
				t.Fatal("outsider sees a team chat")
			}
			if l, _ := s.ListChatProjectsSharedWith(ctx, member.ID); len(l) != 1 || l[0].Name != "proj" {
				t.Fatalf("projects shared with member: %+v", l)
			}
			if l, _ := s.ListChatProjectsSharedWith(ctx, owner.ID); len(l) != 0 {
				t.Fatal("owner's project listed as shared")
			}
			hasSkill := func(uid string) bool {
				l, err := s.ListSkills(ctx, uid, SkillsOwnAndShared)
				must(err)
				for _, x := range l {
					if x.ID == sk.ID {
						return true
					}
				}
				return false
			}
			if !hasSkill(member.ID) || hasSkill(outsider.ID) {
				t.Fatal("skill team share")
			}

			// Leaving the team ends access.
			must(s.RemoveTeamMember(ctx, team.ID, member.ID))
			if yes(s.IsChatSharedWith(ctx, c.ID, member.ID)) || hasSkill(member.ID) {
				t.Fatal("access after leaving the team")
			}
			if err := s.RemoveTeamMember(ctx, team.ID, member.ID); !errors.Is(err, ErrNotFound) {
				t.Fatalf("remove twice: %v", err)
			}

			// SSO group sync: only linked teams, and linking clears hand-added
			// members.
			linked := &Team{Name: "Eng " + NewID()[:6], SSOGroup: "grp-eng-" + NewID()[:6]}
			must(s.CreateTeam(ctx, linked))
			added, removed, err := s.SyncGroupTeams(ctx, member.ID, []string{"other", linked.SSOGroup}, TeamSourceSSO)
			must(err)
			if len(added) != 1 || added[0].TeamID != linked.ID || len(removed) != 0 {
				t.Fatalf("sync add: %+v %+v", added, removed)
			}
			if added, _, _ = s.SyncGroupTeams(ctx, member.ID, []string{linked.SSOGroup}, TeamSourceSSO); len(added) != 0 {
				t.Fatal("sync is not idempotent")
			}
			if ms, _ := s.ListTeamMembers(ctx, linked.ID); len(ms) != 1 || ms[0].Source != TeamSourceSSO || ms[0].Email != member.Email {
				t.Fatalf("linked members: %+v", ms)
			}
			// The unlinked team keeps its hand-added owner.
			_, removed, err = s.SyncGroupTeams(ctx, owner.ID, nil, TeamSourceSSO)
			must(err)
			if len(removed) != 0 || !yes(s.IsTeamMember(ctx, team.ID, owner.ID)) {
				t.Fatal("sync touched an unlinked team")
			}
			_, removed, err = s.SyncGroupTeams(ctx, member.ID, nil, TeamSourceSSO)
			must(err)
			if len(removed) != 1 || yes(s.IsTeamMember(ctx, linked.ID, member.ID)) {
				t.Fatalf("sync remove: %+v", removed)
			}
			team.SSOGroup = "grp-legal"
			must(s.UpdateTeam(ctx, team))
			if ms, _ := s.ListTeamMembers(ctx, team.ID); len(ms) != 0 {
				t.Fatalf("linking kept hand-added members: %+v", ms)
			}
			if err := s.UpdateTeam(ctx, &Team{ID: team.ID, Name: linked.Name}); !errors.Is(err, ErrConflict) {
				t.Fatalf("rename to a taken name: %v", err)
			}

			// Deleting an item removes its team shares; deleting a team
			// removes the rest.
			must(s.DeleteChat(ctx, c.ID))
			if sh, _ := s.ListTeamShares(ctx, ShareChat, c.ID); len(sh) != 0 {
				t.Fatal("team share kept after the chat was deleted")
			}
			must(s.DeleteTeam(ctx, team.ID))
			if sh, _ := s.ListTeamShares(ctx, ShareSession, sess.ID); len(sh) != 0 {
				t.Fatal("team share kept after the team was deleted")
			}
			if _, err := s.GetTeam(ctx, team.ID); !errors.Is(err, ErrNotFound) {
				t.Fatalf("deleted team: %v", err)
			}
			// Purging a user removes their memberships.
			must(s.AddTeamMember(ctx, linked.ID, outsider.ID, TeamSourceManual))
			_, err = s.DeleteUser(ctx, outsider.ID, "")
			must(err)
			if ms, _ := s.ListTeamMembers(ctx, linked.ID); len(ms) != 0 {
				t.Fatal("purged user is still a member")
			}
			must(s.DeleteTeam(ctx, linked.ID))
			must(s.DeleteSkill(ctx, sk.ID))
		})
	}
}

func TestTeamGuard(t *testing.T) {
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
			a, b := &Team{Name: "A " + NewID()[:6]}, &Team{Name: "B " + NewID()[:6]}
			for _, tm := range []*Team{a, b} {
				if err := s.CreateTeam(ctx, tm); err != nil {
					t.Fatal(err)
				}
				if err := s.AddTeamMember(ctx, tm.ID, u.ID, TeamSourceManual); err != nil {
					t.Fatal(err)
				}
			}
			if _, err := s.GetTeamGuard(ctx, a.ID); !errors.Is(err, ErrNotFound) {
				t.Fatalf("no override: %v", err)
			}
			if err := s.SetTeamGuard(ctx, NewID(), `{}`, u.ID); !errors.Is(err, ErrNotFound) {
				t.Fatalf("unknown team: %v", err)
			}
			if err := s.SetTeamGuard(ctx, a.ID, `{"secrets":"warn"}`, u.ID); err != nil {
				t.Fatal(err)
			}
			if err := s.SetTeamGuard(ctx, a.ID, `{"secrets":"block"}`, u.ID); err != nil {
				t.Fatal(err)
			}
			if err := s.SetTeamGuard(ctx, b.ID, `{"secrets":"off"}`, u.ID); err != nil {
				t.Fatal(err)
			}
			if g, err := s.GetTeamGuard(ctx, a.ID); err != nil || g.Policy != `{"secrets":"block"}` || g.UpdatedBy != u.ID {
				t.Fatalf("get: %+v %v", g, err)
			}
			if ps, err := s.UserTeamGuards(ctx, u.ID); err != nil || len(ps) != 2 {
				t.Fatalf("user overrides: %v %v", ps, err)
			}
			if err := s.SetTeamGuard(ctx, b.ID, "", u.ID); err != nil {
				t.Fatal(err)
			}
			if err := s.DeleteTeam(ctx, a.ID); err != nil {
				t.Fatal(err)
			}
			if ps, err := s.UserTeamGuards(ctx, u.ID); err != nil || len(ps) != 0 {
				t.Fatalf("after delete: %v %v", ps, err)
			}
		})
	}
}

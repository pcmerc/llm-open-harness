package server

import (
	"strings"
	"testing"

	"github.com/pcmerc/llm-open-harness/internal/store"
)

func TestTeams(t *testing.T) {
	e := setup(t)
	// Only administrators manage teams.
	if c := e.call(t, "alice", "POST", "/v1/admin/teams", map[string]any{"name": "Legal"}, nil); c != 403 {
		t.Fatalf("operator creates a team: %d", c)
	}
	for _, bad := range []map[string]any{{}, {"name": " "}, {"name": "a\nb"}, {"name": strings.Repeat("x", 101)}, {"name": "ok", "sso_group": "g\x00"}} {
		if c := e.call(t, "admin", "POST", "/v1/admin/teams", bad, nil); c != 400 {
			t.Fatalf("bad team %v: %d", bad, c)
		}
	}
	var legal store.Team
	if c := e.call(t, "admin", "POST", "/v1/admin/teams", map[string]any{"name": " Legal ", "description": "Contracts"}, &legal); c != 201 || legal.Name != "Legal" {
		t.Fatalf("create: %d %+v", c, legal)
	}
	if c := e.call(t, "admin", "POST", "/v1/admin/teams", map[string]any{"name": "legal"}, nil); c != 409 {
		t.Fatalf("duplicate name (case): %d", c)
	}
	var other store.Team
	e.call(t, "admin", "POST", "/v1/admin/teams", map[string]any{"name": "Other"}, &other)

	// Members are added by email; only active users.
	if c := e.call(t, "admin", "POST", "/v1/admin/teams/"+legal.ID+"/members", map[string]any{"email": "nobody@example.com"}, nil); c != 404 {
		t.Fatalf("unknown member: %d", c)
	}
	var members []store.TeamMember
	if c := e.call(t, "admin", "POST", "/v1/admin/teams/"+legal.ID+"/members", map[string]any{"email": " Bob@example.com"}, &members); c != 201 || len(members) != 1 || members[0].Source != store.TeamSourceManual {
		t.Fatalf("add member: %d %+v", c, members)
	}
	e.call(t, "admin", "POST", "/v1/admin/teams/"+legal.ID+"/members", map[string]any{"email": "alice@example.com"}, nil)
	var mine []store.Team
	if e.call(t, "bob", "GET", "/v1/me/teams", nil, &mine); len(mine) != 1 || mine[0].Name != "Legal" || mine[0].Members != 2 {
		t.Fatalf("bob's teams: %+v", mine)
	}
	if e.call(t, "viewer", "GET", "/v1/me/teams", nil, &mine); len(mine) != 0 {
		t.Fatalf("viewer's teams: %+v", mine)
	}

	// Alice shares a session, a chat and a chat project with her team.
	var sess store.Session
	if c := e.call(t, "alice", "POST", "/v1/sessions", map[string]any{"model": "fake"}, &sess); c != 201 {
		t.Fatalf("session: %d", c)
	}
	var chat store.Chat
	e.call(t, "alice", "POST", "/v1/chats", map[string]any{"model": "fake"}, &chat)
	var proj store.ChatProject
	e.call(t, "alice", "POST", "/v1/chat/projects", map[string]any{"name": "Contracts", "instructions": "Cite clauses."}, &proj)
	code, f := e.upload(t, "alice", "/v1/chat/projects/"+proj.ID+"/files?name=nda.md", []byte("# NDA template"))
	if code != 201 {
		t.Fatalf("project file: %d", code)
	}
	fileID := f["id"].(string)
	bases := []string{"/v1/sessions/" + sess.ID, "/v1/chats/" + chat.ID, "/v1/chat/projects/" + proj.ID}
	for _, b := range bases {
		// Nobody else reads it yet.
		if c := e.call(t, "bob", "GET", b, nil, nil); c != 404 {
			t.Fatalf("bob reads %s before sharing: %d", b, c)
		}
		// Not with a team alice isn't in, and not by bob.
		if c := e.call(t, "alice", "POST", b+"/team-shares", map[string]any{"team_id": other.ID}, nil); c != 404 {
			t.Fatalf("share %s with a team alice isn't in: %d", b, c)
		}
		if c := e.call(t, "bob", "POST", b+"/team-shares", map[string]any{"team_id": legal.ID}, nil); c != 404 {
			t.Fatalf("bob shares alice's %s: %d", b, c)
		}
		var sh []store.TeamShare
		if c := e.call(t, "alice", "POST", b+"/team-shares", map[string]any{"team_id": legal.ID}, &sh); c != 201 || len(sh) != 1 || sh[0].TeamName != "Legal" {
			t.Fatalf("share %s: %d %+v", b, c, sh)
		}
		if c := e.call(t, "bob", "GET", b+"/team-shares", nil, nil); c != 404 {
			t.Fatalf("bob lists %s team shares: %d", b, c)
		}
	}
	// Bob reads all three, read-only; the viewer (not in the team) doesn't.
	var sv struct {
		Access string `json:"access"`
	}
	if c := e.call(t, "bob", "GET", bases[0], nil, &sv); c != 200 || sv.Access != "shared" {
		t.Fatalf("bob reads the session: %d %q", c, sv.Access)
	}
	if c := e.call(t, "bob", "POST", bases[0]+"/messages", map[string]any{"text": "hi"}, nil); c != 404 {
		t.Fatalf("bob writes in the session: %d", c)
	}
	if c := e.call(t, "bob", "GET", bases[1], nil, nil); c != 200 {
		t.Fatalf("bob reads the chat: %d", c)
	}
	var pv struct {
		Access string                  `json:"access"`
		Chats  []store.Chat            `json:"chats"`
		Files  []store.ChatProjectFile `json:"files"`
	}
	if c := e.call(t, "bob", "GET", bases[2], nil, &pv); c != 200 || pv.Access != "shared" || len(pv.Files) != 1 || len(pv.Chats) != 0 {
		t.Fatalf("bob reads the project: %d %+v", c, pv)
	}
	if c := e.call(t, "bob", "GET", bases[2]+"/files/"+fileID, nil, nil); c != 200 {
		t.Fatalf("bob reads the project file: %d", c)
	}
	if c := e.call(t, "bob", "PATCH", bases[2], map[string]any{"name": "Mine"}, nil); c != 404 {
		t.Fatalf("bob edits the project: %d", c)
	}
	if c, _ := e.upload(t, "bob", bases[2]+"/files?name=x.md", []byte("x")); c != 404 {
		t.Fatalf("bob adds a project file: %d", c)
	}
	if c := e.call(t, "bob", "POST", "/v1/chats", map[string]any{"project_id": proj.ID}, nil); c != 400 {
		t.Fatalf("bob starts a chat in the project: %d", c)
	}
	for _, b := range bases {
		if c := e.call(t, "viewer", "GET", b, nil, nil); c != 404 {
			t.Fatalf("viewer reads %s: %d", b, c)
		}
	}
	var ss []store.Session
	if e.call(t, "bob", "GET", "/v1/sessions?scope=shared", nil, &ss); len(ss) != 1 || ss[0].ID != sess.ID {
		t.Fatalf("bob's shared sessions: %+v", ss)
	}
	var cs []store.Chat
	if e.call(t, "bob", "GET", "/v1/chats?scope=shared", nil, &cs); len(cs) != 1 || cs[0].ID != chat.ID {
		t.Fatalf("bob's shared chats: %+v", cs)
	}
	var ps []store.ChatProject
	if e.call(t, "bob", "GET", "/v1/chat/projects?scope=shared", nil, &ps); len(ps) != 1 || ps[0].ID != proj.ID {
		t.Fatalf("bob's shared projects: %+v", ps)
	}
	if e.call(t, "alice", "GET", "/v1/chat/projects?scope=shared", nil, &ps); len(ps) != 0 {
		t.Fatalf("alice's own project listed as shared: %+v", ps)
	}
	// Bob can't drop a team share from his list.
	if c := e.call(t, "bob", "DELETE", bases[1]+"/shares/"+e.userID(t, "bob"), nil, nil); c != 409 {
		t.Fatalf("bob removes himself from a team share: %d", c)
	}

	// Skills: only administrators give a skill to a team.
	var sk skillResp
	e.call(t, "alice", "POST", "/v1/skills", map[string]any{"name": "clauses", "description": "Finds clauses.", "instructions": "Look for clauses."}, &sk)
	if c := e.call(t, "alice", "POST", "/v1/skills/"+sk.ID+"/team-shares", map[string]any{"team_id": legal.ID}, nil); c != 403 {
		t.Fatalf("owner gives a skill to a team: %d", c)
	}
	if _, ok := e.skills(t, "bob")["clauses"]; ok {
		t.Fatal("bob sees the skill before it is shared")
	}
	if c := e.call(t, "admin", "POST", "/v1/skills/"+sk.ID+"/team-shares", map[string]any{"team_id": legal.ID}, nil); c != 201 {
		t.Fatalf("admin gives a skill to a team: %d", c)
	}
	if got, ok := e.skills(t, "bob")["clauses"]; !ok || !got.Team || got.Mine {
		t.Fatalf("bob's team skill: %+v %v", got, ok)
	}
	if c := e.call(t, "bob", "GET", "/v1/skills/"+sk.ID, nil, nil); c != 200 {
		t.Fatalf("bob reads the team skill: %d", c)
	}
	if c := e.call(t, "bob", "PATCH", "/v1/skills/"+sk.ID, map[string]any{"enabled": false}, nil); c != 403 {
		t.Fatalf("bob edits the team skill: %d", c)
	}
	if _, ok := e.skills(t, "viewer")["clauses"]; ok {
		t.Fatal("viewer sees the team skill")
	}

	// Leaving the team ends access at once.
	if c := e.call(t, "admin", "DELETE", "/v1/admin/teams/"+legal.ID+"/members/"+e.userID(t, "bob"), nil, nil); c != 204 {
		t.Fatalf("remove member: %d", c)
	}
	for _, b := range append(bases, "/v1/skills/"+sk.ID) {
		if c := e.call(t, "bob", "GET", b, nil, nil); c != 404 {
			t.Fatalf("bob reads %s after leaving: %d", b, c)
		}
	}

	// Linking a team to an SSO group clears hand-added members and locks
	// hand edits.
	var linked store.Team
	if c := e.call(t, "admin", "PATCH", "/v1/admin/teams/"+legal.ID, map[string]any{"sso_group": "legal-staff"}, &linked); c != 200 || linked.SSOGroup != "legal-staff" || linked.Members != 0 {
		t.Fatalf("link: %d %+v", c, linked)
	}
	if c := e.call(t, "admin", "POST", "/v1/admin/teams/"+legal.ID+"/members", map[string]any{"email": "bob@example.com"}, nil); c != 409 {
		t.Fatalf("hand edit of a linked team: %d", c)
	}
	if c := e.call(t, "admin", "PATCH", "/v1/admin/teams/"+other.ID, map[string]any{"sso_group": "legal-staff"}, nil); c != 409 {
		t.Fatalf("two teams on one group: %d", c)
	}
	if _, _, err := e.st.SyncGroupTeams(t.Context(), e.userID(t, "bob"), []string{"legal-staff"}, store.TeamSourceSSO); err != nil {
		t.Fatal(err)
	}
	if c := e.call(t, "bob", "GET", bases[1], nil, nil); c != 200 {
		t.Fatalf("bob reads the chat through the SSO group: %d", c)
	}

	// Removing a team share, then deleting the team.
	if c := e.call(t, "alice", "DELETE", bases[1]+"/team-shares/"+legal.ID, nil, nil); c != 204 {
		t.Fatalf("unshare: %d", c)
	}
	if c := e.call(t, "bob", "GET", bases[1], nil, nil); c != 404 {
		t.Fatalf("bob reads the chat after unsharing: %d", c)
	}
	if c := e.call(t, "admin", "DELETE", "/v1/admin/teams/"+legal.ID, nil, nil); c != 204 {
		t.Fatalf("delete team: %d", c)
	}
	if c := e.call(t, "bob", "GET", bases[0], nil, nil); c != 404 {
		t.Fatalf("bob reads the session after the team was deleted: %d", c)
	}
	var sh []store.TeamShare
	if e.call(t, "alice", "GET", bases[0]+"/team-shares", nil, &sh); len(sh) != 0 {
		t.Fatalf("shares of a deleted team: %+v", sh)
	}

	// Every change is audited.
	var audit []store.AuditEntry
	e.call(t, "admin", "GET", "/v1/admin/audit?limit=200", nil, &audit)
	seen := map[string]bool{}
	for _, a := range audit {
		seen[a.Action] = true
	}
	for _, want := range []string{"team.create", "team.update", "team.delete", "team.member_add", "team.member_remove", "team.share", "team.unshare"} {
		if !seen[want] {
			t.Errorf("no %s audit entry", want)
		}
	}
}

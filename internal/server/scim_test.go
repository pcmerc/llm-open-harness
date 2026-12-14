package server

import (
	"context"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/pcmerc/llm-open-harness/internal/ratelimit"
	"github.com/pcmerc/llm-open-harness/internal/store"
)

const testSCIMToken = "scim-test-token-0123456789abcdefghijklmnop"

func scimEnv(t *testing.T) *env {
	t.Helper()
	e := setup(t)
	t.Setenv("TEST_SCIM_TOKEN", testSCIMToken)
	e.srvCfg.SCIM.TokenEnv = "TEST_SCIM_TOKEN"
	e.srvCfg.SCIM.DefaultRole = "viewer"
	e.toks["scim"] = testSCIMToken
	return e
}

func TestSCIM(t *testing.T) {
	e := scimEnv(t)
	ctx := context.Background()
	user := func(id string) *store.User {
		t.Helper()
		u, err := e.st.GetUser(ctx, id)
		if err != nil {
			t.Fatal(err)
		}
		return u
	}

	// Off: the endpoints don't exist.
	if c := e.call(t, "scim", "GET", "/scim/v2/Users", nil, nil); c != 404 {
		t.Fatalf("scim off: %d", c)
	}
	e.srvCfg.SCIM.Enabled = true
	// Only the SCIM token works, not a user's key.
	for _, who := range []string{"", "admin", "bogus"} {
		if who == "bogus" {
			e.toks["bogus"] = testSCIMToken + "x"
		}
		if c := e.call(t, who, "GET", "/scim/v2/Users", nil, nil); c != 401 {
			t.Fatalf("%q: %d", who, c)
		}
	}
	var spc map[string]any
	if c := e.call(t, "scim", "GET", "/scim/v2/ServiceProviderConfig", nil, &spc); c != 200 || spc["patch"] == nil {
		t.Fatalf("service provider config: %d %v", c, spc)
	}
	for _, p := range []string{"/scim/v2/ResourceTypes", "/scim/v2/Schemas"} {
		if c := e.call(t, "scim", "GET", p, nil, nil); c != 200 {
			t.Fatalf("%s: %d", p, c)
		}
	}

	// Create a user, Okta style.
	var carol map[string]any
	c := e.call(t, "scim", "POST", "/scim/v2/Users", map[string]any{
		"schemas": []string{scimUserSchema}, "userName": "Carol@Example.com", "externalId": "00u1",
		"name": map[string]string{"givenName": "Carol", "familyName": "Jones"}, "active": true,
		"emails": []map[string]any{{"value": "carol@example.com", "primary": true}}, "title": "ignored"}, &carol)
	if c != 201 || carol["userName"] != "carol@example.com" || carol["active"] != true || carol["externalId"] != "00u1" {
		t.Fatalf("create: %d %v", c, carol)
	}
	carolID := carol["id"].(string)
	if u := user(carolID); u.Role != "viewer" || !u.SCIM || u.Name != "Carol Jones" {
		t.Fatalf("created user: %+v", u)
	}
	if c := e.call(t, "scim", "POST", "/scim/v2/Users", map[string]any{"userName": "carol@example.com"}, nil); c != 409 {
		t.Fatalf("duplicate: %d", c)
	}
	if c := e.call(t, "scim", "POST", "/scim/v2/Users", map[string]any{"userName": "not an email"}, nil); c != 400 {
		t.Fatalf("bad userName: %d", c)
	}

	// Find by filter, page, reject other filters.
	var list struct {
		Total     int              `json:"totalResults"`
		Resources []map[string]any `json:"Resources"`
	}
	if c := e.call(t, "scim", "GET", `/scim/v2/Users?filter=userName+eq+%22CAROL%40example.com%22`, nil, &list); c != 200 || list.Total != 1 || list.Resources[0]["id"] != carolID {
		t.Fatalf("filter: %d %+v", c, list)
	}
	if c := e.call(t, "scim", "GET", `/scim/v2/Users?filter=externalId+eq+%2200u1%22`, nil, &list); c != 200 || list.Total != 1 {
		t.Fatalf("filter external id: %d %+v", c, list)
	}
	if c := e.call(t, "scim", "GET", "/scim/v2/Users?startIndex=2&count=2", nil, &list); c != 200 || list.Total != 5 || len(list.Resources) != 2 {
		t.Fatalf("page: %d %+v", c, list)
	}
	if c := e.call(t, "scim", "GET", `/scim/v2/Users?filter=userName+sw+%22c%22`, nil, nil); c != 400 {
		t.Fatalf("unsupported filter: %d", c)
	}

	// Disabling (Entra style, a string boolean) signs the user out.
	tok, _, err := e.server.Tokens.IssueAPIKey(ctx, carolID, "t", time.Hour)
	if err != nil {
		t.Fatal(err)
	}
	e.toks["carol"] = tok
	if c := e.call(t, "carol", "GET", "/v1/me", nil, nil); c != 200 {
		t.Fatalf("carol signed in: %d", c)
	}
	patch := func(path string, ops ...map[string]any) int {
		return e.call(t, "scim", "PATCH", path, map[string]any{"schemas": []string{"urn:ietf:params:scim:api:messages:2.0:PatchOp"}, "Operations": ops}, nil)
	}
	if c := patch("/scim/v2/Users/"+carolID, map[string]any{"op": "Replace", "path": "active", "value": "False"}); c != 200 {
		t.Fatalf("disable: %d", c)
	}
	if !user(carolID).Disabled {
		t.Fatal("not disabled")
	}
	if c := e.call(t, "carol", "GET", "/v1/me", nil, nil); c != 401 {
		t.Fatalf("disabled user's key still works: %d", c)
	}
	// Okta style: replace with an object of attributes.
	if c := patch("/scim/v2/Users/"+carolID, map[string]any{"op": "replace", "value": map[string]any{"active": true, "displayName": "Carol J"}}); c != 200 {
		t.Fatalf("enable: %d", c)
	}
	if u := user(carolID); u.Disabled || u.Name != "Carol J" {
		t.Fatalf("after enable: %+v", u)
	}
	if c := patch("/scim/v2/Users/"+carolID, map[string]any{"op": "frobnicate", "path": "active"}); c != 400 {
		t.Fatalf("bad op: %d", c)
	}
	// Changing the email to one in use fails.
	if c := patch("/scim/v2/Users/"+carolID, map[string]any{"op": "replace", "path": "userName", "value": "bob@example.com"}); c != 409 {
		t.Fatalf("email clash: %d", c)
	}
	var put map[string]any
	if c := e.call(t, "scim", "PUT", "/scim/v2/Users/"+carolID, map[string]any{"userName": "carol.jones@example.com", "active": true}, &put); c != 200 || put["userName"] != "carol.jones@example.com" || put["externalId"] != nil {
		t.Fatalf("put: %d %v", c, put)
	}
	// Linking an account that existed before SCIM marks it as managed.
	aliceID := e.userID(t, "alice")
	if c := patch("/scim/v2/Users/"+aliceID, map[string]any{"op": "add", "path": "externalId", "value": "00u2"}); c != 200 {
		t.Fatalf("link alice: %d", c)
	}
	if u := user(aliceID); !u.SCIM || u.ExternalID != "00u2" || u.Role != "operator" {
		t.Fatalf("alice: %+v", u)
	}

	// Groups fill linked teams and, with role_mapping, set roles.
	e.srvCfg.SCIM.RoleMapping = map[string]string{"Engineers": "operator", "grp-admins": "admin"}
	var eng store.Team
	if c := e.call(t, "admin", "POST", "/v1/admin/teams", map[string]any{"name": "Engineering", "sso_group": "Engineers"}, &eng); c != 201 {
		t.Fatalf("team: %d", c)
	}
	var grp map[string]any
	if c := e.call(t, "scim", "POST", "/scim/v2/Groups", map[string]any{"displayName": "Engineers",
		"members": []map[string]string{{"value": carolID}, {"value": "nobody"}}}, &grp); c != 201 {
		t.Fatalf("group: %d %v", c, grp)
	}
	grpID := grp["id"].(string)
	if ms, _ := grp["members"].([]any); len(ms) != 1 {
		t.Fatalf("unknown members kept: %v", grp)
	}
	members := func(teamID string) map[string]string {
		t.Helper()
		ms, err := e.st.ListTeamMembers(ctx, teamID)
		if err != nil {
			t.Fatal(err)
		}
		out := map[string]string{}
		for _, m := range ms {
			out[m.UserID] = m.Source
		}
		return out
	}
	if m := members(eng.ID); m[carolID] != "scim" || len(m) != 1 {
		t.Fatalf("team members: %v", m)
	}
	if u := user(carolID); u.Role != "operator" {
		t.Fatalf("mapped role: %s", u.Role)
	}
	// Hand edits stay locked on a linked team.
	if c := e.call(t, "admin", "POST", "/v1/admin/teams/"+eng.ID+"/members", map[string]any{"email": "bob@example.com"}, nil); c != 409 {
		t.Fatalf("hand edit of linked team: %d", c)
	}
	// A team linked to an existing group (by external id) is filled at once.
	if c := patch("/scim/v2/Groups/"+grpID, map[string]any{"op": "add", "path": "externalId", "value": "aad-123"}); c != 200 {
		t.Fatalf("group external id: %d", c)
	}
	var eng2 store.Team
	if c := e.call(t, "admin", "POST", "/v1/admin/teams", map[string]any{"name": "Eng by id", "sso_group": "aad-123"}, &eng2); c != 201 || eng2.Members != 1 {
		t.Fatalf("team on existing group: %d %+v", c, eng2)
	}
	// Add Alice, then remove Carol Entra style.
	if c := patch("/scim/v2/Groups/"+grpID, map[string]any{"op": "Add", "path": "members", "value": []map[string]string{{"value": aliceID}}}); c != 200 {
		t.Fatalf("add member: %d", c)
	}
	if c := patch("/scim/v2/Groups/"+grpID, map[string]any{"op": "Remove", "path": `members[value eq "` + carolID + `"]`}); c != 200 {
		t.Fatalf("remove member: %d", c)
	}
	if m := members(eng.ID); len(m) != 1 || m[aliceID] != "scim" {
		t.Fatalf("after member changes: %v", m)
	}
	if u := user(carolID); u.Role != "viewer" {
		t.Fatalf("role after leaving: %s", u.Role)
	}
	var gl struct {
		Total     int              `json:"totalResults"`
		Resources []map[string]any `json:"Resources"`
	}
	if c := e.call(t, "scim", "GET", `/scim/v2/Groups?filter=displayName+eq+%22Engineers%22&excludedAttributes=members`, nil, &gl); c != 200 || gl.Total != 1 || gl.Resources[0]["members"] != nil {
		t.Fatalf("group filter: %d %+v", c, gl)
	}
	// Renaming the group (and dropping its external id) unlinks both teams.
	if c := e.call(t, "scim", "PUT", "/scim/v2/Groups/"+grpID, map[string]any{"displayName": "Platform",
		"members": []map[string]string{{"value": aliceID}}}, nil); c != 200 {
		t.Fatalf("put group: %d", c)
	}
	if m := members(eng.ID); len(m) != 0 {
		t.Fatalf("renamed group still fills team: %v", m)
	}
	if m := members(eng2.ID); len(m) != 0 {
		t.Fatalf("group without external id still fills team: %v", m)
	}
	if u := user(aliceID); u.Role != "viewer" {
		// Alice's role came from scim.default_role once SCIM mapped her.
		t.Fatalf("alice role: %s", u.Role)
	}
	// Bootstrap admins stay admins.
	e.srvCfg.Auth.BootstrapAdminEmails = []string{"alice@example.com"}
	if c := patch("/scim/v2/Groups/"+grpID, map[string]any{"op": "replace", "path": "displayName", "value": "Engineers"}); c != 200 {
		t.Fatalf("rename back: %d", c)
	}
	if u := user(aliceID); u.Role != "admin" {
		t.Fatalf("bootstrap admin role: %s", u.Role)
	}
	if c := e.call(t, "scim", "DELETE", "/scim/v2/Groups/"+grpID, nil, nil); c != 204 {
		t.Fatalf("delete group: %d", c)
	}
	if m := members(eng.ID); len(m) != 0 {
		t.Fatalf("deleted group still fills team: %v", m)
	}
	if c := e.call(t, "scim", "GET", "/scim/v2/Groups/"+grpID, nil, nil); c != 404 {
		t.Fatalf("deleted group: %d", c)
	}

	// DELETE schedules deletion; the account is then gone for SCIM.
	if c := e.call(t, "scim", "DELETE", "/scim/v2/Users/"+carolID, nil, nil); c != 204 {
		t.Fatalf("delete user: %d", c)
	}
	if u := user(carolID); u.DeleteAfter == nil || !u.Disabled {
		t.Fatalf("not scheduled: %+v", u)
	}
	if c := e.call(t, "scim", "GET", "/scim/v2/Users/"+carolID, nil, nil); c != 404 {
		t.Fatalf("pending user visible: %d", c)
	}
	if c := e.call(t, "scim", "GET", `/scim/v2/Users?filter=userName+eq+%22carol.jones%40example.com%22`, nil, &list); c != 200 || list.Total != 0 {
		t.Fatalf("pending user listed: %+v", list)
	}
	// Provisioning the same person again restores the account.
	var again map[string]any
	if c := e.call(t, "scim", "POST", "/scim/v2/Users", map[string]any{"userName": "carol.jones@example.com"}, &again); c != 201 || again["id"] != carolID {
		t.Fatalf("re-provision: %d %v", c, again)
	}
	if u := user(carolID); u.DeleteAfter != nil || u.Disabled {
		t.Fatalf("not restored: %+v", u)
	}

	// Changes are audited as the identity provider.
	audit, err := e.st.ListAudit(ctx, 500)
	if err != nil {
		t.Fatal(err)
	}
	seen := map[string]bool{}
	for _, a := range audit {
		if strings.HasPrefix(a.Action, "scim.") || a.Action == "team.sync" {
			if a.ActorID != "scim" {
				t.Errorf("%s actor %q", a.Action, a.ActorID)
			}
			seen[a.Action] = true
		}
	}
	for _, want := range []string{"scim.user_create", "scim.user_update", "scim.group_create", "scim.group_update", "scim.group_delete", "team.sync"} {
		if !seen[want] {
			t.Errorf("no %s audit", want)
		}
	}
}

func TestSCIMFailedAuthIsLimited(t *testing.T) {
	e := scimEnv(t)
	e.srvCfg.SCIM.Enabled = true
	// A strict limiter, so the test doesn't race the refill rate.
	e.server.Limiter = ratelimit.NewMemory(ratelimit.Limits{RequestsPerMinute: 1, Burst: 3})
	do := func(tok string) int {
		req, _ := http.NewRequest("GET", e.srv.URL+"/scim/v2/Users", nil)
		req.Header.Set("Authorization", "Bearer "+tok)
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		resp.Body.Close()
		return resp.StatusCode
	}
	bad := strings.Repeat("x", 40)
	for i := 0; i < 3; i++ {
		if c := do(bad); c != 401 {
			t.Fatalf("attempt %d: %d", i, c)
		}
	}
	if c := do(bad); c != 429 {
		t.Fatalf("failed SCIM logins are not rate limited: %d", c)
	}
	// Only failures count: the right token still works.
	if c := do(testSCIMToken); c != 200 {
		t.Fatalf("valid token after failures: %d", c)
	}
}

package server

// Teams: administrators make teams and add members by hand, or link a team
// to an SSO group whose members then come from sign-ins (and SCIM); hand
// edits of a linked team are refused. Owners share chats, sessions and
// chat projects read-only with a team they are in (administrators: with
// any team); administrators share skills with teams. A team share gives
// exactly what a share with each member by name gives.

import (
	"errors"
	"net/http"
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/pcmerc/llm-open-harness/internal/auth"
	"github.com/pcmerc/llm-open-harness/internal/store"
)

func (s *Server) teamRoutes(a func(m, p string, perm auth.Permission, h http.HandlerFunc) route) []route {
	session := func(w http.ResponseWriter, r *http.Request) (string, bool) {
		sess, ok := s.loadOwnedSession(w, r, auth.PermSessionAdminAll)
		if !ok {
			return "", false
		}
		return sess.ID, true
	}
	chat := func(w http.ResponseWriter, r *http.Request) (string, bool) {
		c, ok := s.loadChat(w, r)
		if !ok {
			return "", false
		}
		return c.ID, true
	}
	project := func(w http.ResponseWriter, r *http.Request) (string, bool) {
		p, ok := s.loadChatProject(w, r)
		if !ok {
			return "", false
		}
		return p.ID, true
	}
	skill := func(w http.ResponseWriter, r *http.Request) (string, bool) {
		sk, ok := s.loadSkill(w, r, false)
		if !ok {
			return "", false
		}
		return sk.ID, true
	}
	return []route{
		a("GET", "/v1/me/teams", "", s.myTeams),
		a("GET", "/v1/admin/teams", auth.PermUsersManage, s.adminListTeams),
		a("POST", "/v1/admin/teams", auth.PermUsersManage, s.adminCreateTeam),
		a("GET", "/v1/admin/teams/{id}", auth.PermUsersManage, s.adminGetTeam),
		a("PATCH", "/v1/admin/teams/{id}", auth.PermUsersManage, s.adminUpdateTeam),
		a("DELETE", "/v1/admin/teams/{id}", auth.PermUsersManage, s.adminDeleteTeam),
		a("POST", "/v1/admin/teams/{id}/members", auth.PermUsersManage, s.adminAddTeamMember),
		a("DELETE", "/v1/admin/teams/{id}/members/{user_id}", auth.PermUsersManage, s.adminRemoveTeamMember),

		a("GET", "/v1/sessions/{id}/team-shares", auth.PermSessionReadOwn, s.listTeamShares(store.ShareSession, session)),
		a("POST", "/v1/sessions/{id}/team-shares", auth.PermSessionRunOwn, s.addTeamShare(store.ShareSession, session)),
		a("DELETE", "/v1/sessions/{id}/team-shares/{team_id}", auth.PermSessionRunOwn, s.removeTeamShare(store.ShareSession, session)),
		a("GET", "/v1/chats/{id}/team-shares", auth.PermSessionReadOwn, s.chatOn(s.listTeamShares(store.ShareChat, chat))),
		a("POST", "/v1/chats/{id}/team-shares", auth.PermSessionRunOwn, s.chatOn(s.addTeamShare(store.ShareChat, chat))),
		a("DELETE", "/v1/chats/{id}/team-shares/{team_id}", auth.PermSessionRunOwn, s.chatOn(s.removeTeamShare(store.ShareChat, chat))),
		a("GET", "/v1/chat/projects/{id}/team-shares", auth.PermSessionReadOwn, s.chatOn(s.listTeamShares(store.ShareChatProject, project))),
		a("POST", "/v1/chat/projects/{id}/team-shares", auth.PermSessionCreate, s.chatOn(s.addTeamShare(store.ShareChatProject, project))),
		a("DELETE", "/v1/chat/projects/{id}/team-shares/{team_id}", auth.PermSessionCreate, s.chatOn(s.removeTeamShare(store.ShareChatProject, project))),
		// Skills change what models do, so only administrators give them
		// to teams, as they alone share skills with everyone.
		a("GET", "/v1/skills/{id}/team-shares", auth.PermUsersManage, s.skillsOn(s.listTeamShares(store.ShareSkill, skill))),
		a("POST", "/v1/skills/{id}/team-shares", auth.PermUsersManage, s.skillsOn(s.addTeamShare(store.ShareSkill, skill))),
		a("DELETE", "/v1/skills/{id}/team-shares/{team_id}", auth.PermUsersManage, s.skillsOn(s.removeTeamShare(store.ShareSkill, skill))),
	}
}

// teamOnlyShare answers someone removing themselves from an item that
// reached them only through a team.
const teamOnlyShare = "this was shared with a team you're in; it stays while you're in the team"

// ---------- the caller's teams ----------

// myTeams lists the teams the caller is in, for share dialogs. The linked
// SSO group is an administrator's detail and is left out.
func (s *Server) myTeams(w http.ResponseWriter, r *http.Request) {
	ts, err := s.Store.ListUserTeams(r.Context(), principal(r).User.ID)
	if err != nil {
		s.internal(w, r, err)
		return
	}
	for _, t := range ts {
		t.SSOGroup = ""
	}
	writeJSON(w, 200, ts)
}

// ---------- administration ----------

type teamInput struct {
	Name        *string `json:"name"`
	Description *string `json:"description"`
	SSOGroup    *string `json:"sso_group"`
}

// cleanLine trims v and checks it is one line of at most max runes with no
// control characters.
func cleanLine(v string, max int) (string, bool) {
	v = strings.TrimSpace(v)
	if !utf8.ValidString(v) || utf8.RuneCountInString(v) > max {
		return "", false
	}
	for _, r := range v {
		if unicode.IsControl(r) || r == ' ' || r == ' ' {
			return "", false
		}
	}
	return v, true
}

// apply validates the input and copies it into t. It returns a message
// for the client when something is wrong.
func (in teamInput) apply(t *store.Team) string {
	if in.Name != nil {
		v, ok := cleanLine(*in.Name, 100)
		if !ok || v == "" {
			return "name must be 1 to 100 characters on one line"
		}
		t.Name = v
	}
	if in.Description != nil {
		v := strings.TrimSpace(*in.Description)
		if !utf8.ValidString(v) || utf8.RuneCountInString(v) > 1000 || strings.ContainsRune(v, 0) {
			return "description must be at most 1000 characters"
		}
		t.Description = v
	}
	if in.SSOGroup != nil {
		v, ok := cleanLine(*in.SSOGroup, 256)
		if !ok {
			return "sso_group must be at most 256 characters on one line"
		}
		t.SSOGroup = v
	}
	return ""
}

// teamClash reports a team other than t with the same name (ignoring
// case) or the same SSO group.
func (s *Server) teamClash(r *http.Request, t *store.Team) (string, error) {
	all, err := s.Store.ListTeams(r.Context())
	if err != nil {
		return "", err
	}
	for _, o := range all {
		if o.ID == t.ID {
			continue
		}
		if strings.EqualFold(o.Name, t.Name) {
			return "a team with that name already exists", nil
		}
		if t.SSOGroup != "" && o.SSOGroup == t.SSOGroup {
			return "another team is already linked to that SSO group", nil
		}
	}
	return "", nil
}

func (s *Server) adminListTeams(w http.ResponseWriter, r *http.Request) {
	ts, err := s.Store.ListTeams(r.Context())
	if err != nil {
		s.internal(w, r, err)
		return
	}
	writeJSON(w, 200, ts)
}

func (s *Server) adminCreateTeam(w http.ResponseWriter, r *http.Request) {
	var in teamInput
	if !readJSON(w, r, &in) {
		return
	}
	if in.Name == nil {
		writeErr(w, 400, "name is required")
		return
	}
	t := &store.Team{}
	if msg := in.apply(t); msg != "" {
		writeErr(w, 400, msg)
		return
	}
	if msg, err := s.teamClash(r, t); err != nil {
		s.internal(w, r, err)
		return
	} else if msg != "" {
		writeErr(w, 409, msg)
		return
	}
	switch err := s.Store.CreateTeam(r.Context(), t); {
	case errors.Is(err, store.ErrConflict):
		writeErr(w, 409, "a team with that name already exists")
		return
	case errors.Is(err, store.ErrLimit):
		writeErr(w, 409, "too many teams")
		return
	case err != nil:
		s.internal(w, r, err)
		return
	}
	s.audit(r, "team.create", t.ID, map[string]any{"name": t.Name, "sso_group": t.SSOGroup})
	if err := s.fillTeamFromSCIM(r, t); err != nil {
		s.internal(w, r, err)
		return
	}
	if got, err := s.Store.GetTeam(r.Context(), t.ID); err == nil {
		t = got
	}
	writeJSON(w, 201, t)
}

func (s *Server) loadTeam(w http.ResponseWriter, r *http.Request) (*store.Team, bool) {
	t, err := s.Store.GetTeam(r.Context(), r.PathValue("id"))
	if errors.Is(err, store.ErrNotFound) {
		writeErr(w, 404, "team not found")
		return nil, false
	}
	if err != nil {
		s.internal(w, r, err)
		return nil, false
	}
	return t, true
}

func (s *Server) adminGetTeam(w http.ResponseWriter, r *http.Request) {
	t, ok := s.loadTeam(w, r)
	if !ok {
		return
	}
	ms, err := s.Store.ListTeamMembers(r.Context(), t.ID)
	if err != nil {
		s.internal(w, r, err)
		return
	}
	writeJSON(w, 200, map[string]any{"team": t, "members": ms})
}

func (s *Server) adminUpdateTeam(w http.ResponseWriter, r *http.Request) {
	t, ok := s.loadTeam(w, r)
	if !ok {
		return
	}
	var in teamInput
	if !readJSON(w, r, &in) {
		return
	}
	oldGroup := t.SSOGroup
	if msg := in.apply(t); msg != "" {
		writeErr(w, 400, msg)
		return
	}
	if msg, err := s.teamClash(r, t); err != nil {
		s.internal(w, r, err)
		return
	} else if msg != "" {
		writeErr(w, 409, msg)
		return
	}
	switch err := s.Store.UpdateTeam(r.Context(), t); {
	case errors.Is(err, store.ErrConflict):
		writeErr(w, 409, "a team with that name already exists")
		return
	case err != nil:
		s.internal(w, r, err)
		return
	}
	d := map[string]any{"name": t.Name}
	if oldGroup != t.SSOGroup {
		// Members were removed: the new source fills the team.
		d["sso_group"], d["members_cleared"] = t.SSOGroup, true
	}
	s.audit(r, "team.update", t.ID, d)
	if oldGroup != t.SSOGroup {
		if err := s.fillTeamFromSCIM(r, t); err != nil {
			s.internal(w, r, err)
			return
		}
	}
	t, ok = s.loadTeam(w, r)
	if !ok {
		return
	}
	writeJSON(w, 200, t)
}

func (s *Server) adminDeleteTeam(w http.ResponseWriter, r *http.Request) {
	t, ok := s.loadTeam(w, r)
	if !ok {
		return
	}
	if err := s.Store.DeleteTeam(r.Context(), t.ID); err != nil && !errors.Is(err, store.ErrNotFound) {
		s.internal(w, r, err)
		return
	}
	s.audit(r, "team.delete", t.ID, map[string]any{"name": t.Name, "members": t.Members})
	w.WriteHeader(204)
}

func (s *Server) adminAddTeamMember(w http.ResponseWriter, r *http.Request) {
	t, ok := s.loadTeam(w, r)
	if !ok {
		return
	}
	if t.SSOGroup != "" {
		writeErr(w, 409, "this team's members come from its SSO group; unlink it to edit them by hand")
		return
	}
	var in struct {
		Email string `json:"email"`
	}
	if !readJSON(w, r, &in) {
		return
	}
	email := strings.ToLower(strings.TrimSpace(in.Email))
	if email == "" || len(email) > 320 || !utf8.ValidString(email) {
		writeErr(w, 400, "email is required")
		return
	}
	u, err := s.Store.GetUserByEmail(r.Context(), email)
	if err == nil && (u.Disabled || u.DeleteAfter != nil) {
		err = store.ErrNotFound
	}
	if errors.Is(err, store.ErrNotFound) {
		writeErr(w, 404, "no active user has that email address")
		return
	}
	if err != nil {
		s.internal(w, r, err)
		return
	}
	if err := s.Store.AddTeamMember(r.Context(), t.ID, u.ID, store.TeamSourceManual); err != nil {
		s.internal(w, r, err)
		return
	}
	s.audit(r, "team.member_add", t.ID, map[string]any{"user": u.ID, "email": u.Email, "name": t.Name})
	ms, err := s.Store.ListTeamMembers(r.Context(), t.ID)
	if err != nil {
		s.internal(w, r, err)
		return
	}
	writeJSON(w, 201, ms)
}

func (s *Server) adminRemoveTeamMember(w http.ResponseWriter, r *http.Request) {
	t, ok := s.loadTeam(w, r)
	if !ok {
		return
	}
	if t.SSOGroup != "" {
		writeErr(w, 409, "this team's members come from its SSO group; unlink it to edit them by hand")
		return
	}
	uid := r.PathValue("user_id")
	switch err := s.Store.RemoveTeamMember(r.Context(), t.ID, uid); {
	case errors.Is(err, store.ErrNotFound):
		writeErr(w, 404, "not a member of this team")
		return
	case err != nil:
		s.internal(w, r, err)
		return
	}
	s.audit(r, "team.member_remove", t.ID, map[string]any{"user": uid, "name": t.Name})
	w.WriteHeader(204)
}

// ---------- team shares ----------

// itemLoader loads the item a team-share route is about, refusing anyone
// but its owner (or an administrator where the item type allows it), and
// returns its id.
type itemLoader func(w http.ResponseWriter, r *http.Request) (string, bool)

func (s *Server) listTeamShares(kind string, load itemLoader) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		id, ok := load(w, r)
		if !ok {
			return
		}
		sh, err := s.Store.ListTeamShares(r.Context(), kind, id)
		if err != nil {
			s.internal(w, r, err)
			return
		}
		writeJSON(w, 200, sh)
	}
}

// addTeamShare shares an item with a team. People share only with teams
// they are in; administrators with any. Any other team is a 404, so team
// ids can't be probed.
func (s *Server) addTeamShare(kind string, load itemLoader) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		id, ok := load(w, r)
		if !ok {
			return
		}
		var in struct {
			TeamID string `json:"team_id"`
		}
		if !readJSON(w, r, &in) {
			return
		}
		p := principal(r)
		t, err := s.Store.GetTeam(r.Context(), in.TeamID)
		if err == nil && !p.Can(auth.PermUsersManage) {
			var member bool
			if member, err = s.Store.IsTeamMember(r.Context(), t.ID, p.User.ID); err == nil && !member {
				err = store.ErrNotFound
			}
		}
		if errors.Is(err, store.ErrNotFound) {
			writeErr(w, 404, "team not found")
			return
		}
		if err != nil {
			s.internal(w, r, err)
			return
		}
		switch err := s.Store.AddTeamShare(r.Context(), kind, id, t.ID, p.User.ID); {
		case errors.Is(err, store.ErrLimit):
			writeErr(w, 409, "this is shared with too many teams")
			return
		case err != nil:
			s.internal(w, r, err)
			return
		}
		s.audit(r, "team.share", id, map[string]any{"kind": kind, "team": t.ID, "name": t.Name})
		sh, err := s.Store.ListTeamShares(r.Context(), kind, id)
		if err != nil {
			s.internal(w, r, err)
			return
		}
		writeJSON(w, 201, sh)
	}
}

func (s *Server) removeTeamShare(kind string, load itemLoader) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		id, ok := load(w, r)
		if !ok {
			return
		}
		team := r.PathValue("team_id")
		switch err := s.Store.RemoveTeamShare(r.Context(), kind, id, team); {
		case errors.Is(err, store.ErrNotFound):
			writeErr(w, 404, "share not found")
			return
		case err != nil:
			s.internal(w, r, err)
			return
		}
		s.audit(r, "team.unshare", id, map[string]any{"kind": kind, "team": team})
		w.WriteHeader(204)
	}
}

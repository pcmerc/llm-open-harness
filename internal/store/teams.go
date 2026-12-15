package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"slices"
	"time"
)

// ---------- teams ----------
//
// A team is a named group of users. Administrators create teams and add
// members by hand, or link a team to an SSO group: its members then come
// from the groups the identity provider reports at each sign-in (and from
// SCIM), and hand edits are refused. Owners share chats, sessions and chat
// projects read-only with a team; administrators share skills with one.

// Team membership sources.
const (
	TeamSourceManual = "manual" // added by an administrator
	TeamSourceSSO    = "sso"    // from the groups claim at sign-in
	TeamSourceSCIM   = "scim"   // from SCIM group provisioning
)

// Kinds of items shared with a team.
const (
	ShareSession     = "session"
	ShareChat        = "chat"
	ShareChatProject = "chat_project"
	ShareSkill       = "skill"
	ShareAssistant   = "assistant"
)

// Limits on teams and team shares.
const (
	MaxTeams             = 1000
	MaxTeamSharesPerItem = 20
)

// Team is a named group of users.
type Team struct {
	ID          string    `json:"id"`
	Name        string    `json:"name"`
	Description string    `json:"description"`
	SSOGroup    string    `json:"sso_group"`
	Members     int       `json:"members"`
	CreatedAt   time.Time `json:"created_at"`
	UpdatedAt   time.Time `json:"updated_at"`
}

// TeamMember is one user in a team.
type TeamMember struct {
	UserID    string    `json:"user_id"`
	Email     string    `json:"email"`
	Name      string    `json:"name"`
	Disabled  bool      `json:"disabled"`
	Source    string    `json:"source"`
	CreatedAt time.Time `json:"created_at"`
}

// TeamShare is one item shared with one team.
type TeamShare struct {
	TeamID    string    `json:"team_id"`
	TeamName  string    `json:"team_name"`
	Members   int       `json:"members"`
	CreatedBy string    `json:"created_by"`
	CreatedAt time.Time `json:"created_at"`
}

const teamCols = `t.id, t.name, t.description, t.sso_group, t.created_at, t.updated_at,
	(SELECT COUNT(*) FROM team_members m WHERE m.team_id = t.id)`

func scanTeam(sc interface{ Scan(...any) error }) (*Team, error) {
	var t Team
	var c, u int64
	if err := sc.Scan(&t.ID, &t.Name, &t.Description, &t.SSOGroup, &c, &u, &t.Members); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil, ErrNotFound
		}
		return nil, err
	}
	t.CreatedAt, t.UpdatedAt = fromMS(c), fromMS(u)
	return &t, nil
}

func (s *Store) listTeams(ctx context.Context, where string, args ...any) ([]*Team, error) {
	rows, err := s.query(ctx, `SELECT `+teamCols+` FROM teams t `+where+` ORDER BY t.name LIMIT ?`, append(args, MaxTeams)...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []*Team{}
	for rows.Next() {
		t, err := scanTeam(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, t)
	}
	return out, rows.Err()
}

// CreateTeam adds a team. ErrConflict if the name is taken, ErrLimit past
// MaxTeams.
func (s *Store) CreateTeam(ctx context.Context, t *Team) error {
	var n int
	if err := s.queryRow(ctx, `SELECT COUNT(*) FROM teams`).Scan(&n); err != nil {
		return err
	}
	if n >= MaxTeams {
		return ErrLimit
	}
	t.ID = NewID()
	t.CreatedAt = time.Now().UTC()
	t.UpdatedAt = t.CreatedAt
	t.Members = 0
	_, err := s.exec(ctx, `INSERT INTO teams (id, name, description, sso_group, created_at, updated_at) VALUES (?,?,?,?,?,?)`,
		t.ID, t.Name, t.Description, t.SSOGroup, ms(t.CreatedAt), ms(t.UpdatedAt))
	if isUniqueViolation(err) {
		return ErrConflict
	}
	return err
}

// GetTeam returns one team with its member count.
func (s *Store) GetTeam(ctx context.Context, id string) (*Team, error) {
	return scanTeam(s.queryRow(ctx, `SELECT `+teamCols+` FROM teams t WHERE t.id=?`, id))
}

// ListTeams lists every team by name.
func (s *Store) ListTeams(ctx context.Context) ([]*Team, error) {
	return s.listTeams(ctx, "")
}

// ListUserTeams lists the teams userID is in.
func (s *Store) ListUserTeams(ctx context.Context, userID string) ([]*Team, error) {
	return s.listTeams(ctx, `WHERE t.id IN (SELECT team_id FROM team_members WHERE user_id=?)`, userID)
}

// UpdateTeam saves a team's name, description and SSO group. Changing the
// SSO group (linking, unlinking or relinking) removes every member: from
// then on they come from the new source. ErrConflict if the name is taken.
func (s *Store) UpdateTeam(ctx context.Context, t *Team) error {
	old, err := s.GetTeam(ctx, t.ID)
	if err != nil {
		return err
	}
	t.UpdatedAt = time.Now().UTC()
	_, err = s.exec(ctx, `UPDATE teams SET name=?, description=?, sso_group=?, updated_at=? WHERE id=?`,
		t.Name, t.Description, t.SSOGroup, ms(t.UpdatedAt), t.ID)
	if isUniqueViolation(err) {
		return ErrConflict
	}
	if err != nil {
		return err
	}
	if old.SSOGroup != t.SSOGroup {
		if _, err := s.exec(ctx, `DELETE FROM team_members WHERE team_id=?`, t.ID); err != nil {
			return err
		}
	}
	return nil
}

// DeleteTeam removes a team, its memberships and everything shared with it.
func (s *Store) DeleteTeam(ctx context.Context, id string) error {
	for _, q := range []string{`DELETE FROM team_shares WHERE team_id=?`, `DELETE FROM team_members WHERE team_id=?`, `DELETE FROM team_guard WHERE team_id=?`, `DELETE FROM team_budget WHERE team_id=?`} {
		if _, err := s.exec(ctx, q, id); err != nil {
			return err
		}
	}
	return affected(s.exec(ctx, `DELETE FROM teams WHERE id=?`, id))
}

// AddTeamMember adds userID to a team. Adding twice is a no-op.
func (s *Store) AddTeamMember(ctx context.Context, teamID, userID, source string) error {
	_, err := s.exec(ctx, `INSERT INTO team_members (team_id, user_id, source, created_at) VALUES (?,?,?,?)`,
		teamID, userID, source, now())
	if isUniqueViolation(err) {
		return nil
	}
	return err
}

// RemoveTeamMember takes userID out of a team. ErrNotFound if they weren't in it.
func (s *Store) RemoveTeamMember(ctx context.Context, teamID, userID string) error {
	return affected(s.exec(ctx, `DELETE FROM team_members WHERE team_id=? AND user_id=?`, teamID, userID))
}

// IsTeamMember reports whether userID is in teamID.
func (s *Store) IsTeamMember(ctx context.Context, teamID, userID string) (bool, error) {
	var one int
	err := s.queryRow(ctx, `SELECT 1 FROM team_members WHERE team_id=? AND user_id=?`, teamID, userID).Scan(&one)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	return err == nil, err
}

// ListTeamMembers lists a team's members by email.
func (s *Store) ListTeamMembers(ctx context.Context, teamID string) ([]TeamMember, error) {
	rows, err := s.query(ctx, `SELECT m.user_id, u.email, u.name, u.disabled, m.source, m.created_at
		FROM team_members m JOIN users u ON u.id = m.user_id WHERE m.team_id=? ORDER BY u.email`, teamID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []TeamMember{}
	for rows.Next() {
		var m TeamMember
		var d, c int64
		if err := rows.Scan(&m.UserID, &m.Email, &m.Name, &d, &m.Source, &c); err != nil {
			return nil, err
		}
		m.Disabled, m.CreatedAt = d != 0, fromMS(c)
		out = append(out, m)
	}
	return out, rows.Err()
}

// TeamChange is one membership a sync added or removed.
type TeamChange struct {
	TeamID string `json:"team_id"`
	Name   string `json:"name"`
}

// SyncGroupTeams makes userID a member of exactly the linked teams whose
// SSO group is in groups, with the given source. Teams without an SSO
// group are left alone. It returns what changed.
func (s *Store) SyncGroupTeams(ctx context.Context, userID string, groups []string, source string) (added, removed []TeamChange, err error) {
	linked, err := s.listTeams(ctx, `WHERE t.sso_group<>''`)
	if err != nil {
		return nil, nil, err
	}
	if len(linked) == 0 {
		return nil, nil, nil
	}
	mine, err := s.ListUserTeams(ctx, userID)
	if err != nil {
		return nil, nil, err
	}
	in := map[string]bool{}
	for _, t := range mine {
		in[t.ID] = true
	}
	for _, t := range linked {
		want := slices.Contains(groups, t.SSOGroup)
		switch {
		case want && !in[t.ID]:
			if err := s.AddTeamMember(ctx, t.ID, userID, source); err != nil {
				return added, removed, err
			}
			added = append(added, TeamChange{t.ID, t.Name})
		case !want && in[t.ID]:
			if err := s.RemoveTeamMember(ctx, t.ID, userID); err != nil && !errors.Is(err, ErrNotFound) {
				return added, removed, err
			}
			removed = append(removed, TeamChange{t.ID, t.Name})
		}
	}
	return added, removed, nil
}

// ---------- team shares ----------

// AddTeamShare shares an item read-only with a team. Sharing twice is a
// no-op; ErrLimit past MaxTeamSharesPerItem teams.
func (s *Store) AddTeamShare(ctx context.Context, kind, itemID, teamID, by string) error {
	var n int
	if err := s.queryRow(ctx, `SELECT COUNT(*) FROM team_shares WHERE kind=? AND item_id=?`, kind, itemID).Scan(&n); err != nil {
		return err
	}
	if n >= MaxTeamSharesPerItem {
		return ErrLimit
	}
	_, err := s.exec(ctx, `INSERT INTO team_shares (kind, item_id, team_id, created_by, created_at) VALUES (?,?,?,?,?)`,
		kind, itemID, teamID, by, now())
	if isUniqueViolation(err) {
		return nil
	}
	return err
}

// RemoveTeamShare revokes a team share. ErrNotFound if there was none.
func (s *Store) RemoveTeamShare(ctx context.Context, kind, itemID, teamID string) error {
	return affected(s.exec(ctx, `DELETE FROM team_shares WHERE kind=? AND item_id=? AND team_id=?`, kind, itemID, teamID))
}

// DeleteTeamShares removes every team share of an item; used when the
// item is deleted.
func (s *Store) DeleteTeamShares(ctx context.Context, kind, itemID string) error {
	_, err := s.exec(ctx, `DELETE FROM team_shares WHERE kind=? AND item_id=?`, kind, itemID)
	return err
}

// ListTeamShares lists the teams an item is shared with.
func (s *Store) ListTeamShares(ctx context.Context, kind, itemID string) ([]TeamShare, error) {
	rows, err := s.query(ctx, `SELECT ts.team_id, t.name, (SELECT COUNT(*) FROM team_members m WHERE m.team_id = t.id),
		ts.created_by, ts.created_at
		FROM team_shares ts JOIN teams t ON t.id = ts.team_id
		WHERE ts.kind=? AND ts.item_id=? ORDER BY t.name`, kind, itemID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []TeamShare{}
	for rows.Next() {
		var x TeamShare
		var c int64
		if err := rows.Scan(&x.TeamID, &x.TeamName, &x.Members, &x.CreatedBy, &c); err != nil {
			return nil, err
		}
		x.CreatedAt = fromMS(c)
		out = append(out, x)
	}
	return out, rows.Err()
}

// teamShared is a SQL condition: the item whose id is idExpr is shared
// with a team the user (the next argument) is in. kind is one of the
// Share constants, never user input.
func teamShared(kind, idExpr string) string {
	return `EXISTS (SELECT 1 FROM team_shares ts JOIN team_members tm ON tm.team_id = ts.team_id
		WHERE ts.kind='` + kind + `' AND ts.item_id = ` + idExpr + ` AND tm.user_id = ?)`
}

// IsTeamShared reports whether an item is shared with a team userID is in.
func (s *Store) IsTeamShared(ctx context.Context, kind, itemID, userID string) (bool, error) {
	var one int
	err := s.queryRow(ctx, `SELECT 1 FROM team_shares ts JOIN team_members tm ON tm.team_id = ts.team_id
		WHERE ts.kind=? AND ts.item_id=? AND tm.user_id=?`, kind, itemID, userID).Scan(&one)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	return err == nil, err
}

// IsChatProjectSharedWith reports whether a chat project is shared with
// a team userID is in.
func (s *Store) IsChatProjectSharedWith(ctx context.Context, projectID, userID string) (bool, error) {
	return s.IsTeamShared(ctx, ShareChatProject, projectID, userID)
}

// ListChatProjectsSharedWith lists other users' chat projects shared with
// a team userID is in, most recently updated first.
func (s *Store) ListChatProjectsSharedWith(ctx context.Context, userID string) ([]*ChatProject, error) {
	rows, err := s.query(ctx, `SELECT `+prefixed("p.", chatProjectCols)+` FROM chat_projects p
		WHERE p.user_id<>? AND `+teamShared(ShareChatProject, "p.id")+` ORDER BY p.updated_at DESC LIMIT 500`, userID, userID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []*ChatProject{}
	for rows.Next() {
		p, err := s.scanChatProject(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, p)
	}
	return out, rows.Err()
}

// ---------- sensitive-data guard overrides ----------

// TeamGuard is a team's override of the sensitive-data policy, as JSON.
type TeamGuard struct {
	TeamID    string    `json:"team_id"`
	Policy    string    `json:"policy"`
	UpdatedBy string    `json:"updated_by"`
	UpdatedAt time.Time `json:"updated_at"`
}

// GetTeamGuard returns a team's override, or ErrNotFound when it has none.
func (s *Store) GetTeamGuard(ctx context.Context, teamID string) (*TeamGuard, error) {
	var g TeamGuard
	var u int64
	err := s.queryRow(ctx, `SELECT team_id, policy, updated_by, updated_at FROM team_guard WHERE team_id=?`, teamID).Scan(&g.TeamID, &g.Policy, &g.UpdatedBy, &u)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ErrNotFound
	}
	if err != nil {
		return nil, err
	}
	g.UpdatedAt = fromMS(u)
	return &g, nil
}

// SetTeamGuard saves a team's override; an empty policy removes it.
func (s *Store) SetTeamGuard(ctx context.Context, teamID, policy, by string) error {
	if _, err := s.GetTeam(ctx, teamID); err != nil {
		return err
	}
	if _, err := s.exec(ctx, `DELETE FROM team_guard WHERE team_id=?`, teamID); err != nil {
		return err
	}
	if policy == "" {
		return nil
	}
	_, err := s.exec(ctx, `INSERT INTO team_guard (team_id, policy, updated_by, updated_at) VALUES (?,?,?,?)`, teamID, policy, by, ms(time.Now().UTC()))
	return err
}

// UserTeamGuards returns the overrides of the teams userID is in.
func (s *Store) UserTeamGuards(ctx context.Context, userID string) ([]string, error) {
	rows, err := s.query(ctx, `SELECT g.policy FROM team_guard g JOIN team_members m ON m.team_id = g.team_id WHERE m.user_id=? ORDER BY g.team_id LIMIT ?`, userID, MaxTeams)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []string
	for rows.Next() {
		var p string
		if err := rows.Scan(&p); err != nil {
			return nil, err
		}
		out = append(out, p)
	}
	return out, rows.Err()
}

// ---------- budgets ----------

// TeamBudget is a team's monthly spending limit and its members.
type TeamBudget struct {
	TeamID string `json:"team_id"`
	Name   string `json:"name"`
	// Micros is the limit in millionths of the usage currency.
	Micros    int64     `json:"-"`
	UpdatedBy string    `json:"updated_by"`
	UpdatedAt time.Time `json:"updated_at"`
	Members   []string  `json:"-"` // user ids
}

// GetTeamBudget returns a team's monthly limit in micros, or ErrNotFound.
func (s *Store) GetTeamBudget(ctx context.Context, teamID string) (int64, error) {
	var v int64
	err := s.queryRow(ctx, `SELECT monthly_micros FROM team_budget WHERE team_id=?`, teamID).Scan(&v)
	if errors.Is(err, sql.ErrNoRows) {
		return 0, ErrNotFound
	}
	return v, err
}

// SetTeamBudget sets a team's monthly limit; 0 removes it.
func (s *Store) SetTeamBudget(ctx context.Context, teamID string, micros int64, by string) error {
	if micros < 0 {
		return fmt.Errorf("budget can't be negative")
	}
	if _, err := s.GetTeam(ctx, teamID); err != nil {
		return err
	}
	if _, err := s.exec(ctx, `DELETE FROM team_budget WHERE team_id=?`, teamID); err != nil {
		return err
	}
	if micros == 0 {
		return nil
	}
	_, err := s.exec(ctx, `INSERT INTO team_budget (team_id, monthly_micros, updated_by, updated_at) VALUES (?,?,?,?)`, teamID, micros, by, ms(time.Now().UTC()))
	return err
}

// ListTeamBudgets returns every team with a budget, with its members.
func (s *Store) ListTeamBudgets(ctx context.Context) ([]*TeamBudget, error) {
	rows, err := s.query(ctx, `SELECT b.team_id, t.name, b.monthly_micros, b.updated_by, b.updated_at FROM team_budget b JOIN teams t ON t.id = b.team_id ORDER BY t.name`)
	if err != nil {
		return nil, err
	}
	var out []*TeamBudget
	for rows.Next() {
		var b TeamBudget
		var u int64
		if err := rows.Scan(&b.TeamID, &b.Name, &b.Micros, &b.UpdatedBy, &u); err != nil {
			rows.Close()
			return nil, err
		}
		b.UpdatedAt = fromMS(u)
		out = append(out, &b)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return nil, err
	}
	for _, b := range out {
		ms, err := s.ListTeamMembers(ctx, b.TeamID)
		if err != nil {
			return nil, err
		}
		for _, m := range ms {
			b.Members = append(b.Members, m.UserID)
		}
	}
	return out, nil
}

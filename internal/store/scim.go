package store

import (
	"context"
	"database/sql"
	"errors"
	"strings"
	"time"
)

// ---------- SCIM provisioning ----------
//
// An identity provider manages users and groups through SCIM. Users are
// ordinary accounts marked scim; SCIM groups are kept here only to fill
// the teams linked to them (a team's sso_group equals the group's display
// name or external id).

// MaxSCIMGroupMembers bounds one SCIM group.
const MaxSCIMGroupMembers = 50000

// SetUserIdentity changes a user's email and external id and marks the
// account as SCIM-managed or not. ErrConflict if the email is taken.
func (s *Store) SetUserIdentity(ctx context.Context, id, email, externalID string, scim bool) error {
	res, err := s.exec(ctx, `UPDATE users SET email=?, external_id=?, scim=? WHERE id=?`, email, externalID, b2i(scim), id)
	if isUniqueViolation(err) {
		return ErrConflict
	}
	return affected(res, err)
}

// UserFilter selects users for a SCIM query: at most one of ID, Email
// and ExternalID is set. Live leaves out accounts waiting to be deleted.
type UserFilter struct {
	ID, Email, ExternalID string
	Live                  bool
}

// FindUsers returns one page of users by email, optionally filtered, and
// the total number that match. offset counts from 0.
func (s *Store) FindUsers(ctx context.Context, f UserFilter, offset, limit int) ([]*User, int, error) {
	where, args := "", []any{}
	switch {
	case f.ID != "":
		where, args = ` WHERE id=?`, []any{f.ID}
	case f.Email != "":
		where, args = ` WHERE email=?`, []any{strings.ToLower(f.Email)}
	case f.ExternalID != "":
		where, args = ` WHERE external_id=?`, []any{f.ExternalID}
	}
	if f.Live {
		if where == "" {
			where = ` WHERE delete_after=0`
		} else {
			where += ` AND delete_after=0`
		}
	}
	var total int
	if err := s.queryRow(ctx, `SELECT COUNT(*) FROM users`+where, args...).Scan(&total); err != nil {
		return nil, 0, err
	}
	rows, err := s.query(ctx, `SELECT `+userCols+` FROM users`+where+` ORDER BY email, id LIMIT ? OFFSET ?`, append(args, limit, offset)...)
	if err != nil {
		return nil, 0, err
	}
	defer rows.Close()
	out := []*User{}
	for rows.Next() {
		u, err := scanUser(rows)
		if err != nil {
			return nil, 0, err
		}
		out = append(out, u)
	}
	return out, total, rows.Err()
}

// SCIMGroup is a group the identity provider manages.
type SCIMGroup struct {
	ID          string
	DisplayName string
	ExternalID  string
	Members     []Member
	CreatedAt   time.Time
	UpdatedAt   time.Time
}

// Member is one user in a SCIM group.
type Member struct {
	UserID string
	Email  string
}

func scanSCIMGroup(sc interface{ Scan(...any) error }) (*SCIMGroup, error) {
	var g SCIMGroup
	var c, u int64
	if err := sc.Scan(&g.ID, &g.DisplayName, &g.ExternalID, &c, &u); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil, ErrNotFound
		}
		return nil, err
	}
	g.CreatedAt, g.UpdatedAt = fromMS(c), fromMS(u)
	return &g, nil
}

const scimGroupCols = `id, display_name, external_id, created_at, updated_at`

// CreateSCIMGroup adds a group. ErrConflict if one has the same display name.
func (s *Store) CreateSCIMGroup(ctx context.Context, g *SCIMGroup) error {
	var n int
	if err := s.queryRow(ctx, `SELECT COUNT(*) FROM scim_groups WHERE display_name=?`, g.DisplayName).Scan(&n); err != nil {
		return err
	}
	if n > 0 {
		return ErrConflict
	}
	g.ID = NewID()
	g.CreatedAt = time.Now().UTC()
	g.UpdatedAt = g.CreatedAt
	_, err := s.exec(ctx, `INSERT INTO scim_groups (`+scimGroupCols+`) VALUES (?,?,?,?,?)`,
		g.ID, g.DisplayName, g.ExternalID, ms(g.CreatedAt), ms(g.UpdatedAt))
	return err
}

// GetSCIMGroup returns a group, with its members when members is true.
func (s *Store) GetSCIMGroup(ctx context.Context, id string, members bool) (*SCIMGroup, error) {
	g, err := scanSCIMGroup(s.queryRow(ctx, `SELECT `+scimGroupCols+` FROM scim_groups WHERE id=?`, id))
	if err != nil || !members {
		return g, err
	}
	g.Members, err = s.SCIMGroupMembers(ctx, id)
	return g, err
}

// FindSCIMGroups returns one page of groups by name, optionally only
// those with the given display name or external id, and the total.
func (s *Store) FindSCIMGroups(ctx context.Context, displayName, externalID string, offset, limit int) ([]*SCIMGroup, int, error) {
	where, args := "", []any{}
	switch {
	case displayName != "":
		where, args = ` WHERE display_name=?`, []any{displayName}
	case externalID != "":
		where, args = ` WHERE external_id=?`, []any{externalID}
	}
	var total int
	if err := s.queryRow(ctx, `SELECT COUNT(*) FROM scim_groups`+where, args...).Scan(&total); err != nil {
		return nil, 0, err
	}
	rows, err := s.query(ctx, `SELECT `+scimGroupCols+` FROM scim_groups`+where+` ORDER BY display_name, id LIMIT ? OFFSET ?`, append(args, limit, offset)...)
	if err != nil {
		return nil, 0, err
	}
	defer rows.Close()
	out := []*SCIMGroup{}
	for rows.Next() {
		g, err := scanSCIMGroup(rows)
		if err != nil {
			return nil, 0, err
		}
		out = append(out, g)
	}
	return out, total, rows.Err()
}

// UpdateSCIMGroup saves a group's display name and external id.
// ErrConflict if another group has the display name.
func (s *Store) UpdateSCIMGroup(ctx context.Context, g *SCIMGroup) error {
	var n int
	if err := s.queryRow(ctx, `SELECT COUNT(*) FROM scim_groups WHERE display_name=? AND id<>?`, g.DisplayName, g.ID).Scan(&n); err != nil {
		return err
	}
	if n > 0 {
		return ErrConflict
	}
	g.UpdatedAt = time.Now().UTC()
	return affected(s.exec(ctx, `UPDATE scim_groups SET display_name=?, external_id=?, updated_at=? WHERE id=?`,
		g.DisplayName, g.ExternalID, ms(g.UpdatedAt), g.ID))
}

// DeleteSCIMGroup removes a group and its memberships, returning who was
// in it so their teams can be updated.
func (s *Store) DeleteSCIMGroup(ctx context.Context, id string) ([]string, error) {
	users, err := s.ids(ctx, `SELECT user_id FROM scim_group_members WHERE group_id=?`, id)
	if err != nil {
		return nil, err
	}
	if _, err := s.exec(ctx, `DELETE FROM scim_group_members WHERE group_id=?`, id); err != nil {
		return nil, err
	}
	return users, affected(s.exec(ctx, `DELETE FROM scim_groups WHERE id=?`, id))
}

// SCIMGroupMembers lists a group's members by email.
func (s *Store) SCIMGroupMembers(ctx context.Context, groupID string) ([]Member, error) {
	rows, err := s.query(ctx, `SELECT m.user_id, u.email FROM scim_group_members m JOIN users u ON u.id = m.user_id
		WHERE m.group_id=? ORDER BY u.email`, groupID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []Member{}
	for rows.Next() {
		var m Member
		if err := rows.Scan(&m.UserID, &m.Email); err != nil {
			return nil, err
		}
		out = append(out, m)
	}
	return out, rows.Err()
}

// AddSCIMGroupMembers adds existing users to a group; unknown ids are
// skipped. It returns the ids actually added. ErrLimit past
// MaxSCIMGroupMembers.
func (s *Store) AddSCIMGroupMembers(ctx context.Context, groupID string, userIDs []string) ([]string, error) {
	var n int
	if err := s.queryRow(ctx, `SELECT COUNT(*) FROM scim_group_members WHERE group_id=?`, groupID).Scan(&n); err != nil {
		return nil, err
	}
	var added []string
	for _, uid := range userIDs {
		if _, err := s.GetUser(ctx, uid); errors.Is(err, ErrNotFound) {
			continue
		} else if err != nil {
			return added, err
		}
		if n >= MaxSCIMGroupMembers {
			return added, ErrLimit
		}
		_, err := s.exec(ctx, `INSERT INTO scim_group_members (group_id, user_id) VALUES (?,?)`, groupID, uid)
		if isUniqueViolation(err) {
			continue
		}
		if err != nil {
			return added, err
		}
		n++
		added = append(added, uid)
	}
	return added, nil
}

// RemoveSCIMGroupMembers takes users out of a group, returning those who
// were in it.
func (s *Store) RemoveSCIMGroupMembers(ctx context.Context, groupID string, userIDs []string) ([]string, error) {
	var removed []string
	for _, uid := range userIDs {
		res, err := s.exec(ctx, `DELETE FROM scim_group_members WHERE group_id=? AND user_id=?`, groupID, uid)
		if err := affected(res, err); errors.Is(err, ErrNotFound) {
			continue
		} else if err != nil {
			return removed, err
		}
		removed = append(removed, uid)
	}
	return removed, nil
}

// UserSCIMGroupKeys returns the display names and external ids of the
// SCIM groups userID is in: what linked teams are matched against.
func (s *Store) UserSCIMGroupKeys(ctx context.Context, userID string) ([]string, error) {
	rows, err := s.query(ctx, `SELECT g.display_name, g.external_id FROM scim_groups g
		JOIN scim_group_members m ON m.group_id = g.id WHERE m.user_id=?`, userID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []string{}
	for rows.Next() {
		var name, ext string
		if err := rows.Scan(&name, &ext); err != nil {
			return nil, err
		}
		out = append(out, name)
		if ext != "" {
			out = append(out, ext)
		}
	}
	return out, rows.Err()
}

// SCIMGroupUsers returns the users in SCIM groups whose display name or
// external id is key: the members a team linked to key should have.
func (s *Store) SCIMGroupUsers(ctx context.Context, key string) ([]string, error) {
	return s.ids(ctx, `SELECT DISTINCT m.user_id FROM scim_group_members m JOIN scim_groups g ON g.id = m.group_id
		WHERE g.display_name=? OR (g.external_id<>'' AND g.external_id=?)`, key, key)
}

package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"time"
)

// Skill sources.
const (
	SkillCreated = "created" // written in the app
	SkillUpload  = "upload"  // imported from a zip
	SkillGitHub  = "github"  // installed by an administrator from GitHub
)

// Skill is a SKILL.md with its other files. It is private to its owner
// unless Shared, which only administrators set.
type Skill struct {
	ID          string `json:"id"`
	UserID      string `json:"user_id"`
	Name        string `json:"name"`
	Description string `json:"description"`
	// Files is nil unless asked for: path -> text.
	Files map[string]string `json:"-"`
	// Origin is where it came from, e.g. github.com/o/r@<commit>:path.
	Origin    string    `json:"origin,omitempty"`
	Source    string    `json:"source"`
	Size      int64     `json:"size"`
	FileCount int       `json:"file_count"`
	Enabled   bool      `json:"enabled"`
	Shared    bool      `json:"shared"`
	SharedBy  string    `json:"shared_by,omitempty"`
	CreatedAt time.Time `json:"created_at"`
	UpdatedAt time.Time `json:"updated_at"`
}

func (s *Store) sealSkillFiles(sk *Skill) (string, error) {
	raw, err := json.Marshal(sk.Files)
	if err != nil {
		return "", err
	}
	return s.sealCol("skills", "files", sk.ID, string(raw)), nil
}

// CreateSkill stores a new skill (Files must be set).
func (s *Store) CreateSkill(ctx context.Context, sk *Skill) error {
	sk.ID = NewID()
	t := now()
	sk.CreatedAt, sk.UpdatedAt = fromMS(t), fromMS(t)
	files, err := s.sealSkillFiles(sk)
	if err != nil {
		return err
	}
	_, err = s.exec(ctx, `INSERT INTO skills (id, user_id, name, description, files, origin, source, size, file_count, enabled, shared, shared_by, created_at, updated_at)
		VALUES (?,?,?,?,?,?,?,?,?,?,?,?,?,?)`, sk.ID, sk.UserID, s.sealCol("skills", "name", sk.ID, sk.Name),
		s.sealCol("skills", "description", sk.ID, sk.Description), files, s.sealCol("skills", "origin", sk.ID, sk.Origin),
		sk.Source, sk.Size, sk.FileCount, b2i(sk.Enabled), b2i(sk.Shared), sk.SharedBy, t, t)
	return err
}

// UpdateSkill rewrites a skill. Files are rewritten only when set.
func (s *Store) UpdateSkill(ctx context.Context, sk *Skill) error {
	t := now()
	sk.UpdatedAt = fromMS(t)
	q := `UPDATE skills SET name=?, description=?, origin=?, source=?, size=?, file_count=?, enabled=?, shared=?, shared_by=?, updated_at=?`
	args := []any{s.sealCol("skills", "name", sk.ID, sk.Name), s.sealCol("skills", "description", sk.ID, sk.Description),
		s.sealCol("skills", "origin", sk.ID, sk.Origin), sk.Source, sk.Size, sk.FileCount, b2i(sk.Enabled), b2i(sk.Shared), sk.SharedBy, t}
	if sk.Files != nil {
		files, err := s.sealSkillFiles(sk)
		if err != nil {
			return err
		}
		q += `, files=?`
		args = append(args, files)
	}
	return affected(s.exec(ctx, q+` WHERE id=?`, append(args, sk.ID)...))
}

const skillCols = `id, user_id, name, description, origin, source, size, file_count, enabled, shared, shared_by, created_at, updated_at`

func (s *Store) scanSkill(r interface{ Scan(...any) error }, files *string) (*Skill, error) {
	var sk Skill
	var en, sh, cr, up int64
	dest := []any{&sk.ID, &sk.UserID, &sk.Name, &sk.Description, &sk.Origin, &sk.Source, &sk.Size, &sk.FileCount, &en, &sh, &sk.SharedBy, &cr, &up}
	if files != nil {
		dest = append(dest, files)
	}
	if err := r.Scan(dest...); err != nil {
		return nil, err
	}
	fs := []field{{"name", &sk.Name}, {"description", &sk.Description}, {"origin", &sk.Origin}}
	if files != nil {
		fs = append(fs, field{"files", files})
	}
	if err := s.openCols("skills", sk.ID, fs...); err != nil {
		return nil, err
	}
	if files != nil {
		if err := json.Unmarshal([]byte(*files), &sk.Files); err != nil {
			return nil, fmt.Errorf("skills files %s: %w", sk.ID, err)
		}
	}
	sk.Enabled, sk.Shared = en != 0, sh != 0
	sk.CreatedAt, sk.UpdatedAt = fromMS(cr), fromMS(up)
	return &sk, nil
}

// GetSkill loads a skill, with its files when withFiles.
func (s *Store) GetSkill(ctx context.Context, id string, withFiles bool) (*Skill, error) {
	q := `SELECT ` + skillCols
	var files *string
	if withFiles {
		q += `, files`
		files = new(string)
	}
	sk, err := s.scanSkill(s.queryRow(ctx, q+` FROM skills WHERE id=?`, id), files)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ErrNotFound
	}
	return sk, err
}

// SkillScope selects skills to list.
type SkillScope int

const (
	SkillsOwn          SkillScope = iota // the user's own
	SkillsOwnAndShared                   // the user's own and every shared one
	SkillsAll                            // every skill (administrators)
)

// ListSkills lists skills without their files, oldest first.
func (s *Store) ListSkills(ctx context.Context, userID string, scope SkillScope) ([]*Skill, error) {
	q := `SELECT ` + skillCols + ` FROM skills`
	var args []any
	switch scope {
	case SkillsOwn:
		q += ` WHERE user_id=?`
		args = append(args, userID)
	case SkillsOwnAndShared:
		q += ` WHERE user_id=? OR shared=1 OR ` + teamShared(ShareSkill, "skills.id")
		args = append(args, userID, userID)
	}
	rows, err := s.query(ctx, q+` ORDER BY created_at, id LIMIT 5000`, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []*Skill{}
	for rows.Next() {
		sk, err := s.scanSkill(rows, nil)
		if err != nil {
			return nil, err
		}
		out = append(out, sk)
	}
	return out, rows.Err()
}

// CountSkills counts a user's skills.
func (s *Store) CountSkills(ctx context.Context, userID string) (int, error) {
	var n int
	err := s.queryRow(ctx, `SELECT COUNT(*) FROM skills WHERE user_id=?`, userID).Scan(&n)
	return n, err
}

// DeleteSkill removes a skill.
func (s *Store) DeleteSkill(ctx context.Context, id string) error {
	if err := s.DeleteTeamShares(ctx, ShareSkill, id); err != nil {
		return err
	}
	return affected(s.exec(ctx, `DELETE FROM skills WHERE id=?`, id))
}

package store

import (
	"context"
	"encoding/json"
	"time"

	"github.com/pcmerc/llm-open-harness/internal/config"
)

// ProjectConfig holds defaults applied to sessions in a project.
type ProjectConfig struct {
	VerifyCommands []string `json:"verify_commands,omitempty"`
	AutoApprove    []string `json:"auto_approve,omitempty"`
	DisabledTools  []string `json:"disabled_tools,omitempty"`
	// EgressHosts narrows sandbox.egress.allowed_hosts for the project's
	// sessions (sandbox.network: proxy). nil uses the admin list; an empty
	// list turns network access off.
	EgressHosts *[]string `json:"egress_hosts,omitempty"`
	// Repo is the Git repository new sessions in the project work on
	// (git.enabled), unless the session names its own.
	Repo *RepoSpec `json:"repo,omitempty"`
	// Subagents are the project's own named subagents.
	Subagents []config.SubagentDef `json:"subagents,omitempty"`
}

// RepoSpec names a repository on a configured Git host, and optionally
// the branch to start from (default: the repository's default branch).
type RepoSpec struct {
	Host   string `json:"host"`
	Repo   string `json:"repo"`
	Branch string `json:"branch,omitempty"`
}

// Project groups sessions and carries shared instructions and memory that
// are added to the system prompt of every session in it.
type Project struct {
	ID           string        `json:"id"`
	UserID       string        `json:"user_id"`
	Name         string        `json:"name"`
	Description  string        `json:"description"`
	Instructions string        `json:"instructions"`
	Memory       string        `json:"memory"`
	DefaultModel string        `json:"default_model"`
	Config       ProjectConfig `json:"config"`
	CreatedAt    time.Time     `json:"created_at"`
	UpdatedAt    time.Time     `json:"updated_at"`
}

const projectCols = `id, user_id, name, description, instructions, memory, default_model, config, created_at, updated_at`

func (s *Store) scanProject(sc interface{ Scan(...any) error }) (*Project, error) {
	var p Project
	var cfg string
	var c, u int64
	if err := sc.Scan(&p.ID, &p.UserID, &p.Name, &p.Description, &p.Instructions, &p.Memory, &p.DefaultModel, &cfg, &c, &u); err != nil {
		return nil, notFound(err)
	}
	if err := s.openCols("projects", p.ID, field{"name", &p.Name}, field{"description", &p.Description},
		field{"instructions", &p.Instructions}, field{"memory", &p.Memory}, field{"config", &cfg}); err != nil {
		return nil, err
	}
	_ = json.Unmarshal([]byte(cfg), &p.Config)
	p.CreatedAt, p.UpdatedAt = fromMS(c), fromMS(u)
	return &p, nil
}

func (s *Store) CreateProject(ctx context.Context, p *Project) error {
	p.ID = NewID()
	p.CreatedAt = time.Now().UTC()
	p.UpdatedAt = p.CreatedAt
	cfg, _ := json.Marshal(p.Config)
	_, err := s.exec(ctx, `INSERT INTO projects (`+projectCols+`) VALUES (?,?,?,?,?,?,?,?,?,?)`,
		p.ID, p.UserID, s.sealCol("projects", "name", p.ID, p.Name), s.sealCol("projects", "description", p.ID, p.Description),
		s.sealCol("projects", "instructions", p.ID, p.Instructions), s.sealCol("projects", "memory", p.ID, p.Memory),
		p.DefaultModel, s.sealCol("projects", "config", p.ID, string(cfg)), ms(p.CreatedAt), ms(p.UpdatedAt))
	return err
}

func (s *Store) GetProject(ctx context.Context, id string) (*Project, error) {
	return s.scanProject(s.queryRow(ctx, `SELECT `+projectCols+` FROM projects WHERE id=?`, id))
}

// ListProjects lists a user's projects ("" = all users), most recent first.
func (s *Store) ListProjects(ctx context.Context, userID string) ([]*Project, error) {
	q, args := `SELECT `+projectCols+` FROM projects`, []any{}
	if userID != "" {
		q += ` WHERE user_id=?`
		args = append(args, userID)
	}
	rows, err := s.query(ctx, q+` ORDER BY updated_at DESC LIMIT 500`, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []*Project{}
	for rows.Next() {
		p, err := s.scanProject(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, p)
	}
	return out, rows.Err()
}

func (s *Store) CountProjects(ctx context.Context, userID string) (int, error) {
	var n int
	err := s.queryRow(ctx, `SELECT COUNT(*) FROM projects WHERE user_id=?`, userID).Scan(&n)
	return n, err
}

func (s *Store) UpdateProject(ctx context.Context, p *Project) error {
	p.UpdatedAt = time.Now().UTC()
	cfg, _ := json.Marshal(p.Config)
	return affected(s.exec(ctx, `UPDATE projects SET name=?, description=?, instructions=?, memory=?, default_model=?, config=?, updated_at=? WHERE id=?`,
		s.sealCol("projects", "name", p.ID, p.Name), s.sealCol("projects", "description", p.ID, p.Description),
		s.sealCol("projects", "instructions", p.ID, p.Instructions), s.sealCol("projects", "memory", p.ID, p.Memory),
		p.DefaultModel, s.sealCol("projects", "config", p.ID, string(cfg)), ms(p.UpdatedAt), p.ID))
}

// DeleteProject removes a project. Its sessions are kept and become
// unassigned; schedules that target it are deleted.
func (s *Store) DeleteProject(ctx context.Context, id string) error {
	if _, err := s.exec(ctx, `UPDATE sessions SET project_id='' WHERE project_id=?`, id); err != nil {
		return err
	}
	if _, err := s.exec(ctx, `DELETE FROM schedules WHERE project_id=?`, id); err != nil {
		return err
	}
	if err := s.DeleteEmbedding(ctx, EmbedProject, id); err != nil {
		return err
	}
	return affected(s.exec(ctx, `DELETE FROM projects WHERE id=?`, id))
}

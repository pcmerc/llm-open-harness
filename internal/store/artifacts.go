package store

import (
	"context"
	"time"
)

// ChatArtifact is a document, code file or diagram a model (or the user)
// wrote in a chat, kept beside the conversation with every version. Its
// title and the content of each version are sealed.
type ChatArtifact struct {
	ID       string `json:"id"`
	ChatID   string `json:"chat_id"`
	UserID   string `json:"-"`
	Kind     string `json:"kind"`
	Language string `json:"language,omitempty"`
	Title    string `json:"title"`
	// Versions is the newest version number; older ones may have been
	// pruned (see ArtifactVersion.Version).
	Versions  int       `json:"versions"`
	CreatedAt time.Time `json:"created_at"`
	UpdatedAt time.Time `json:"updated_at"`
}

// ArtifactVersion is one version of an artifact. MessageID is the chat
// message it belongs to: the answer that wrote it, or for a user's edit the
// message the chat was showing, so each branch sees its own versions.
type ArtifactVersion struct {
	ID         string    `json:"id"`
	ArtifactID string    `json:"artifact_id"`
	ChatID     string    `json:"-"`
	UserID     string    `json:"-"`
	Version    int       `json:"version"`
	MessageID  string    `json:"message_id"`
	Source     string    `json:"source"` // model | user
	Kind       string    `json:"kind"`
	Language   string    `json:"language,omitempty"`
	Title      string    `json:"title"`
	Content    string    `json:"content,omitempty"`
	Size       int       `json:"size"`
	CreatedAt  time.Time `json:"created_at"`
}

// Version sources.
const (
	ArtifactByModel = "model"
	ArtifactByUser  = "user"
)

const artifactCols = `id, chat_id, user_id, kind, language, title, versions, created_at, updated_at`

func (s *Store) scanArtifact(sc interface{ Scan(...any) error }) (*ChatArtifact, error) {
	var a ChatArtifact
	var c, u int64
	if err := sc.Scan(&a.ID, &a.ChatID, &a.UserID, &a.Kind, &a.Language, &a.Title, &a.Versions, &c, &u); err != nil {
		return nil, err
	}
	if err := s.openCols("chat_artifacts", a.ID, field{"title", &a.Title}); err != nil {
		return nil, err
	}
	a.CreatedAt, a.UpdatedAt = fromMS(c), fromMS(u)
	return &a, nil
}

// CreateArtifact stores a new artifact with v as its version 1.
func (s *Store) CreateArtifact(ctx context.Context, a *ChatArtifact, v *ArtifactVersion) error {
	a.ID = NewID()
	a.CreatedAt = time.Now().UTC()
	a.UpdatedAt = a.CreatedAt
	a.Versions = 1
	a.Kind, a.Language, a.Title = v.Kind, v.Language, v.Title
	if _, err := s.exec(ctx, `INSERT INTO chat_artifacts (`+artifactCols+`) VALUES (?,?,?,?,?,?,?,?,?)`,
		a.ID, a.ChatID, a.UserID, a.Kind, a.Language, s.sealCol("chat_artifacts", "title", a.ID, a.Title), a.Versions, ms(a.CreatedAt), ms(a.UpdatedAt)); err != nil {
		return err
	}
	v.ArtifactID, v.ChatID, v.UserID, v.Version = a.ID, a.ChatID, a.UserID, 1
	return s.insertArtifactVersion(ctx, v)
}

func (s *Store) insertArtifactVersion(ctx context.Context, v *ArtifactVersion) error {
	v.ID = NewID()
	v.CreatedAt = time.Now().UTC()
	v.Size = len(v.Content)
	_, err := s.exec(ctx, `INSERT INTO chat_artifact_versions (id, artifact_id, chat_id, user_id, version, message_id, source, kind, language, title, content, size, created_at)
		VALUES (?,?,?,?,?,?,?,?,?,?,?,?,?)`,
		v.ID, v.ArtifactID, v.ChatID, v.UserID, v.Version, v.MessageID, v.Source, v.Kind, v.Language,
		s.sealCol("chat_artifact_versions", "title", v.ID, v.Title), s.sealCol("chat_artifact_versions", "content", v.ID, v.Content), v.Size, ms(v.CreatedAt))
	return err
}

// AddArtifactVersion stores v as the artifact's next version and makes its
// title and kind the artifact's. Only the newest keep versions are kept.
func (s *Store) AddArtifactVersion(ctx context.Context, a *ChatArtifact, v *ArtifactVersion, keep int) error {
	v.ArtifactID, v.ChatID, v.UserID = a.ID, a.ChatID, a.UserID
	var err error
	for try := 0; try < 4; try++ {
		var next int
		if err = s.queryRow(ctx, `SELECT COALESCE(MAX(version), 0) + 1 FROM chat_artifact_versions WHERE artifact_id=?`, a.ID).Scan(&next); err != nil {
			return err
		}
		if cur := a.Versions + 1; cur > next {
			next = cur // versions pruned to none: keep counting up
		}
		v.Version = next
		if err = s.insertArtifactVersion(ctx, v); !isUniqueViolation(err) {
			break
		}
	}
	if err != nil {
		return err
	}
	a.Versions, a.Kind, a.Language, a.Title, a.UpdatedAt = v.Version, v.Kind, v.Language, v.Title, v.CreatedAt
	if _, err := s.exec(ctx, `UPDATE chat_artifacts SET versions=?, kind=?, language=?, title=?, updated_at=? WHERE id=?`,
		a.Versions, a.Kind, a.Language, s.sealCol("chat_artifacts", "title", a.ID, a.Title), ms(a.UpdatedAt), a.ID); err != nil {
		return err
	}
	if keep > 0 {
		if _, err := s.exec(ctx, `DELETE FROM chat_artifact_versions WHERE artifact_id=? AND version<=?`, a.ID, v.Version-keep); err != nil {
			return err
		}
	}
	return nil
}

// GetArtifact returns an artifact without its versions.
func (s *Store) GetArtifact(ctx context.Context, id string) (*ChatArtifact, error) {
	a, err := s.scanArtifact(s.queryRow(ctx, `SELECT `+artifactCols+` FROM chat_artifacts WHERE id=?`, id))
	return a, notFound(err)
}

// ListChatArtifacts lists a chat's artifacts, oldest first.
func (s *Store) ListChatArtifacts(ctx context.Context, chatID string) ([]*ChatArtifact, error) {
	return s.listArtifacts(ctx, `SELECT `+artifactCols+` FROM chat_artifacts WHERE chat_id=? ORDER BY created_at, id LIMIT 500`, chatID)
}

// ListUserArtifacts lists a user's artifacts, newest change first.
func (s *Store) ListUserArtifacts(ctx context.Context, userID string, limit int) ([]*ChatArtifact, error) {
	if limit <= 0 || limit > 1000 {
		limit = 1000
	}
	return s.listArtifacts(ctx, `SELECT `+artifactCols+` FROM chat_artifacts WHERE user_id=? ORDER BY updated_at DESC, id LIMIT ?`, userID, limit)
}

func (s *Store) listArtifacts(ctx context.Context, q string, args ...any) ([]*ChatArtifact, error) {
	rows, err := s.query(ctx, q, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []*ChatArtifact{}
	for rows.Next() {
		a, err := s.scanArtifact(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, a)
	}
	return out, rows.Err()
}

// CountChatArtifacts counts a chat's artifacts.
func (s *Store) CountChatArtifacts(ctx context.Context, chatID string) (int, error) {
	var n int
	err := s.queryRow(ctx, `SELECT COUNT(*) FROM chat_artifacts WHERE chat_id=?`, chatID).Scan(&n)
	return n, err
}

// ListArtifactVersions lists the versions of a chat's artifacts, oldest
// first, with their content only when withContent is set.
func (s *Store) ListArtifactVersions(ctx context.Context, chatID string, withContent bool) ([]*ArtifactVersion, error) {
	content := "''"
	if withContent {
		content = "content"
	}
	rows, err := s.query(ctx, `SELECT id, artifact_id, chat_id, user_id, version, message_id, source, kind, language, title, `+content+`, size, created_at
		FROM chat_artifact_versions WHERE chat_id=? ORDER BY artifact_id, version LIMIT 25000`, chatID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []*ArtifactVersion{}
	for rows.Next() {
		v, err := s.scanArtifactVersion(rows, withContent)
		if err != nil {
			return nil, err
		}
		out = append(out, v)
	}
	return out, rows.Err()
}

func (s *Store) scanArtifactVersion(sc interface{ Scan(...any) error }, withContent bool) (*ArtifactVersion, error) {
	var v ArtifactVersion
	var c int64
	if err := sc.Scan(&v.ID, &v.ArtifactID, &v.ChatID, &v.UserID, &v.Version, &v.MessageID, &v.Source, &v.Kind, &v.Language, &v.Title, &v.Content, &v.Size, &c); err != nil {
		return nil, err
	}
	fs := []field{{"title", &v.Title}}
	if withContent {
		fs = append(fs, field{"content", &v.Content})
	}
	if err := s.openCols("chat_artifact_versions", v.ID, fs...); err != nil {
		return nil, err
	}
	v.CreatedAt = fromMS(c)
	return &v, nil
}

// GetArtifactVersion returns one version of an artifact with its content.
func (s *Store) GetArtifactVersion(ctx context.Context, artifactID string, version int) (*ArtifactVersion, error) {
	v, err := s.scanArtifactVersion(s.queryRow(ctx, `SELECT id, artifact_id, chat_id, user_id, version, message_id, source, kind, language, title, content, size, created_at
		FROM chat_artifact_versions WHERE artifact_id=? AND version=?`, artifactID, version), true)
	return v, notFound(err)
}

// deleteChatArtifacts deletes a chat's artifacts and their versions.
func (s *Store) deleteChatArtifacts(ctx context.Context, chatID string) error {
	if _, err := s.exec(ctx, `DELETE FROM chat_artifact_versions WHERE chat_id=?`, chatID); err != nil {
		return err
	}
	_, err := s.exec(ctx, `DELETE FROM chat_artifacts WHERE chat_id=?`, chatID)
	return err
}

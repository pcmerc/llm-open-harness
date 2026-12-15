package store

import (
	"context"
	"time"
)

// Library item kinds.
const (
	LibraryPrompt = "prompt"
	LibraryFile   = "file"
)

// LibraryItem is a saved prompt (Content holds the text) or a saved file
// (the bytes live in the library directory; Size and SHA256 describe them).
type LibraryItem struct {
	ID          string    `json:"id"`
	UserID      string    `json:"user_id"`
	Kind        string    `json:"kind"`
	Name        string    `json:"name"`
	Description string    `json:"description"`
	Content     string    `json:"content,omitempty"`
	Size        int64     `json:"size"`
	SHA256      string    `json:"sha256,omitempty"`
	CreatedAt   time.Time `json:"created_at"`
	UpdatedAt   time.Time `json:"updated_at"`
}

const libraryCols = `id, user_id, kind, name, description, content, size, sha256, created_at, updated_at`

func (s *Store) scanLibraryItem(sc interface{ Scan(...any) error }) (*LibraryItem, error) {
	var it LibraryItem
	var c, u int64
	if err := sc.Scan(&it.ID, &it.UserID, &it.Kind, &it.Name, &it.Description, &it.Content, &it.Size, &it.SHA256, &c, &u); err != nil {
		return nil, notFound(err)
	}
	if err := s.openCols("library_items", it.ID, field{"name", &it.Name}, field{"description", &it.Description},
		field{"content", &it.Content}, field{"sha256", &it.SHA256}); err != nil {
		return nil, err
	}
	it.CreatedAt, it.UpdatedAt = fromMS(c), fromMS(u)
	return &it, nil
}

func (s *Store) CreateLibraryItem(ctx context.Context, it *LibraryItem) error {
	if it.ID == "" {
		it.ID = NewID()
	}
	it.CreatedAt = time.Now().UTC()
	it.UpdatedAt = it.CreatedAt
	_, err := s.exec(ctx, `INSERT INTO library_items (`+libraryCols+`) VALUES (?,?,?,?,?,?,?,?,?,?)`,
		it.ID, it.UserID, it.Kind, s.sealCol("library_items", "name", it.ID, it.Name),
		s.sealCol("library_items", "description", it.ID, it.Description), s.sealCol("library_items", "content", it.ID, it.Content),
		it.Size, s.sealCol("library_items", "sha256", it.ID, it.SHA256), ms(it.CreatedAt), ms(it.UpdatedAt))
	return err
}

func (s *Store) GetLibraryItem(ctx context.Context, id string) (*LibraryItem, error) {
	return s.scanLibraryItem(s.queryRow(ctx, `SELECT `+libraryCols+` FROM library_items WHERE id=?`, id))
}

// ListLibrary lists a user's items, optionally of one kind.
func (s *Store) ListLibrary(ctx context.Context, userID, kind string) ([]*LibraryItem, error) {
	q, args := `SELECT `+libraryCols+` FROM library_items WHERE user_id=?`, []any{userID}
	if kind != "" {
		q += ` AND kind=?`
		args = append(args, kind)
	}
	rows, err := s.query(ctx, q+` ORDER BY updated_at DESC LIMIT 1000`, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []*LibraryItem{}
	for rows.Next() {
		it, err := s.scanLibraryItem(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, it)
	}
	return out, rows.Err()
}

func (s *Store) CountLibrary(ctx context.Context, userID string) (int, error) {
	var n int
	err := s.queryRow(ctx, `SELECT COUNT(*) FROM library_items WHERE user_id=?`, userID).Scan(&n)
	return n, err
}

func (s *Store) UpdateLibraryItem(ctx context.Context, it *LibraryItem) error {
	it.UpdatedAt = time.Now().UTC()
	return affected(s.exec(ctx, `UPDATE library_items SET name=?, description=?, content=?, updated_at=? WHERE id=?`,
		s.sealCol("library_items", "name", it.ID, it.Name), s.sealCol("library_items", "description", it.ID, it.Description),
		s.sealCol("library_items", "content", it.ID, it.Content), ms(it.UpdatedAt), it.ID))
}

func (s *Store) DeleteLibraryItem(ctx context.Context, id string) error {
	if err := s.DeleteEmbedding(ctx, EmbedLibrary, id); err != nil {
		return err
	}
	return affected(s.exec(ctx, `DELETE FROM library_items WHERE id=?`, id))
}

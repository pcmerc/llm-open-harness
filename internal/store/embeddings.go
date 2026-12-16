package store

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/base64"
	"encoding/binary"
	"errors"
	"fmt"
	"math"
	"strings"
	"time"
)

// Kinds of indexed items. Retrieval kinds (chat attachments, chat project
// files) hold one vector per passage; Search page kinds hold a few vectors
// for the item's title and text.
const (
	EmbedChatAttachment  = "chat_attachment"
	EmbedChatProjectFile = "chat_project_file"
	EmbedChat            = "chat"
	EmbedSession         = "session"
	EmbedProject         = "project"
	EmbedLibrary         = "library"
	EmbedAssistantFile   = "assistant_file"
)

// EmbedSearchKinds are the kinds the Search page ranks by meaning.
var EmbedSearchKinds = []string{EmbedChat, EmbedSession, EmbedProject, EmbedLibrary}

// embedTables maps each kind to the table of its items, for finding new,
// changed and deleted ones.
var embedTables = map[string]struct{ table, changed string }{
	EmbedChatAttachment:  {"chat_attachments", "created_at"},
	EmbedChatProjectFile: {"chat_project_files", "created_at"},
	EmbedChat:            {"chats", "updated_at"},
	EmbedSession:         {"sessions", "updated_at"},
	EmbedProject:         {"projects", "updated_at"},
	EmbedLibrary:         {"library_items", "updated_at"},
	EmbedAssistantFile:   {"assistant_files", "created_at"},
}

// Embedding is the vectors of one item: Chunks vectors of Dims numbers,
// one after another, made by the embedding model Model from text whose
// SHA-256 is Hash. Chunks = 0 records an item that was looked at and has
// nothing to index (no text, or not allowed to leave a local model).
type Embedding struct {
	UserID    string
	Kind      string
	ItemID    string
	Model     string
	Chunks    int
	Dims      int
	Hash      [32]byte
	Vectors   []float32
	UpdatedAt time.Time
}

// Vector returns the i-th vector.
func (e *Embedding) Vector(i int) []float32 { return e.Vectors[i*e.Dims : (i+1)*e.Dims] }

// EmbedModelID shortens an embedding model key to fit an id column.
func EmbedModelID(key string) string {
	h := sha256.Sum256([]byte(key))
	return fmt.Sprintf("%x", h[:16])
}

// EmbedHash is the hash stored with an item's vectors: when the text
// changes, the vectors are made again.
func EmbedHash(text string) [32]byte { return sha256.Sum256([]byte(text)) }

func embeddingID(kind, itemID string) string { return kind + ":" + itemID }

// Vectors are kept as IEEE half floats, which is plenty for ranking and
// halves the space. The stored value is "e1", the text hash, then the
// vectors; sealed when encryption is on, else base64 after "p:".
const embedFormat = "e1"

func encodeEmbedding(e *Embedding) []byte {
	b := make([]byte, 0, len(embedFormat)+32+2*len(e.Vectors))
	b = append(b, embedFormat...)
	b = append(b, e.Hash[:]...)
	for _, f := range e.Vectors {
		b = binary.LittleEndian.AppendUint16(b, float16(f))
	}
	return b
}

func decodeEmbedding(e *Embedding, b []byte) error {
	if len(b) < len(embedFormat)+32 || string(b[:len(embedFormat)]) != embedFormat {
		return errors.New("unknown embedding format")
	}
	b = b[len(embedFormat):]
	copy(e.Hash[:], b[:32])
	b = b[32:]
	if len(b) != 2*e.Chunks*e.Dims {
		return errors.New("embedding size doesn't match")
	}
	e.Vectors = make([]float32, e.Chunks*e.Dims)
	for i := range e.Vectors {
		e.Vectors[i] = float32From16(binary.LittleEndian.Uint16(b[2*i:]))
	}
	return nil
}

func (s *Store) sealEmbedding(id string, raw []byte) string {
	if s.Keys == nil {
		return "p:" + base64.StdEncoding.EncodeToString(raw)
	}
	return s.Keys.SealString(aadCol("embeddings", "data", id), string(raw))
}

func (s *Store) openEmbedding(id, v string) ([]byte, error) {
	if rest, ok := strings.CutPrefix(v, "p:"); ok {
		return base64.StdEncoding.DecodeString(rest)
	}
	out, err := s.Keys.OpenString(aadCol("embeddings", "data", id), v)
	if err != nil {
		return nil, err
	}
	return []byte(out), nil
}

// PutEmbedding stores an item's vectors, replacing earlier ones.
func (s *Store) PutEmbedding(ctx context.Context, e *Embedding) error {
	if _, ok := embedTables[e.Kind]; !ok {
		return fmt.Errorf("unknown embedding kind %q", e.Kind)
	}
	if len(e.Vectors) != e.Chunks*e.Dims {
		return errors.New("embedding: vectors don't match chunks and dims")
	}
	id := embeddingID(e.Kind, e.ItemID)
	e.UpdatedAt = time.Now().UTC()
	data := s.sealEmbedding(id, encodeEmbedding(e))
	upd := func() (int64, error) {
		res, err := s.exec(ctx, `UPDATE embeddings SET user_id=?, model=?, chunks=?, dims=?, data=?, updated_at=? WHERE id=?`,
			e.UserID, e.Model, e.Chunks, e.Dims, data, ms(e.UpdatedAt), id)
		if err != nil {
			return 0, err
		}
		return res.RowsAffected()
	}
	if n, err := upd(); err != nil || n > 0 {
		return err
	}
	_, err := s.exec(ctx, `INSERT INTO embeddings (id, user_id, kind, item_id, model, chunks, dims, data, updated_at) VALUES (?,?,?,?,?,?,?,?,?)`,
		id, e.UserID, e.Kind, e.ItemID, e.Model, e.Chunks, e.Dims, data, ms(e.UpdatedAt))
	if isUniqueViolation(err) {
		_, err = upd()
	}
	return err
}

const embeddingCols = `id, user_id, kind, item_id, model, chunks, dims, data, updated_at`

func (s *Store) scanEmbedding(sc interface{ Scan(...any) error }) (*Embedding, error) {
	var e Embedding
	var id, data string
	var up int64
	if err := sc.Scan(&id, &e.UserID, &e.Kind, &e.ItemID, &e.Model, &e.Chunks, &e.Dims, &data, &up); err != nil {
		return nil, err
	}
	e.UpdatedAt = fromMS(up)
	raw, err := s.openEmbedding(id, data)
	if err != nil {
		return nil, fmt.Errorf("embeddings %s: %w", id, err)
	}
	if err := decodeEmbedding(&e, raw); err != nil {
		return nil, fmt.Errorf("embeddings %s: %w", id, err)
	}
	return &e, nil
}

// GetEmbedding returns an item's vectors (ErrNotFound when not indexed).
func (s *Store) GetEmbedding(ctx context.Context, kind, itemID string) (*Embedding, error) {
	e, err := s.scanEmbedding(s.queryRow(ctx, `SELECT `+embeddingCols+` FROM embeddings WHERE id=?`, embeddingID(kind, itemID)))
	if err != nil {
		return nil, notFound(err)
	}
	return e, nil
}

// maxSearchEmbeddings bounds the items one search ranks by meaning.
const maxSearchEmbeddings = 20000

// ListEmbeddings returns a user's indexed items of the given kinds made by
// model, newest first; items with nothing indexed are left out.
func (s *Store) ListEmbeddings(ctx context.Context, userID, model string, kinds []string) ([]*Embedding, error) {
	if len(kinds) == 0 {
		return nil, nil
	}
	args := []any{userID, model}
	marks := make([]string, len(kinds))
	for i, k := range kinds {
		marks[i] = "?"
		args = append(args, k)
	}
	args = append(args, maxSearchEmbeddings)
	rows, err := s.query(ctx, `SELECT `+embeddingCols+` FROM embeddings WHERE user_id=? AND model=? AND chunks>0 AND kind IN (`+
		strings.Join(marks, ",")+`) ORDER BY updated_at DESC LIMIT ?`, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []*Embedding
	for rows.Next() {
		e, err := s.scanEmbedding(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, e)
	}
	return out, rows.Err()
}

// DeleteEmbedding forgets an item's vectors, so it is indexed again.
func (s *Store) DeleteEmbedding(ctx context.Context, kind, itemID string) error {
	_, err := s.exec(ctx, `DELETE FROM embeddings WHERE id=?`, embeddingID(kind, itemID))
	return err
}

// EmbedCandidate is an item to index.
type EmbedCandidate struct {
	ItemID string
	UserID string
	Role   string
}

// EmbedCandidates lists up to limit items of kind, newest first, that
// have no vectors from model or changed since they were indexed. Only
// active users with one of roles (none = all) are listed.
func (s *Store) EmbedCandidates(ctx context.Context, kind, model string, roles []string, limit int) ([]EmbedCandidate, error) {
	t, ok := embedTables[kind]
	if !ok {
		return nil, fmt.Errorf("unknown embedding kind %q", kind)
	}
	var args []any
	roleCond := ""
	if len(roles) > 0 {
		marks := make([]string, len(roles))
		for i, r := range roles {
			marks[i] = "?"
			args = append(args, r)
		}
		roleCond = " AND u.role IN (" + strings.Join(marks, ",") + ")"
	}
	args = append(args, kind, model, limit)
	q := `SELECT x.id, x.user_id, u.role FROM ` + t.table + ` x
		JOIN users u ON u.id=x.user_id AND u.disabled=0` + roleCond + `
		LEFT JOIN embeddings e ON e.kind=? AND e.item_id=x.id
		WHERE e.id IS NULL OR e.model<>? OR e.updated_at < x.` + t.changed + `
		ORDER BY x.` + t.changed + ` DESC LIMIT ?`
	rows, err := s.query(ctx, q, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []EmbedCandidate
	for rows.Next() {
		var c EmbedCandidate
		if err := rows.Scan(&c.ItemID, &c.UserID, &c.Role); err != nil {
			return nil, err
		}
		out = append(out, c)
	}
	return out, rows.Err()
}

// TouchEmbedding marks an unchanged item as indexed now.
func (s *Store) TouchEmbedding(ctx context.Context, kind, itemID string) error {
	_, err := s.exec(ctx, `UPDATE embeddings SET updated_at=? WHERE id=?`, now(), embeddingID(kind, itemID))
	return err
}

// PruneEmbeddings deletes vectors of deleted items, of users who are
// disabled or whose role may no longer use embeddings (roles; none = all),
// and every vector when model is "" (embeddings turned off).
func (s *Store) PruneEmbeddings(ctx context.Context, model string, roles []string) (int64, error) {
	if model == "" {
		res, err := s.exec(ctx, `DELETE FROM embeddings`)
		if err != nil {
			return 0, err
		}
		return res.RowsAffected()
	}
	var total int64
	for kind, t := range embedTables {
		res, err := s.exec(ctx, `DELETE FROM embeddings WHERE kind=? AND item_id NOT IN (SELECT id FROM `+t.table+`)`, kind)
		if err != nil {
			return total, err
		}
		n, _ := res.RowsAffected()
		total += n
	}
	cond, args := `disabled<>0`, []any{}
	if len(roles) > 0 {
		marks := make([]string, len(roles))
		for i, r := range roles {
			marks[i] = "?"
			args = append(args, r)
		}
		cond += ` OR role NOT IN (` + strings.Join(marks, ",") + `)`
	}
	res, err := s.exec(ctx, `DELETE FROM embeddings WHERE user_id NOT IN (SELECT id FROM users)
		OR user_id IN (SELECT id FROM users WHERE `+cond+`)`, args...)
	if err != nil {
		return total, err
	}
	n, _ := res.RowsAffected()
	return total + n, nil
}

// EmbeddingCount is the indexed items of one kind.
type EmbeddingCount struct {
	Kind    string `json:"kind"`
	Items   int    `json:"items"`
	Chunks  int    `json:"chunks"`
	Current int    `json:"current"` // items made by the current model
}

// EmbeddingStats counts indexed items per kind.
func (s *Store) EmbeddingStats(ctx context.Context, model string) ([]EmbeddingCount, error) {
	rows, err := s.query(ctx, `SELECT kind, COUNT(*), COALESCE(SUM(chunks),0), COALESCE(SUM(CASE WHEN model=? THEN 1 ELSE 0 END),0)
		FROM embeddings GROUP BY kind ORDER BY kind`, model)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []EmbeddingCount{}
	for rows.Next() {
		var c EmbeddingCount
		if err := rows.Scan(&c.Kind, &c.Items, &c.Chunks, &c.Current); err != nil {
			return nil, err
		}
		out = append(out, c)
	}
	return out, rows.Err()
}

// AcquireNamedLease claims the job name for owner for ttl. It succeeds when
// the job is free, its lease expired, or owner already holds it.
func (s *Store) AcquireNamedLease(ctx context.Context, name, owner string, ttl time.Duration) (bool, error) {
	n := now()
	try := func() (bool, error) {
		res, err := s.exec(ctx, `UPDATE named_leases SET owner=?, expires_at=? WHERE name=? AND (owner=? OR expires_at<?)`,
			owner, n+ttl.Milliseconds(), name, owner, n)
		if err != nil {
			return false, err
		}
		c, err := res.RowsAffected()
		return c == 1, err
	}
	if ok, err := try(); err != nil || ok {
		return ok, err
	}
	_, err := s.exec(ctx, `INSERT INTO named_leases (name, owner, expires_at) VALUES (?,?,?)`, name, owner, n+ttl.Milliseconds())
	if err == nil {
		return true, nil
	}
	if isUniqueViolation(err) {
		// MySQL counts only changed rows, so a renewal within the same
		// millisecond reads as 0 rows: check who holds it.
		var holder string
		if err := s.queryRow(ctx, `SELECT owner FROM named_leases WHERE name=? AND expires_at>=?`, name, n).Scan(&holder); err != nil {
			if errors.Is(err, sql.ErrNoRows) {
				return false, nil
			}
			return false, err
		}
		return holder == owner, nil
	}
	return false, err
}

// float16 converts to an IEEE 754 half float, rounding to nearest even.
func float16(f float32) uint16 {
	b := math.Float32bits(f)
	sign := uint16(b>>16) & 0x8000
	exp := int((b>>23)&0xff) - 127 + 15
	mant := b & 0x7fffff
	switch {
	case (b>>23)&0xff == 0xff: // Inf or NaN
		if mant != 0 {
			return sign | 0x7e00
		}
		return sign | 0x7c00
	case exp >= 31: // too large: Inf
		return sign | 0x7c00
	case exp <= 0: // subnormal or zero
		if exp < -10 {
			return sign
		}
		mant |= 0x800000
		shift := uint32(14 - exp)
		half := uint16(mant >> shift)
		if rem := mant & (1<<shift - 1); rem > 1<<(shift-1) || (rem == 1<<(shift-1) && half&1 == 1) {
			half++
		}
		return sign | half
	}
	half := sign | uint16(exp)<<10 | uint16(mant>>13)
	if rem := mant & 0x1fff; rem > 0x1000 || (rem == 0x1000 && half&1 == 1) {
		half++ // may carry into the exponent, which is still correct
	}
	return half
}

// float32From16 converts an IEEE 754 half float.
func float32From16(h uint16) float32 {
	sign := uint32(h&0x8000) << 16
	exp := uint32(h>>10) & 0x1f
	mant := uint32(h & 0x3ff)
	switch {
	case exp == 0x1f:
		return math.Float32frombits(sign | 0x7f800000 | mant<<13)
	case exp == 0:
		if mant == 0 {
			return math.Float32frombits(sign)
		}
		// Subnormal: normalize.
		e := uint32(127 - 15 + 1)
		for mant&0x400 == 0 {
			mant <<= 1
			e--
		}
		return math.Float32frombits(sign | e<<23 | (mant&0x3ff)<<13)
	}
	return math.Float32frombits(sign | (exp+127-15)<<23 | mant<<13)
}

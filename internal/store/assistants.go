package store

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"slices"
	"time"
)

// ---------- Chat assistants ----------
//
// An assistant is a reusable setup for chats: instructions, knowledge
// files, a suggested or locked model, conversation starters, the modes
// that start on and the MCP tools and skills it may use. Its owner edits
// it with named co-editors and shares it with teams. Sharing it with the
// whole organization needs an administrator's approval, and so does every
// later change to such an assistant: while one waits, the approved version
// stays live and the change is kept as a draft (Draft, and files in the
// added and removed states). The spec, draft, review note and files are
// sealed at rest.

// Review states of an assistant.
const (
	ReviewNone     = ""
	ReviewPending  = "pending"
	ReviewRejected = "rejected"
)

// States of an assistant's knowledge files.
const (
	AssistantFileLive    = "live"    // part of the live assistant
	AssistantFileAdded   = "added"   // added in a draft waiting for approval
	AssistantFileRemoved = "removed" // live, removed in a draft waiting for approval
)

// Modes an assistant sets, and their settings.
const (
	ModeOn     = "on"     // starts on in the assistant's chats
	ModeOff    = "off"    // starts off; the user may turn it on
	ModeHidden = "hidden" // not offered in the assistant's chats
)

// AssistantModes are the Chat modes an assistant sets: web search,
// Analyze (code execution), Image and Research.
var AssistantModes = []string{"search", "analyze", "image", "research"}

// AssistantSpec is what an assistant is.
type AssistantSpec struct {
	Name         string   `json:"name"`
	Description  string   `json:"description"`
	Instructions string   `json:"instructions"`
	Starters     []string `json:"starters"`
	// Model is the model alias it suggests ("" = the user's choice);
	// ModelLocked makes its chats always use it.
	Model       string `json:"model"`
	ModelLocked bool   `json:"model_locked"`
	// Modes maps each of AssistantModes to ModeOn, ModeOff or ModeHidden
	// (missing = ModeOff).
	Modes map[string]string `json:"modes"`
	// ToolsAll offers every MCP tool the user's role may use; otherwise
	// only those named in Tools. Skills likewise.
	ToolsAll  bool     `json:"tools_all"`
	Tools     []string `json:"tools"`
	SkillsAll bool     `json:"skills_all"`
	Skills    []string `json:"skills"`
}

// Mode returns the setting of one mode.
func (sp AssistantSpec) Mode(name string) string {
	if v := sp.Modes[name]; v == ModeOn || v == ModeHidden {
		return v
	}
	return ModeOff
}

// AllowsTool reports whether the assistant offers the named MCP tool.
func (sp AssistantSpec) AllowsTool(name string) bool {
	return sp.ToolsAll || slices.Contains(sp.Tools, name)
}

// AllowsSkill reports whether the assistant offers the named skill.
func (sp AssistantSpec) AllowsSkill(name string) bool {
	return sp.SkillsAll || slices.Contains(sp.Skills, name)
}

// Assistant is one assistant.
type Assistant struct {
	ID     string        `json:"id"`
	UserID string        `json:"user_id"`
	Spec   AssistantSpec `json:"spec"`
	// Draft holds changes to an organization-wide assistant that wait for
	// approval; nil when there are none.
	Draft *AssistantSpec `json:"draft,omitempty"`
	// Org: an administrator approved it for the whole organization.
	Org        bool      `json:"org"`
	Review     string    `json:"review"`
	ReviewNote string    `json:"review_note,omitempty"`
	ReviewedBy string    `json:"reviewed_by,omitempty"`
	ReviewedAt time.Time `json:"reviewed_at,omitzero"`
	CreatedAt  time.Time `json:"created_at"`
	UpdatedAt  time.Time `json:"updated_at"`
}

// Editing returns the spec an editor changes: the draft when there is one
// (or will be one: changes to an organization-wide assistant), else the
// live spec.
func (a *Assistant) Editing() AssistantSpec {
	if a.Draft != nil {
		return *a.Draft
	}
	return a.Spec
}

const assistantCols = `id, user_id, spec, draft, org, review, review_note, reviewed_by, reviewed_at, created_at, updated_at`

func (s *Store) scanAssistant(sc interface{ Scan(...any) error }) (*Assistant, error) {
	var a Assistant
	var spec, draft string
	var org, rv, cr, up int64
	if err := sc.Scan(&a.ID, &a.UserID, &spec, &draft, &org, &a.Review, &a.ReviewNote, &a.ReviewedBy, &rv, &cr, &up); err != nil {
		return nil, notFound(err)
	}
	if err := s.openCols("assistants", a.ID, field{"spec", &spec}, field{"draft", &draft}, field{"review_note", &a.ReviewNote}); err != nil {
		return nil, err
	}
	if err := json.Unmarshal([]byte(spec), &a.Spec); err != nil {
		return nil, err
	}
	if draft != "" {
		var d AssistantSpec
		if err := json.Unmarshal([]byte(draft), &d); err != nil {
			return nil, err
		}
		a.Draft = &d
	}
	a.Org = org == 1
	if rv > 0 {
		a.ReviewedAt = fromMS(rv)
	}
	a.CreatedAt, a.UpdatedAt = fromMS(cr), fromMS(up)
	return &a, nil
}

func (s *Store) assistantVals(a *Assistant) (spec, draft, note string, err error) {
	b, err := json.Marshal(a.Spec)
	if err != nil {
		return "", "", "", err
	}
	spec = s.sealCol("assistants", "spec", a.ID, string(b))
	if a.Draft != nil {
		d, err := json.Marshal(a.Draft)
		if err != nil {
			return "", "", "", err
		}
		draft = s.sealCol("assistants", "draft", a.ID, string(d))
	}
	return spec, draft, s.sealCol("assistants", "review_note", a.ID, a.ReviewNote), nil
}

func boolInt(b bool) int64 {
	if b {
		return 1
	}
	return 0
}

// CreateAssistant stores a new assistant.
func (s *Store) CreateAssistant(ctx context.Context, a *Assistant) error {
	a.ID = NewID()
	a.CreatedAt = time.Now().UTC()
	a.UpdatedAt = a.CreatedAt
	spec, draft, note, err := s.assistantVals(a)
	if err != nil {
		return err
	}
	_, err = s.exec(ctx, `INSERT INTO assistants (`+assistantCols+`) VALUES (?,?,?,?,?,?,?,?,?,?,?)`,
		a.ID, a.UserID, spec, draft, boolInt(a.Org), a.Review, note, a.ReviewedBy, msOrZero(a.ReviewedAt), ms(a.CreatedAt), ms(a.UpdatedAt))
	return err
}

func msOrZero(t time.Time) int64 {
	if t.IsZero() {
		return 0
	}
	return ms(t)
}

// UpdateAssistant stores an assistant's spec, draft and review state.
func (s *Store) UpdateAssistant(ctx context.Context, a *Assistant) error {
	a.UpdatedAt = time.Now().UTC()
	spec, draft, note, err := s.assistantVals(a)
	if err != nil {
		return err
	}
	return affected(s.exec(ctx, `UPDATE assistants SET spec=?, draft=?, org=?, review=?, review_note=?, reviewed_by=?, reviewed_at=?, updated_at=? WHERE id=?`,
		spec, draft, boolInt(a.Org), a.Review, note, a.ReviewedBy, msOrZero(a.ReviewedAt), ms(a.UpdatedAt), a.ID))
}

// GetAssistant returns one assistant.
func (s *Store) GetAssistant(ctx context.Context, id string) (*Assistant, error) {
	return s.scanAssistant(s.queryRow(ctx, `SELECT `+assistantCols+` FROM assistants WHERE id=?`, id))
}

func (s *Store) listAssistants(ctx context.Context, where string, args ...any) ([]*Assistant, error) {
	rows, err := s.query(ctx, `SELECT `+prefixed("a.", assistantCols)+` FROM assistants a WHERE `+where+` ORDER BY a.updated_at DESC LIMIT 500`, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []*Assistant{}
	for rows.Next() {
		a, err := s.scanAssistant(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, a)
	}
	return out, rows.Err()
}

// ListAssistantsEditable lists the assistants a user owns or co-edits.
func (s *Store) ListAssistantsEditable(ctx context.Context, userID string) ([]*Assistant, error) {
	return s.listAssistants(ctx, `a.user_id=? OR EXISTS (SELECT 1 FROM assistant_editors e WHERE e.assistant_id=a.id AND e.user_id=?)`, userID, userID)
}

// ListAssistantsSharedWith lists other people's assistants shared with a
// team the user is in that they don't co-edit.
func (s *Store) ListAssistantsSharedWith(ctx context.Context, userID string) ([]*Assistant, error) {
	return s.listAssistants(ctx, `a.user_id<>? AND NOT EXISTS (SELECT 1 FROM assistant_editors e WHERE e.assistant_id=a.id AND e.user_id=?) AND `+
		teamShared(ShareAssistant, "a.id"), userID, userID, userID)
}

// ListOrgAssistants lists the assistants approved for the whole
// organization.
func (s *Store) ListOrgAssistants(ctx context.Context) ([]*Assistant, error) {
	return s.listAssistants(ctx, `a.org=1`)
}

// ListAssistantsInReview lists the assistants (or changes) waiting for an
// administrator's approval.
func (s *Store) ListAssistantsInReview(ctx context.Context) ([]*Assistant, error) {
	return s.listAssistants(ctx, `a.review=?`, ReviewPending)
}

// CountAssistants counts the assistants a user owns.
func (s *Store) CountAssistants(ctx context.Context, userID string) (int, error) {
	var n int
	err := s.queryRow(ctx, `SELECT COUNT(*) FROM assistants WHERE user_id=?`, userID).Scan(&n)
	return n, err
}

// DeleteAssistant removes an assistant with its files, editors and team
// shares. Its chats are kept, without it.
func (s *Store) DeleteAssistant(ctx context.Context, id string) error {
	for _, q := range []string{
		`UPDATE chats SET assistant_id='' WHERE assistant_id=?`,
		`DELETE FROM embeddings WHERE kind='` + EmbedAssistantFile + `' AND item_id IN (SELECT id FROM assistant_files WHERE assistant_id=?)`,
		`DELETE FROM assistant_files WHERE assistant_id=?`,
		`DELETE FROM assistant_editors WHERE assistant_id=?`,
		`DELETE FROM team_shares WHERE kind='` + ShareAssistant + `' AND item_id=?`,
	} {
		if _, err := s.exec(ctx, q, id); err != nil {
			return err
		}
	}
	return affected(s.exec(ctx, `DELETE FROM assistants WHERE id=?`, id))
}

// ---------- access ----------

// AssistantAccess is how a user reaches an assistant.
type AssistantAccess string

// Ways to reach an assistant, from most to least.
const (
	AssistantOwner  AssistantAccess = "owner"
	AssistantEditor AssistantAccess = "editor"
	AssistantTeam   AssistantAccess = "team"
	AssistantOrg    AssistantAccess = "org"
	AssistantNone   AssistantAccess = ""
)

// CanEdit reports whether the access lets a user change the assistant.
func (x AssistantAccess) CanEdit() bool { return x == AssistantOwner || x == AssistantEditor }

// AssistantAccessFor says how userID reaches a: owner, co-editor, a team
// share, the organization, or not at all.
func (s *Store) AssistantAccessFor(ctx context.Context, a *Assistant, userID string) (AssistantAccess, error) {
	if a.UserID == userID {
		return AssistantOwner, nil
	}
	if ok, err := s.IsAssistantEditor(ctx, a.ID, userID); err != nil || ok {
		if ok {
			return AssistantEditor, nil
		}
		return AssistantNone, err
	}
	if ok, err := s.IsTeamShared(ctx, ShareAssistant, a.ID, userID); err != nil || ok {
		if ok {
			return AssistantTeam, nil
		}
		return AssistantNone, err
	}
	if a.Org {
		return AssistantOrg, nil
	}
	return AssistantNone, nil
}

// ---------- editors ----------

// AssistantCoEditor is a co-editor of an assistant.
type AssistantCoEditor struct {
	UserID    string    `json:"user_id"`
	Email     string    `json:"email"`
	Name      string    `json:"name"`
	AddedBy   string    `json:"added_by"`
	CreatedAt time.Time `json:"created_at"`
}

// AddAssistantEditor makes a user a co-editor (a no-op when they are one).
func (s *Store) AddAssistantEditor(ctx context.Context, assistantID, userID, by string) error {
	_, err := s.exec(ctx, `INSERT INTO assistant_editors (assistant_id, user_id, added_by, created_at) VALUES (?,?,?,?)`, assistantID, userID, by, now())
	if isUniqueViolation(err) {
		return nil
	}
	return err
}

// RemoveAssistantEditor removes a co-editor. ErrNotFound if they weren't.
func (s *Store) RemoveAssistantEditor(ctx context.Context, assistantID, userID string) error {
	return affected(s.exec(ctx, `DELETE FROM assistant_editors WHERE assistant_id=? AND user_id=?`, assistantID, userID))
}

// IsAssistantEditor reports whether a user co-edits an assistant.
func (s *Store) IsAssistantEditor(ctx context.Context, assistantID, userID string) (bool, error) {
	var one int
	err := s.queryRow(ctx, `SELECT 1 FROM assistant_editors WHERE assistant_id=? AND user_id=?`, assistantID, userID).Scan(&one)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	return err == nil, err
}

// ListAssistantEditors lists an assistant's co-editors.
func (s *Store) ListAssistantEditors(ctx context.Context, assistantID string) ([]AssistantCoEditor, error) {
	rows, err := s.query(ctx, `SELECT e.user_id, u.email, u.name, e.added_by, e.created_at
		FROM assistant_editors e JOIN users u ON u.id=e.user_id WHERE e.assistant_id=? ORDER BY u.email`, assistantID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []AssistantCoEditor{}
	for rows.Next() {
		var e AssistantCoEditor
		var cr int64
		if err := rows.Scan(&e.UserID, &e.Email, &e.Name, &e.AddedBy, &cr); err != nil {
			return nil, err
		}
		e.CreatedAt = fromMS(cr)
		out = append(out, e)
	}
	return out, rows.Err()
}

// ---------- knowledge files ----------

// AssistantFile is a knowledge file of an assistant: text, extracted
// from documents on upload.
type AssistantFile struct {
	ID          string    `json:"id"`
	AssistantID string    `json:"assistant_id"`
	UserID      string    `json:"-"` // the assistant's owner
	Name        string    `json:"name"`
	Content     string    `json:"content,omitempty"`
	Size        int64     `json:"size"`
	State       string    `json:"state"`
	CreatedAt   time.Time `json:"created_at"`
}

// CreateAssistantFile stores a knowledge file.
func (s *Store) CreateAssistantFile(ctx context.Context, f *AssistantFile) error {
	f.ID = NewID()
	f.CreatedAt = time.Now().UTC()
	f.Size = int64(len(f.Content))
	if f.State == "" {
		f.State = AssistantFileLive
	}
	_, err := s.exec(ctx, `INSERT INTO assistant_files (id, assistant_id, user_id, name, content, size, state, created_at) VALUES (?,?,?,?,?,?,?,?)`,
		f.ID, f.AssistantID, f.UserID, s.sealCol("assistant_files", "name", f.ID, f.Name),
		s.sealCol("assistant_files", "content", f.ID, f.Content), f.Size, f.State, ms(f.CreatedAt))
	return err
}

// ListAssistantFiles lists an assistant's files in every state, with
// content when withContent is set.
func (s *Store) ListAssistantFiles(ctx context.Context, assistantID string, withContent bool) ([]*AssistantFile, error) {
	content := "''"
	if withContent {
		content = "content"
	}
	rows, err := s.query(ctx, `SELECT id, assistant_id, user_id, name, `+content+`, size, state, created_at FROM assistant_files
		WHERE assistant_id=? ORDER BY created_at, id LIMIT 1000`, assistantID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []*AssistantFile{}
	for rows.Next() {
		f, err := s.scanAssistantFile(rows, withContent)
		if err != nil {
			return nil, err
		}
		out = append(out, f)
	}
	return out, rows.Err()
}

func (s *Store) scanAssistantFile(sc interface{ Scan(...any) error }, withContent bool) (*AssistantFile, error) {
	var f AssistantFile
	var cr int64
	if err := sc.Scan(&f.ID, &f.AssistantID, &f.UserID, &f.Name, &f.Content, &f.Size, &f.State, &cr); err != nil {
		return nil, notFound(err)
	}
	fs := []field{{"name", &f.Name}}
	if withContent {
		fs = append(fs, field{"content", &f.Content})
	}
	if err := s.openCols("assistant_files", f.ID, fs...); err != nil {
		return nil, err
	}
	f.CreatedAt = fromMS(cr)
	return &f, nil
}

// GetAssistantFile returns one knowledge file with its content.
func (s *Store) GetAssistantFile(ctx context.Context, id string) (*AssistantFile, error) {
	return s.scanAssistantFile(s.queryRow(ctx, `SELECT id, assistant_id, user_id, name, content, size, state, created_at FROM assistant_files WHERE id=?`, id), true)
}

// LiveFiles keeps the files of the live assistant.
func LiveFiles(fs []*AssistantFile) []*AssistantFile {
	var out []*AssistantFile
	for _, f := range fs {
		if f.State != AssistantFileAdded {
			out = append(out, f)
		}
	}
	return out
}

// DraftFiles keeps the files of the assistant as edited: without those a
// draft removes, with those it adds.
func DraftFiles(fs []*AssistantFile) []*AssistantFile {
	var out []*AssistantFile
	for _, f := range fs {
		if f.State != AssistantFileRemoved {
			out = append(out, f)
		}
	}
	return out
}

// SetAssistantFileState changes one file's state.
func (s *Store) SetAssistantFileState(ctx context.Context, assistantID, id, state string) error {
	return affected(s.exec(ctx, `UPDATE assistant_files SET state=? WHERE id=? AND assistant_id=?`, state, id, assistantID))
}

// DeleteAssistantFile removes one file and its vectors.
func (s *Store) DeleteAssistantFile(ctx context.Context, assistantID, id string) error {
	if err := affected(s.exec(ctx, `DELETE FROM assistant_files WHERE id=? AND assistant_id=?`, id, assistantID)); err != nil {
		return err
	}
	return s.DeleteEmbedding(ctx, EmbedAssistantFile, id)
}

// ApplyAssistantFileDraft makes a draft's files live: removed files go,
// added ones stay.
func (s *Store) ApplyAssistantFileDraft(ctx context.Context, assistantID string) error {
	if _, err := s.exec(ctx, `DELETE FROM embeddings WHERE kind=? AND item_id IN (SELECT id FROM assistant_files WHERE assistant_id=? AND state=?)`,
		EmbedAssistantFile, assistantID, AssistantFileRemoved); err != nil {
		return err
	}
	if _, err := s.exec(ctx, `DELETE FROM assistant_files WHERE assistant_id=? AND state=?`, assistantID, AssistantFileRemoved); err != nil {
		return err
	}
	_, err := s.exec(ctx, `UPDATE assistant_files SET state=? WHERE assistant_id=? AND state=?`, AssistantFileLive, assistantID, AssistantFileAdded)
	return err
}

// DiscardAssistantFileDraft undoes a draft's file changes.
func (s *Store) DiscardAssistantFileDraft(ctx context.Context, assistantID string) error {
	if _, err := s.exec(ctx, `DELETE FROM embeddings WHERE kind=? AND item_id IN (SELECT id FROM assistant_files WHERE assistant_id=? AND state=?)`,
		EmbedAssistantFile, assistantID, AssistantFileAdded); err != nil {
		return err
	}
	if _, err := s.exec(ctx, `DELETE FROM assistant_files WHERE assistant_id=? AND state=?`, assistantID, AssistantFileAdded); err != nil {
		return err
	}
	_, err := s.exec(ctx, `UPDATE assistant_files SET state=? WHERE assistant_id=? AND state=?`, AssistantFileLive, assistantID, AssistantFileRemoved)
	return err
}

// AssistantReviewHash identifies exactly what an administrator reviews:
// the spec and the files (which never change once added).
func AssistantReviewHash(sp AssistantSpec, files []*AssistantFile) string {
	h := sha256.New()
	b, _ := json.Marshal(sp)
	h.Write(b)
	ids := make([]string, 0, len(files))
	for _, f := range files {
		ids = append(ids, f.ID)
	}
	slices.Sort(ids)
	for _, id := range ids {
		h.Write([]byte{0})
		h.Write([]byte(id))
	}
	return hex.EncodeToString(h.Sum(nil))
}

// ---------- usage ----------

// AssistantUsage counts the use of an assistant: chats started with it,
// the people who started them, messages in the last 30 days, and when it
// was last used. Counts only, never content.
type AssistantUsage struct {
	Chats      int       `json:"chats"`
	People     int       `json:"people"`
	Messages30 int       `json:"messages_30d"`
	LastUsed   time.Time `json:"last_used,omitzero"`
}

// GetAssistantUsage counts an assistant's use.
func (s *Store) GetAssistantUsage(ctx context.Context, assistantID string) (AssistantUsage, error) {
	var u AssistantUsage
	var last sql.NullInt64
	if err := s.queryRow(ctx, `SELECT COUNT(*), COUNT(DISTINCT user_id), MAX(updated_at) FROM chats WHERE assistant_id=?`, assistantID).
		Scan(&u.Chats, &u.People, &last); err != nil {
		return u, err
	}
	if last.Valid && last.Int64 > 0 {
		u.LastUsed = fromMS(last.Int64)
	}
	err := s.queryRow(ctx, `SELECT COUNT(*) FROM chat_messages m JOIN chats c ON c.id=m.chat_id
		WHERE c.assistant_id=? AND m.role=? AND m.created_at>=?`, assistantID, ChatUser, ms(time.Now().Add(-30*24*time.Hour))).Scan(&u.Messages30)
	return u, err
}

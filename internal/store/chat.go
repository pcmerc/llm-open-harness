package store

import (
	"context"
	"database/sql"
	"encoding/base64"
	"encoding/json"
	"errors"
	"strings"
	"time"
)

// ---------- Chat ----------
//
// Chat is separate from coding sessions. A chat holds a tree of messages:
// editing a message or regenerating an answer adds a sibling, and
// current_leaf names the branch shown. Names, titles, message content,
// attachment bytes, project text and memories are sealed at rest.

// Chat message roles and statuses.
const (
	ChatUser      = "user"
	ChatAssistant = "assistant"

	ChatDone      = "done"
	ChatStreaming = "streaming"
	ChatStopped   = "stopped"
	ChatError     = "error"
)

// Chat is one conversation.
type Chat struct {
	ID          string `json:"id"`
	UserID      string `json:"user_id"`
	ProjectID   string `json:"project_id"`
	Title       string `json:"title"`
	Model       string `json:"model"`
	CurrentLeaf string `json:"current_leaf"`
	// CompactAt is the chat's own compaction point (a fraction of the
	// context window); 0 uses the server's (agent.compaction_ratio).
	CompactAt float64 `json:"compact_at,omitempty"`
	// AssistantID is the assistant the chat was started with ("" none).
	AssistantID string    `json:"assistant_id,omitempty"`
	RunUntil    time.Time `json:"-"`
	Running     bool      `json:"running"`
	CreatedAt   time.Time `json:"created_at"`
	UpdatedAt   time.Time `json:"updated_at"`
}

const chatCols = `id, user_id, project_id, title, model, current_leaf, run_until, created_at, updated_at, compact_at, assistant_id`

func (s *Store) scanChat(sc interface{ Scan(...any) error }) (*Chat, error) {
	var c Chat
	var ru, cr, up, ca int64
	if err := sc.Scan(&c.ID, &c.UserID, &c.ProjectID, &c.Title, &c.Model, &c.CurrentLeaf, &ru, &cr, &up, &ca, &c.AssistantID); err != nil {
		return nil, notFound(err)
	}
	if err := s.openCols("chats", c.ID, field{"title", &c.Title}); err != nil {
		return nil, err
	}
	c.RunUntil, c.CreatedAt, c.UpdatedAt = fromMS(ru), fromMS(cr), fromMS(up)
	c.CompactAt = float64(ca) / 1000
	c.Running = ru > now()
	return &c, nil
}

func (s *Store) CreateChat(ctx context.Context, c *Chat) error {
	c.ID = NewID()
	c.CreatedAt = time.Now().UTC()
	c.UpdatedAt = c.CreatedAt
	_, err := s.exec(ctx, `INSERT INTO chats (`+chatCols+`) VALUES (?,?,?,?,?,?,?,?,?,?,?)`,
		c.ID, c.UserID, c.ProjectID, s.sealCol("chats", "title", c.ID, c.Title), c.Model, c.CurrentLeaf, 0, ms(c.CreatedAt), ms(c.UpdatedAt), permille(c.CompactAt), c.AssistantID)
	return err
}

func (s *Store) GetChat(ctx context.Context, id string) (*Chat, error) {
	return s.scanChat(s.queryRow(ctx, `SELECT `+chatCols+` FROM chats WHERE id=?`, id))
}

// ListChats lists a user's chats, most recently updated first. projectID
// "" lists all of them.
func (s *Store) ListChats(ctx context.Context, userID, projectID string, limit int) ([]*Chat, error) {
	if limit <= 0 || limit > 500 {
		limit = 500
	}
	q, args := `SELECT `+chatCols+` FROM chats WHERE user_id=?`, []any{userID}
	if projectID != "" {
		q += ` AND project_id=?`
		args = append(args, projectID)
	}
	rows, err := s.query(ctx, q+` ORDER BY updated_at DESC LIMIT ?`, append(args, limit)...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []*Chat{}
	for rows.Next() {
		c, err := s.scanChat(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, c)
	}
	return out, rows.Err()
}

// UpdateChat stores title, model and project.
func (s *Store) UpdateChat(ctx context.Context, c *Chat) error {
	c.UpdatedAt = time.Now().UTC()
	return affected(s.exec(ctx, `UPDATE chats SET title=?, model=?, project_id=?, compact_at=?, updated_at=? WHERE id=?`,
		s.sealCol("chats", "title", c.ID, c.Title), c.Model, c.ProjectID, permille(c.CompactAt), ms(c.UpdatedAt), c.ID))
}

// permille stores a fraction as an integer (the stores keep no floats).
func permille(v float64) int64 { return int64(v*1000 + 0.5) }

// SetChatLeaf selects the branch shown (and continued) in a chat.
func (s *Store) SetChatLeaf(ctx context.Context, chatID, leafID string) error {
	return affected(s.exec(ctx, `UPDATE chats SET current_leaf=?, updated_at=? WHERE id=?`, leafID, now(), chatID))
}

// DeleteChat removes a chat with its messages and attachments.
func (s *Store) DeleteChat(ctx context.Context, id string) error {
	// MySQL ignores inline REFERENCES, so shares go explicitly.
	if _, err := s.exec(ctx, `DELETE FROM chat_shares WHERE chat_id=?`, id); err != nil {
		return err
	}
	if err := s.DeleteTeamShares(ctx, ShareChat, id); err != nil {
		return err
	}
	if _, err := s.exec(ctx, `DELETE FROM chat_approvals WHERE chat_id=?`, id); err != nil {
		return err
	}
	if _, err := s.exec(ctx, `DELETE FROM embeddings WHERE kind=? AND item_id IN (SELECT id FROM chat_attachments WHERE chat_id=?)`, EmbedChatAttachment, id); err != nil {
		return err
	}
	if err := s.DeleteEmbedding(ctx, EmbedChat, id); err != nil {
		return err
	}
	if err := s.deleteChatArtifacts(ctx, id); err != nil {
		return err
	}
	if _, err := s.exec(ctx, `DELETE FROM chat_summaries WHERE chat_id=?`, id); err != nil {
		return err
	}
	if _, err := s.exec(ctx, `DELETE FROM chat_attachments WHERE chat_id=?`, id); err != nil {
		return err
	}
	if _, err := s.exec(ctx, `DELETE FROM chat_messages WHERE chat_id=?`, id); err != nil {
		return err
	}
	return affected(s.exec(ctx, `DELETE FROM chats WHERE id=?`, id))
}

// ErrChatBusy means another answer is being written in the chat.
var ErrChatBusy = errors.New("chat is busy")

// StartChatRun takes the chat's run lease until the given time. Only one
// answer is written per chat at a time, across server replicas.
func (s *Store) StartChatRun(ctx context.Context, chatID string, until time.Time) error {
	res, err := s.exec(ctx, `UPDATE chats SET run_until=?, stop_requested=0, updated_at=? WHERE id=? AND run_until<?`,
		ms(until), now(), chatID, now())
	if err := affected(res, err); err != nil {
		if errors.Is(err, ErrNotFound) {
			if _, gerr := s.GetChat(ctx, chatID); gerr == nil {
				return ErrChatBusy
			}
		}
		return err
	}
	return nil
}

// ExtendChatRun keeps the lease and reports whether a stop was requested.
func (s *Store) ExtendChatRun(ctx context.Context, chatID string, until time.Time) (stop bool, err error) {
	if _, err := s.exec(ctx, `UPDATE chats SET run_until=? WHERE id=? AND run_until>0`, ms(until), chatID); err != nil {
		return false, err
	}
	var st int64
	if err := s.queryRow(ctx, `SELECT stop_requested FROM chats WHERE id=?`, chatID).Scan(&st); err != nil {
		return false, notFound(err)
	}
	return st != 0, nil
}

// EndChatRun releases the lease.
func (s *Store) EndChatRun(ctx context.Context, chatID string) error {
	_, err := s.exec(ctx, `UPDATE chats SET run_until=0, stop_requested=0, updated_at=? WHERE id=?`, now(), chatID)
	return err
}

// RequestChatStop asks the running answer to stop.
func (s *Store) RequestChatStop(ctx context.Context, chatID string) error {
	_, err := s.exec(ctx, `UPDATE chats SET stop_requested=1 WHERE id=? AND run_until>?`, chatID, now())
	return err
}

// ChatMessage is one node of a chat's message tree. Content is the
// message's JSON (provider-neutral messages), opaque to the store.
type ChatMessage struct {
	ID           string    `json:"id"`
	ChatID       string    `json:"chat_id"`
	ParentID     string    `json:"parent_id"`
	Role         string    `json:"role"`
	Content      string    `json:"-"`
	Attachments  []string  `json:"attachments"`
	Model        string    `json:"model,omitempty"`
	Status       string    `json:"status"`
	Error        string    `json:"error,omitempty"`
	InputTokens  int64     `json:"input_tokens,omitempty"`
	OutputTokens int64     `json:"output_tokens,omitempty"`
	CreatedAt    time.Time `json:"created_at"`
	UpdatedAt    time.Time `json:"updated_at"`
}

const chatMsgCols = `id, chat_id, parent_id, role, content, attachments, model, status, error, input_tokens, output_tokens, created_at, updated_at`

func (s *Store) scanChatMessage(sc interface{ Scan(...any) error }) (*ChatMessage, error) {
	var m ChatMessage
	var att string
	var cr, up int64
	if err := sc.Scan(&m.ID, &m.ChatID, &m.ParentID, &m.Role, &m.Content, &att, &m.Model, &m.Status, &m.Error,
		&m.InputTokens, &m.OutputTokens, &cr, &up); err != nil {
		return nil, notFound(err)
	}
	if err := s.openCols("chat_messages", m.ID, field{"content", &m.Content}, field{"error", &m.Error}); err != nil {
		return nil, err
	}
	_ = json.Unmarshal([]byte(att), &m.Attachments)
	if m.Attachments == nil {
		m.Attachments = []string{}
	}
	m.CreatedAt, m.UpdatedAt = fromMS(cr), fromMS(up)
	return &m, nil
}

// AddChatMessage stores a message and makes it the chat's current leaf.
// Attachments, already uploaded by userID and not yet used, are bound to
// it; any other id is refused and nothing is stored.
func (s *Store) AddChatMessage(ctx context.Context, userID string, m *ChatMessage) error {
	m.ID = NewID()
	m.CreatedAt = time.Now().UTC()
	m.UpdatedAt = m.CreatedAt
	if m.Attachments == nil {
		m.Attachments = []string{}
	}
	att, _ := json.Marshal(m.Attachments)
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	// Keep a chat's messages in insertion order even within a millisecond:
	// listings sort by time, and the newest of several versions is the last.
	var last sql.NullInt64
	if err := tx.QueryRowContext(ctx, s.rebind(`SELECT MAX(created_at) FROM chat_messages WHERE chat_id=?`), m.ChatID).Scan(&last); err != nil {
		return err
	}
	if last.Valid && ms(m.CreatedAt) <= last.Int64 {
		m.CreatedAt = time.UnixMilli(last.Int64 + 1).UTC()
		m.UpdatedAt = m.CreatedAt
	}
	for _, a := range m.Attachments {
		res, err := tx.ExecContext(ctx, s.rebind(`UPDATE chat_attachments SET chat_id=?, message_id=? WHERE id=? AND user_id=? AND message_id=''`),
			m.ChatID, m.ID, a, userID)
		if err := affected(res, err); err != nil {
			return err
		}
	}
	if _, err := tx.ExecContext(ctx, s.rebind(`INSERT INTO chat_messages (`+chatMsgCols+`) VALUES (?,?,?,?,?,?,?,?,?,?,?,?,?)`),
		m.ID, m.ChatID, m.ParentID, m.Role, s.sealCol("chat_messages", "content", m.ID, m.Content), string(att), m.Model, m.Status,
		s.sealCol("chat_messages", "error", m.ID, m.Error), m.InputTokens, m.OutputTokens, ms(m.CreatedAt), ms(m.UpdatedAt)); err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, s.rebind(`UPDATE chats SET current_leaf=?, updated_at=? WHERE id=?`), m.ID, ms(m.CreatedAt), m.ChatID); err != nil {
		return err
	}
	return tx.Commit()
}

// UpdateChatMessage stores an answer's content, status, error and usage.
func (s *Store) UpdateChatMessage(ctx context.Context, m *ChatMessage) error {
	m.UpdatedAt = time.Now().UTC()
	return affected(s.exec(ctx, `UPDATE chat_messages SET content=?, status=?, error=?, model=?, input_tokens=?, output_tokens=?, updated_at=? WHERE id=?`,
		s.sealCol("chat_messages", "content", m.ID, m.Content), m.Status, s.sealCol("chat_messages", "error", m.ID, m.Error),
		m.Model, m.InputTokens, m.OutputTokens, ms(m.UpdatedAt), m.ID))
}

func (s *Store) GetChatMessage(ctx context.Context, id string) (*ChatMessage, error) {
	return s.scanChatMessage(s.queryRow(ctx, `SELECT `+chatMsgCols+` FROM chat_messages WHERE id=?`, id))
}

// maxChatMessages bounds the messages loaded for one chat.
const maxChatMessages = 5000

// ListChatMessages returns every message of a chat (all branches), oldest
// first.
func (s *Store) ListChatMessages(ctx context.Context, chatID string) ([]*ChatMessage, error) {
	rows, err := s.query(ctx, `SELECT `+chatMsgCols+` FROM chat_messages WHERE chat_id=? ORDER BY created_at, id LIMIT ?`, chatID, maxChatMessages)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []*ChatMessage{}
	for rows.Next() {
		m, err := s.scanChatMessage(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, m)
	}
	return out, rows.Err()
}

// CountChatMessages counts a chat's messages (all branches).
func (s *Store) CountChatMessages(ctx context.Context, chatID string) (int, error) {
	var n int
	err := s.queryRow(ctx, `SELECT COUNT(*) FROM chat_messages WHERE chat_id=?`, chatID).Scan(&n)
	return n, err
}

// FailStreamingChatMessages marks answers left streaming by a run that
// ended without finishing them (a server stopped mid-answer).
func (s *Store) FailStreamingChatMessages(ctx context.Context, chatID string) error {
	_, err := s.exec(ctx, `UPDATE chat_messages SET status=?, updated_at=? WHERE chat_id=? AND status=?`, ChatStopped, now(), chatID, ChatStreaming)
	return err
}

// ChatAttachment is a file attached to a chat message. Data is only
// loaded by GetChatAttachment.
type ChatAttachment struct {
	ID        string `json:"id"`
	UserID    string `json:"-"`
	ChatID    string `json:"chat_id,omitempty"`
	MessageID string `json:"message_id,omitempty"`
	Name      string `json:"name"`
	MediaType string `json:"media_type"`
	Size      int64  `json:"size"`
	Data      []byte `json:"-"`
	// Text is what was read from the file: a document's text (pages split
	// by a form feed), or a vision model's reading of a picture. Sealed.
	Text       string    `json:"-"`
	Pages      int       `json:"pages,omitempty"`
	TextSource string    `json:"text_source,omitempty"` // "", document, vision
	CreatedAt  time.Time `json:"created_at"`
}

// Where an attachment's text came from.
const (
	TextFromDocument = "document"
	TextFromVision   = "vision"
)

// CreateChatAttachment stores an uploaded file, not yet bound to a message.
func (s *Store) CreateChatAttachment(ctx context.Context, a *ChatAttachment) error {
	a.ID = NewID()
	a.CreatedAt = time.Now().UTC()
	a.Size = int64(len(a.Data))
	_, err := s.exec(ctx, `INSERT INTO chat_attachments (id, user_id, chat_id, message_id, name, media_type, size, data, extracted, pages, text_source, created_at) VALUES (?,?,?,?,?,?,?,?,?,?,?,?)`,
		a.ID, a.UserID, "", "", s.sealCol("chat_attachments", "name", a.ID, a.Name), a.MediaType, a.Size,
		s.sealCol("chat_attachments", "data", a.ID, base64.StdEncoding.EncodeToString(a.Data)),
		s.sealCol("chat_attachments", "extracted", a.ID, a.Text), a.Pages, a.TextSource, ms(a.CreatedAt))
	return err
}

// AddGeneratedChatAttachment stores a file a model made (a generated
// image) as an attachment of answer m, which must exist, and lists it in
// m.Attachments. Like uploads, its name and bytes are sealed and it goes
// with the chat when the chat is deleted.
func (s *Store) AddGeneratedChatAttachment(ctx context.Context, m *ChatMessage, a *ChatAttachment) error {
	a.ID = NewID()
	a.CreatedAt = time.Now().UTC()
	a.Size = int64(len(a.Data))
	a.ChatID, a.MessageID = m.ChatID, m.ID
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	var att string
	if err := tx.QueryRowContext(ctx, s.rebind(`SELECT attachments FROM chat_messages WHERE id=? AND chat_id=?`), m.ID, m.ChatID).Scan(&att); err != nil {
		return notFound(err)
	}
	var ids []string
	_ = json.Unmarshal([]byte(att), &ids)
	ids = append(ids, a.ID)
	buf, _ := json.Marshal(ids)
	if _, err := tx.ExecContext(ctx, s.rebind(`INSERT INTO chat_attachments (id, user_id, chat_id, message_id, name, media_type, size, data, extracted, pages, text_source, created_at) VALUES (?,?,?,?,?,?,?,?,?,?,?,?)`),
		a.ID, a.UserID, a.ChatID, a.MessageID, s.sealCol("chat_attachments", "name", a.ID, a.Name), a.MediaType, a.Size,
		s.sealCol("chat_attachments", "data", a.ID, base64.StdEncoding.EncodeToString(a.Data)),
		s.sealCol("chat_attachments", "extracted", a.ID, a.Text), a.Pages, a.TextSource, ms(a.CreatedAt)); err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, s.rebind(`UPDATE chat_messages SET attachments=? WHERE id=?`), string(buf), m.ID); err != nil {
		return err
	}
	if err := tx.Commit(); err != nil {
		return err
	}
	m.Attachments = ids
	return nil
}

// ReplaceGeneratedChatAttachment replaces the bytes and media type of a
// file answer a.MessageID made (a file a later code run in the same
// answer rewrote).
func (s *Store) ReplaceGeneratedChatAttachment(ctx context.Context, a *ChatAttachment) error {
	a.Size = int64(len(a.Data))
	if err := affected(s.exec(ctx, `UPDATE chat_attachments SET media_type=?, size=?, data=? WHERE id=? AND message_id=? AND message_id<>''`,
		a.MediaType, a.Size, s.sealCol("chat_attachments", "data", a.ID, base64.StdEncoding.EncodeToString(a.Data)), a.ID, a.MessageID)); err != nil {
		return err
	}
	return s.DeleteEmbedding(ctx, EmbedChatAttachment, a.ID)
}

// SetChatAttachmentText stores text read from an attachment after upload
// (a vision model's reading).
func (s *Store) SetChatAttachmentText(ctx context.Context, id, text, source string, pages int) error {
	if err := affected(s.exec(ctx, `UPDATE chat_attachments SET extracted=?, text_source=?, pages=? WHERE id=?`,
		s.sealCol("chat_attachments", "extracted", id, text), source, pages, id)); err != nil {
		return err
	}
	// Vectors of the old text, if any, no longer fit: index it again.
	return s.DeleteEmbedding(ctx, EmbedChatAttachment, id)
}

// GetChatAttachment returns an attachment with its bytes.
func (s *Store) GetChatAttachment(ctx context.Context, id string) (*ChatAttachment, error) {
	var a ChatAttachment
	var data string
	var cr int64
	var text sql.NullString
	err := s.queryRow(ctx, `SELECT id, user_id, chat_id, message_id, name, media_type, size, data, extracted, pages, text_source, created_at FROM chat_attachments WHERE id=?`, id).
		Scan(&a.ID, &a.UserID, &a.ChatID, &a.MessageID, &a.Name, &a.MediaType, &a.Size, &data, &text, &a.Pages, &a.TextSource, &cr)
	if err != nil {
		return nil, notFound(err)
	}
	a.Text = text.String
	if err := s.openCols("chat_attachments", a.ID, field{"name", &a.Name}, field{"data", &data}, field{"extracted", &a.Text}); err != nil {
		return nil, err
	}
	if a.Data, err = base64.StdEncoding.DecodeString(data); err != nil {
		return nil, err
	}
	a.CreatedAt = fromMS(cr)
	return &a, nil
}

// ListChatAttachments returns a chat's attachments without their bytes.
func (s *Store) ListChatAttachments(ctx context.Context, chatID string) ([]*ChatAttachment, error) {
	rows, err := s.query(ctx, `SELECT id, user_id, chat_id, message_id, name, media_type, size, pages, text_source, created_at FROM chat_attachments WHERE chat_id=? ORDER BY created_at LIMIT ?`, chatID, maxChatMessages)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []*ChatAttachment{}
	for rows.Next() {
		var a ChatAttachment
		var cr int64
		if err := rows.Scan(&a.ID, &a.UserID, &a.ChatID, &a.MessageID, &a.Name, &a.MediaType, &a.Size, &a.Pages, &a.TextSource, &cr); err != nil {
			return nil, err
		}
		if err := s.openCols("chat_attachments", a.ID, field{"name", &a.Name}); err != nil {
			return nil, err
		}
		a.CreatedAt = fromMS(cr)
		out = append(out, &a)
	}
	return out, rows.Err()
}

// CountUnboundChatAttachments counts a user's uploads not yet sent.
func (s *Store) CountUnboundChatAttachments(ctx context.Context, userID string) (int, error) {
	var n int
	err := s.queryRow(ctx, `SELECT COUNT(*) FROM chat_attachments WHERE user_id=? AND message_id=''`, userID).Scan(&n)
	return n, err
}

// DeleteUnboundChatAttachment removes one of a user's uploads that was
// never sent.
func (s *Store) DeleteUnboundChatAttachment(ctx context.Context, userID, id string) error {
	return affected(s.exec(ctx, `DELETE FROM chat_attachments WHERE id=? AND user_id=? AND message_id=''`, id, userID))
}

// PruneChatAttachments deletes uploads never sent before the given time.
func (s *Store) PruneChatAttachments(ctx context.Context, before time.Time) (int64, error) {
	res, err := s.exec(ctx, `DELETE FROM chat_attachments WHERE message_id='' AND created_at<?`, ms(before))
	if err != nil {
		return 0, err
	}
	return res.RowsAffected()
}

// ChatProject groups chats and adds instructions and knowledge files to
// their system prompt. Chat projects are separate from coding projects.
type ChatProject struct {
	ID           string    `json:"id"`
	UserID       string    `json:"user_id"`
	Name         string    `json:"name"`
	Description  string    `json:"description"`
	Instructions string    `json:"instructions"`
	CreatedAt    time.Time `json:"created_at"`
	UpdatedAt    time.Time `json:"updated_at"`
}

const chatProjectCols = `id, user_id, name, description, instructions, created_at, updated_at`

func (s *Store) scanChatProject(sc interface{ Scan(...any) error }) (*ChatProject, error) {
	var p ChatProject
	var cr, up int64
	if err := sc.Scan(&p.ID, &p.UserID, &p.Name, &p.Description, &p.Instructions, &cr, &up); err != nil {
		return nil, notFound(err)
	}
	if err := s.openCols("chat_projects", p.ID, field{"name", &p.Name}, field{"description", &p.Description}, field{"instructions", &p.Instructions}); err != nil {
		return nil, err
	}
	p.CreatedAt, p.UpdatedAt = fromMS(cr), fromMS(up)
	return &p, nil
}

func (s *Store) CreateChatProject(ctx context.Context, p *ChatProject) error {
	p.ID = NewID()
	p.CreatedAt = time.Now().UTC()
	p.UpdatedAt = p.CreatedAt
	_, err := s.exec(ctx, `INSERT INTO chat_projects (`+chatProjectCols+`) VALUES (?,?,?,?,?,?,?)`,
		p.ID, p.UserID, s.sealCol("chat_projects", "name", p.ID, p.Name), s.sealCol("chat_projects", "description", p.ID, p.Description),
		s.sealCol("chat_projects", "instructions", p.ID, p.Instructions), ms(p.CreatedAt), ms(p.UpdatedAt))
	return err
}

func (s *Store) GetChatProject(ctx context.Context, id string) (*ChatProject, error) {
	return s.scanChatProject(s.queryRow(ctx, `SELECT `+chatProjectCols+` FROM chat_projects WHERE id=?`, id))
}

func (s *Store) ListChatProjects(ctx context.Context, userID string) ([]*ChatProject, error) {
	rows, err := s.query(ctx, `SELECT `+chatProjectCols+` FROM chat_projects WHERE user_id=? ORDER BY updated_at DESC LIMIT 500`, userID)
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

func (s *Store) CountChatProjects(ctx context.Context, userID string) (int, error) {
	var n int
	err := s.queryRow(ctx, `SELECT COUNT(*) FROM chat_projects WHERE user_id=?`, userID).Scan(&n)
	return n, err
}

func (s *Store) UpdateChatProject(ctx context.Context, p *ChatProject) error {
	p.UpdatedAt = time.Now().UTC()
	return affected(s.exec(ctx, `UPDATE chat_projects SET name=?, description=?, instructions=?, updated_at=? WHERE id=?`,
		s.sealCol("chat_projects", "name", p.ID, p.Name), s.sealCol("chat_projects", "description", p.ID, p.Description),
		s.sealCol("chat_projects", "instructions", p.ID, p.Instructions), ms(p.UpdatedAt), p.ID))
}

// DeleteChatProject removes a project and its files. Its chats are kept
// and leave the project.
func (s *Store) DeleteChatProject(ctx context.Context, id string) error {
	if _, err := s.exec(ctx, `UPDATE chats SET project_id='' WHERE project_id=?`, id); err != nil {
		return err
	}
	if _, err := s.exec(ctx, `DELETE FROM embeddings WHERE kind=? AND item_id IN (SELECT id FROM chat_project_files WHERE project_id=?)`, EmbedChatProjectFile, id); err != nil {
		return err
	}
	if _, err := s.exec(ctx, `DELETE FROM chat_project_files WHERE project_id=?`, id); err != nil {
		return err
	}
	if err := s.DeleteTeamShares(ctx, ShareChatProject, id); err != nil {
		return err
	}
	return affected(s.exec(ctx, `DELETE FROM chat_projects WHERE id=?`, id))
}

// ChatProjectFile is a text knowledge file of a chat project.
type ChatProjectFile struct {
	ID        string    `json:"id"`
	ProjectID string    `json:"project_id"`
	UserID    string    `json:"-"`
	Name      string    `json:"name"`
	Content   string    `json:"content,omitempty"`
	Size      int64     `json:"size"`
	CreatedAt time.Time `json:"created_at"`
}

func (s *Store) CreateChatProjectFile(ctx context.Context, f *ChatProjectFile) error {
	f.ID = NewID()
	f.CreatedAt = time.Now().UTC()
	f.Size = int64(len(f.Content))
	if _, err := s.exec(ctx, `INSERT INTO chat_project_files (id, project_id, user_id, name, content, size, created_at) VALUES (?,?,?,?,?,?,?)`,
		f.ID, f.ProjectID, f.UserID, s.sealCol("chat_project_files", "name", f.ID, f.Name),
		s.sealCol("chat_project_files", "content", f.ID, f.Content), f.Size, ms(f.CreatedAt)); err != nil {
		return err
	}
	_, err := s.exec(ctx, `UPDATE chat_projects SET updated_at=? WHERE id=?`, ms(f.CreatedAt), f.ProjectID)
	return err
}

// ListChatProjectFiles lists a project's files, with content when
// withContent is set.
func (s *Store) ListChatProjectFiles(ctx context.Context, projectID string, withContent bool) ([]*ChatProjectFile, error) {
	content := "''"
	if withContent {
		content = "content"
	}
	rows, err := s.query(ctx, `SELECT id, project_id, user_id, name, `+content+`, size, created_at FROM chat_project_files WHERE project_id=? ORDER BY created_at LIMIT 500`, projectID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []*ChatProjectFile{}
	for rows.Next() {
		var f ChatProjectFile
		var cr int64
		if err := rows.Scan(&f.ID, &f.ProjectID, &f.UserID, &f.Name, &f.Content, &f.Size, &cr); err != nil {
			return nil, err
		}
		fs := []field{{"name", &f.Name}}
		if withContent {
			fs = append(fs, field{"content", &f.Content})
		}
		if err := s.openCols("chat_project_files", f.ID, fs...); err != nil {
			return nil, err
		}
		f.CreatedAt = fromMS(cr)
		out = append(out, &f)
	}
	return out, rows.Err()
}

// GetChatProjectFile returns one project file with its content.
func (s *Store) GetChatProjectFile(ctx context.Context, id string) (*ChatProjectFile, error) {
	var f ChatProjectFile
	var cr int64
	err := s.queryRow(ctx, `SELECT id, project_id, user_id, name, content, size, created_at FROM chat_project_files WHERE id=?`, id).
		Scan(&f.ID, &f.ProjectID, &f.UserID, &f.Name, &f.Content, &f.Size, &cr)
	if err != nil {
		return nil, notFound(err)
	}
	if err := s.openCols("chat_project_files", f.ID, field{"name", &f.Name}, field{"content", &f.Content}); err != nil {
		return nil, err
	}
	f.CreatedAt = fromMS(cr)
	return &f, nil
}

// ChatProjectFilesSize sums the size of a project's files.
func (s *Store) ChatProjectFilesSize(ctx context.Context, projectID string) (count int, size int64, err error) {
	var sz sql.NullInt64
	err = s.queryRow(ctx, `SELECT COUNT(*), SUM(size) FROM chat_project_files WHERE project_id=?`, projectID).Scan(&count, &sz)
	return count, sz.Int64, err
}

func (s *Store) DeleteChatProjectFile(ctx context.Context, projectID, id string) error {
	if err := affected(s.exec(ctx, `DELETE FROM chat_project_files WHERE id=? AND project_id=?`, id, projectID)); err != nil {
		return err
	}
	return s.DeleteEmbedding(ctx, EmbedChatProjectFile, id)
}

// ChatMemory is a short fact the model saved about a user, shown to them
// and added to the system prompt of their chats.
type ChatMemory struct {
	ID        string    `json:"id"`
	UserID    string    `json:"-"`
	Content   string    `json:"content"`
	ChatID    string    `json:"chat_id,omitempty"`
	CreatedAt time.Time `json:"created_at"`
	UpdatedAt time.Time `json:"updated_at"`
}

func (s *Store) CreateChatMemory(ctx context.Context, m *ChatMemory) error {
	m.ID = NewID()
	m.CreatedAt = time.Now().UTC()
	m.UpdatedAt = m.CreatedAt
	_, err := s.exec(ctx, `INSERT INTO chat_memories (id, user_id, content, chat_id, created_at, updated_at) VALUES (?,?,?,?,?,?)`,
		m.ID, m.UserID, s.sealCol("chat_memories", "content", m.ID, m.Content), m.ChatID, ms(m.CreatedAt), ms(m.UpdatedAt))
	return err
}

func (s *Store) ListChatMemories(ctx context.Context, userID string) ([]*ChatMemory, error) {
	rows, err := s.query(ctx, `SELECT id, user_id, content, chat_id, created_at, updated_at FROM chat_memories WHERE user_id=? ORDER BY created_at LIMIT 1000`, userID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []*ChatMemory{}
	for rows.Next() {
		var m ChatMemory
		var cr, up int64
		if err := rows.Scan(&m.ID, &m.UserID, &m.Content, &m.ChatID, &cr, &up); err != nil {
			return nil, err
		}
		if err := s.openCols("chat_memories", m.ID, field{"content", &m.Content}); err != nil {
			return nil, err
		}
		m.CreatedAt, m.UpdatedAt = fromMS(cr), fromMS(up)
		out = append(out, &m)
	}
	return out, rows.Err()
}

func (s *Store) CountChatMemories(ctx context.Context, userID string) (int, error) {
	var n int
	err := s.queryRow(ctx, `SELECT COUNT(*) FROM chat_memories WHERE user_id=?`, userID).Scan(&n)
	return n, err
}

// UpdateChatMemory changes one of a user's memories.
func (s *Store) UpdateChatMemory(ctx context.Context, userID, id, content string) error {
	return affected(s.exec(ctx, `UPDATE chat_memories SET content=?, updated_at=? WHERE id=? AND user_id=?`,
		s.sealCol("chat_memories", "content", id, content), now(), id, userID))
}

// DeleteChatMemory removes one of a user's memories.
func (s *Store) DeleteChatMemory(ctx context.Context, userID, id string) error {
	return affected(s.exec(ctx, `DELETE FROM chat_memories WHERE id=? AND user_id=?`, id, userID))
}

// DeleteChatMemories removes all of a user's memories.
func (s *Store) DeleteChatMemories(ctx context.Context, userID string) error {
	_, err := s.exec(ctx, `DELETE FROM chat_memories WHERE user_id=?`, userID)
	return err
}

// ChatMemoryEnabled reports whether the model may save and read memories
// for a user. Default on.
func (s *Store) ChatMemoryEnabled(ctx context.Context, userID string) (bool, error) {
	var v int64
	err := s.queryRow(ctx, `SELECT memory_enabled FROM chat_settings WHERE user_id=?`, userID).Scan(&v)
	if errors.Is(err, sql.ErrNoRows) {
		return true, nil
	}
	return v != 0, err
}

// SetChatMemoryEnabled turns memory on or off for a user.
func (s *Store) SetChatMemoryEnabled(ctx context.Context, userID string, on bool) error {
	v := int64(0)
	if on {
		v = 1
	}
	res, err := s.exec(ctx, `UPDATE chat_settings SET memory_enabled=?, updated_at=? WHERE user_id=?`, v, now(), userID)
	if err != nil {
		return err
	}
	if n, _ := res.RowsAffected(); n == 1 {
		return nil
	}
	_, err = s.exec(ctx, `INSERT INTO chat_settings (user_id, memory_enabled, updated_at) VALUES (?,?,?)`, userID, v, now())
	if isUniqueViolation(err) {
		_, err = s.exec(ctx, `UPDATE chat_settings SET memory_enabled=?, updated_at=? WHERE user_id=?`, v, now(), userID)
	}
	return err
}

// SanitizeChatTitle keeps a title to one short line.
func SanitizeChatTitle(t string) string {
	t = strings.Join(strings.Fields(t), " ")
	if r := []rune(t); len(r) > 120 {
		t = string(r[:120])
	}
	return t
}

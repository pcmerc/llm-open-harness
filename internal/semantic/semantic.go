// Package semantic ranks text by meaning with an embedding model, alongside
// the keyword (BM25) ranking in internal/docs. It indexes Chat documents and
// project files, passage by passage, and the items of the Search page
// (chats, sessions, projects, library items), and keeps the vectors sealed
// in the store.
//
// What may be embedded follows two rules. A user's content is embedded only
// when their role may use the embedding model (embeddings.allowed_roles).
// Text that has only been sent to a local model (a chat or session on a
// local model, and its attachments) goes to a cloud embedding model only
// with embeddings.cloud_for_local.
package semantic

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/pcmerc/llm-open-harness/internal/docs"
	"github.com/pcmerc/llm-open-harness/internal/llm"
	"github.com/pcmerc/llm-open-harness/internal/llm/registry"
	"github.com/pcmerc/llm-open-harness/internal/store"
)

// maxInputChars bounds one text sent to the embedding model. Passages are
// at most about 1200 characters; this only cuts long titles or queries.
const maxInputChars = 8000

// searchChunks is the passages indexed per Search page item.
const searchChunks = 8

// ErrOff means embeddings aren't configured.
var ErrOff = errors.New("search by meaning is not set up on this server")

// Service embeds and ranks. A nil *Service, or one without an embedding
// model, does nothing: callers fall back to keyword ranking.
type Service struct {
	Store *store.Store
	Emb   *registry.Embedding
	// ModelLocal reports whether a chat or session model runs locally. An
	// alias it doesn't know counts as local, so its text stays put.
	ModelLocal func(alias string) bool

	status status
}

// On reports whether embeddings are configured.
func (s *Service) On() bool { return s != nil && s.Emb != nil && s.Emb.Embedder != nil }

// Allowed reports whether u's content and searches may be embedded.
func (s *Service) Allowed(u *store.User) bool {
	return s.On() && u != nil && s.Emb.AllowedFor(u.Role)
}

// Model is the id the current model's vectors are stored under.
func (s *Service) Model() string { return store.EmbedModelID(s.Emb.Key) }

func (s *Service) local(alias string) bool {
	if s.ModelLocal == nil {
		return true
	}
	return s.ModelLocal(alias)
}

// embed turns texts into unit vectors, in batches, and records the tokens
// in u's usage report.
func (s *Service) embed(ctx context.Context, userID string, texts []string, kind llm.EmbedKind) ([][]float32, error) {
	prefix := s.Emb.DocumentPrefix
	if kind == llm.EmbedQuery {
		prefix = s.Emb.QueryPrefix
	}
	out := make([][]float32, 0, len(texts))
	tokens := 0
	defer func() {
		if tokens > 0 && s.Store != nil {
			_ = s.Store.RecordUsage(context.WithoutCancel(ctx), store.UsageEvent{UserID: userID, Model: store.UsageEmbeddings,
				Source: store.UsageSearch, Input: tokens, NoBudget: true})
		}
	}()
	for start := 0; start < len(texts); start += s.Emb.BatchSize {
		end := min(start+s.Emb.BatchSize, len(texts))
		batch := make([]string, 0, end-start)
		for _, t := range texts[start:end] {
			batch = append(batch, prefix+clip(t, maxInputChars))
		}
		rctx, cancel := context.WithTimeout(ctx, s.Emb.Timeout)
		resp, err := s.Emb.Embedder.Embed(rctx, llm.EmbedRequest{Model: s.Emb.Model, Texts: batch, Kind: kind, Dimensions: s.Emb.Dimensions})
		cancel()
		if err != nil {
			return nil, err
		}
		if err := llm.CheckVectors("embeddings", len(batch), resp.Vectors); err != nil {
			return nil, err
		}
		if len(out) > 0 && len(resp.Vectors[0]) != len(out[0]) {
			return nil, errors.New("embeddings: the model returned vectors of different lengths")
		}
		tokens += resp.InputTokens
		if resp.InputTokens == 0 { // estimate for providers that don't say
			for _, t := range batch {
				tokens += (len(t) + 3) / 4
			}
		}
		for _, v := range resp.Vectors {
			out = append(out, normalize(v))
		}
	}
	return out, nil
}

// Query embeds a search query for u. contentLocal says whether what the
// query is matched against has only been sent to local models. It returns
// nil without error when the query may not be embedded.
func (s *Service) Query(ctx context.Context, u *store.User, text string, contentLocal bool) ([]float32, error) {
	if !s.Allowed(u) || !s.Emb.Reads(contentLocal) || strings.TrimSpace(text) == "" {
		return nil, nil
	}
	vs, err := s.embed(ctx, u.ID, []string{text}, llm.EmbedQuery)
	if err != nil {
		s.status.fail(err)
		return nil, err
	}
	return vs[0], nil
}

// Item is one thing to index.
type Item struct {
	Kind, ID string
	UserID   string
	// Text is the whole indexed text (its hash decides when to index
	// again) and Chunks the passages embedded from it.
	Text   string
	Chunks []string
	// Local: the text has only been sent to local models.
	Local bool
}

// Ensure returns the item's vectors, making and storing them when they are
// missing or out of date. It returns nil without error when the item may
// not be embedded (u's role, or local text and a cloud model) or has no
// text.
func (s *Service) Ensure(ctx context.Context, u *store.User, it Item) (*store.Embedding, error) {
	if !s.Allowed(u) {
		return nil, nil
	}
	model := s.Model()
	hash := store.EmbedHash(it.Text)
	if e, err := s.Store.GetEmbedding(ctx, it.Kind, it.ID); err == nil && e.Model == model && e.Hash == hash {
		switch {
		case e.Chunks > 0:
			return e, nil
		case len(it.Chunks) == 0 || !s.Emb.Reads(it.Local):
			return nil, nil
		}
		// Skipped before (it was local then) but may be read now: index.
	} else if err != nil && !errors.Is(err, store.ErrNotFound) {
		return nil, err
	}
	e := &store.Embedding{UserID: it.UserID, Kind: it.Kind, ItemID: it.ID, Model: model, Hash: hash}
	chunks := it.Chunks
	if len(chunks) > s.Emb.MaxChunks {
		chunks = chunks[:s.Emb.MaxChunks]
	}
	if len(chunks) > 0 && s.Emb.Reads(it.Local) {
		vs, err := s.embed(ctx, it.UserID, chunks, llm.EmbedDocument)
		if err != nil {
			s.status.fail(err)
			return nil, err
		}
		e.Chunks, e.Dims = len(vs), len(vs[0])
		e.Vectors = make([]float32, 0, e.Chunks*e.Dims)
		for _, v := range vs {
			e.Vectors = append(e.Vectors, v...)
		}
	}
	// Chunks = 0 records that there is nothing to index, so the item
	// isn't looked at again until it changes.
	if err := s.Store.PutEmbedding(ctx, e); err != nil {
		return nil, err
	}
	s.status.ok()
	if e.Chunks == 0 {
		return nil, nil
	}
	return e, nil
}

// Similarities scores each of e's vectors against q (cosine: both are unit
// vectors). Vectors of another length score nothing.
func Similarities(q []float32, e *store.Embedding) []float32 {
	if e == nil || len(q) != e.Dims {
		return nil
	}
	out := make([]float32, e.Chunks)
	for i := range out {
		out[i] = Dot(q, e.Vector(i))
	}
	return out
}

// Dot is the dot product of two vectors of the same length.
func Dot(a, b []float32) float32 {
	var sum float32
	for i := range a {
		sum += a[i] * b[i]
	}
	return sum
}

func normalize(v []float32) []float32 {
	var sum float64
	for _, x := range v {
		sum += float64(x) * float64(x)
	}
	if sum == 0 {
		return v
	}
	n := float32(1 / math.Sqrt(sum))
	out := make([]float32, len(v))
	for i, x := range v {
		out[i] = x * n
	}
	return out
}

func clip(s string, n int) string {
	if len(s) <= n {
		return s
	}
	for n > 0 && !utf8.RuneStart(s[n]) {
		n--
	}
	return s[:n]
}

// Passages is the text of a document or project file as indexed: the
// passages docs.Chunk makes, which retrieval ranks.
func Passages(id, name, text string, paged bool) []docs.Passage {
	return docs.Chunk(id, name, text, paged)
}

func passageTexts(ps []docs.Passage) []string {
	out := make([]string, len(ps))
	for i, p := range ps {
		out[i] = p.Text
	}
	return out
}

// AttachmentItem is the item for a chat attachment's text. chatModel is
// the chat's model alias.
func (s *Service) AttachmentItem(a *store.ChatAttachment, chatModel string) Item {
	return Item{Kind: store.EmbedChatAttachment, ID: a.ID, UserID: a.UserID, Text: a.Text,
		Chunks: passageTexts(Passages(a.ID, a.Name, a.Text, a.Pages > 0)), Local: s.local(chatModel)}
}

// ProjectFileItem is the item for a chat project file.
func ProjectFileItem(f *store.ChatProjectFile) Item {
	return Item{Kind: store.EmbedChatProjectFile, ID: f.ID, UserID: f.UserID, Text: f.Content,
		Chunks: passageTexts(Passages(f.ID, f.Name, f.Content, false))}
}

// AssistantFileItem is the item for an assistant's knowledge file. local:
// the assistant is locked to a local model, so its files stay with local
// embedding models.
func AssistantFileItem(f *store.AssistantFile, local bool) Item {
	return Item{Kind: store.EmbedAssistantFile, ID: f.ID, UserID: f.UserID, Text: f.Content,
		Chunks: passageTexts(Passages(f.ID, f.Name, f.Content, false)), Local: local}
}

// AssistantLocal reports whether an assistant's files count as local
// content: it is locked to a local model.
func (s *Service) AssistantLocal(a *store.Assistant) bool {
	sp := a.Spec
	if a.Draft != nil && a.Draft.ModelLocked {
		sp = *a.Draft
	}
	return sp.ModelLocked && sp.Model != "" && s.local(sp.Model)
}

// searchItem builds the Search page item for one chat, session, project or
// library item: its title and text, cut to a few passages.
func (s *Service) searchItem(ctx context.Context, kind, id string) (Item, error) {
	it := Item{Kind: kind, ID: id}
	var title string
	var parts []string
	switch kind {
	case store.EmbedChat:
		c, err := s.Store.GetChat(ctx, id)
		if err != nil {
			return it, err
		}
		it.UserID, title, it.Local = c.UserID, c.Title, s.local(c.Model)
		msgs, err := s.Store.ListChatMessages(ctx, id)
		if err != nil {
			return it, err
		}
		for _, m := range msgs {
			if m.Role != store.ChatUser {
				continue
			}
			var st struct {
				Text string `json:"text"`
			}
			if json.Unmarshal([]byte(m.Content), &st) == nil && strings.TrimSpace(st.Text) != "" {
				parts = append(parts, st.Text)
			}
		}
	case store.EmbedSession:
		ss, err := s.Store.GetSession(ctx, id)
		if err != nil {
			return it, err
		}
		it.UserID, title, it.Local = ss.UserID, ss.Title, s.local(ss.Model)
		msgs, err := s.Store.ListMessages(ctx, id, false)
		if err != nil {
			return it, err
		}
		for _, m := range msgs {
			if m.Role != string(llm.RoleUser) {
				continue
			}
			var lm llm.Message
			if json.Unmarshal(m.Content, &lm) == nil {
				if t := strings.TrimSpace(lm.Text()); t != "" {
					parts = append(parts, t)
				}
			}
		}
	case store.EmbedProject:
		p, err := s.Store.GetProject(ctx, id)
		if err != nil {
			return it, err
		}
		it.UserID, title = p.UserID, p.Name
		parts = append(parts, p.Description, p.Instructions)
	case store.EmbedLibrary:
		li, err := s.Store.GetLibraryItem(ctx, id)
		if err != nil {
			return it, err
		}
		it.UserID, title = li.UserID, li.Name
		parts = append(parts, li.Description)
		if utf8.ValidString(li.Content) && !strings.ContainsRune(li.Content, 0) {
			parts = append(parts, li.Content)
		}
	default:
		return it, fmt.Errorf("not a search kind: %s", kind)
	}
	var b strings.Builder
	b.WriteString(title)
	for _, p := range parts {
		if p = strings.TrimSpace(p); p != "" {
			b.WriteString("\n\n")
			b.WriteString(p)
		}
	}
	it.Text = strings.TrimSpace(b.String())
	ps := Passages(id, title, it.Text, false)
	if len(ps) > searchChunks {
		ps = ps[:searchChunks]
	}
	it.Chunks = passageTexts(ps)
	return it, nil
}

// Hit is an item that matches a search by meaning.
type Hit struct {
	Kind, ID string
	Score    float32
}

// maxHits is the most items a search by meaning returns.
const maxHits = 20

// Search ranks u's indexed Search page items against a query by meaning,
// best first. Weak matches, well below the best one, are left out.
func (s *Service) Search(ctx context.Context, u *store.User, query string) ([]Hit, error) {
	q, err := s.Query(ctx, u, query, false)
	if err != nil || q == nil {
		return nil, err
	}
	list, err := s.Store.ListEmbeddings(ctx, u.ID, s.Model(), store.EmbedSearchKinds)
	if err != nil {
		return nil, err
	}
	var hits []Hit
	for _, e := range list {
		best := float32(-2)
		for _, sim := range Similarities(q, e) {
			best = max(best, sim)
		}
		if best > -2 {
			hits = append(hits, Hit{Kind: e.Kind, ID: e.ItemID, Score: best})
		}
	}
	sortHits(hits)
	if len(hits) == 0 {
		return nil, nil
	}
	// Similarity scales differ between models: keep what is close to the
	// best match rather than above a fixed number.
	// Nothing pointing the query's way (similarity 0 or below) is no match.
	floor := max(hits[0].Score-0.15, hits[0].Score*0.75)
	out := hits[:0]
	for _, h := range hits {
		if h.Score <= 0 || h.Score < floor || len(out) == maxHits {
			break
		}
		out = append(out, h)
	}
	return out, nil
}

func sortHits(h []Hit) {
	for i := 1; i < len(h); i++ { // insertion sort keeps equal scores in order
		for j := i; j > 0 && h[j].Score > h[j-1].Score; j-- {
			h[j], h[j-1] = h[j-1], h[j]
		}
	}
}

// Status is what administrators see about the index.
type Status struct {
	On        bool                   `json:"on"`
	Provider  string                 `json:"provider,omitempty"`
	Model     string                 `json:"model,omitempty"`
	Local     bool                   `json:"local"`
	Roles     []string               `json:"allowed_roles,omitempty"`
	LastPass  time.Time              `json:"last_pass,omitempty"`
	LastError string                 `json:"last_error,omitempty"`
	ErrorAt   time.Time              `json:"error_at,omitempty"`
	Items     []store.EmbeddingCount `json:"items"`
}

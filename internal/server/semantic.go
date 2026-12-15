package server

import (
	"context"
	"log/slog"
	"net/http"
	"time"

	"github.com/pcmerc/llm-open-harness/internal/semantic"
	"github.com/pcmerc/llm-open-harness/internal/store"
)

// Search by meaning: the embedding model (embeddings.provider) ranks the
// Search page and Chat retrieval alongside words. See internal/semantic.

// relatedWait bounds how long a search waits on the embedding model.
const relatedWait = 10 * time.Second

func (s *Server) newSemantic() *semantic.Service {
	svc := &semantic.Service{Store: s.Store, ModelLocal: func(alias string) bool {
		if s.Models == nil {
			return true
		}
		m, ok := s.Models.Model(alias)
		return !ok || m.Local
	}}
	if s.Models != nil {
		svc.Emb = s.Models.Embedding()
	}
	return svc
}

// StartIndexer indexes new and changed items for search by meaning until
// ctx ends. With embeddings off it deletes stored vectors once.
func (s *Server) StartIndexer(ctx context.Context) {
	if s.Semantic == nil {
		s.Semantic = s.newSemantic()
	}
	owner := "server"
	if s.Runner != nil && s.Runner.Owner != "" {
		owner = s.Runner.Owner
	}
	go s.Semantic.Run(ctx, owner)
}

// related finds the caller's chats, sessions, projects and library items
// that match q by meaning and aren't among the keyword hits.
func (s *Server) related(ctx context.Context, u *store.User, q string, chatsOnly bool, have []store.SearchHit) []store.SearchHit {
	if !s.Semantic.Allowed(u) {
		return []store.SearchHit{}
	}
	ctx, cancel := context.WithTimeout(ctx, relatedWait)
	defer cancel()
	hits, err := s.Semantic.Search(ctx, u, q)
	if err != nil {
		slog.Warn("search by meaning", "err", err)
		return []store.SearchHit{}
	}
	seen := map[string]bool{}
	for _, h := range have {
		switch {
		case h.ChatID != "":
			seen["chat:"+h.ChatID] = true
		case h.SessionID != "":
			seen["session:"+h.SessionID] = true
		default:
			seen[h.Kind+":"+h.ID] = true
		}
	}
	out := []store.SearchHit{}
	for _, h := range hits {
		if chatsOnly && h.Kind != store.EmbedChat {
			continue
		}
		hit, ok := s.relatedHit(ctx, u, h)
		if !ok {
			continue
		}
		key := hit.Kind + ":" + hit.ID
		if seen[key] {
			continue
		}
		seen[key] = true
		out = append(out, hit)
	}
	return out
}

// relatedHit loads one item matched by meaning; only the caller's own.
func (s *Server) relatedHit(ctx context.Context, u *store.User, h semantic.Hit) (store.SearchHit, bool) {
	hit := store.SearchHit{Match: "meaning", Score: h.Score}
	switch h.Kind {
	case store.EmbedChat:
		if s.Cfg.Chat.Disabled {
			return hit, false
		}
		c, err := s.Store.GetChat(ctx, h.ID)
		if err != nil || c.UserID != u.ID {
			return hit, false
		}
		hit.Kind, hit.ID, hit.ChatID, hit.Title, hit.UpdatedAt = "chat", c.ID, c.ID, c.Title, c.UpdatedAt
	case store.EmbedSession:
		ss, err := s.Store.GetSession(ctx, h.ID)
		if err != nil || ss.UserID != u.ID {
			return hit, false
		}
		hit.Kind, hit.ID, hit.SessionID, hit.Title, hit.UpdatedAt = "session", ss.ID, ss.ID, ss.Title, ss.UpdatedAt
	case store.EmbedProject:
		p, err := s.Store.GetProject(ctx, h.ID)
		if err != nil || p.UserID != u.ID {
			return hit, false
		}
		hit.Kind, hit.ID, hit.Title, hit.UpdatedAt = "project", p.ID, p.Name, p.UpdatedAt
	case store.EmbedLibrary:
		li, err := s.Store.GetLibraryItem(ctx, h.ID)
		if err != nil || li.UserID != u.ID {
			return hit, false
		}
		hit.Kind, hit.ID, hit.Title, hit.Snippet, hit.UpdatedAt = li.Kind, li.ID, li.Name, li.Description, li.UpdatedAt
	default:
		return hit, false
	}
	return hit, true
}

// adminEmbeddings reports the embedding model and the index.
func (s *Server) adminEmbeddings(w http.ResponseWriter, r *http.Request) {
	st, err := s.Semantic.Status(r.Context())
	if err != nil {
		s.internal(w, r, err)
		return
	}
	writeJSON(w, 200, st)
}

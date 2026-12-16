package semantic

import (
	"context"
	"errors"
	"log/slog"
	"sync"
	"time"

	"github.com/pcmerc/llm-open-harness/internal/store"
)

// status records how indexing went, for administrators.
type status struct {
	mu       sync.Mutex
	lastPass time.Time
	lastErr  string
	errAt    time.Time
}

func (st *status) fail(err error) {
	if err == nil || errors.Is(err, context.Canceled) {
		return
	}
	st.mu.Lock()
	defer st.mu.Unlock()
	st.lastErr, st.errAt = err.Error(), time.Now().UTC()
}

func (st *status) ok() {
	st.mu.Lock()
	defer st.mu.Unlock()
	st.lastErr = ""
}

// Status reports the index for administrators.
func (s *Service) Status(ctx context.Context) (Status, error) {
	out := Status{On: s.On(), Items: []store.EmbeddingCount{}}
	model := ""
	if out.On {
		out.Provider, out.Model, out.Local, out.Roles = s.Emb.Provider, s.Emb.Model, s.Emb.Local, s.Emb.AllowedRoles
		model = s.Model()
	}
	if s != nil {
		s.status.mu.Lock()
		out.LastPass, out.LastError, out.ErrorAt = s.status.lastPass, s.status.lastErr, s.status.errAt
		s.status.mu.Unlock()
		if s.Store != nil {
			items, err := s.Store.EmbeddingStats(ctx, model)
			if err != nil {
				return out, err
			}
			out.Items = items
		}
	}
	return out, nil
}

// indexKinds is the order a pass indexes in: retrieval first, since a
// question about a new document may be waiting on it.
var indexKinds = []string{store.EmbedChatAttachment, store.EmbedChatProjectFile, store.EmbedAssistantFile, store.EmbedChat, store.EmbedSession, store.EmbedProject, store.EmbedLibrary}

const (
	indexLease     = "embeddings-indexer"
	passItems      = 200 // items looked at per kind per pass
	pruneEvery     = 30  // passes between clean-ups
	failurePause   = 5   // passes to wait after the model fails
	indexItemLimit = 2 * time.Minute
)

// Run indexes new and changed items every index_interval until ctx ends.
// One replica at a time indexes (a lease in the store). With embeddings
// off, it deletes stored vectors once and returns.
func (s *Service) Run(ctx context.Context, owner string) {
	if s == nil || s.Store == nil {
		return
	}
	if !s.On() {
		if ok, err := s.Store.AcquireNamedLease(ctx, indexLease, owner, time.Minute); err == nil && ok {
			if n, err := s.Store.PruneEmbeddings(ctx, "", nil); err != nil {
				slog.Warn("embeddings: clean up", "err", err)
			} else if n > 0 {
				slog.Info("embeddings: off; deleted stored vectors", "rows", n)
			}
		}
		return
	}
	interval := s.Emb.IndexInterval
	t := time.NewTicker(interval)
	defer t.Stop()
	pass, pause := 0, 0
	for {
		if pause > 0 {
			pause--
		} else if ok, err := s.Store.AcquireNamedLease(ctx, indexLease, owner, 3*interval+indexItemLimit); err == nil && ok {
			if pass%pruneEvery == 0 {
				if _, err := s.Store.PruneEmbeddings(ctx, s.Model(), s.Emb.AllowedRoles); err != nil {
					slog.Warn("embeddings: prune", "err", err)
				}
			}
			pass++
			if err := s.indexPass(ctx, interval); err != nil && ctx.Err() == nil {
				slog.Warn("embeddings: index", "err", err)
				pause = failurePause
			}
		}
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		}
	}
}

// indexPass indexes what has changed, for at most about one interval.
func (s *Service) indexPass(ctx context.Context, budget time.Duration) error {
	defer func() {
		s.status.mu.Lock()
		s.status.lastPass = time.Now().UTC()
		s.status.mu.Unlock()
	}()
	deadline := time.Now().Add(budget)
	users := map[string]*store.User{}
	for _, kind := range indexKinds {
		cands, err := s.Store.EmbedCandidates(ctx, kind, s.Model(), s.Emb.AllowedRoles, passItems)
		if err != nil {
			return err
		}
		for _, c := range cands {
			if time.Now().After(deadline) {
				return nil
			}
			u := users[c.UserID]
			if u == nil {
				if u, err = s.Store.GetUser(ctx, c.UserID); err != nil {
					continue
				}
				users[c.UserID] = u
			}
			if err := s.IndexItem(ctx, u, kind, c.ItemID); err != nil {
				if errors.Is(err, store.ErrNotFound) {
					continue // deleted meanwhile
				}
				return err
			}
		}
	}
	return nil
}

// IndexItem indexes one item now (after an upload, or from the indexer).
func (s *Service) IndexItem(ctx context.Context, u *store.User, kind, id string) error {
	if !s.Allowed(u) {
		return nil
	}
	ctx, cancel := context.WithTimeout(ctx, indexItemLimit)
	defer cancel()
	var it Item
	switch kind {
	case store.EmbedChatAttachment:
		a, err := s.Store.GetChatAttachment(ctx, id)
		if err != nil {
			return err
		}
		model := ""
		if c, err := s.Store.GetChat(ctx, a.ChatID); err == nil {
			model = c.Model
		}
		it = s.AttachmentItem(a, model)
	case store.EmbedChatProjectFile:
		f, err := s.Store.GetChatProjectFile(ctx, id)
		if err != nil {
			return err
		}
		it = ProjectFileItem(f)
	case store.EmbedAssistantFile:
		f, err := s.Store.GetAssistantFile(ctx, id)
		if err != nil {
			return err
		}
		a, err := s.Store.GetAssistant(ctx, f.AssistantID)
		if err != nil {
			return err
		}
		it = AssistantFileItem(f, s.AssistantLocal(a))
	default:
		var err error
		if it, err = s.searchItem(ctx, kind, id); err != nil {
			return err
		}
	}
	if it.UserID != u.ID {
		return nil
	}
	if e, err := s.Store.GetEmbedding(ctx, kind, id); err == nil && e.Model == s.Model() && e.Hash == store.EmbedHash(it.Text) &&
		(e.Chunks > 0 || len(it.Chunks) == 0 || !s.Emb.Reads(it.Local)) {
		return s.Store.TouchEmbedding(ctx, kind, id) // nothing changed
	}
	_, err := s.Ensure(ctx, u, it)
	return err
}

// IndexSoon indexes an item in the background, e.g. right after a file is
// uploaded, so it is ready when the user asks about it.
func (s *Service) IndexSoon(u *store.User, kind, id string) {
	if !s.Allowed(u) {
		return
	}
	go func() {
		if err := s.IndexItem(context.Background(), u, kind, id); err != nil && !errors.Is(err, store.ErrNotFound) {
			slog.Warn("embeddings: index", "kind", kind, "err", err)
		}
	}()
}

package server

import (
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"net/http"
	"os"
	"strings"
	"unicode/utf8"

	"github.com/pcmerc/llm-open-harness/internal/agent"
	"github.com/pcmerc/llm-open-harness/internal/auth"
	"github.com/pcmerc/llm-open-harness/internal/store"
)

// Session access levels, returned to clients as "access".
const (
	accessOwner  = "owner"  // the session's user
	accessAdmin  = "admin"  // may read (and, with session:admin:all, run) any session
	accessShared = "shared" // shared read-only by the owner
)

// loadReadableSession loads the session if the caller owns it, may read
// all sessions, or had it shared with them. Anything else is a 404, so
// session ids can't be probed.
func (s *Server) loadReadableSession(w http.ResponseWriter, r *http.Request) (*store.Session, string, bool) {
	p := principal(r)
	sess, err := s.Store.GetSession(r.Context(), r.PathValue("id"))
	if err != nil {
		if errors.Is(err, store.ErrNotFound) {
			writeErr(w, 404, "session not found")
		} else {
			s.internal(w, r, err)
		}
		return nil, "", false
	}
	switch {
	case sess.UserID == p.User.ID:
		return sess, accessOwner, true
	case p.Can(auth.PermSessionReadAll):
		return sess, accessAdmin, true
	}
	shared, err := s.Store.IsSharedWith(r.Context(), sess.ID, p.User.ID)
	if err != nil {
		s.internal(w, r, err)
		return nil, "", false
	}
	if !shared {
		writeErr(w, 404, "session not found")
		return nil, "", false
	}
	return sess, accessShared, true
}

// openReadableWorkspace is openWorkspace for read-only views that shared
// users may see (changes and diffs, not raw files or archives).
func (s *Server) openReadableWorkspace(w http.ResponseWriter, r *http.Request) (*store.Session, *os.Root, bool) {
	sess, _, ok := s.loadReadableSession(w, r)
	if !ok {
		return nil, nil, false
	}
	root, _, err := s.Runner.Workspace(sess.ID)
	if err != nil {
		s.internal(w, r, err)
		return nil, nil, false
	}
	return sess, root, true
}

// ---------- shares ----------

func (s *Server) listShares(w http.ResponseWriter, r *http.Request) {
	sess, ok := s.loadOwnedSession(w, r, auth.PermSessionAdminAll)
	if !ok {
		return
	}
	sh, err := s.Store.ListShares(r.Context(), sess.ID)
	if err != nil {
		s.internal(w, r, err)
		return
	}
	writeJSON(w, 200, sh)
}

func (s *Server) addShare(w http.ResponseWriter, r *http.Request) {
	sess, ok := s.loadOwnedSession(w, r, auth.PermSessionAdminAll)
	if !ok {
		return
	}
	var in struct {
		Email string `json:"email"`
	}
	if !readJSON(w, r, &in) {
		return
	}
	email := strings.ToLower(strings.TrimSpace(in.Email))
	if email == "" || len(email) > 320 || !utf8.ValidString(email) {
		writeErr(w, 400, "email is required")
		return
	}
	u, err := s.Store.GetUserByEmail(r.Context(), email)
	if err == nil && u.Disabled {
		err = store.ErrNotFound
	}
	if errors.Is(err, store.ErrNotFound) {
		writeErr(w, 404, "no active user has that email address")
		return
	}
	if err != nil {
		s.internal(w, r, err)
		return
	}
	if u.ID == sess.UserID {
		writeErr(w, 400, "the session owner already has access")
		return
	}
	switch err := s.Store.AddShare(r.Context(), sess.ID, u.ID, principal(r).User.ID); {
	case errors.Is(err, store.ErrLimit):
		writeErr(w, 409, "this session is shared with too many people")
		return
	case err != nil:
		s.internal(w, r, err)
		return
	}
	s.audit(r, "session.share", sess.ID, map[string]any{"user": u.ID, "email": u.Email})
	sh, err := s.Store.ListShares(r.Context(), sess.ID)
	if err != nil {
		s.internal(w, r, err)
		return
	}
	writeJSON(w, 201, sh)
}

// removeShare revokes a share. The owner (or an admin) can revoke anyone;
// a shared user can remove themselves.
func (s *Server) removeShare(w http.ResponseWriter, r *http.Request) {
	target := r.PathValue("user_id")
	p := principal(r)
	var sess *store.Session
	if target == p.User.ID {
		var access string
		var ok bool
		if sess, access, ok = s.loadReadableSession(w, r); !ok {
			return
		}
		if access != accessShared {
			writeErr(w, 404, "share not found")
			return
		}
	} else {
		var ok bool
		if sess, ok = s.loadOwnedSession(w, r, auth.PermSessionAdminAll); !ok {
			return
		}
	}
	switch err := s.Store.RemoveShare(r.Context(), sess.ID, target); {
	case errors.Is(err, store.ErrNotFound) && target == p.User.ID:
		writeErr(w, 409, teamOnlyShare)
		return
	case errors.Is(err, store.ErrNotFound):
		writeErr(w, 404, "share not found")
		return
	case err != nil:
		s.internal(w, r, err)
		return
	}
	s.audit(r, "session.unshare", sess.ID, map[string]any{"user": target})
	w.WriteHeader(204)
}

// ---------- plan ----------

func (s *Server) getPlan(w http.ResponseWriter, r *http.Request) {
	sess, _, ok := s.loadReadableSession(w, r)
	if !ok {
		return
	}
	ev, err := s.Store.LatestEvent(r.Context(), sess.ID, agent.EvPlan)
	if err != nil {
		s.internal(w, r, err)
		return
	}
	out := map[string]any{"steps": []any{}, "seq": 0, "updated_at": nil}
	if ev != nil {
		var d struct {
			Steps json.RawMessage `json:"steps"`
		}
		if json.Unmarshal(ev.Data, &d) == nil && len(d.Steps) > 0 {
			out["steps"] = d.Steps
		}
		out["seq"], out["updated_at"] = ev.Seq, ev.CreatedAt
	}
	writeJSON(w, 200, out)
}

// ---------- queued messages ----------

func (s *Server) listQueue(w http.ResponseWriter, r *http.Request) {
	sess, _, ok := s.loadReadableSession(w, r)
	if !ok {
		return
	}
	q, err := s.Store.ListQueue(r.Context(), sess.ID)
	if err != nil {
		s.internal(w, r, err)
		return
	}
	writeJSON(w, 200, q)
}

// enqueueMessage queues a follow-up. If the session is idle it starts at
// once; otherwise it runs after the current turn finishes successfully.
func (s *Server) enqueueMessage(w http.ResponseWriter, r *http.Request) {
	sess, ok := s.loadOwnedSession(w, r, auth.PermSessionAdminAll)
	if !ok {
		return
	}
	var in struct {
		Text           string `json:"text"`
		WebSearch      bool   `json:"web_search"`
		AllowSensitive bool   `json:"allow_sensitive"`
	}
	if !readJSON(w, r, &in) {
		return
	}
	if strings.TrimSpace(in.Text) == "" || len(in.Text) > 200_000 || !utf8.ValidString(in.Text) {
		writeErr(w, 400, "text must be non-empty valid UTF-8 up to 200k bytes")
		return
	}
	masked, ok := s.guardCheck(w, r, sess.UserID, in.AllowSensitive, true, guardText{"message", in.Text})
	if !ok {
		return
	}
	q := &store.QueuedMessage{SessionID: sess.ID, UserID: principal(r).User.ID, Text: in.Text, WebSearch: in.WebSearch && s.Runner.Search != nil}
	switch err := s.Store.EnqueueMessage(r.Context(), q); {
	case errors.Is(err, store.ErrLimit):
		writeErr(w, 409, "the queue is full")
		return
	case err != nil:
		s.internal(w, r, err)
		return
	}
	s.audit(r, "session.queue", sess.ID, map[string]any{"chars": len(in.Text)})
	s.queueChanged(r.Context(), sess.ID)
	started := s.drainQueue(sess.ID) == nil
	out := map[string]any{"queued": q, "started": started}
	if len(masked) > 0 {
		out["guard"] = map[string]any{"masked": masked}
	}
	writeJSON(w, 201, out)
}

func (s *Server) deleteQueued(w http.ResponseWriter, r *http.Request) {
	sess, ok := s.loadOwnedSession(w, r, auth.PermSessionAdminAll)
	if !ok {
		return
	}
	switch err := s.Store.DeleteQueued(r.Context(), sess.ID, r.PathValue("qid")); {
	case errors.Is(err, store.ErrNotFound):
		writeErr(w, 404, "queued message not found")
		return
	case err != nil:
		s.internal(w, r, err)
		return
	}
	s.queueChanged(r.Context(), sess.ID)
	w.WriteHeader(204)
}

// runNextQueued starts the oldest queued message; used when the queue was
// paused because the previous turn failed or was stopped.
func (s *Server) runNextQueued(w http.ResponseWriter, r *http.Request) {
	sess, ok := s.loadOwnedSession(w, r, auth.PermSessionAdminAll)
	if !ok {
		return
	}
	switch err := s.drainQueue(sess.ID); {
	case err == nil:
		s.audit(r, "session.run", sess.ID, map[string]any{"queued": true})
		writeJSON(w, 202, map[string]string{"status": "accepted"})
	case errors.Is(err, errQueueEmpty):
		writeErr(w, 404, "nothing is queued")
	case s.writeBudgetRefusal(w, r, sess.UserID, err):
	case errors.Is(err, agent.ErrBusy):
		writeErr(w, 409, "session is already running")
	case errors.Is(err, errTooManyRuns):
		writeErr(w, 429, "too many concurrent runs")
	case errors.Is(err, errLimiterDown):
		writeErr(w, 503, "rate limiter unavailable")
	default:
		s.internal(w, r, err)
	}
}

var errQueueEmpty = errors.New("queue is empty")

// queueChanged tells live clients to refresh the queue.
func (s *Server) queueChanged(ctx context.Context, sessionID string) {
	n := 0
	if q, err := s.Store.ListQueue(ctx, sessionID); err == nil {
		n = len(q)
	}
	s.Runner.Emit(ctx, sessionID, agent.EvQueued, map[string]int{"count": n})
}

// drainQueue starts the oldest queued message if the session is idle. The
// message is removed first (so two replicas can't both run it) and put back
// if the run can't start.
func (s *Server) drainQueue(sessionID string) error {
	if s.closing.Load() {
		return errors.New("server is shutting down")
	}
	ctx := context.Background()
	sess, err := s.Store.GetSession(ctx, sessionID)
	if err != nil {
		return err
	}
	switch sess.Status {
	case agent.StatusRunning, agent.StatusWaiting, agent.StatusCancelling:
		return agent.ErrBusy
	}
	q, err := s.Store.PopQueued(ctx, sessionID)
	if err != nil {
		return err
	}
	if q == nil {
		return errQueueEmpty
	}
	owner, err := s.Store.GetUser(ctx, sess.UserID)
	if err == nil {
		err = s.launchRun(sess, owner, q.Text, agent.RunOptions{WebSearch: q.WebSearch && s.Runner.Search != nil})
	}
	if err != nil {
		if rerr := s.Store.RequeueMessage(ctx, q); rerr != nil {
			slog.Error("requeue message", "session", sessionID, "err", rerr)
		}
		return err
	}
	s.queueChanged(ctx, sessionID)
	return nil
}

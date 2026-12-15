package server

import (
	"errors"
	"log/slog"
	"net/http"

	"github.com/pcmerc/llm-open-harness/internal/budget"
	"github.com/pcmerc/llm-open-harness/internal/chat"
	"github.com/pcmerc/llm-open-harness/internal/store"
)

// chatContext estimates how full the context window is on the branch a
// chat shows, for its model or the one in ?model= (as the composer would
// send it). Owner only.
func (s *Server) chatContext(w http.ResponseWriter, r *http.Request) {
	c, ok := s.loadChat(w, r)
	if !ok {
		return
	}
	user := principal(r).User
	model, _, msg := s.chatRunModel(c, user.Role, r.URL.Query().Get("model"), "")
	if msg != "" {
		writeErr(w, 400, msg)
		return
	}
	u, err := s.Chat.Context(r.Context(), c, user, model)
	if err != nil {
		s.internal(w, r, err)
		return
	}
	writeJSON(w, 200, u)
}

// compactChat summarizes the older messages of the branch a chat shows
// now, with the chat's model (or ?model=). Owner only; refused while an
// answer is being written.
func (s *Server) compactChat(w http.ResponseWriter, r *http.Request) {
	c, ok := s.loadChat(w, r)
	if !ok {
		return
	}
	user := principal(r).User
	model, _, msg := s.chatRunModel(c, user.Role, r.URL.Query().Get("model"), "")
	if msg != "" {
		writeErr(w, 400, msg)
		return
	}
	before, _ := s.Chat.Context(r.Context(), c, user, model)
	sum, err := s.Chat.CompactNow(r.Context(), c, user, model)
	switch {
	case errors.Is(err, store.ErrChatBusy):
		writeErr(w, 409, "an answer is being written; compact the chat once it has finished")
		return
	case errors.Is(err, chat.ErrStopped):
		writeErr(w, 409, "compaction was stopped")
		return
	case errors.Is(err, chat.ErrNothingToCompact):
		writeErr(w, 400, err.Error())
		return
	case errors.Is(err, chat.ErrBudget):
		writeErr(w, 429, "your daily token budget is used up")
		return
	case errors.As(err, new(*budget.Exceeded)):
		writeErr(w, 429, err.Error())
		return
	case err != nil:
		slog.Warn("compact chat", "chat", c.ID, "err", err)
		writeErr(w, 502, "the model couldn't summarize the conversation; try again later")
		return
	}
	// The chat as it is now (its lease released).
	if c, err = s.Store.GetChat(r.Context(), c.ID); err != nil {
		s.internal(w, r, err)
		return
	}
	after, err := s.Chat.Context(r.Context(), c, user, model)
	if err != nil {
		s.internal(w, r, err)
		return
	}
	detail := map[string]any{"messages": sum.Messages, "tokens_after": after.Tokens}
	if before != nil {
		detail["tokens_before"] = before.Tokens
	}
	s.audit(r, "chat.compact", c.ID, detail)
	writeJSON(w, 200, after)
}

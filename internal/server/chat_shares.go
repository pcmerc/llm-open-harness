package server

import (
	"errors"
	"net/http"
	"strings"
	"unicode/utf8"

	"github.com/pcmerc/llm-open-harness/internal/store"
)

// Read-only chat sharing. The owner shares a chat with named users; they
// can read every branch and its attachments but not write, edit, switch
// the owner's branch or see the owner's memories and projects. Unlike
// sessions, administrators get no access of their own: a chat nobody
// shared with them is a 404.

// loadReadableChat loads the chat if the caller owns it or had it shared
// with them. Anything else is a 404, so chat ids can't be probed.
func (s *Server) loadReadableChat(w http.ResponseWriter, r *http.Request) (*store.Chat, string, bool) {
	c, err := s.Store.GetChat(r.Context(), r.PathValue("id"))
	if err != nil {
		if errors.Is(err, store.ErrNotFound) {
			writeErr(w, 404, "chat not found")
		} else {
			s.internal(w, r, err)
		}
		return nil, "", false
	}
	uid := principal(r).User.ID
	if c.UserID == uid {
		return c, accessOwner, true
	}
	shared, err := s.Store.IsChatSharedWith(r.Context(), c.ID, uid)
	if err != nil {
		s.internal(w, r, err)
		return nil, "", false
	}
	if !shared {
		writeErr(w, 404, "chat not found")
		return nil, "", false
	}
	return c, accessShared, true
}

func (s *Server) listChatShares(w http.ResponseWriter, r *http.Request) {
	c, ok := s.loadChat(w, r)
	if !ok {
		return
	}
	sh, err := s.Store.ListChatShares(r.Context(), c.ID)
	if err != nil {
		s.internal(w, r, err)
		return
	}
	writeJSON(w, 200, sh)
}

func (s *Server) addChatShare(w http.ResponseWriter, r *http.Request) {
	c, ok := s.loadChat(w, r)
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
	if u.ID == c.UserID {
		writeErr(w, 400, "you already have access to your own chat")
		return
	}
	switch err := s.Store.AddChatShare(r.Context(), c.ID, u.ID, principal(r).User.ID); {
	case errors.Is(err, store.ErrLimit):
		writeErr(w, 409, "this chat is shared with too many people")
		return
	case err != nil:
		s.internal(w, r, err)
		return
	}
	s.audit(r, "chat.share", c.ID, map[string]any{"user": u.ID, "email": u.Email})
	sh, err := s.Store.ListChatShares(r.Context(), c.ID)
	if err != nil {
		s.internal(w, r, err)
		return
	}
	writeJSON(w, 201, sh)
}

// removeChatShare revokes a share. The owner can revoke anyone; a shared
// user can remove themselves.
func (s *Server) removeChatShare(w http.ResponseWriter, r *http.Request) {
	target := r.PathValue("user_id")
	var c *store.Chat
	if target == principal(r).User.ID {
		var access string
		var ok bool
		if c, access, ok = s.loadReadableChat(w, r); !ok {
			return
		}
		if access != accessShared {
			writeErr(w, 404, "share not found")
			return
		}
	} else {
		var ok bool
		if c, ok = s.loadChat(w, r); !ok {
			return
		}
	}
	switch err := s.Store.RemoveChatShare(r.Context(), c.ID, target); {
	case errors.Is(err, store.ErrNotFound) && target == principal(r).User.ID:
		// They can read it, so it reached them through a team.
		writeErr(w, 409, teamOnlyShare)
		return
	case errors.Is(err, store.ErrNotFound):
		writeErr(w, 404, "share not found")
		return
	case err != nil:
		s.internal(w, r, err)
		return
	}
	s.audit(r, "chat.unshare", c.ID, map[string]any{"user": target})
	w.WriteHeader(204)
}

// chatAttachmentReadable reports whether the caller may download a: they
// uploaded it, or it belongs to a message of a chat shared with them.
// Unsent uploads are only ever their uploader's.
func (s *Server) chatAttachmentReadable(r *http.Request, a *store.ChatAttachment) (bool, error) {
	uid := principal(r).User.ID
	if a.UserID == uid {
		return true, nil
	}
	if a.ChatID == "" || a.MessageID == "" {
		return false, nil
	}
	return s.Store.IsChatSharedWith(r.Context(), a.ChatID, uid)
}

package server

import (
	"fmt"
	"net/http"
	"slices"
	"strings"

	"github.com/pcmerc/llm-open-harness/internal/chat"
	"github.com/pcmerc/llm-open-harness/internal/config"
	"github.com/pcmerc/llm-open-harness/internal/guard"
	"github.com/pcmerc/llm-open-harness/internal/store"
)

// answerMode is what an answer is asked to be besides an ordinary one.
type answerMode struct {
	analyze  bool
	research string
	run      *chat.ResearchRun
	// assistant is the chat's assistant, nil for a plain chat.
	assistant *store.Assistant
}

// researchSettings tells the web UI what research offers a user.
func (s *Server) researchSettings(role string) map[string]any {
	rs := s.Chat.Research
	if rs == nil || rs.Refusal(role) != "" {
		return map[string]any{"enabled": false}
	}
	depths := []map[string]any{}
	for _, name := range config.ResearchDepths {
		d, _ := rs.Cfg.Depth(name)
		depths = append(depths, map[string]any{"name": name, "rounds": d.Rounds, "searches": d.Searches, "pages": d.Pages,
			"timeout_seconds": int(d.Timeout.Seconds())})
	}
	return map[string]any{"enabled": true, "default": config.ResearchStandard, "depths": depths, "max_steps": rs.Cfg.MaxSteps}
}

// researchInput is what a message or regeneration sent with Research on
// asks for: the depth the plan is made for.
type researchInput struct {
	Research string `json:"research"`
}

// checkResearch reports why a Research request can't be made, with its
// HTTP status, or 0 when it can.
func (s *Server) checkResearch(in researchInput, img imageInput, code codeInput, role string) (int, string) {
	if in.Research == "" {
		return 0, ""
	}
	if !slices.Contains(config.ResearchDepths, in.Research) {
		return 400, "research must be quick, standard or deep"
	}
	if img.Image || code.Analyze {
		return 400, "research can't be used with image or analyze"
	}
	if why := s.Chat.Research.Refusal(role); why != "" {
		return 403, "Research is off: " + why
	}
	return 0, ""
}

type startResearchInput struct {
	// MessageID is the plan answer to start.
	MessageID string          `json:"message_id"`
	Depth     string          `json:"depth"`
	Plan      []chat.PlanStep `json:"plan"`
	Model     string          `json:"model"`
	Effort    string          `json:"effort"`
	// AllowSensitive sends questions the sensitive-data policy warns
	// about, after the user was asked.
	AllowSensitive bool `json:"allow_sensitive"`
}

// startResearch runs a research plan, as the user edited it, in the plan's
// answer, and streams it as server-sent events like an answer.
func (s *Server) startResearch(w http.ResponseWriter, r *http.Request) {
	c, ok := s.loadChat(w, r)
	if !ok {
		return
	}
	var in startResearchInput
	if !readJSON(w, r, &in) {
		return
	}
	user := principal(r).User
	if why := s.Chat.Research.Refusal(user.Role); why != "" {
		writeErr(w, 403, "Research is off: "+why)
		return
	}
	if !slices.Contains(config.ResearchDepths, in.Depth) {
		writeErr(w, 400, "depth must be quick, standard or deep")
		return
	}
	if c.Running {
		writeErr(w, 409, "an answer is still being written")
		return
	}
	m, err := s.Store.GetChatMessage(r.Context(), in.MessageID)
	if err != nil || m.ChatID != c.ID || m.Role != store.ChatAssistant {
		writeErr(w, 400, "message_id must be an answer in this chat")
		return
	}
	st := chat.Decode(m.Content).Research
	switch {
	case st == nil:
		writeErr(w, 400, "message_id must be a research plan")
		return
	case st.Stage == "done":
		writeErr(w, 409, "this research is done; send a new message with Research on for another")
		return
	case st.Stage != "plan" && m.Status != store.ChatError && m.Status != store.ChatStopped:
		writeErr(w, 409, "this research is already running")
		return
	}
	all, err := s.Store.ListChatMessages(r.Context(), c.ID)
	if err != nil {
		s.internal(w, r, err)
		return
	}
	if slices.ContainsFunc(all, func(x *store.ChatMessage) bool { return x.ParentID == m.ID }) {
		writeErr(w, 409, "the chat went on after this plan; send a new message with Research on")
		return
	}
	plan, err := chat.CleanPlan(in.Plan, s.Chat.Research.Cfg.MaxSteps)
	if err != nil {
		writeErr(w, 400, err.Error())
		return
	}
	// Searches go to the search service as written, so the policy's
	// masking can't protect them: refuse any it flags. Questions go to the
	// model, which masks as usual.
	var questions, queries []string
	for _, p := range plan {
		questions = append(questions, p.Question)
		queries = append(queries, p.Queries...)
	}
	if pol := s.guardPolicy(r.Context(), user.ID); pol.Active() {
		if fs := pol.Scan(strings.Join(queries, "\n")); len(fs) > 0 {
			writeJSON(w, 422, guardRefusal{
				Error: fmt.Sprintf("A search in this plan contains %s. Searches are sent to the web search service as written; remove it and try again.", guard.Describe(fs)),
				Guard: guardFindings{Action: guard.Strictest(fs), Found: guard.Summarize(fs)}})
			return
		}
	}
	masked, ok := s.guardCheck(w, r, user.ID, in.AllowSensitive, true, guardText{"research plan", strings.Join(questions, "\n")})
	if !ok {
		return
	}
	parent, err := s.Store.GetChatMessage(r.Context(), m.ParentID)
	if err != nil || parent.ChatID != c.ID {
		writeErr(w, 400, "the plan's message is gone")
		return
	}
	alias := in.Model
	if alias == "" {
		alias = m.Model
	}
	asst, model, effort, ok := s.answerSetup(w, r, c, alias, in.Effort)
	if !ok {
		return
	}
	if code, msg := checkAssistantModes(asst, false, imageInput{}, codeInput{}, researchInput{Research: in.Depth}); code != 0 {
		writeErr(w, code, msg)
		return
	}
	s.streamAnswer(w, r, c, parent, model, effort, false, imageInput{},
		answerMode{run: &chat.ResearchRun{Message: m, Depth: in.Depth, Plan: plan}, assistant: asst}, false, masked)
}

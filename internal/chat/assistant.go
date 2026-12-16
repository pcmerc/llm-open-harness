package chat

import (
	"context"

	"github.com/pcmerc/llm-open-harness/internal/llm"
	"github.com/pcmerc/llm-open-harness/internal/semantic"
	"github.com/pcmerc/llm-open-harness/internal/skills"
	"github.com/pcmerc/llm-open-harness/internal/store"
)

// Assistants: a chat started with an assistant gets its instructions and
// knowledge files, and only the MCP tools and skills it allows (within
// what the user's role may use). The server checks the user may still use
// the assistant before each answer, and applies its model and modes.

// MCPToolSpecs lists the MCP tools offered in Chat to role.
func (r *Runner) MCPToolSpecs(role string) []llm.ToolSpec { return r.mcpSpecs(role) }

// knowledge is the knowledge files of a chat: its assistant's and its
// project's, in the shape the prompt and retrieval take.
type knowledge struct {
	files []*store.ChatProjectFile
	// assistant marks the files that are the assistant's.
	assistant map[string]bool
	// local: the assistant is locked to a local model.
	local bool
}

// item is the semantic item of one knowledge file.
func (k knowledge) item(f *store.ChatProjectFile) semantic.Item {
	if k.assistant[f.ID] {
		return semantic.AssistantFileItem(&store.AssistantFile{ID: f.ID, AssistantID: f.ProjectID, UserID: f.UserID, Name: f.Name, Content: f.Content}, k.local)
	}
	return semantic.ProjectFileItem(f)
}

// loadKnowledge reads the chat's knowledge files: the assistant's live
// files, then the project's (the user's own projects only).
func (r *Runner) loadKnowledge(ctx context.Context, req Request) (*store.ChatProject, knowledge, error) {
	k := knowledge{assistant: map[string]bool{}}
	if a := req.Assistant; a != nil {
		fs, err := r.Store.ListAssistantFiles(ctx, a.ID, true)
		if err != nil {
			return nil, k, err
		}
		for _, f := range store.LiveFiles(fs) {
			k.files = append(k.files, &store.ChatProjectFile{ID: f.ID, ProjectID: a.ID, UserID: f.UserID, Name: f.Name, Content: f.Content, Size: f.Size, CreatedAt: f.CreatedAt})
			k.assistant[f.ID] = true
		}
		if r.Semantic != nil {
			k.local = r.Semantic.AssistantLocal(a)
		}
	}
	var project *store.ChatProject
	if req.Chat.ProjectID != "" {
		if p, err := r.Store.GetChatProject(ctx, req.Chat.ProjectID); err == nil && p.UserID == req.User.ID {
			project = p
			fs, err := r.Store.ListChatProjectFiles(ctx, p.ID, true)
			if err != nil {
				return nil, k, err
			}
			k.files = append(k.files, fs...)
		}
	}
	return project, k, nil
}

// assistantCatalog offers only the skills an assistant allows.
type assistantCatalog struct {
	inner skills.Catalog
	spec  store.AssistantSpec
}

func (c assistantCatalog) List(ctx context.Context) ([]skills.Summary, error) {
	list, err := c.inner.List(ctx)
	if err != nil {
		return nil, err
	}
	var out []skills.Summary
	for _, s := range list {
		if c.spec.AllowsSkill(s.Name) {
			out = append(out, s)
		}
	}
	return out, nil
}

func (c assistantCatalog) Load(ctx context.Context, name string) (*skills.Bundle, bool, error) {
	if !c.spec.AllowsSkill(name) {
		return nil, false, nil
	}
	return c.inner.Load(ctx, name)
}

// toolAllowed reports whether the chat's assistant (if any) allows an MCP
// tool.
func (req Request) toolAllowed(name string) bool {
	return req.Assistant == nil || !IsMCP(name) || req.Assistant.Spec.AllowsTool(name)
}

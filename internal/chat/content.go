package chat

import (
	"bytes"
	"encoding/json"
	"strings"
	"time"

	"github.com/pcmerc/llm-open-harness/internal/llm"
	"github.com/pcmerc/llm-open-harness/internal/skills"
	"github.com/pcmerc/llm-open-harness/internal/store"
)

// Stored is the content of a chat message as kept (sealed) in the store.
// A user message holds its text; an answer holds the model calls of one
// turn: assistant messages and, between them, tool results.
type Stored struct {
	Text string        `json:"text,omitempty"`
	Turn []llm.Message `json:"turn,omitempty"`
	// Sources (answers only) is what the app gathered before the model ran.
	Sources []Source `json:"sources,omitempty"`
	// Artifacts (answers only) are the artifact versions the answer made.
	Artifacts []ArtifactRef `json:"artifacts,omitempty"`
	// Image (answers only) is set when the Image button made the answer.
	Image *ImageTurn `json:"image,omitempty"`
	// Research (answers only) is a research answer's plan and progress.
	Research *ResearchState `json:"research,omitempty"`
}

// Decode reads a stored message; bad content reads as empty.
func Decode(content string) Stored {
	var s Stored
	_ = json.Unmarshal([]byte(content), &s)
	return s
}

// AnswerText is the text of an answer's assistant messages.
func (s Stored) AnswerText() string {
	var parts []string
	for _, m := range s.Turn {
		if m.Role == llm.RoleAssistant {
			if t := strings.TrimSpace(m.Text()); t != "" {
				parts = append(parts, t)
			}
		}
	}
	return strings.Join(parts, "\n\n")
}

// Encode serializes a stored message.
func (s Stored) Encode() string {
	b, _ := json.Marshal(s)
	return string(b)
}

// Tool names offered to the model.
const (
	ToolWebFetch = "web_fetch"
	// ToolWebSearch (search.go) and ToolReadFile (vision.go) are also shown.
	ToolMemorySave   = "memory_save"
	ToolMemoryDelete = "memory_delete"
)

// Part is one piece of a message as the UI shows it.
type Part struct {
	Type string `json:"type"` // text, thinking, tool
	Text string `json:"text,omitempty"`
	// Tool calls
	ToolID string `json:"tool_id,omitempty"`
	Name   string `json:"name,omitempty"`
	// URL (web_fetch), Content (memory_save) or MemoryID (memory_delete).
	URL      string `json:"url,omitempty"`
	Content  string `json:"content,omitempty"`
	MemoryID string `json:"memory_id,omitempty"`
	// Status is running, done, error, blocked (a URL the user has to
	// allow first) or approval (an MCP tool call waiting for the user).
	Status string `json:"status,omitempty"`
	Detail string `json:"detail,omitempty"`
	// ApprovalID names the approval while Status is approval.
	ApprovalID string `json:"approval_id,omitempty"`
	// Artifacts (type artifact, or a create/update_artifact tool call):
	// the version made, its kind and (in Content) its title.
	ArtifactID string `json:"artifact_id,omitempty"`
	Version    int    `json:"version,omitempty"`
	Kind       string `json:"kind,omitempty"`
	// Code and Output (run_code): the code run, and what it printed.
	Code   string `json:"code,omitempty"`
	Output string `json:"output,omitempty"`
	// Research (type research): the plan, progress and sources.
	Research *ResearchState `json:"research,omitempty"`
}

// AttachmentInfo describes an attached file without its bytes.
type AttachmentInfo struct {
	ID        string `json:"id"`
	Name      string `json:"name"`
	MediaType string `json:"media_type"`
	Size      int64  `json:"size"`
	Pages     int    `json:"pages,omitempty"`
	// Read says where text read from the file came from: document (its
	// own text) or vision (a vision model's reading); empty when none.
	Read string `json:"read,omitempty"`
}

// View is a chat message as the API returns it.
type View struct {
	ID           string           `json:"id"`
	ParentID     string           `json:"parent_id"`
	Role         string           `json:"role"`
	Status       string           `json:"status"`
	Model        string           `json:"model,omitempty"`
	Error        string           `json:"error,omitempty"`
	Parts        []Part           `json:"parts"`
	Attachments  []AttachmentInfo `json:"attachments"`
	InputTokens  int64            `json:"input_tokens,omitempty"`
	OutputTokens int64            `json:"output_tokens,omitempty"`
	CreatedAt    time.Time        `json:"created_at"`
}

// blockedPrefix starts the tool result of a fetch the user must allow.
const blockedPrefix = "BLOCKED: "

// MakeView turns a stored message into its view. atts names the chat's
// attachments by id.
func MakeView(m *store.ChatMessage, atts map[string]AttachmentInfo) View {
	v := View{ID: m.ID, ParentID: m.ParentID, Role: m.Role, Status: m.Status, Model: m.Model, Error: m.Error,
		Parts: []Part{}, Attachments: []AttachmentInfo{}, InputTokens: m.InputTokens, OutputTokens: m.OutputTokens, CreatedAt: m.CreatedAt}
	for _, id := range m.Attachments {
		if a, ok := atts[id]; ok {
			v.Attachments = append(v.Attachments, a)
		}
	}
	st := Decode(m.Content)
	if m.Role == store.ChatUser {
		v.Parts = append(v.Parts, Part{Type: "text", Text: st.Text})
		return v
	}
	for _, src := range st.Sources {
		v.Parts = append(v.Parts, sourcePart(src))
	}
	if st.Research != nil {
		v.Parts = append(v.Parts, Part{Type: "research", Research: st.Research})
		if st.Research.Stage == researchStagePlan {
			return v // the plan's text is for the model; the UI shows the plan
		}
	}
	v.Parts = append(v.Parts, TurnParts(st.Turn, st.Artifacts)...)
	if st.Image != nil {
		// Text is the prompt as the image model rewrote it, if it did.
		v.Parts = append(v.Parts, Part{Type: "image", Text: st.Image.Revised})
	}
	return v
}

// TurnParts lists the visible parts of an answer: text, shown reasoning,
// tool calls with their outcome and the artifacts it made (refs).
func TurnParts(turn []llm.Message, refs []ArtifactRef) []Part {
	parts := []Part{}
	results := map[string]llm.ContentBlock{}
	for _, m := range turn {
		for _, b := range m.Content {
			if b.Type == llm.BlockToolResult {
				results[b.ToolUseID] = b
			}
		}
	}
	for _, m := range turn {
		if m.Role != llm.RoleAssistant {
			continue
		}
		for _, b := range m.Content {
			switch b.Type {
			case llm.BlockText:
				if b.Text == "" {
					continue
				}
				if n := len(parts); n > 0 && parts[n-1].Type == "text" {
					parts[n-1].Text += b.Text
				} else {
					parts = append(parts, Part{Type: "text", Text: b.Text})
				}
			case llm.BlockThought:
				parts = append(parts, Part{Type: "thinking", Text: b.Text})
			case llm.BlockToolUse:
				parts = append(parts, withArtifact(toolPart(b, results), refs))
			}
		}
	}
	if len(refs) == 0 {
		return parts
	}
	// Fenced blocks became artifacts: show a card where each one was.
	out := make([]Part, 0, len(parts))
	for _, p := range parts {
		if p.Type == "text" {
			out = append(out, artifactParts(p.Text, refs)...)
		} else {
			out = append(out, p)
		}
	}
	return out
}

func toolPart(b llm.ContentBlock, results map[string]llm.ContentBlock) Part {
	p := Part{Type: "tool", ToolID: b.ToolUseID, Name: b.ToolName, Status: "running"}
	var in struct {
		URL     string `json:"url"`
		Content string `json:"content"`
		ID      string `json:"id"`
		Query   string `json:"query"`
		Name    string `json:"name"`
		Path    string `json:"path"`
		Script  string `json:"script"`
		Title   string `json:"title"`
		Prompt  string `json:"prompt"`
		Code    string `json:"code"`
	}
	_ = json.Unmarshal(b.ToolInput, &in)
	switch b.ToolName {
	case skills.ToolUse:
		p.Content = firstLine(in.Name, 100)
	case skills.ToolRead:
		p.Content = firstLine(in.Name+"/"+in.Path, 300)
	case skills.ToolScript:
		p.Content = firstLine(in.Name+"/"+in.Script, 300)
	case ToolWebSearch, ToolProjectSearch:
		p.Content = firstLine(strings.Join(strings.Fields(in.Query), " "), 300)
	case ToolWebFetch:
		p.URL = in.URL
	case ToolMemorySave:
		p.Content = in.Content
	case ToolMemoryDelete:
		p.MemoryID = in.ID
	case ToolCreateArtifact, ToolUpdateArtifact:
		p.Content, p.ArtifactID = firstLine(in.Title, maxArtifactTitle), in.ID
	case ToolGenerateImage:
		p.Content = firstLine(strings.Join(strings.Fields(in.Prompt), " "), 300)
	case ToolRunCode:
		p.Code = capText(in.Code, maxPartCode)
	default:
		if IsMCP(b.ToolName) {
			// The arguments, so the user knows what they approve.
			p.Content = firstLine(compactJSON(b.ToolInput), 300)
		}
	}
	r, ok := results[b.ToolUseID]
	if !ok {
		return p
	}
	if b.ToolName == ToolRunCode {
		// The first line is the exit code; the rest is what the code printed.
		head, rest, _ := strings.Cut(r.ToolOutput, "\n")
		// The note about saved files is for the model; people see "Saved:".
		rest = strings.Replace(rest, savedPrefix, "Saved: ", 1)
		p.Status, p.Detail, p.Output = "done", firstLine(head, 200), capText(rest, maxPartOutput)
		if r.IsError {
			p.Status = "error"
		}
		return p
	}
	switch {
	case r.IsError && strings.HasPrefix(r.ToolOutput, blockedPrefix):
		p.Status = "blocked"
		if n, ok := NormalizeURL(in.URL); ok {
			p.URL = n
		}
	case r.IsError:
		p.Status, p.Detail = "error", firstLine(r.ToolOutput, 300)
		if IsMCP(b.ToolName) {
			// The first sentence: the rest is guidance for the model.
			if i := strings.Index(p.Detail, ". "); i > 0 {
				p.Detail = p.Detail[:i+1]
			}
		}
	default:
		p.Status = "done"
		switch b.ToolName {
		case ToolWebFetch:
			p.Detail = fetchTitle(r.ToolOutput)
		case ToolWebSearch:
			p.Detail = resultCount(len(resultLineRe.FindAllString(r.ToolOutput, -1)))
		case skills.ToolScript:
			p.Detail = firstLine(r.ToolOutput, 100)
		case ToolGenerateImage:
			p.Detail, _, _ = strings.Cut(firstLine(r.ToolOutput, 100), ";")
		}
	}
	return p
}

// Caps on what a run_code part shows.
const (
	maxPartCode   = 64 << 10
	maxPartOutput = 32 << 10
)

// capText cuts s to at most n bytes, on a character boundary.
func capText(s string, n int) string {
	if len(s) <= n {
		return s
	}
	for n > 0 && (s[n]&0xC0) == 0x80 {
		n--
	}
	return s[:n] + "\n…"
}

func firstLine(s string, max int) string {
	s, _, _ = strings.Cut(s, "\n")
	if r := []rune(s); len(r) > max {
		s = string(r[:max]) + "…"
	}
	return s
}

// fetchTitle reads the title line of a web_fetch result.
func fetchTitle(out string) string {
	for _, line := range strings.SplitN(out, "\n", 6) {
		if t, ok := strings.CutPrefix(line, "Title: "); ok {
			return firstLine(t, 200)
		}
	}
	return ""
}

// compactJSON is raw JSON without insignificant spaces ("" if invalid).
func compactJSON(raw json.RawMessage) string {
	var b bytes.Buffer
	if json.Compact(&b, raw) != nil {
		return ""
	}
	return b.String()
}

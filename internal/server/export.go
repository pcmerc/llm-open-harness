package server

import (
	"archive/zip"
	"context"
	"encoding/csv"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"path"
	"strings"
	"sync"
	"time"
	"unicode"

	"github.com/pcmerc/llm-open-harness/internal/archive"
	"github.com/pcmerc/llm-open-harness/internal/chat"
	"github.com/pcmerc/llm-open-harness/internal/llm"
	"github.com/pcmerc/llm-open-harness/internal/store"
)

// exportGap is the least time between two exports by one user on one
// server: an export reads everything the user has.
const exportGap = 5 * time.Minute

// exportGate allows one export per user at a time and one per exportGap.
type exportGate struct {
	mu   sync.Mutex
	last map[string]time.Time
	busy map[string]bool
}

func (g *exportGate) start(userID string) (func(), time.Duration) {
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.last == nil {
		g.last, g.busy = map[string]time.Time{}, map[string]bool{}
	}
	if g.busy[userID] {
		return nil, exportGap
	}
	if wait := exportGap - time.Since(g.last[userID]); wait > 0 {
		return nil, wait
	}
	g.busy[userID] = true
	return func() {
		g.mu.Lock()
		delete(g.busy, userID)
		g.last[userID] = time.Now()
		g.mu.Unlock()
	}, 0
}

const exportReadme = `This archive holds your data from LLM Open Harness, exported %s.

account.json        your account, teams, preferences and notification settings
chats/              each chat as JSON (every message and branch) and Markdown
chats/<id>/files/   files attached to the chat
chats/<id>/artifacts/  the chat's artifacts, every version kept
chat-projects/      chat projects with their instructions and files
assistants/         assistants you own, with their knowledge files
memories.json       what Chat remembers about you
sessions/           each coding session as JSON (the full history) and Markdown
projects.json       coding-session projects
schedules.json      scheduled runs
library/            your saved prompts (library.json) and files
skills/             your own skills, one folder each
usage.csv           tokens you used per day and model

Not included: workspace files (download them from each session), chats,
sessions and skills other people shared with you, and the audit log.
`

// exportMe streams a zip of everything the caller owns.
func (s *Server) exportMe(w http.ResponseWriter, r *http.Request) {
	u := principal(r).User
	done, wait := s.exports.start(u.ID)
	if done == nil {
		w.Header().Set("Retry-After", fmt.Sprint(int(wait.Seconds())+1))
		writeErr(w, 429, "an export ran recently; try again in a few minutes")
		return
	}
	defer done()
	_ = http.NewResponseController(w).SetWriteDeadline(time.Now().Add(transferWindow))
	stamp := time.Now().UTC()
	attachmentHeaders(w, "harness-export-"+stamp.Format("2006-01-02")+".zip", "application/zip")
	zw := zip.NewWriter(w)
	x := &exporter{s: s, zw: zw, ctx: r.Context(), user: u}
	err := x.run(stamp)
	if err == nil {
		err = zw.Close()
	}
	if err != nil {
		// Headers are sent: a cut-off zip is all a client can get, and it
		// fails to open rather than looking complete.
		slog.Warn("export failed", "user_id", u.ID, "err", err)
		return
	}
	s.audit(r, "user.export", u.ID, x.counts)
}

type exporter struct {
	s      *Server
	zw     *zip.Writer
	ctx    context.Context
	user   *store.User
	counts map[string]int
}

func (x *exporter) file(name string) (io.Writer, error) {
	if _, err := archive.CleanName(name); err != nil {
		return nil, err
	}
	return x.zw.CreateHeader(&zip.FileHeader{Name: name, Method: zip.Deflate, Modified: time.Now().UTC()})
}

func (x *exporter) json(name string, v any) error {
	f, err := x.file(name)
	if err != nil {
		return err
	}
	enc := json.NewEncoder(f)
	enc.SetIndent("", "  ")
	return enc.Encode(v)
}

func (x *exporter) text(name, body string) error {
	f, err := x.file(name)
	if err != nil {
		return err
	}
	_, err = io.WriteString(f, body)
	return err
}

// safeName makes a file name from user text: one path element, no
// control characters, at most 80 characters.
func safeName(s, fallback string) string {
	s = strings.Map(func(r rune) rune {
		if r == '/' || r == '\\' || r == ':' || unicode.IsControl(r) {
			return '_'
		}
		return r
	}, strings.TrimSpace(s))
	for strings.Contains(s, "..") {
		s = strings.ReplaceAll(s, "..", "_")
	}
	s = strings.Trim(s, ". ")
	if r := []rune(s); len(r) > 80 {
		s = string(r[:80])
	}
	if s == "" {
		return fallback
	}
	return s
}

func (x *exporter) run(stamp time.Time) error {
	x.counts = map[string]int{}
	if err := x.text("README.txt", fmt.Sprintf(exportReadme, stamp.Format(time.RFC3339))); err != nil {
		return err
	}
	if err := x.account(); err != nil {
		return err
	}
	for _, step := range []func() error{x.chats, x.chatProjects, x.assistants, x.sessions, x.library, x.skills, x.usage} {
		if err := x.ctx.Err(); err != nil {
			return err
		}
		if err := step(); err != nil {
			return err
		}
	}
	return nil
}

func (x *exporter) account() error {
	st, ctx, uid := x.s.Store, x.ctx, x.user.ID
	prefs, _ := st.GetPrefs(ctx, uid)
	optouts, _ := st.MailOptOuts(ctx, uid)
	memOn, _ := st.ChatMemoryEnabled(ctx, uid)
	teams := []string{}
	if ts, err := st.ListUserTeams(ctx, uid); err == nil {
		for _, t := range ts {
			teams = append(teams, t.Name)
		}
	}
	git := []map[string]any{}
	if as, err := st.ListGitAccounts(ctx, uid); err == nil {
		for _, a := range as {
			// Which accounts are connected, never their tokens.
			git = append(git, map[string]any{"host": a.Host, "login": a.Login, "kind": a.Kind, "connected_at": a.CreatedAt})
		}
	}
	// Which second factors are set up, never their secrets.
	factors := []map[string]any{}
	if fs, err := st.ListMFAFactors(ctx, uid, ""); err == nil {
		for _, f := range fs {
			factors = append(factors, map[string]any{"kind": f.Kind, "name": f.Name, "created_at": f.CreatedAt, "last_used_at": f.LastUsedAt})
		}
	}
	acct := map[string]any{
		"teams":        teams,
		"git_accounts": git,
		"mfa_factors":  factors,
		"user": map[string]any{"id": uid, "email": x.user.Email, "name": x.user.Name, "role": x.user.Role,
			"created_at": x.user.CreatedAt, "last_login_at": x.user.LastLoginAt},
		"preferences":         json.RawMessage(orJSON(prefs)),
		"email_opt_outs":      optouts,
		"chat_memory_enabled": memOn,
	}
	if err := x.json("account.json", acct); err != nil {
		return err
	}
	mems, err := st.ListChatMemories(ctx, uid)
	if err != nil {
		return err
	}
	x.counts["memories"] = len(mems)
	if err := x.json("memories.json", orEmptyList(mems)); err != nil {
		return err
	}
	projects, err := st.ListProjects(ctx, uid)
	if err != nil {
		return err
	}
	if err := x.json("projects.json", orEmptyList(projects)); err != nil {
		return err
	}
	schedules, err := st.ListSchedules(ctx, uid)
	if err != nil {
		return err
	}
	return x.json("schedules.json", orEmptyList(schedules))
}

func orJSON(s string) string {
	if json.Valid([]byte(s)) && s != "" {
		return s
	}
	return "{}"
}

func orEmptyList[T any](xs []T) []T {
	if xs == nil {
		return []T{}
	}
	return xs
}

func (x *exporter) chats() error {
	ids, err := x.s.Store.UserChatIDs(x.ctx, x.user.ID)
	if err != nil {
		return err
	}
	for _, id := range ids {
		c, err := x.s.Store.GetChat(x.ctx, id)
		if err != nil || c.UserID != x.user.ID {
			continue
		}
		detail, err := x.s.chatDetail(x.ctx, c)
		if err != nil {
			return err
		}
		if err := x.json("chats/"+id+".json", detail); err != nil {
			return err
		}
		views, _ := detail["messages"].([]chat.View)
		var b strings.Builder
		fmt.Fprintf(&b, "# %s\n\n", oneLine(c.Title, "Untitled chat"))
		for _, v := range views {
			who := "You"
			if v.Role != store.ChatUser {
				who = "Assistant"
				if v.Model != "" {
					who += " (" + v.Model + ")"
				}
			}
			fmt.Fprintf(&b, "## %s · %s\n\n", who, v.CreatedAt.UTC().Format(time.RFC3339))
			for _, a := range v.Attachments {
				fmt.Fprintf(&b, "_Attached: %s_\n\n", oneLine(a.Name, "file"))
			}
			for _, p := range v.Parts {
				switch p.Type {
				case "text":
					b.WriteString(p.Text + "\n\n")
				case "tool":
					fmt.Fprintf(&b, "_Used %s_\n\n", oneLine(p.Name, "a tool"))
				case "artifact":
					fmt.Fprintf(&b, "_Artifact: %s (version %d)_\n\n", oneLine(p.Content, "untitled"), p.Version)
				}
			}
		}
		if err := x.text("chats/"+id+".md", b.String()); err != nil {
			return err
		}
		atts, err := x.s.Store.ListChatAttachments(x.ctx, id)
		if err != nil {
			return err
		}
		for _, a := range atts {
			full, err := x.s.Store.GetChatAttachment(x.ctx, a.ID)
			if err != nil {
				continue
			}
			f, err := x.file("chats/" + id + "/files/" + a.ID + "-" + safeName(a.Name, "file"))
			if err != nil {
				return err
			}
			if _, err := f.Write(full.Data); err != nil {
				return err
			}
		}
		vs, err := x.s.Store.ListArtifactVersions(x.ctx, id, true)
		if err != nil {
			return err
		}
		for _, v := range vs {
			// As for downloads: SVG cleaned, CSV guarded, so opening it
			// runs nothing. Content that can't be cleaned is kept as text.
			name, body := chat.ArtifactFileName(v.Title, v.Kind, v.Language, v.Content)+".txt", v.Content
			if src, err := artifactSource(v); err == nil {
				name, body = src.name, string(src.body)
			}
			f, err := x.file(fmt.Sprintf("chats/%s/artifacts/%s-v%d-%s", id, v.ArtifactID, v.Version, name))
			if err != nil {
				return err
			}
			if _, err := f.Write([]byte(body)); err != nil {
				return err
			}
		}
		x.counts["chats"]++
	}
	return nil
}

func oneLine(s, fallback string) string {
	s = strings.Join(strings.Fields(s), " ")
	if s == "" {
		return fallback
	}
	return s
}

func (x *exporter) chatProjects() error {
	ps, err := x.s.Store.ListChatProjects(x.ctx, x.user.ID)
	if err != nil {
		return err
	}
	for _, p := range ps {
		files, err := x.s.Store.ListChatProjectFiles(x.ctx, p.ID, true)
		if err != nil {
			return err
		}
		if err := x.json("chat-projects/"+p.ID+".json", map[string]any{"project": p, "files": orEmptyList(files)}); err != nil {
			return err
		}
	}
	return nil
}

func (x *exporter) assistants() error {
	as, err := x.s.Store.ListAssistantsEditable(x.ctx, x.user.ID)
	if err != nil {
		return err
	}
	for _, a := range as {
		if a.UserID != x.user.ID {
			continue // co-edited: someone else's
		}
		files, err := x.s.Store.ListAssistantFiles(x.ctx, a.ID, true)
		if err != nil {
			return err
		}
		if err := x.json("assistants/"+a.ID+".json", map[string]any{"assistant": a, "files": orEmptyList(files)}); err != nil {
			return err
		}
	}
	return nil
}

func (x *exporter) sessions() error {
	ids, err := x.s.Store.UserSessionIDs(x.ctx, x.user.ID)
	if err != nil {
		return err
	}
	for _, id := range ids {
		sess, err := x.s.Store.GetSession(x.ctx, id)
		if err != nil || sess.UserID != x.user.ID {
			continue
		}
		msgs, err := x.s.Store.ListMessages(x.ctx, id, false)
		if err != nil {
			return err
		}
		if err := x.json("sessions/"+id+".json", map[string]any{"session": sess, "messages": orEmptyList(msgs)}); err != nil {
			return err
		}
		var b strings.Builder
		fmt.Fprintf(&b, "# %s\n\nModel: %s\n\n", oneLine(sess.Title, "Untitled session"), sess.Model)
		for _, m := range msgs {
			var blocks []llm.ContentBlock
			if json.Unmarshal(m.Content, &blocks) != nil {
				continue
			}
			who := "You"
			if m.Role == string(llm.RoleAssistant) {
				who = "Agent"
			}
			wrote := false
			for _, bl := range blocks {
				switch bl.Type {
				case llm.BlockText:
					if !wrote {
						fmt.Fprintf(&b, "## %s\n\n", who)
						wrote = true
					}
					b.WriteString(bl.Text + "\n\n")
				case llm.BlockToolUse:
					fmt.Fprintf(&b, "_Ran %s_\n\n", oneLine(bl.ToolName, "a tool"))
				}
			}
		}
		if err := x.text("sessions/"+id+".md", b.String()); err != nil {
			return err
		}
		x.counts["sessions"]++
	}
	return nil
}

func (x *exporter) library() error {
	items, err := x.s.Store.ListLibrary(x.ctx, x.user.ID, "")
	if err != nil {
		return err
	}
	if err := x.json("library/library.json", orEmptyList(items)); err != nil {
		return err
	}
	root, err := x.s.libraryDir(x.user.ID)
	if err != nil {
		return err
	}
	defer root.Close()
	for _, it := range items {
		if it.Kind != store.LibraryFile {
			continue
		}
		f, _, st, err := x.s.openLibraryFile(root, it)
		if err != nil {
			slog.Warn("export: library file", "item", it.ID, "err", err)
			continue
		}
		out, err := x.file("library/files/" + it.ID + "-" + safeName(it.Name, "file"))
		if err == nil {
			_, err = io.Copy(out, st)
		}
		f.Close()
		if err != nil {
			return err
		}
		x.counts["library_files"]++
	}
	return nil
}

func (x *exporter) skills() error {
	list, err := x.s.Store.ListSkills(x.ctx, x.user.ID, store.SkillsOwn)
	if err != nil {
		return err
	}
	for _, sk := range list {
		full, err := x.s.Store.GetSkill(x.ctx, sk.ID, true)
		if err != nil || full.UserID != x.user.ID {
			continue
		}
		base := "skills/" + safeName(full.Name, full.ID) + "-" + full.ID[:8] + "/"
		for p, body := range full.Files {
			clean, err := archive.CleanName(p)
			if err != nil {
				continue
			}
			if err := x.text(path.Join(base, clean), body); err != nil {
				return err
			}
		}
		x.counts["skills"]++
	}
	return nil
}

func (x *exporter) usage() error {
	rows, err := x.s.Store.UsageReport(x.ctx, store.UsageQuery{From: "0000-00-00", To: "9999-99-99", UserID: x.user.ID, By: "day"})
	if err != nil {
		return err
	}
	f, err := x.file("usage.csv")
	if err != nil {
		return err
	}
	cw := csv.NewWriter(f)
	_ = cw.Write([]string{"day", "model", "requests", "input_tokens", "output_tokens", "cache_read_tokens", "cache_write_tokens"})
	for _, r := range rows {
		_ = cw.Write([]string{r.Key, safeCell(r.Model), itoa(r.Requests), itoa(r.Input), itoa(r.Output), itoa(r.CacheRead), itoa(r.CacheWrite)})
	}
	cw.Flush()
	return cw.Error()
}

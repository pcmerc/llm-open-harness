package main

import (
	"archive/zip"
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"io/fs"
	"net/http"
	"net/url"
	"os"
	"os/signal"
	"path/filepath"
	"strings"
	"time"
)

// ---------- Chat ----------

// chatPart and chatView mirror the server's chat message view.
type chatPart struct {
	Type       string `json:"type"`
	Text       string `json:"text"`
	ToolID     string `json:"tool_id"`
	Name       string `json:"name"`
	URL        string `json:"url"`
	Content    string `json:"content"`
	Status     string `json:"status"`
	Detail     string `json:"detail"`
	ApprovalID string `json:"approval_id"`
}

type chatView struct {
	ID          string     `json:"id"`
	ParentID    string     `json:"parent_id"`
	Role        string     `json:"role"`
	Status      string     `json:"status"`
	Model       string     `json:"model"`
	Error       string     `json:"error"`
	Parts       []chatPart `json:"parts"`
	Attachments []struct {
		Name string `json:"name"`
	} `json:"attachments"`
}

type chatInfo struct {
	ID          string    `json:"id"`
	Title       string    `json:"title"`
	Model       string    `json:"model"`
	CurrentLeaf string    `json:"current_leaf"`
	Running     bool      `json:"running"`
	UpdatedAt   time.Time `json:"updated_at"`
}

type chatDetail struct {
	Chat     chatInfo   `json:"chat"`
	Messages []chatView `json:"messages"`
	Access   string     `json:"access"`
}

func chatPathOf(id, suffix string) string { return "/v1/chats/" + url.PathEscape(id) + suffix }

// stdinIsTerminal reports whether stdin is interactive (not a pipe or file).
func stdinIsTerminal() bool {
	fi, err := os.Stdin.Stat()
	return err == nil && fi.Mode()&os.ModeCharDevice != 0
}

// ask sends a message to a chat (a new one unless -chat is given) and
// streams the answer to stdout. Tool lines go to stderr.
func ask(cl *client, args []string) error {
	fs := flag.NewFlagSet("ask", flag.ExitOnError)
	chatID := fs.String("chat", "", "continue this chat (default: a new chat)")
	model := fs.String("model", "", "model alias")
	effort := fs.String("effort", "", "reasoning effort, for models that offer it")
	project := fs.String("project", "", "Chat project ID for a new chat")
	search := fs.Bool("search", false, "let the model search the web for this message")
	thinking := fs.Bool("thinking", false, "show the model's reasoning on stderr")
	var attach multi
	fs.Var(&attach, "attach", "attach a file (repeatable)")
	_ = fs.Parse(args)
	msg := strings.Join(fs.Args(), " ")
	fromStdin := false
	if msg == "-" || (msg == "" && !stdinIsTerminal()) {
		b, err := io.ReadAll(io.LimitReader(os.Stdin, 1<<20))
		if err != nil {
			return err
		}
		msg, fromStdin = string(b), true
	}
	if strings.TrimSpace(msg) == "" && len(attach) == 0 {
		return errors.New("usage: harness ask [-chat ID] [-model ALIAS] [-search] [-attach FILE]... MESSAGE (or - to read stdin)")
	}

	parent := ""
	if *chatID == "" {
		var c chatInfo
		body := map[string]any{"model": *model}
		if *project != "" {
			body["project_id"] = *project
		}
		if err := cl.do("POST", "/v1/chats", body, &c); err != nil {
			return err
		}
		*chatID = c.ID
		fmt.Fprintln(os.Stderr, "chat:", c.ID)
	} else {
		var d chatDetail
		if err := cl.do("GET", chatPathOf(*chatID, ""), nil, &d); err != nil {
			return err
		}
		if d.Chat.Running {
			return errors.New("an answer is still being written in this chat; wait, or run: harness chats stop " + *chatID)
		}
		for _, m := range d.Messages {
			if m.ID == d.Chat.CurrentLeaf && m.Role == "assistant" {
				parent = m.ID
			}
		}
	}

	var ids []string
	for _, f := range attach {
		id, err := uploadChatFile(cl, f)
		if err != nil {
			return err
		}
		ids = append(ids, id)
	}
	body := map[string]any{"text": msg, "parent_id": parent, "attachments": ids, "web_search": *search}
	if *model != "" {
		body["model"] = *model
	}
	if *effort != "" {
		body["effort"] = *effort
	}
	return streamChat(cl, *chatID, "/messages", body, *thinking, !fromStdin && stdinIsTerminal())
}

// uploadChatFile uploads a local file as a chat attachment.
func uploadChatFile(cl *client, local string) (string, error) {
	f, err := os.Open(local)
	if err != nil {
		return "", err
	}
	defer f.Close()
	name := filepath.Base(local)
	resp, err := cl.raw("POST", "/v1/chat/attachments?name="+url.QueryEscape(name), "application/octet-stream", f)
	if err != nil {
		return "", err
	}
	defer resp.Body.Close()
	var a struct {
		ID   string `json:"id"`
		Read string `json:"read"`
	}
	if err := json.NewDecoder(io.LimitReader(resp.Body, 1<<20)).Decode(&a); err != nil {
		return "", err
	}
	fmt.Fprintf(os.Stderr, "attached %s\n", safeTerm(name))
	return a.ID, nil
}

// streamChat posts body and renders the server-sent events of the answer.
// Ctrl-C stops the answer on the server.
func streamChat(cl *client, chatID, suffix string, body any, thinking, interactive bool) error {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt)
	defer stop()
	b, _ := json.Marshal(body)
	req, err := http.NewRequestWithContext(ctx, "POST", strings.TrimRight(cl.c.Server, "/")+chatPathOf(chatID, suffix), bytes.NewReader(b))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "text/event-stream")
	if cl.c.Token != "" {
		req.Header.Set("Authorization", "Bearer "+cl.c.Token)
	}
	resp, err := transferClient.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode != 200 {
		data, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
		var e struct{ Error string }
		if json.Unmarshal(data, &e) != nil || e.Error == "" {
			e.Error = strings.TrimSpace(string(data))
		}
		return fmt.Errorf("%d %s", resp.StatusCode, safeTerm(e.Error))
	}
	r := &chatRenderer{cl: cl, chatID: chatID, thinking: thinking, interactive: interactive, stdin: bufio.NewReader(os.Stdin), seen: map[string]string{}}
	sc := bufio.NewScanner(resp.Body)
	sc.Buffer(make([]byte, 1<<20), 16<<20)
	var typ string
	for sc.Scan() {
		line := sc.Text()
		switch {
		case strings.HasPrefix(line, "event: "):
			typ = line[7:]
		case strings.HasPrefix(line, "data: "):
			if err := r.event(typ, []byte(line[6:])); err != nil {
				return err
			}
		}
	}
	if ctx.Err() != nil {
		// Interrupted: stop the answer; what was written so far is kept.
		_ = cl.do("POST", chatPathOf(chatID, "/stop"), nil, nil)
		fmt.Fprintln(os.Stderr, "\nstopped")
		return nil
	}
	if r.printed {
		fmt.Println()
	}
	return sc.Err()
}

type chatRenderer struct {
	cl          *client
	chatID      string
	thinking    bool
	interactive bool
	stdin       *bufio.Reader
	printed     bool              // answer text was printed
	seen        map[string]string // tool id -> last status shown
}

func (r *chatRenderer) event(typ string, data []byte) error {
	const dim, red, reset = "\033[2m", "\033[31m", "\033[0m"
	switch typ {
	case "delta":
		var d struct {
			Text     *string `json:"text"`
			Thinking *string `json:"thinking"`
			Reset    bool    `json:"reset"`
		}
		_ = json.Unmarshal(data, &d)
		switch {
		case d.Reset:
			if r.printed {
				fmt.Printf("\n%s[the model started its answer again]%s\n", dim, reset)
			}
		case d.Thinking != nil:
			if r.thinking {
				fmt.Fprint(os.Stderr, dim+safeTerm(*d.Thinking)+reset)
			}
		case d.Text != nil:
			fmt.Print(safeTerm(*d.Text))
			r.printed = true
		}
	case "tool":
		var p chatPart
		_ = json.Unmarshal(data, &p)
		if r.seen[p.ToolID] == p.Status || p.Status == "running" {
			return nil
		}
		r.seen[p.ToolID] = p.Status
		if r.printed {
			fmt.Println()
			r.printed = false
		}
		if p.Status == "approval" {
			return r.approve(p)
		}
		color := dim
		if p.Status == "error" || p.Status == "blocked" {
			color = red
		}
		fmt.Fprintf(os.Stderr, "%s· %s%s\n", color, safeTerm(toolLine(p)), reset)
	case "done":
		var v chatView
		_ = json.Unmarshal(data, &v)
		if !r.printed {
			// Nothing streamed (an answer without deltas): print it whole.
			for _, p := range v.Parts {
				if p.Type == "text" {
					fmt.Print(safeTerm(p.Text))
					r.printed = true
				}
			}
		}
		if v.Status == "error" {
			return fmt.Errorf("the answer failed: %s", safeTerm(v.Error))
		}
	case "error":
		var d struct{ Error string }
		_ = json.Unmarshal(data, &d)
		return fmt.Errorf("%s", safeTerm(d.Error))
	}
	return nil
}

// approve asks about an MCP tool call waiting for the chat's owner.
func (r *chatRenderer) approve(p chatPart) error {
	const bold, reset = "\033[1m", "\033[0m"
	fmt.Fprintf(os.Stderr, "%s⚠ approval needed%s: %s %s\n", bold, reset, safeTerm(p.Name), safeTerm(trunc(p.Content, 2000)))
	if !r.interactive || p.ApprovalID == "" {
		fmt.Fprintln(os.Stderr, "  approve or deny it in the web UI; the answer waits")
		return nil
	}
	fmt.Fprint(os.Stderr, "  approve? [y/N] ")
	ans, _ := r.stdin.ReadString('\n')
	a := strings.ToLower(strings.TrimSpace(ans))
	ok := a == "y" || a == "yes"
	if err := r.cl.do("POST", chatPathOf(r.chatID, "/approvals/"+url.PathEscape(p.ApprovalID)), map[string]bool{"approve": ok}, nil); err != nil {
		fmt.Fprintln(os.Stderr, "  ", err)
	}
	return nil
}

// toolLine describes a finished tool call in one line.
func toolLine(p chatPart) string {
	what := p.Name
	switch {
	case p.Name == "web_fetch":
		what = "read " + p.URL
	case p.Name == "web_search":
		what = fmt.Sprintf("searched the web for %q", p.Content)
	case p.Name == "memory_save":
		what = fmt.Sprintf("saved to memory: %q", p.Content)
	case p.Name == "memory_delete":
		what = "removed a memory"
	case strings.HasPrefix(p.Name, "mcp__"):
		what = "used " + strings.TrimPrefix(p.Name, "mcp__") + " " + trunc(p.Content, 200)
	case p.Content != "":
		what += " " + p.Content
	}
	switch p.Status {
	case "error":
		what = "failed: " + what
	case "blocked":
		what = "blocked (allow the link in the web UI or send it): " + what
	}
	if p.Detail != "" {
		what += " — " + p.Detail
	}
	return what
}

// chats lists, shows, searches, shares and deletes chats.
func chats(cl *client, args []string) error {
	sub := "list"
	if len(args) > 0 && !strings.HasPrefix(args[0], "-") {
		sub, args = args[0], args[1:]
	}
	need := func(n int, use string) error {
		if len(args) != n {
			return errors.New("usage: harness chats " + use)
		}
		return nil
	}
	switch sub {
	case "list":
		fs := flag.NewFlagSet("chats", flag.ExitOnError)
		shared := fs.Bool("shared", false, "chats others shared with you")
		_ = fs.Parse(args)
		p := "/v1/chats?limit=200"
		if *shared {
			p += "&scope=shared"
		}
		var list []chatInfo
		if err := cl.do("GET", p, nil, &list); err != nil {
			return err
		}
		for _, c := range list {
			fmt.Printf("%s  %s  %-14s %s\n", c.ID, c.UpdatedAt.Local().Format("2006-01-02 15:04"), safeTerm(c.Model), safeTerm(c.Title))
		}
	case "show":
		if err := need(1, "show CHAT_ID"); err != nil {
			return err
		}
		return showChat(cl, args[0])
	case "delete":
		if err := need(1, "delete CHAT_ID"); err != nil {
			return err
		}
		return cl.do("DELETE", chatPathOf(args[0], ""), nil, nil)
	case "stop":
		if err := need(1, "stop CHAT_ID"); err != nil {
			return err
		}
		return cl.do("POST", chatPathOf(args[0], "/stop"), nil, nil)
	case "search":
		if len(args) == 0 {
			return errors.New("usage: harness chats search QUERY")
		}
		var res struct {
			Hits []struct {
				ID      string `json:"id"`
				ChatID  string `json:"chat_id"`
				Title   string `json:"title"`
				Snippet string `json:"snippet"`
			} `json:"hits"`
		}
		if err := cl.do("GET", "/v1/search?scope=chats&q="+url.QueryEscape(strings.Join(args, " ")), nil, &res); err != nil {
			return err
		}
		for _, h := range res.Hits {
			id := h.ChatID
			if id == "" {
				id = h.ID
			}
			fmt.Printf("%s  %s\n", id, safeTerm(h.Title))
			if h.Snippet != "" {
				fmt.Printf("    %s\n", safeTerm(strings.ReplaceAll(h.Snippet, "\n", " ")))
			}
		}
	case "shares":
		if err := need(1, "shares CHAT_ID"); err != nil {
			return err
		}
		var v any
		if err := cl.do("GET", chatPathOf(args[0], "/shares"), nil, &v); err != nil {
			return err
		}
		printJSON(v)
	case "share":
		if err := need(2, "share CHAT_ID EMAIL"); err != nil {
			return err
		}
		return cl.do("POST", chatPathOf(args[0], "/shares"), map[string]string{"email": args[1]}, nil)
	case "unshare":
		if err := need(2, "unshare CHAT_ID USER_ID"); err != nil {
			return err
		}
		return cl.do("DELETE", chatPathOf(args[0], "/shares/"+url.PathEscape(args[1])), nil, nil)
	default:
		return errors.New("usage: harness chats [list [-shared] | show ID | search QUERY | delete ID | stop ID | shares ID | share ID EMAIL | unshare ID USER_ID]")
	}
	return nil
}

// showChat prints the branch of a chat that is shown in the web UI.
func showChat(cl *client, id string) error {
	var d chatDetail
	if err := cl.do("GET", chatPathOf(id, ""), nil, &d); err != nil {
		return err
	}
	byID := map[string]chatView{}
	for _, m := range d.Messages {
		byID[m.ID] = m
	}
	var path []chatView
	for cur, n := d.Chat.CurrentLeaf, 0; cur != "" && n < 10000; n++ {
		m, ok := byID[cur]
		if !ok {
			break
		}
		path = append(path, m)
		cur = m.ParentID
	}
	fmt.Printf("# %s\n", safeTerm(d.Chat.Title))
	for i := len(path) - 1; i >= 0; i-- {
		m := path[i]
		who := "You"
		if m.Role == "assistant" {
			who = "Assistant"
			if m.Model != "" {
				who += " (" + safeTerm(m.Model) + ")"
			}
		}
		fmt.Printf("\n## %s\n\n", who)
		for _, a := range m.Attachments {
			fmt.Printf("[attached: %s]\n", safeTerm(a.Name))
		}
		for _, p := range m.Parts {
			switch p.Type {
			case "text":
				fmt.Println(safeTerm(p.Text))
			case "tool":
				fmt.Printf("> %s\n", safeTerm(toolLine(p)))
			}
		}
		if m.Status == "error" && m.Error != "" {
			fmt.Printf("[error: %s]\n", safeTerm(m.Error))
		}
	}
	return nil
}

// ---------- Skills ----------

type skillInfo struct {
	ID          string `json:"id"`
	Name        string `json:"name"`
	Description string `json:"description"`
	Enabled     bool   `json:"enabled"`
	Shared      bool   `json:"shared"`
	Mine        bool   `json:"mine"`
	Off         bool   `json:"off"`
	Owner       string `json:"owner"`
	FileCount   int    `json:"file_count"`
}

// maxSkillZip bounds a skill archive built from a local directory.
const maxSkillZip = 32 << 20

func skillsCmd(cl *client, args []string) error {
	sub := "list"
	if len(args) > 0 && !strings.HasPrefix(args[0], "-") {
		sub, args = args[0], args[1:]
	}
	path := func(id, suffix string) string { return "/v1/skills/" + url.PathEscape(id) + suffix }
	switch sub {
	case "list":
		fs := flag.NewFlagSet("skills", flag.ExitOnError)
		all := fs.Bool("all", false, "every user's skills (admin)")
		_ = fs.Parse(args)
		p := "/v1/skills"
		if *all {
			p += "?all=1"
		}
		var list []skillInfo
		if err := cl.do("GET", p, nil, &list); err != nil {
			return err
		}
		for _, s := range list {
			state := "on"
			if !s.Enabled || s.Off {
				state = "off"
			}
			who := "mine"
			if !s.Mine {
				who = "shared"
				if s.Owner != "" {
					who = s.Owner
				}
			} else if s.Shared {
				who = "mine, shared"
			}
			fmt.Printf("%s  %-3s %-24s %-14s %s\n", s.ID, state, safeTerm(s.Name), safeTerm(who), safeTerm(trunc(s.Description, 80)))
		}
	case "show":
		if len(args) != 1 {
			return errors.New("usage: harness skills show SKILL_ID")
		}
		var v any
		if err := cl.do("GET", path(args[0], ""), nil, &v); err != nil {
			return err
		}
		printJSON(v)
	case "import":
		fs := flag.NewFlagSet("skills import", flag.ExitOnError)
		replace := fs.Bool("replace", false, "replace your skill with the same name")
		_ = fs.Parse(args)
		if fs.NArg() != 1 {
			return errors.New("usage: harness skills import [-replace] SKILL.zip|DIR")
		}
		data, err := skillArchive(fs.Arg(0))
		if err != nil {
			return err
		}
		p := "/v1/skills/import"
		if *replace {
			p += "?replace=1"
		}
		resp, err := cl.raw("POST", p, "application/zip", bytes.NewReader(data))
		if err != nil {
			return err
		}
		defer resp.Body.Close()
		var res struct {
			Skill   skillInfo `json:"skill"`
			Skipped []string  `json:"skipped"`
		}
		if err := json.NewDecoder(io.LimitReader(resp.Body, 4<<20)).Decode(&res); err != nil {
			return err
		}
		fmt.Printf("imported %s (%s)\n", safeTerm(res.Skill.Name), res.Skill.ID)
		for _, f := range res.Skipped {
			fmt.Fprintf(os.Stderr, "skipped %s\n", safeTerm(f))
		}
	case "export":
		if len(args) < 1 || len(args) > 2 {
			return errors.New("usage: harness skills export SKILL_ID [FILE.zip]")
		}
		s, err := getSkillInfo(cl, args[0])
		if err != nil {
			return err
		}
		local := "skill.zip"
		if b := filepath.Base(s.Name); b != "." && b != ".." && b != string(filepath.Separator) && b != "" {
			local = b + ".zip"
		}
		if len(args) == 2 {
			local = args[1]
		}
		resp, err := cl.raw("GET", path(args[0], "/export"), "", nil)
		if err != nil {
			return err
		}
		defer resp.Body.Close()
		// O_EXCL: never overwrite, and never follow a symlink at the target.
		f, err := os.OpenFile(local, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o644)
		if err != nil {
			return fmt.Errorf("%w (refusing to overwrite)", err)
		}
		n, err := io.Copy(f, resp.Body)
		if cerr := f.Close(); err == nil {
			err = cerr
		}
		if err != nil {
			os.Remove(local)
			return err
		}
		fmt.Printf("exported %s (%d bytes)\n", local, n)
	case "enable", "disable":
		if len(args) != 1 {
			return fmt.Errorf("usage: harness skills %s SKILL_ID", sub)
		}
		s, err := getSkillInfo(cl, args[0])
		if err != nil {
			return err
		}
		on := sub == "enable"
		body := map[string]bool{"enabled": on}
		if !s.Mine {
			// A shared skill is turned off for the caller only.
			body = map[string]bool{"off": !on}
		}
		return cl.do("PATCH", path(args[0], ""), body, nil)
	case "delete":
		if len(args) != 1 {
			return errors.New("usage: harness skills delete SKILL_ID")
		}
		return cl.do("DELETE", path(args[0], ""), nil, nil)
	case "install-github":
		fs := flag.NewFlagSet("skills install-github", flag.ExitOnError)
		ref := fs.String("ref", "", "commit SHA, branch or tag")
		dir := fs.String("path", "", "folder in the repository to look in")
		share := fs.Bool("share", true, "share the installed skills with everyone")
		preview := fs.Bool("preview", false, "only list the skills found")
		var dirs multi
		fs.Var(&dirs, "skill", "install only this skill folder (repeatable)")
		_ = fs.Parse(args)
		if fs.NArg() != 1 {
			return errors.New("usage: harness skills install-github [-ref REF] [-path DIR] [-skill DIR]... [-share=false] [-preview] OWNER/REPO")
		}
		body := map[string]any{"repo": fs.Arg(0), "commit": *ref, "path": *dir, "dirs": dirs, "share": *share}
		endpoint := "/v1/admin/skills/github/install"
		if *preview {
			endpoint = "/v1/admin/skills/github/preview"
		}
		var v any
		if err := cl.do("POST", endpoint, body, &v); err != nil {
			return err
		}
		printJSON(v)
	default:
		return errors.New("usage: harness skills [list [-all] | show ID | import [-replace] ZIP|DIR | export ID [FILE] | enable ID | disable ID | delete ID | install-github REPO]")
	}
	return nil
}

func getSkillInfo(cl *client, id string) (skillInfo, error) {
	var v struct {
		Skill skillInfo `json:"skill"`
	}
	err := cl.do("GET", "/v1/skills/"+url.PathEscape(id), nil, &v)
	return v.Skill, err
}

// skillArchive reads a skill .zip, or zips a local skill directory (the
// folder holding SKILL.md). Symlinks and other special files are skipped,
// so nothing outside the directory is read.
func skillArchive(p string) ([]byte, error) {
	fi, err := os.Stat(p)
	if err != nil {
		return nil, err
	}
	if !fi.IsDir() {
		if fi.Size() > maxSkillZip {
			return nil, fmt.Errorf("%s is larger than %d MiB", p, maxSkillZip>>20)
		}
		return os.ReadFile(p)
	}
	if _, err := os.Stat(filepath.Join(p, "SKILL.md")); err != nil {
		return nil, fmt.Errorf("%s has no SKILL.md", p)
	}
	var buf bytes.Buffer
	zw := zip.NewWriter(&buf)
	root := filepath.Base(filepath.Clean(p))
	var total int64
	err = filepath.WalkDir(p, func(full string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		name := d.Name()
		if full != p && strings.HasPrefix(name, ".") {
			if d.IsDir() {
				return filepath.SkipDir
			}
			return nil
		}
		if !d.Type().IsRegular() {
			return nil
		}
		rel, err := filepath.Rel(p, full)
		if err != nil {
			return err
		}
		info, err := d.Info()
		if err != nil {
			return err
		}
		if total += info.Size(); total > maxSkillZip {
			return fmt.Errorf("%s is larger than %d MiB", p, maxSkillZip>>20)
		}
		w, err := zw.Create(root + "/" + filepath.ToSlash(rel))
		if err != nil {
			return err
		}
		f, err := os.Open(full)
		if err != nil {
			return err
		}
		defer f.Close()
		_, err = io.Copy(w, f)
		return err
	})
	if err != nil {
		return nil, err
	}
	if err := zw.Close(); err != nil {
		return nil, err
	}
	return buf.Bytes(), nil
}

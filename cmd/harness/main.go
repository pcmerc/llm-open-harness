// Command harness is the CLI client for harness-server.
package main

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"os/signal"
	"path/filepath"
	"strings"
	"time"

	"github.com/pcmerc/llm-open-harness/internal/version"
)

const usage = `harness — CLI for llm-open-harness

Auth:
  harness login [-server URL] [-provider NAME]   SSO login via browser (loopback redirect)
  harness login -code CODE                       finish SSO login with a one-time code
  harness login -api-key                         read an API key from stdin
  harness logout | whoami

Agent:
  harness models
  harness sessions [-all]
  harness new -model ALIAS [-title T] [-verify CMD]... [-auto-approve TOOL]... [-system TEXT] [-repo HOST:OWNER/NAME[@BRANCH]]
  harness chat SESSION_ID MESSAGE                send a message and stream progress (prompts for approvals)
  harness run -model ALIAS [-verify CMD]... MESSAGE   new session + chat
  harness watch SESSION_ID                       stream events
  harness cancel SESSION_ID
  harness approve|deny APPROVAL_ID [reason]
  harness history SESSION_ID

Git:
  harness git [hosts]                            list Git hosts and your connections
  harness git repos [-q TEXT] HOST               list repositories you can use
  harness git token HOST                         connect with an access token read from stdin
  harness git disconnect HOST                    forget (and revoke) your connection

Chat:
  harness ask [-chat ID] [-model ALIAS] [-effort E] [-search] [-attach FILE]... [-project ID] MESSAGE|-
                                                 ask in a new chat (or continue one) and stream the answer
  harness chats [list [-shared] | show ID | search QUERY | delete ID | stop ID | shares ID | share ID EMAIL | unshare ID USER_ID]

Skills:
  harness skills [list [-all] | show ID | import [-replace] ZIP|DIR | export ID [FILE] | enable ID | disable ID | delete ID]
  harness skills install-github [-ref REF] [-path DIR] [-skill DIR]... [-share=false] [-preview] OWNER/REPO   (admin)

Workspace files:
  harness files SESSION_ID [DIR]                 list a workspace directory
  harness upload SESSION_ID LOCAL [REMOTE]       upload a file, or a directory (as tar.gz)
  harness download SESSION_ID REMOTE [LOCAL]     download one file (never overwrites)
  harness download-all [-path DIR] SESSION_ID [LOCAL_DIR]   download the workspace into a new directory

Keys & admin:
  harness keys [create NAME [-ttl-days N] | revoke ID]
  harness users | harness user-add EMAIL ROLE | harness user-set ID [-role R] [-disabled true|false]
  harness user-delete ID | harness user-restore ID   disable now, delete after the grace period / undo
  harness audit
  harness usage [-from DAY] [-to DAY] [-by user|model|day|source] [-source chat|code|search] [-user ID] [-model ALIAS] [-csv]

Your data:
  harness export [FILE.zip]                      download everything you own (never overwrites)

Other:
  harness version                                print the CLI version

Env: HARNESS_SERVER, HARNESS_TOKEN override saved credentials.
`

type creds struct {
	Server string `json:"server"`
	Token  string `json:"token"`
}

func credsPath() string {
	dir, err := os.UserConfigDir()
	if err != nil {
		dir = "."
	}
	return filepath.Join(dir, "llm-open-harness", "credentials.json")
}

func loadCreds() creds {
	var c creds
	if b, err := os.ReadFile(credsPath()); err == nil {
		_ = json.Unmarshal(b, &c)
	}
	if v := os.Getenv("HARNESS_SERVER"); v != "" {
		c.Server = v
	}
	if v := os.Getenv("HARNESS_TOKEN"); v != "" {
		c.Token = v
	}
	if c.Server == "" {
		c.Server = "http://127.0.0.1:8080"
	}
	return c
}

func saveCreds(c creds) error {
	p := credsPath()
	if err := os.MkdirAll(filepath.Dir(p), 0o700); err != nil {
		return err
	}
	b, _ := json.MarshalIndent(c, "", "  ")
	return os.WriteFile(p, b, 0o600) // token file is readable only by the user
}

type client struct {
	c    creds
	http *http.Client
}

func (cl *client) do(method, path string, body, out any) error {
	var rd io.Reader
	if body != nil {
		b, err := json.Marshal(body)
		if err != nil {
			return err
		}
		rd = bytes.NewReader(b)
	}
	req, err := http.NewRequest(method, strings.TrimRight(cl.c.Server, "/")+path, rd)
	if err != nil {
		return err
	}
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	if cl.c.Token != "" {
		req.Header.Set("Authorization", "Bearer "+cl.c.Token)
	}
	resp, err := cl.http.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	data, _ := io.ReadAll(io.LimitReader(resp.Body, 64<<20))
	if resp.StatusCode >= 300 {
		var e struct{ Error string }
		_ = json.Unmarshal(data, &e)
		if e.Error == "" {
			e.Error = strings.TrimSpace(string(data))
		}
		return fmt.Errorf("%s %s: %d %s", method, path, resp.StatusCode, e.Error)
	}
	if out != nil && len(data) > 0 {
		return json.Unmarshal(data, out)
	}
	return nil
}

func printJSON(v any) {
	b, _ := json.MarshalIndent(v, "", "  ")
	fmt.Println(string(b))
}

type multi []string

func (m *multi) String() string     { return strings.Join(*m, ",") }
func (m *multi) Set(v string) error { *m = append(*m, v); return nil }

func main() {
	if len(os.Args) < 2 {
		fmt.Print(usage)
		os.Exit(2)
	}
	cl := &client{c: loadCreds(), http: &http.Client{Timeout: 60 * time.Second}}
	if err := dispatch(cl, os.Args[1], os.Args[2:]); err != nil {
		fmt.Fprintln(os.Stderr, "error:", err)
		os.Exit(1)
	}
}

func dispatch(cl *client, cmd string, args []string) error {
	switch cmd {
	case "login":
		return login(cl, args)
	case "logout":
		err := cl.do("POST", "/auth/logout", nil, nil)
		cl.c.Token = ""
		_ = saveCreds(cl.c)
		return err
	case "whoami":
		var v any
		if err := cl.do("GET", "/v1/me", nil, &v); err != nil {
			return err
		}
		printJSON(v)
	case "models":
		var v any
		if err := cl.do("GET", "/v1/models", nil, &v); err != nil {
			return err
		}
		printJSON(v)
	case "sessions":
		fs := flag.NewFlagSet(cmd, flag.ExitOnError)
		all := fs.Bool("all", false, "all users (admin)")
		_ = fs.Parse(args)
		var v []map[string]any
		q := ""
		if *all {
			q = "?all=true"
		}
		if err := cl.do("GET", "/v1/sessions"+q, nil, &v); err != nil {
			return err
		}
		for _, s := range v {
			fmt.Printf("%s  %-16v %-10v %v\n", s["id"], s["status"], s["model"], s["title"])
		}
	case "new":
		id, err := newSession(cl, args)
		if err != nil {
			return err
		}
		fmt.Println(id)
	case "run":
		fs := flag.NewFlagSet(cmd, flag.ExitOnError)
		model := fs.String("model", "", "model alias")
		var verify, auto multi
		fs.Var(&verify, "verify", "verification command (repeatable)")
		fs.Var(&auto, "auto-approve", "tool to auto-approve (repeatable)")
		_ = fs.Parse(args)
		msg := strings.Join(fs.Args(), " ")
		if msg == "" {
			return errors.New("message required")
		}
		var s struct{ ID string }
		if err := cl.do("POST", "/v1/sessions", map[string]any{"model": *model, "title": trunc(msg, 80),
			"config": map[string]any{"verify_commands": verify, "auto_approve": auto}}, &s); err != nil {
			return err
		}
		fmt.Fprintln(os.Stderr, "session:", s.ID)
		return chat(cl, s.ID, msg)
	case "chat":
		if len(args) < 2 {
			return errors.New("usage: harness chat SESSION_ID MESSAGE")
		}
		return chat(cl, args[0], strings.Join(args[1:], " "))
	case "watch":
		if len(args) != 1 {
			return errors.New("usage: harness watch SESSION_ID")
		}
		return stream(cl, args[0], 0, false)
	case "cancel":
		if len(args) != 1 {
			return errors.New("usage: harness cancel SESSION_ID")
		}
		return cl.do("POST", "/v1/sessions/"+url.PathEscape(args[0])+"/cancel", nil, nil)
	case "approve", "deny":
		if len(args) < 1 {
			return fmt.Errorf("usage: harness %s APPROVAL_ID [reason]", cmd)
		}
		return cl.do("POST", "/v1/approvals/"+url.PathEscape(args[0]), map[string]string{"decision": cmd, "reason": strings.Join(args[1:], " ")}, nil)
	case "history":
		if len(args) != 1 {
			return errors.New("usage: harness history SESSION_ID")
		}
		var v any
		if err := cl.do("GET", "/v1/sessions/"+url.PathEscape(args[0])+"/messages", nil, &v); err != nil {
			return err
		}
		printJSON(v)
	case "git":
		return gitCmd(cl, args)
	case "ask":
		return ask(cl, args)
	case "chats":
		return chats(cl, args)
	case "skills":
		return skillsCmd(cl, args)
	case "files":
		return listFiles(cl, args)
	case "upload":
		return upload(cl, args)
	case "download":
		return download(cl, args)
	case "download-all":
		return downloadAll(cl, args)
	case "keys":
		return keys(cl, args)
	case "users":
		var v any
		if err := cl.do("GET", "/v1/admin/users", nil, &v); err != nil {
			return err
		}
		printJSON(v)
	case "user-add":
		if len(args) != 2 {
			return errors.New("usage: harness user-add EMAIL ROLE")
		}
		var v any
		if err := cl.do("POST", "/v1/admin/users", map[string]string{"email": args[0], "role": args[1]}, &v); err != nil {
			return err
		}
		printJSON(v)
	case "user-set":
		if len(args) < 1 {
			return errors.New("usage: harness user-set ID [-role R] [-disabled true|false]")
		}
		fs := flag.NewFlagSet(cmd, flag.ExitOnError)
		role := fs.String("role", "", "")
		disabled := fs.String("disabled", "", "")
		_ = fs.Parse(args[1:])
		body := map[string]any{}
		if *role != "" {
			body["role"] = *role
		}
		if *disabled != "" {
			body["disabled"] = *disabled == "true"
		}
		var v any
		if err := cl.do("PATCH", "/v1/admin/users/"+url.PathEscape(args[0]), body, &v); err != nil {
			return err
		}
		printJSON(v)
	case "usage":
		return usageCmd(cl, args)
	case "export":
		return exportCmd(cl, args)
	case "user-delete":
		return userDeleteCmd(cl, args)
	case "user-restore":
		return userRestoreCmd(cl, args)
	case "audit":
		var v any
		if err := cl.do("GET", "/v1/admin/audit", nil, &v); err != nil {
			return err
		}
		printJSON(v)
	case "version", "--version":
		fmt.Println("harness", version.String())
		return nil
	case "help", "-h", "--help":
		fmt.Print(usage)
	default:
		return fmt.Errorf("unknown command %q", cmd)
	}
	return nil
}

func trunc(s string, n int) string {
	if len(s) <= n {
		return s
	}
	return s[:n]
}

func newSession(cl *client, args []string) (string, error) {
	fs := flag.NewFlagSet("new", flag.ExitOnError)
	model := fs.String("model", "", "model alias")
	title := fs.String("title", "", "title")
	system := fs.String("system", "", "extra system instructions")
	var verify, auto multi
	fs.Var(&verify, "verify", "verification command (repeatable)")
	fs.Var(&auto, "auto-approve", "tool to auto-approve (repeatable)")
	repo := fs.String("repo", "", "clone HOST:OWNER/NAME[@BRANCH] into the workspace")
	_ = fs.Parse(args)
	body := map[string]any{"model": *model, "title": *title,
		"config": map[string]any{"verify_commands": verify, "auto_approve": auto, "system_prompt": *system}}
	if *repo != "" {
		r, err := parseRepo(*repo)
		if err != nil {
			return "", err
		}
		body["repo"] = r
	}
	var s struct{ ID string }
	err := cl.do("POST", "/v1/sessions", body, &s)
	return s.ID, err
}

func keys(cl *client, args []string) error {
	if len(args) == 0 {
		var v any
		if err := cl.do("GET", "/v1/apikeys", nil, &v); err != nil {
			return err
		}
		printJSON(v)
		return nil
	}
	switch args[0] {
	case "create":
		fs := flag.NewFlagSet("create", flag.ExitOnError)
		ttl := fs.Int("ttl-days", 90, "")
		_ = fs.Parse(args[1:])
		if fs.NArg() != 1 {
			return errors.New("usage: harness keys create NAME [-ttl-days N]")
		}
		var v struct{ Key string }
		if err := cl.do("POST", "/v1/apikeys", map[string]any{"name": fs.Arg(0), "ttl_days": *ttl}, &v); err != nil {
			return err
		}
		fmt.Fprintln(os.Stderr, "Store this key now; it will not be shown again:")
		fmt.Println(v.Key)
	case "revoke":
		if len(args) != 2 {
			return errors.New("usage: harness keys revoke ID")
		}
		return cl.do("DELETE", "/v1/apikeys/"+url.PathEscape(args[1]), nil, nil)
	default:
		return errors.New("usage: harness keys [create NAME | revoke ID]")
	}
	return nil
}

func login(cl *client, args []string) error {
	fs := flag.NewFlagSet("login", flag.ExitOnError)
	server := fs.String("server", cl.c.Server, "server URL")
	provider := fs.String("provider", "", "identity provider name")
	code := fs.String("code", "", "one-time login code")
	apiKey := fs.Bool("api-key", false, "read API key from stdin")
	_ = fs.Parse(args)
	cl.c.Server = strings.TrimRight(*server, "/")
	if u, err := url.Parse(cl.c.Server); err != nil || (u.Scheme != "https" && !strings.HasPrefix(u.Host, "127.0.0.1") && !strings.HasPrefix(u.Host, "localhost")) {
		return errors.New("server must use https (http is allowed only for localhost)")
	}

	if *apiKey {
		fmt.Fprint(os.Stderr, "API key: ")
		line, err := bufio.NewReader(os.Stdin).ReadString('\n')
		if err != nil && line == "" {
			return err
		}
		cl.c.Token = strings.TrimSpace(line)
		if err := cl.do("GET", "/v1/me", nil, nil); err != nil {
			return err
		}
		return saveCreds(cl.c)
	}
	if *code != "" {
		return exchange(cl, *code)
	}

	var ps struct{ OIDC []string }
	if err := cl.do("GET", "/auth/providers", nil, &ps); err != nil {
		return err
	}
	if *provider == "" {
		if len(ps.OIDC) != 1 {
			return fmt.Errorf("choose -provider from %v", ps.OIDC)
		}
		*provider = ps.OIDC[0]
	}
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		return err
	}
	port := ln.Addr().(*net.TCPAddr).Port
	codes := make(chan string, 1)
	srv := &http.Server{ReadHeaderTimeout: 5 * time.Second, Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/callback" {
			http.NotFound(w, r)
			return
		}
		select {
		case codes <- r.URL.Query().Get("code"):
		default:
		}
		fmt.Fprintln(w, "Login complete. You can close this window.")
	})}
	go srv.Serve(ln)
	defer srv.Close()
	loginURL := fmt.Sprintf("%s/auth/oidc/%s/login?cli_port=%d", cl.c.Server, url.PathEscape(*provider), port)
	fmt.Fprintf(os.Stderr, "Open this URL in your browser to sign in:\n\n  %s\n\nWaiting...\n", loginURL)
	select {
	case c := <-codes:
		return exchange(cl, c)
	case <-time.After(5 * time.Minute):
		return errors.New("timed out waiting for login")
	}
}

func exchange(cl *client, code string) error {
	var v struct {
		Token     string    `json:"token"`
		ExpiresAt time.Time `json:"expires_at"`
	}
	if err := cl.do("POST", "/auth/exchange", map[string]string{"code": code}, &v); err != nil {
		return err
	}
	cl.c.Token = v.Token
	fmt.Fprintf(os.Stderr, "Logged in; session expires %s\n", v.ExpiresAt.Local().Format(time.RFC1123))
	return saveCreds(cl.c)
}

func chat(cl *client, sessionID, msg string) error {
	// Start streaming from the current end of the event log.
	var evs []struct{ Seq int64 }
	if err := cl.do("GET", "/v1/sessions/"+url.PathEscape(sessionID)+"/events?after=0", nil, &evs); err != nil {
		return err
	}
	var after int64
	for len(evs) > 0 {
		after = evs[len(evs)-1].Seq
		evs = nil
		if err := cl.do("GET", fmt.Sprintf("/v1/sessions/%s/events?after=%d", url.PathEscape(sessionID), after), nil, &evs); err != nil {
			return err
		}
	}
	if err := cl.do("POST", "/v1/sessions/"+url.PathEscape(sessionID)+"/messages", map[string]string{"text": msg}, nil); err != nil {
		return err
	}
	return stream(cl, sessionID, after, true)
}

// stream follows SSE events and renders them; with interactive it prompts for approvals.
func stream(cl *client, sessionID string, after int64, interactive bool) error {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt)
	defer stop()
	req, err := http.NewRequestWithContext(ctx, "GET", fmt.Sprintf("%s/v1/sessions/%s/events?after=%d", cl.c.Server, url.PathEscape(sessionID), after), nil)
	if err != nil {
		return err
	}
	req.Header.Set("Accept", "text/event-stream")
	req.Header.Set("Authorization", "Bearer "+cl.c.Token)
	resp, err := (&http.Client{}).Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode != 200 {
		b, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
		return fmt.Errorf("stream: %d %s", resp.StatusCode, b)
	}
	sc := bufio.NewScanner(resp.Body)
	sc.Buffer(make([]byte, 1<<20), 16<<20)
	stdin := bufio.NewReader(os.Stdin)
	var typ string
	for sc.Scan() {
		line := sc.Text()
		switch {
		case strings.HasPrefix(line, "event: "):
			typ = line[7:]
		case strings.HasPrefix(line, "data: "):
			var d map[string]any
			_ = json.Unmarshal([]byte(line[6:]), &d)
			if done := render(cl, typ, d, interactive, stdin); done {
				return nil
			}
		}
	}
	if ctx.Err() != nil {
		return nil
	}
	return sc.Err()
}

// streamedText is true while the current model call's text has been
// printed from assistant_delta events, so assistant_message doesn't repeat it.
var streamedText bool

// safeTerm strips control characters (ANSI escapes, OSC sequences, ...)
// from untrusted model and tool output before it reaches the terminal.
func safeTerm(s string) string {
	return strings.Map(func(r rune) rune {
		if r == '\n' || r == '\t' {
			return r
		}
		if r < 0x20 || r == 0x7f || (r >= 0x80 && r < 0xa0) {
			return -1
		}
		return r
	}, s)
}

func render(cl *client, typ string, d map[string]any, interactive bool, stdin *bufio.Reader) bool {
	const dim, bold, red, green, reset = "\033[2m", "\033[1m", "\033[31m", "\033[32m", "\033[0m"
	switch typ {
	case "assistant_delta":
		if d["reset"] == true {
			if streamedText {
				fmt.Printf("\n%s[stream interrupted; retrying]%s\n", dim, reset)
			}
			streamedText = false
			return false
		}
		fmt.Print(safeTerm(fmt.Sprint(d["text"])))
		streamedText = true
	case "assistant_message":
		if streamedText {
			fmt.Println()
			streamedText = false
			return false
		}
		if blocks, ok := d["content"].([]any); ok {
			for _, b := range blocks {
				m, _ := b.(map[string]any)
				if m["type"] == "text" {
					fmt.Printf("%s\n", safeTerm(fmt.Sprint(m["text"])))
				}
			}
		}
	case "tool_call":
		in, _ := json.Marshal(d["input"])
		fmt.Printf("%s→ %v %s%s\n", dim, safeTerm(fmt.Sprint(d["tool"])), safeTerm(trunc(string(in), 300)), reset)
	case "tool_result":
		color := dim
		if d["is_error"] == true {
			color = red
		}
		fmt.Printf("%s  %s%s\n", color, strings.ReplaceAll(safeTerm(trunc(fmt.Sprint(d["output"]), 800)), "\n", "\n  "), reset)
	case "approval_requested":
		in, _ := json.Marshal(d["input"])
		fmt.Printf("%s⚠ approval needed%s for %v: %s\n", bold, reset, safeTerm(fmt.Sprint(d["tool"])), safeTerm(trunc(string(in), 2000)))
		id := fmt.Sprint(d["approval_id"])
		if !interactive {
			fmt.Printf("  run: harness approve %s   |   harness deny %s\n", id, id)
			return false
		}
		fmt.Print("  approve? [y/N] ")
		ans, _ := stdin.ReadString('\n')
		dec := "deny"
		if a := strings.ToLower(strings.TrimSpace(ans)); a == "y" || a == "yes" {
			dec = "approve"
		}
		if err := cl.do("POST", "/v1/approvals/"+url.PathEscape(id), map[string]string{"decision": dec}, nil); err != nil {
			fmt.Fprintln(os.Stderr, "  ", err)
		}
	case "verification":
		if d["passed"] == true {
			fmt.Printf("%s✓ verify: %v%s\n", green, safeTerm(fmt.Sprint(d["command"])), reset)
		} else {
			fmt.Printf("%s✗ verify: %v (attempt %v)%s\n", red, safeTerm(fmt.Sprint(d["command"])), d["attempt"], reset)
		}
	case "context_compacted":
		fmt.Printf("%s[context compacted: %v messages summarized]%s\n", dim, d["messages_compacted"], reset)
	case "error":
		if streamedText {
			fmt.Println()
			streamedText = false
		}
		fmt.Printf("%serror: %v%s\n", red, safeTerm(fmt.Sprint(d["error"])), reset)
	case "run_finished":
		fmt.Printf("%s[run finished: %v]%s\n", dim, d["status"], reset)
		return interactive
	}
	return false
}

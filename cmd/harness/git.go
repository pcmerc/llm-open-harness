package main

import (
	"bufio"
	"errors"
	"flag"
	"fmt"
	"io"
	"net/url"
	"os"
	"strings"
	"text/tabwriter"
)

// parseRepo reads HOST:OWNER/NAME[@BRANCH], as used by `harness new -repo`.
func parseRepo(v string) (map[string]string, error) {
	host, rest, ok := strings.Cut(v, ":")
	if !ok || host == "" || rest == "" {
		return nil, errors.New("-repo must look like HOST:OWNER/NAME[@BRANCH]")
	}
	repo, branch, _ := strings.Cut(rest, "@")
	if !strings.Contains(repo, "/") {
		return nil, errors.New("-repo must look like HOST:OWNER/NAME[@BRANCH]")
	}
	m := map[string]string{"host": host, "repo": repo}
	if branch != "" {
		m["branch"] = branch
	}
	return m, nil
}

// gitCmd manages the signed-in user's Git host connections. The token for
// `git token` is read from stdin so it never lands in shell history.
func gitCmd(cl *client, args []string) error {
	sub := "hosts"
	if len(args) > 0 {
		sub, args = args[0], args[1:]
	}
	switch sub {
	case "hosts", "list":
		var v []struct {
			Name, Type, URL, Login, Kind string
			OAuth, Tokens, Connected     bool
		}
		if err := cl.do("GET", "/v1/git/hosts", nil, &v); err != nil {
			return err
		}
		w := tabwriter.NewWriter(os.Stdout, 0, 4, 2, ' ', 0)
		fmt.Fprintln(w, "HOST\tTYPE\tURL\tCONNECTED")
		for _, h := range v {
			c := "no"
			if h.Connected {
				c = h.Login + " (" + h.Kind + ")"
			}
			fmt.Fprintf(w, "%s\t%s\t%s\t%s\n", h.Name, h.Type, h.URL, c)
		}
		return w.Flush()
	case "repos":
		fs := flag.NewFlagSet("git repos", flag.ContinueOnError)
		q := fs.String("q", "", "filter by name")
		if err := fs.Parse(args); err != nil {
			return err
		}
		if fs.NArg() != 1 {
			return errors.New("usage: harness git repos [-q TEXT] HOST")
		}
		var v []struct {
			Name          string `json:"name"`
			DefaultBranch string `json:"default_branch"`
			Private       bool   `json:"private"`
		}
		p := "/v1/git/hosts/" + url.PathEscape(fs.Arg(0)) + "/repos"
		if *q != "" {
			p += "?q=" + url.QueryEscape(*q)
		}
		if err := cl.do("GET", p, nil, &v); err != nil {
			return err
		}
		for _, r := range v {
			fmt.Printf("%s\t%s\n", r.Name, r.DefaultBranch)
		}
	case "token":
		if len(args) != 1 {
			return errors.New("usage: harness git token HOST   (reads the token from stdin)")
		}
		fmt.Fprintln(os.Stderr, "Paste the access token and press Enter:")
		line, err := bufio.NewReader(io.LimitReader(os.Stdin, 4096)).ReadString('\n')
		if err != nil && line == "" {
			return err
		}
		tok := strings.TrimSpace(line)
		if tok == "" {
			return errors.New("no token given")
		}
		var v struct{ Login string }
		if err := cl.do("PUT", "/v1/git/hosts/"+url.PathEscape(args[0])+"/token", map[string]string{"token": tok}, &v); err != nil {
			return err
		}
		fmt.Println("connected as", v.Login)
	case "disconnect":
		if len(args) != 1 {
			return errors.New("usage: harness git disconnect HOST")
		}
		return cl.do("DELETE", "/v1/git/hosts/"+url.PathEscape(args[0]), nil, nil)
	default:
		return errors.New("usage: harness git [hosts | repos [-q TEXT] HOST | token HOST | disconnect HOST]   (OAuth sign-in is in the web UI)")
	}
	return nil
}

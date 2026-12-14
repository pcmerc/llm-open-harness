package tools

import (
	"context"
	"encoding/json"
	"net/netip"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"unicode/utf8"
)

func newEnv(t *testing.T) (*Env, string) {
	t.Helper()
	dir := t.TempDir()
	root, err := os.OpenRoot(dir)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { root.Close() })
	return &Env{Root: root, RootPath: dir, MaxOutput: 4096}, dir
}

func run(t *testing.T, tool Tool, env *Env, in string) (string, error) {
	t.Helper()
	return tool.Run(context.Background(), env, json.RawMessage(in))
}

func TestWriteReadEdit(t *testing.T) {
	env, _ := newEnv(t)
	if _, err := run(t, WriteFile{}, env, `{"path":"a/b.txt","content":"hello world\nhello again"}`); err != nil {
		t.Fatal(err)
	}
	out, err := run(t, ReadFile{}, env, `{"path":"a/b.txt"}`)
	if err != nil || !strings.Contains(out, "hello world") {
		t.Fatalf("read: %q %v", out, err)
	}
	if _, err := run(t, EditFile{}, env, `{"path":"a/b.txt","old_string":"hello","new_string":"bye"}`); err == nil {
		t.Fatal("expected ambiguity error")
	}
	if _, err := run(t, EditFile{}, env, `{"path":"a/b.txt","old_string":"hello world","new_string":"bye"}`); err != nil {
		t.Fatal(err)
	}
	out, _ = run(t, SearchFiles{}, env, `{"pattern":"^bye"}`)
	if !strings.Contains(out, "a/b.txt:1:bye") {
		t.Fatalf("search: %q", out)
	}
}

func TestPathEscapesBlocked(t *testing.T) {
	env, dir := newEnv(t)
	outside := filepath.Join(filepath.Dir(dir), "secret.txt")
	os.WriteFile(outside, []byte("TOPSECRET"), 0o600)
	t.Cleanup(func() { os.Remove(outside) })
	// Symlink inside the workspace pointing outside it.
	if err := os.Symlink(outside, filepath.Join(dir, "link")); err != nil {
		t.Fatal(err)
	}
	cases := []struct {
		tool Tool
		in   string
	}{
		{ReadFile{}, `{"path":"../secret.txt"}`},
		{ReadFile{}, `{"path":"/etc/passwd"}`},
		{ReadFile{}, `{"path":"a/../../secret.txt"}`},
		{ReadFile{}, `{"path":"link"}`},
		{WriteFile{}, `{"path":"link","content":"x"}`},
		{WriteFile{}, `{"path":"../evil","content":"x"}`},
	}
	for _, c := range cases {
		out, err := run(t, c.tool, env, c.in)
		if err == nil || strings.Contains(out, "TOPSECRET") {
			t.Errorf("%s %s: escape not blocked (out=%q)", c.tool.Spec().Name, c.in, out)
		}
	}
	if b, _ := os.ReadFile(outside); string(b) != "TOPSECRET" {
		t.Fatal("outside file was modified")
	}
}

func TestStrictInput(t *testing.T) {
	env, _ := newEnv(t)
	if _, err := run(t, ReadFile{}, env, `{"path":"x","evil":1}`); err == nil || !strings.Contains(err.Error(), "unknown field") {
		t.Fatalf("unknown fields must be rejected: %v", err)
	}
}

func TestPublicIP(t *testing.T) {
	for _, s := range []string{"127.0.0.1", "10.1.2.3", "169.254.169.254", "192.168.0.1", "::1", "fd00::1", "100.64.0.1", "0.0.0.0", "::ffff:127.0.0.1"} {
		if PublicIP(netip.MustParseAddr(s)) {
			t.Errorf("%s should not be public", s)
		}
	}
	for _, s := range []string{"8.8.8.8", "2606:4700::1111"} {
		if !PublicIP(netip.MustParseAddr(s)) {
			t.Errorf("%s should be public", s)
		}
	}
}

func TestHTTPFetchAllowlist(t *testing.T) {
	env, _ := newEnv(t)
	h := NewHTTPFetch([]string{"example.com", "*.example.org"})
	for _, u := range []string{"http://evil.com/", "file:///etc/passwd", "http://user:pw@example.com/", "http://example.com.evil.com/"} {
		if _, err := run(t, h, env, `{"url":"`+u+`"}`); err == nil {
			t.Errorf("%s should be refused", u)
		}
	}
	if !hostAllowed("api.example.org", h.AllowedHosts) || hostAllowed("example.org.evil.com", h.AllowedHosts) {
		t.Fatal("wildcard matching wrong")
	}
}

func TestTruncateUTF8(t *testing.T) {
	s := Truncate(strings.Repeat("é", 10), 5)
	if !strings.HasPrefix(s, "éé") || strings.Contains(s[:4], "\xc3\n") {
		t.Fatalf("bad truncation %q", s)
	}
}

func TestTruncateMiddle(t *testing.T) {
	s := strings.Repeat("a", 500) + strings.Repeat("é", 500) + strings.Repeat("z", 500)
	got := TruncateMiddle(s, 200)
	if !strings.HasPrefix(got, strings.Repeat("a", 80)) || !strings.HasSuffix(got, strings.Repeat("z", 120)) ||
		!strings.Contains(got, "bytes omitted") || !utf8.ValidString(got) {
		t.Fatalf("bad middle truncation %q", got)
	}
	if TruncateMiddle("short", 200) != "short" {
		t.Fatal("short string changed")
	}
	mixed := strings.Repeat("é", 300)
	if g := TruncateMiddle(mixed, 101); !utf8.ValidString(g) {
		t.Fatalf("invalid UTF-8 %q", g)
	}
}

func TestReadToolOutput(t *testing.T) {
	env := &Env{MaxOutput: 1 << 10, ToolOutput: func(_ context.Context, id string) (string, bool, error) {
		if id != "a" {
			return "", false, nil
		}
		return "one\ntwo\nthree", true, nil
	}}
	run := func(in string) (string, error) {
		return ReadToolOutput{}.Run(context.Background(), env, json.RawMessage(in))
	}
	if got, err := run(`{"id":"a"}`); err != nil || got != "[lines 1-3 of 3]\none\ntwo\nthree" {
		t.Fatalf("got %q %v", got, err)
	}
	if got, _ := run(`{"id":"a","offset":3,"limit":5}`); got != "[lines 3-3 of 3]\nthree" {
		t.Fatalf("got %q", got)
	}
	if got, _ := run(`{"id":"a","offset":9}`); got != "[the output has 3 lines]" {
		t.Fatalf("got %q", got)
	}
	if _, err := run(`{"id":"b"}`); err == nil {
		t.Fatal("unknown id accepted")
	}
	if _, err := run(`{"id":"a","path":"/etc/passwd"}`); err == nil {
		t.Fatal("unknown field accepted")
	}
	if _, err := (ReadToolOutput{}).Run(context.Background(), &Env{}, json.RawMessage(`{"id":"a"}`)); err == nil {
		t.Fatal("ran without a lookup")
	}
}

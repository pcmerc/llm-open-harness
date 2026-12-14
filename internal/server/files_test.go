package server

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"context"
	"io"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/pcmerc/llm-open-harness/internal/agent"
	"github.com/pcmerc/llm-open-harness/internal/llm"
	"github.com/pcmerc/llm-open-harness/internal/store"
)

// raw sends a request with a raw body and returns status, headers and body.
func (e *env) raw(t *testing.T, who, method, path string, body []byte) (int, http.Header, []byte) {
	t.Helper()
	var rd io.Reader
	if body != nil {
		rd = bytes.NewReader(body)
	}
	req, _ := http.NewRequest(method, e.srv.URL+path, rd)
	if who != "" {
		req.Header.Set("Authorization", "Bearer "+e.toks[who])
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	out, _ := io.ReadAll(resp.Body)
	return resp.StatusCode, resp.Header, out
}

func fileURL(sid, p string) string {
	return "/v1/sessions/" + sid + "/files/content?path=" + url.QueryEscape(p)
}

func newSession(t *testing.T, e *env, who string) (*store.Session, string) {
	t.Helper()
	var s store.Session
	if c := e.call(t, who, "POST", "/v1/sessions", map[string]any{"model": "fake"}, &s); c != 201 {
		t.Fatalf("create session: %d", c)
	}
	ws := filepath.Join(e.ws, s.ID)
	if err := os.MkdirAll(ws, 0o750); err != nil {
		t.Fatal(err)
	}
	return &s, ws
}

func TestFileUploadDownloadAndList(t *testing.T) {
	e := setup(t)
	s, ws := newSession(t, e, "alice")

	if c, _, b := e.raw(t, "alice", "PUT", fileURL(s.ID, "src/main.go"), []byte("package main\n")); c != 201 {
		t.Fatalf("upload: %d %s", c, b)
	}
	if b, _ := os.ReadFile(filepath.Join(ws, "src/main.go")); string(b) != "package main\n" {
		t.Fatalf("on disk: %q", b)
	}
	// Downloads are attachments that can never render as a page.
	_ = os.WriteFile(filepath.Join(ws, "evil.html"), []byte("<script>alert(1)</script>"), 0o644)
	c, h, b := e.raw(t, "alice", "GET", fileURL(s.ID, "evil.html"), nil)
	if c != 200 || string(b) != "<script>alert(1)</script>" {
		t.Fatalf("download: %d %s", c, b)
	}
	if h.Get("Content-Type") != "application/octet-stream" || !strings.HasPrefix(h.Get("Content-Disposition"), "attachment") ||
		!strings.Contains(h.Get("Content-Security-Policy"), "sandbox") || h.Get("X-Content-Type-Options") != "nosniff" {
		t.Fatalf("download headers: %v", h)
	}
	if !strings.Contains(h.Get("Content-Disposition"), `filename=evil.html`) {
		t.Fatalf("disposition: %s", h.Get("Content-Disposition"))
	}

	var list struct {
		Path    string      `json:"path"`
		Entries []fileEntry `json:"entries"`
	}
	if c := e.call(t, "alice", "GET", "/v1/sessions/"+s.ID+"/files", nil, &list); c != 200 {
		t.Fatalf("list: %d", c)
	}
	if len(list.Entries) != 2 || list.Entries[0].Name != "src" || list.Entries[0].Type != "dir" || list.Entries[1].Type != "file" {
		t.Fatalf("list = %+v", list.Entries)
	}
	if c := e.call(t, "alice", "GET", "/v1/sessions/"+s.ID+"/files?path=src", nil, &list); c != 200 || len(list.Entries) != 1 || list.Entries[0].Path != "src/main.go" {
		t.Fatalf("list src: %d %+v", c, list)
	}
	if c, _, _ := e.raw(t, "alice", "GET", fileURL(s.ID, "missing"), nil); c != 404 {
		t.Fatalf("missing file: %d", c)
	}
	if c, _, _ := e.raw(t, "alice", "GET", fileURL(s.ID, "src"), nil); c != 400 {
		t.Fatalf("directory download: %d", c)
	}

	// Audit trail.
	var audit []store.AuditEntry
	e.call(t, "admin", "GET", "/v1/admin/audit", nil, &audit)
	seen := map[string]bool{}
	for _, a := range audit {
		seen[a.Action] = true
	}
	if !seen["workspace.upload"] || !seen["workspace.download"] {
		t.Fatalf("audit actions: %v", seen)
	}
}

func TestFilePathConfinement(t *testing.T) {
	e := setup(t)
	s, ws := newSession(t, e, "alice")
	outsideDir := t.TempDir()
	secret := filepath.Join(outsideDir, "secret")
	_ = os.WriteFile(secret, []byte("top secret"), 0o644)
	_ = os.Symlink(secret, filepath.Join(ws, "link"))
	_ = os.Symlink(outsideDir, filepath.Join(ws, "dirlink"))

	for _, p := range []string{"../x", "a/../../x", "/etc/passwd", "..", `..\x`, "a\x00b"} {
		if c, _, b := e.raw(t, "alice", "GET", fileURL(s.ID, p), nil); c == 200 {
			t.Errorf("read %q: %d %s", p, c, b)
		}
		if c, _, _ := e.raw(t, "alice", "PUT", fileURL(s.ID, p), []byte("x")); c == 201 {
			t.Errorf("write %q accepted", p)
		}
		if c, _, _ := e.raw(t, "alice", "GET", "/v1/sessions/"+s.ID+"/files?path="+url.QueryEscape(p), nil); c == 200 {
			t.Errorf("list %q accepted", p)
		}
	}
	// Symlinks out of the workspace are not followed for reads or listings.
	for _, p := range []string{"link", "dirlink/secret"} {
		if c, _, b := e.raw(t, "alice", "GET", fileURL(s.ID, p), nil); c == 200 || bytes.Contains(b, []byte("top secret")) {
			t.Errorf("read through symlink %q: %d %s", p, c, b)
		}
	}
	if c, _, _ := e.raw(t, "alice", "GET", "/v1/sessions/"+s.ID+"/files?path=dirlink", nil); c == 200 {
		t.Error("listed through a directory symlink")
	}
	if c, _, b := e.raw(t, "alice", "GET", "/v1/sessions/"+s.ID+"/archive?path=dirlink", nil); c == 200 {
		t.Errorf("archived through a directory symlink: %s", b)
	}
	// ...nor for writes: an upload replaces the link, the target is untouched.
	if c, _, _ := e.raw(t, "alice", "PUT", fileURL(s.ID, "link"), []byte("new")); c != 201 {
		t.Fatalf("replace link: %d", c)
	}
	if b, _ := os.ReadFile(secret); string(b) != "top secret" {
		t.Fatalf("wrote through symlink: %q", b)
	}
	if c, _, _ := e.raw(t, "alice", "PUT", fileURL(s.ID, "dirlink/new"), []byte("x")); c == 201 {
		t.Fatal("wrote through a directory symlink")
	}
	if _, err := os.Stat(filepath.Join(outsideDir, "new")); err == nil {
		t.Fatal("file created outside the workspace")
	}
	// The whole-workspace archive skips the symlinks.
	c, _, b := e.raw(t, "alice", "GET", "/v1/sessions/"+s.ID+"/archive", nil)
	if c != 200 {
		t.Fatalf("archive: %d", c)
	}
	if names := tarNames(t, b); strings.Contains(strings.Join(names, ","), "dirlink") {
		t.Fatalf("archive followed a symlink: %v", names)
	}
}

func TestFileAccessControl(t *testing.T) {
	e := setup(t)
	s, ws := newSession(t, e, "alice")
	_ = os.WriteFile(filepath.Join(ws, "f"), []byte("alice's"), 0o644)
	for _, r := range []struct{ method, path string }{
		{"GET", "/v1/sessions/" + s.ID + "/files"},
		{"GET", fileURL(s.ID, "f")},
		{"PUT", fileURL(s.ID, "f")},
		{"GET", "/v1/sessions/" + s.ID + "/archive"},
		{"POST", "/v1/sessions/" + s.ID + "/archive"},
	} {
		if c, _, _ := e.raw(t, "bob", r.method, r.path, []byte("x")); c != 404 {
			t.Errorf("bob %s %s: %d", r.method, r.path, c)
		}
		if c, _, _ := e.raw(t, "", r.method, r.path, []byte("x")); c != 401 {
			t.Errorf("anonymous %s %s: %d", r.method, r.path, c)
		}
	}
	if c, _, b := e.raw(t, "admin", "GET", fileURL(s.ID, "f"), nil); c != 200 || string(b) != "alice's" {
		t.Fatalf("admin read: %d", c)
	}
	// A viewer owns no sessions and cannot write anyone's.
	if c, _, _ := e.raw(t, "viewer", "PUT", fileURL(s.ID, "f"), []byte("x")); c != 404 && c != 403 {
		t.Fatalf("viewer upload: %d", c)
	}
	if b, _ := os.ReadFile(filepath.Join(ws, "f")); string(b) != "alice's" {
		t.Fatal("file modified by an unauthorized user")
	}
}

func TestFileUploadLimitsAndRunConflict(t *testing.T) {
	e := setup(t)
	e.srvCfg.Server.MaxUploadBytes = 64
	s, ws := newSession(t, e, "alice")
	if c, _, _ := e.raw(t, "alice", "PUT", fileURL(s.ID, "big"), bytes.Repeat([]byte("x"), 65)); c != 413 {
		t.Fatalf("oversized upload: %d", c)
	}
	if _, err := os.Stat(filepath.Join(ws, "big")); err == nil {
		t.Fatal("partial upload left on disk")
	}
	if c, _, _ := e.raw(t, "alice", "PUT", fileURL(s.ID, "ok"), bytes.Repeat([]byte("x"), 64)); c != 201 {
		t.Fatalf("upload at the limit: %d", c)
	}
	// The general body limit still applies to other routes.
	if c := e.call(t, "alice", "POST", "/v1/sessions/"+s.ID+"/messages", map[string]string{"text": strings.Repeat("x", int(e.srvCfg.Server.MaxBodyBytes))}, nil); c != 413 && c != 400 {
		t.Fatalf("message body limit: %d", c)
	}

	// While a run holds the session, writes are refused but reads work.
	e.model.pause = make(chan struct{})
	e.model.steps = []llm.Message{llm.TextMessage(llm.RoleAssistant, "working on it")}
	if c := e.call(t, "alice", "POST", "/v1/sessions/"+s.ID+"/messages", map[string]string{"text": "go"}, nil); c != 202 {
		t.Fatalf("run: %d", c)
	}
	waitFor(t, e, s.ID, agent.EvAssistantDelta, 0)
	if c, _, _ := e.raw(t, "alice", "PUT", fileURL(s.ID, "ok"), []byte("x")); c != 409 {
		t.Fatalf("upload during run: %d", c)
	}
	if c, _, _ := e.raw(t, "alice", "POST", "/v1/sessions/"+s.ID+"/archive", gzTar(t, map[string]string{"a": "b"})); c != 409 {
		t.Fatalf("archive upload during run: %d", c)
	}
	if c, _, _ := e.raw(t, "alice", "GET", fileURL(s.ID, "ok"), nil); c != 200 {
		t.Fatalf("download during run: %d", c)
	}
	close(e.model.pause)
	waitFor(t, e, s.ID, agent.EvRunFinished, 0)
	deadline := time.Now().Add(5 * time.Second)
	for {
		c, _, _ := e.raw(t, "alice", "PUT", fileURL(s.ID, "ok"), []byte("after"))
		if c == 201 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("upload after run: %d", c)
		}
		time.Sleep(20 * time.Millisecond)
	}
	// An upload holds the lease, so a run cannot start during it.
	release, err := e.runner.Hold(context.Background(), s.ID)
	if err != nil {
		t.Fatal(err)
	}
	if c := e.call(t, "alice", "POST", "/v1/sessions/"+s.ID+"/messages", map[string]string{"text": "go"}, nil); c != 409 {
		t.Fatalf("run during upload: %d", c)
	}
	release()
}

func gzTar(t *testing.T, files map[string]string) []byte {
	t.Helper()
	var buf bytes.Buffer
	zw := gzip.NewWriter(&buf)
	tw := tar.NewWriter(zw)
	for name, body := range files {
		_ = tw.WriteHeader(&tar.Header{Name: name, Typeflag: tar.TypeReg, Mode: 0o644, Size: int64(len(body))})
		_, _ = tw.Write([]byte(body))
	}
	_ = tw.Close()
	_ = zw.Close()
	return buf.Bytes()
}

func tarNames(t *testing.T, gz []byte) []string {
	t.Helper()
	zr, err := gzip.NewReader(bytes.NewReader(gz))
	if err != nil {
		t.Fatal(err)
	}
	tr := tar.NewReader(zr)
	var names []string
	for {
		h, err := tr.Next()
		if err == io.EOF {
			return names
		}
		if err != nil {
			t.Fatal(err)
		}
		names = append(names, h.Name)
	}
}

func TestArchiveRoundTripAndHostileArchive(t *testing.T) {
	e := setup(t)
	s, ws := newSession(t, e, "alice")
	body := gzTar(t, map[string]string{"proj/a.txt": "A", "proj/sub/b.txt": "B"})
	if c, _, b := e.raw(t, "alice", "POST", "/v1/sessions/"+s.ID+"/archive?path=in", body); c != 201 {
		t.Fatalf("archive upload: %d %s", c, b)
	}
	if b, _ := os.ReadFile(filepath.Join(ws, "in/proj/sub/b.txt")); string(b) != "B" {
		t.Fatalf("extracted: %q", b)
	}
	c, h, b := e.raw(t, "alice", "GET", "/v1/sessions/"+s.ID+"/archive", nil)
	if c != 200 || h.Get("Content-Type") != "application/gzip" || !strings.HasPrefix(h.Get("Content-Disposition"), "attachment") {
		t.Fatalf("archive download: %d %v", c, h)
	}
	names := strings.Join(tarNames(t, b), ",")
	if !strings.Contains(names, "in/proj/a.txt") || !strings.Contains(names, "in/proj/sub/b.txt") {
		t.Fatalf("archive names: %s", names)
	}
	// Hostile archives are rejected and write nothing outside.
	for name, files := range map[string]map[string]string{"traversal": {"../../escape": "x"}, "absolute": {"/tmp/escape": "x"}} {
		if c, _, _ := e.raw(t, "alice", "POST", "/v1/sessions/"+s.ID+"/archive", gzTar(t, files)); c != 400 {
			t.Errorf("%s archive: %d", name, c)
		}
	}
	if _, err := os.Stat(filepath.Join(e.ws, "escape")); err == nil {
		t.Fatal("archive escaped the workspace")
	}
	if c, _, _ := e.raw(t, "alice", "POST", "/v1/sessions/"+s.ID+"/archive", []byte("not gzip")); c != 400 {
		t.Fatalf("garbage archive: %d", c)
	}
	if c, _, _ := e.raw(t, "alice", "POST", "/v1/sessions/"+s.ID+"/archive?path=../x", body); c != 400 {
		t.Fatalf("archive target outside: %d", c)
	}
}

func TestFileUploadNeedsCSRFWithCookies(t *testing.T) {
	e := setup(t)
	s, ws := newSession(t, e, "alice")
	b := login(t, e, "alice")
	put := func(hdr map[string]string) int {
		req, _ := http.NewRequest("PUT", e.srv.URL+fileURL(s.ID, "c.txt"), strings.NewReader("data"))
		for _, c := range b.cookies {
			req.AddCookie(c)
		}
		for k, v := range hdr {
			req.Header.Set(k, v)
		}
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		resp.Body.Close()
		return resp.StatusCode
	}
	if c := put(nil); c != 403 {
		t.Fatalf("cookie upload without CSRF token: %d", c)
	}
	if c := put(map[string]string{"Sec-Fetch-Site": "cross-site", "X-CSRF-Token": b.cookies["olh_csrf"].Value}); c != 403 {
		t.Fatalf("cross-site upload: %d", c)
	}
	if _, err := os.Stat(filepath.Join(ws, "c.txt")); err == nil {
		t.Fatal("CSRF upload was written")
	}
	if c := put(b.csrf()); c != 201 {
		t.Fatalf("same-site upload with token: %d", c)
	}
}

// login returns a cookie session for who.
func login(t *testing.T, e *env, who string) *browser {
	t.Helper()
	b := &browser{t: t, base: e.srv.URL, cookies: map[string]*http.Cookie{}}
	if resp, _ := b.do("POST", "/auth/web/login", map[string]string{"api_key": e.toks[who]}, nil); resp.StatusCode != 200 {
		t.Fatalf("login: %d", resp.StatusCode)
	}
	return b
}

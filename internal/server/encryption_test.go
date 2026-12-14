package server

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/pcmerc/llm-open-harness/internal/seal"
	"github.com/pcmerc/llm-open-harness/internal/store"
)

func testKeys(t *testing.T, cur byte, prev ...byte) *seal.Keyring {
	t.Helper()
	var p [][]byte
	for _, b := range prev {
		p = append(p, bytes.Repeat([]byte{b}, 32))
	}
	k, err := seal.New(bytes.Repeat([]byte{cur}, 32), p...)
	if err != nil {
		t.Fatal(err)
	}
	return k
}

func diskHas(t *testing.T, dir string, needle []byte) bool {
	t.Helper()
	found := false
	_ = filepath.WalkDir(dir, func(p string, d os.DirEntry, err error) error {
		if err == nil && !d.IsDir() {
			b, _ := os.ReadFile(p)
			found = found || bytes.Contains(b, needle)
		}
		return nil
	})
	return found
}

func TestEncryptedLibraryFiles(t *testing.T) {
	e := setup(t)
	upload := func(name string, body []byte) store.LibraryItem {
		t.Helper()
		c, _, out := e.raw(t, "alice", "PUT", "/v1/library/files?name="+name, body)
		if c != 201 {
			t.Fatalf("upload %s: %d %s", name, c, out)
		}
		var it store.LibraryItem
		_ = json.Unmarshal(out, &it)
		return it
	}
	download := func(id string) (int, []byte) {
		c, _, b := e.raw(t, "alice", "GET", "/v1/library/"+id+"/content", nil)
		return c, b
	}

	legacyBody := []byte("LEGACY-PLAINTEXT-FILE")
	legacy := upload("legacy.txt", legacyBody)

	e.st.Keys = testKeys(t, 1)
	marker := []byte("SECRET-LIBRARY-MARKER")
	big := bytes.Repeat([]byte("0123456789abcdef"), 12000) // ~190 KiB: several chunks
	copy(big[70000:], marker)
	it := upload("big.bin", big)
	if it.Size != int64(len(big)) {
		t.Fatalf("size %d", it.Size)
	}
	if diskHas(t, e.srvCfg.Library.Root, marker) {
		t.Fatal("library file stored in clear")
	}
	if c, b := download(it.ID); c != 200 || !bytes.Equal(b, big) {
		t.Fatalf("download: %d %d bytes", c, len(b))
	}
	if c, b := download(legacy.ID); c != 200 || !bytes.Equal(b, legacyBody) {
		t.Fatalf("legacy download: %d", c)
	}

	// Range requests read across chunks of the sealed file.
	req, _ := http.NewRequest("GET", e.srv.URL+"/v1/library/"+it.ID+"/content", nil)
	req.Header.Set("Authorization", "Bearer "+e.toks["alice"])
	req.Header.Set("Range", fmt.Sprintf("bytes=%d-%d", 70000, 70000+len(marker)-1))
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	var part bytes.Buffer
	_, _ = part.ReadFrom(resp.Body)
	resp.Body.Close()
	if resp.StatusCode != 206 || !bytes.Equal(part.Bytes(), marker) {
		t.Fatalf("range: %d %q", resp.StatusCode, part.Bytes())
	}

	// Copy into a session decrypts into the workspace.
	s, ws := newSession(t, e, "alice")
	if c := e.call(t, "alice", "POST", "/v1/library/"+it.ID+"/copy-to-session", map[string]any{"session_id": s.ID, "path": "in.bin"}, nil); c != 201 {
		t.Fatalf("copy: %d", c)
	}
	if b, _ := os.ReadFile(filepath.Join(ws, "in.bin")); !bytes.Equal(b, big) {
		t.Fatal("copied file differs")
	}

	// The plaintext limit applies, not the sealed size.
	e.srvCfg.Library.MaxFileBytes = 10
	if c, _, _ := e.raw(t, "alice", "PUT", "/v1/library/files?name=ok.bin", []byte("0123456789")); c != 201 {
		t.Fatalf("at limit: %d", c)
	}
	if c, _, _ := e.raw(t, "alice", "PUT", "/v1/library/files?name=big2.bin", []byte("0123456789x")); c != 413 {
		t.Fatalf("over limit: %d", c)
	}
	e.srvCfg.Library.MaxFileBytes = 1 << 20

	// A tampered file is refused, never served.
	path := filepath.Join(e.srvCfg.Library.Root, it.UserID, it.ID)
	raw, _ := os.ReadFile(path)
	bad := append([]byte{}, raw...)
	bad[len(bad)/2] ^= 1
	_ = os.WriteFile(path, bad, 0o600)
	if c, b := download(it.ID); c != 500 || bytes.Contains(b, marker) {
		t.Fatalf("tampered download: %d", c)
	}
	// Another user's sealed file put in place of this one fails too.
	other := upload("other.bin", []byte("other"))
	otherRaw, _ := os.ReadFile(filepath.Join(e.srvCfg.Library.Root, other.UserID, other.ID))
	_ = os.WriteFile(path, otherRaw, 0o600)
	if c, _ := download(it.ID); c != 500 {
		t.Fatalf("swapped file: %d", c)
	}
	_ = os.WriteFile(path, raw, 0o600)

	// Rotation: reencrypt seals the legacy file and moves all to key 2.
	e.st.Keys = testKeys(t, 2, 1)
	st, err := ReencryptLibrary(context.Background(), e.srvCfg.Library.Root, e.st.Keys)
	if err != nil || st.Rewritten != st.Files || st.Files < 4 || st.Skipped != 0 {
		t.Fatalf("reencrypt: %+v %v", st, err)
	}
	if diskHas(t, e.srvCfg.Library.Root, legacyBody) {
		t.Fatal("legacy file still in clear")
	}
	if st, _ := ReencryptLibrary(context.Background(), e.srvCfg.Library.Root, e.st.Keys); st.Rewritten != 0 {
		t.Fatalf("second run rewrote %d", st.Rewritten)
	}
	if ents, _ := filepath.Glob(filepath.Join(e.srvCfg.Library.Root, it.UserID, ".upload-*")); len(ents) != 0 {
		t.Fatalf("temp files left: %v", ents)
	}
	if _, err := e.st.Reencrypt(context.Background(), nil); err != nil {
		t.Fatal(err)
	}
	e.st.Keys = testKeys(t, 2)
	for id, want := range map[string][]byte{it.ID: big, legacy.ID: legacyBody} {
		if c, b := download(id); c != 200 || !bytes.Equal(b, want) {
			t.Fatalf("after rotation %s: %d", id, c)
		}
	}
}

func TestEncryptedEntitiesAPI(t *testing.T) {
	e := setup(t)
	e.st.Keys = testKeys(t, 1)
	var p store.Project
	if c := e.call(t, "alice", "POST", "/v1/projects", map[string]any{"name": "Apollo plan", "instructions": "be brief"}, &p); c != 201 {
		t.Fatalf("create project: %d", c)
	}
	var s store.Session
	if c := e.call(t, "alice", "POST", "/v1/sessions", map[string]any{"model": "fake", "title": "Moon landing notes"}, &s); c != 201 {
		t.Fatalf("create session: %d", c)
	}
	var got struct {
		Project  store.Project    `json:"project"`
		Sessions []*store.Session `json:"sessions"`
	}
	if c := e.call(t, "alice", "GET", "/v1/projects/"+p.ID, nil, &got); c != 200 || got.Project.Name != "Apollo plan" || got.Project.Instructions != "be brief" {
		t.Fatalf("project: %d %+v", c, got)
	}
	var res struct {
		Hits []store.SearchHit `json:"hits"`
	}
	if c := e.call(t, "alice", "GET", "/v1/search?q=moon", nil, &res); c != 200 || len(res.Hits) != 1 || res.Hits[0].Title != "Moon landing notes" {
		t.Fatalf("search: %d %+v", c, res)
	}
	if c := e.call(t, "alice", "GET", "/v1/search?q=apollo", nil, &res); c != 200 || len(res.Hits) != 1 || res.Hits[0].Kind != "project" {
		t.Fatalf("search project: %d %+v", c, res)
	}
	// Bob's search can't see Alice's decrypted titles.
	if c := e.call(t, "bob", "GET", "/v1/search?q=moon", nil, &res); c != 200 || len(res.Hits) != 0 {
		t.Fatalf("bob search: %d %+v", c, res)
	}
	var audit []store.AuditEntry
	if c := e.call(t, "admin", "GET", "/v1/admin/audit", nil, &audit); c != 200 || !strings.Contains(fmt.Sprint(string(audit[len(audit)-1].Detail), audit), "Apollo plan") {
		t.Fatalf("audit details unreadable for admins: %d", c)
	}
}

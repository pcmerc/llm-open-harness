package backup

import (
	"bytes"
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/xml"
	"fmt"
	"io"
	mrand "math/rand/v2"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/pcmerc/llm-open-harness/internal/config"
	"github.com/pcmerc/llm-open-harness/internal/seal"
	"github.com/pcmerc/llm-open-harness/internal/store"
)

// AWS's published Signature Version 4 examples for S3.
func TestSigV4Vectors(t *testing.T) {
	s := &S3{Region: "us-east-1", access: "AKIAIOSFODNN7EXAMPLE", secret: "wJalrXUtnFEMI/K7MDENG/bPxRfiCYEXAMPLEKEY"}
	at := time.Date(2013, 5, 24, 0, 0, 0, 0, time.UTC)
	empty := "e3b0c44298fc1c149afbf4c8996fb92427ae41e4649b934ca495991b7852b855"
	sig := func(r *http.Request) string {
		return regexp.MustCompile(`Signature=([0-9a-f]+)`).FindStringSubmatch(r.Header.Get("Authorization"))[1]
	}

	get, _ := http.NewRequest("GET", "https://examplebucket.s3.amazonaws.com/test.txt", nil)
	get.Header.Set("Range", "bytes=0-9")
	s.sign(get, empty, at)
	if got := sig(get); got != "f0e8bdb87c964420e857bd35b5d6ed310bd44f0170aba48dd91039c6036bdb41" {
		t.Fatalf("GET object signature %s", got)
	}

	list, _ := http.NewRequest("GET", "https://examplebucket.s3.amazonaws.com/?"+canonicalQuery(url.Values{"prefix": {"J"}, "max-keys": {"2"}}), nil)
	s.sign(list, empty, at)
	if got := sig(list); got != "34b48302e7b5fa45bde8084f4b7868a86f0a534bc59db6670ed5711ef69dc6f7" {
		t.Fatalf("list signature %s", got)
	}
}

// freshDSN returns a new, empty database for driver, or "" if that
// database isn't available to the tests.
func freshDSN(t *testing.T, driver string) string {
	t.Helper()
	if driver == "sqlite" {
		return "file:" + filepath.Join(t.TempDir(), "db-"+store.NewID()[:6]+".db")
	}
	base := os.Getenv(map[string]string{"postgres": "HARNESS_TEST_POSTGRES_DSN", "mysql": "HARNESS_TEST_MYSQL_DSN"}[driver])
	if base == "" {
		return ""
	}
	name := "bk_" + store.NewID()[:10]
	drv := map[string]string{"postgres": "pgx", "mysql": "mysql"}[driver]
	admin, err := sql.Open(drv, base)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := admin.Exec("CREATE DATABASE " + name); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		admin.Exec("DROP DATABASE " + name)
		admin.Close()
	})
	return strings.Replace(base, "/harness", "/"+name, 1)
}

type fixture struct {
	keys, dataKeys *seal.Keyring
	pepper         []byte
	lib, ws        string
}

func newFixture(t *testing.T) *fixture {
	bk, _ := seal.New(bytes.Repeat([]byte{7}, 32))
	dk, _ := seal.New(bytes.Repeat([]byte{9}, 32))
	f := &fixture{keys: bk, dataKeys: dk, pepper: []byte("pepper-0123456789abcdef0123456789"), lib: t.TempDir(), ws: t.TempDir()}
	write := func(p, s string, mode os.FileMode) {
		os.MkdirAll(filepath.Dir(p), 0o750)
		if err := os.WriteFile(p, []byte(s), mode); err != nil {
			t.Fatal(err)
		}
		os.Chmod(p, mode)
	}
	write(filepath.Join(f.lib, "u1", "a.bin"), "library file", 0o600)
	write(filepath.Join(f.ws, ".baselines", "s1", "base"), "baseline", 0o600)
	write(filepath.Join(f.ws, "s1", "src", "main.go"), "package main", 0o644)
	write(filepath.Join(f.ws, "s1", "run.sh"), "#!/bin/sh", 0o4755) // setuid is dropped
	write(filepath.Join(f.ws, ".skill-runs", "x"), "not backed up", 0o600)
	os.MkdirAll(filepath.Join(f.ws, "s1", "empty"), 0o750)
	os.Symlink("src/main.go", filepath.Join(f.ws, "s1", "link"))
	os.Symlink("/etc/passwd", filepath.Join(f.lib, "u1", "evil")) // the library holds no links
	return f
}

func (f *fixture) source(t *testing.T, driver, dsn string) *store.Store {
	ctx := context.Background()
	st, err := store.Open(ctx, driver, dsn)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { st.Close() })
	st.Keys, st.AuditKey = f.dataKeys, store.AuditChainKey(f.pepper)
	u := &store.User{Email: "a@example.com", Role: "admin"}
	if err := st.CreateUser(ctx, u); err != nil {
		t.Fatal(err)
	}
	if err := st.CreateProject(ctx, &store.Project{UserID: u.ID, Name: "Apollo", Instructions: "secret plan"}); err != nil {
		t.Fatal(err)
	}
	for i := range 5 {
		if err := st.Audit(ctx, u.ID, "test.event", "t", "1.2.3.4", map[string]any{"n": i}); err != nil {
			t.Fatal(err)
		}
	}
	return st
}

func (f *fixture) service(st *store.Store, target Target) *Service {
	return &Service{Store: st, Keys: f.keys, Target: target, DataKeys: f.dataKeys, PepperCheck: PepperCheck(f.pepper),
		LibraryRoot: f.lib, WorkspaceRoot: f.ws, IncludeWorkspaces: true}
}

func TestRoundTrip(t *testing.T) {
	ctx := context.Background()
	drivers := []string{"sqlite"}
	for _, d := range []string{"postgres", "mysql"} {
		if os.Getenv(map[string]string{"postgres": "HARNESS_TEST_POSTGRES_DSN", "mysql": "HARNESS_TEST_MYSQL_DSN"}[d]) != "" {
			drivers = append(drivers, d)
		}
	}
	for _, from := range drivers {
		for _, to := range drivers {
			t.Run(from+"_to_"+to, func(t *testing.T) {
				f := newFixture(t)
				src := f.source(t, from, freshDSN(t, from))
				svc := f.service(src, &Dir{Path: t.TempDir()})
				res, err := svc.Create(ctx, svc.NewName())
				if err != nil {
					t.Fatal(err)
				}
				if res.Manifest.Tables["users"] != 1 || res.Manifest.Tables["audit_log"] != 5 || res.Manifest.Files["library"] != 1 ||
					res.Manifest.Files["baselines"] != 1 || res.Manifest.Files["workspaces"] != 2 {
					t.Fatalf("manifest: %+v", res.Manifest)
				}
				file, err := svc.Target.Open(ctx, res.Name)
				if err != nil {
					t.Fatal(err)
				}
				defer file.Close()
				// The stored file is encrypted: nothing readable leaks.
				raw, _ := os.ReadFile(filepath.Join(svc.Target.(*Dir).Path, res.Name))
				if bytes.Contains(raw, []byte("library file")) || bytes.Contains(raw, []byte("a@example.com")) {
					t.Fatal("backup is not encrypted")
				}

				lib, ws := filepath.Join(t.TempDir(), "lib"), filepath.Join(t.TempDir(), "ws")
				o := RestoreOptions{Driver: to, DSN: freshDSN(t, to), LibraryRoot: lib, WorkspaceRoot: ws, DataKeys: f.dataKeys, PepperCheck: PepperCheck(f.pepper)}
				r, err := Restore(ctx, f.keys, file, o)
				if err != nil {
					t.Fatal(err)
				}
				defer r.Store.Close()
				r.Store.Keys, r.Store.AuditKey = f.dataKeys, store.AuditChainKey(f.pepper)
				ps, err := r.Store.ListProjects(ctx, "")
				if err != nil || len(ps) != 1 || ps[0].Instructions != "secret plan" {
					t.Fatalf("projects: %v %+v", err, ps)
				}
				v, err := r.Store.VerifyAudit(ctx)
				if err != nil || !v.OK || v.Checked != 5 {
					t.Fatalf("audit chain after restore: %v %+v", err, v)
				}
				if err := r.Store.Audit(ctx, "", "backup.restored", res.Name, "", nil); err != nil {
					t.Fatal(err)
				}
				if v, _ := r.Store.VerifyAudit(ctx); !v.OK || v.LastSeq != 6 {
					t.Fatalf("chain continues: %+v", v)
				}
				for p, want := range map[string]string{
					filepath.Join(lib, "u1", "a.bin"):             "library file",
					filepath.Join(ws, ".baselines", "s1", "base"): "baseline",
					filepath.Join(ws, "s1", "src", "main.go"):     "package main",
					filepath.Join(ws, "s1", "link"):               "package main",
				} {
					if b, err := os.ReadFile(p); err != nil || string(b) != want {
						t.Fatalf("%s: %q %v", p, b, err)
					}
				}
				if info, err := os.Stat(filepath.Join(ws, "s1", "run.sh")); err != nil || info.Mode()&os.ModeSetuid != 0 || info.Mode().Perm() != 0o755 {
					t.Fatalf("run.sh mode: %v %v", info.Mode(), err)
				}
				for _, p := range []string{filepath.Join(ws, ".skill-runs"), filepath.Join(lib, "u1", "evil")} {
					if _, err := os.Lstat(p); err == nil {
						t.Fatalf("%s restored", p)
					}
				}
				if _, err := os.Stat(filepath.Join(ws, "s1", "empty")); err != nil {
					t.Fatal("empty directory not restored")
				}
			})
		}
	}
}

func TestRestoreRefusals(t *testing.T) {
	ctx := context.Background()
	f := newFixture(t)
	src := f.source(t, "sqlite", freshDSN(t, "sqlite"))
	svc := f.service(src, &Dir{Path: t.TempDir()})
	res, err := svc.Create(ctx, svc.NewName())
	if err != nil {
		t.Fatal(err)
	}
	open := func() File {
		file, err := svc.Target.Open(ctx, res.Name)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { file.Close() })
		return file
	}
	opts := func() RestoreOptions {
		return RestoreOptions{Driver: "sqlite", DSN: freshDSN(t, "sqlite"), LibraryRoot: filepath.Join(t.TempDir(), "l"),
			WorkspaceRoot: filepath.Join(t.TempDir(), "w"), DataKeys: f.dataKeys, PepperCheck: PepperCheck(f.pepper)}
	}
	expect := func(name string, keys *seal.Keyring, o RestoreOptions, want string) {
		t.Helper()
		_, err := Restore(ctx, keys, open(), o)
		if err == nil || !strings.Contains(err.Error(), want) {
			t.Fatalf("%s: %v", name, err)
		}
	}
	other, _ := seal.New(bytes.Repeat([]byte{8}, 32))
	expect("backup key", other, opts(), "another backup key")
	o := opts()
	o.DataKeys = other
	expect("data key", f.keys, o, "which this server doesn't hold")
	o = opts()
	o.PepperCheck = PepperCheck([]byte("another pepper 0123456789abcdef0123"))
	expect("pepper", f.keys, o, "another token pepper")
	o = opts()
	os.MkdirAll(o.WorkspaceRoot, 0o750)
	os.WriteFile(filepath.Join(o.WorkspaceRoot, "x"), nil, 0o600)
	expect("non-empty dir", f.keys, o, "already holds files")
	o = opts()
	used, _ := store.Open(ctx, "sqlite", o.DSN)
	used.Close()
	expect("non-empty db", f.keys, o, "isn't empty")

	// A changed byte fails authentication.
	p := filepath.Join(svc.Target.(*Dir).Path, res.Name)
	b, _ := os.ReadFile(p)
	b[len(b)/2] ^= 1
	os.WriteFile(p, b, 0o600)
	expect("tampered", f.keys, opts(), "can't be decrypted")
}

func TestPrune(t *testing.T) {
	ctx := context.Background()
	dir := &Dir{Path: t.TempDir()}
	now := time.Date(2026, 12, 15, 12, 0, 0, 0, time.UTC)
	var names []string
	for i := range 6 { // one a day, newest first
		n := newName(now.Add(-time.Duration(i) * 24 * time.Hour))
		names = append(names, n)
		if _, err := dir.Put(ctx, n, strings.NewReader("x")); err != nil {
			t.Fatal(err)
		}
	}
	os.WriteFile(filepath.Join(dir.Path, "notes.txt"), nil, 0o600) // not ours: kept
	svc := &Service{Target: dir, Now: func() time.Time { return now }}
	if d, _ := svc.Prune(ctx); len(d) != 0 {
		t.Fatalf("no limits pruned %v", d)
	}
	svc.KeepLast, svc.KeepDays = 2, 3 // kept: the newest two, and those under 3 days old
	d, err := svc.Prune(ctx)
	sort.Strings(d)
	if err != nil || len(d) != 3 || d[0] != names[5] || d[2] != names[3] {
		t.Fatalf("pruned %v %v", d, err)
	}
	svc.KeepLast, svc.KeepDays = 0, 1 // all older than a day, but never the newest
	os.Remove(filepath.Join(dir.Path, names[0]))
	if d, _ := svc.Prune(ctx); len(d) != 1 || d[0] != names[2] {
		t.Fatalf("pruned %v", d)
	}
	objs, _ := dir.List(ctx)
	if len(objs) != 1 || objs[0].Name != names[1] {
		t.Fatalf("left %v", objs)
	}
	if _, err := os.Stat(filepath.Join(dir.Path, "notes.txt")); err != nil {
		t.Fatal("other files are left alone")
	}
}

// fakeS3 is enough of S3 for the target: objects, multipart uploads,
// listing and deletes, with signatures checked for shape.
type fakeS3 struct {
	mu      sync.Mutex
	objects map[string][]byte
	uploads map[string]map[int][]byte
	parts   int
	aborted int
}

func (f *fakeS3) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	defer f.mu.Unlock()
	body, _ := io.ReadAll(r.Body)
	sum := sha256.Sum256(body)
	if !strings.HasPrefix(r.Header.Get("Authorization"), "AWS4-HMAC-SHA256 Credential=AK/") || r.Header.Get("X-Amz-Content-Sha256") != hex.EncodeToString(sum[:]) {
		w.WriteHeader(403)
		fmt.Fprint(w, "<Error><Code>SignatureDoesNotMatch</Code><Message>leaks the request</Message></Error>")
		return
	}
	key := strings.TrimPrefix(r.URL.Path, "/bkt/")
	q := r.URL.Query()
	switch {
	case r.Method == "GET" && r.URL.Path == "/bkt/":
		type c struct {
			Key  string
			Size int
		}
		var out struct {
			XMLName  xml.Name `xml:"ListBucketResult"`
			Contents []c
		}
		for k, v := range f.objects {
			if strings.HasPrefix(k, q.Get("prefix")) {
				out.Contents = append(out.Contents, c{k, len(v)})
			}
		}
		xml.NewEncoder(w).Encode(out)
	case r.Method == "POST" && q.Has("uploads"):
		id := "up" + strconv.Itoa(len(f.uploads)+1)
		f.uploads[id] = map[int][]byte{}
		fmt.Fprintf(w, "<InitiateMultipartUploadResult><UploadId>%s</UploadId></InitiateMultipartUploadResult>", id)
	case r.Method == "PUT" && q.Has("uploadId"):
		n, _ := strconv.Atoi(q.Get("partNumber"))
		f.uploads[q.Get("uploadId")][n] = body
		f.parts++
		w.Header().Set("ETag", `"etag`+strconv.Itoa(n)+`"`)
	case r.Method == "POST" && q.Has("uploadId"):
		up := f.uploads[q.Get("uploadId")]
		var all []byte
		for i := 1; i <= len(up); i++ {
			all = append(all, up[i]...)
		}
		f.objects[key] = all
		delete(f.uploads, q.Get("uploadId"))
		fmt.Fprint(w, "<CompleteMultipartUploadResult/>")
	case r.Method == "DELETE" && q.Has("uploadId"):
		f.aborted++
		delete(f.uploads, q.Get("uploadId"))
		w.WriteHeader(204)
	case r.Method == "PUT":
		f.objects[key] = body
	case r.Method == "GET":
		b, ok := f.objects[key]
		if !ok {
			w.WriteHeader(404)
			return
		}
		w.Write(b)
	case r.Method == "DELETE":
		delete(f.objects, key)
		w.WriteHeader(204)
	}
}

func TestS3Target(t *testing.T) {
	ctx := context.Background()
	fake := &fakeS3{objects: map[string][]byte{}, uploads: map[string]map[int][]byte{}}
	srv := httptest.NewServer(fake)
	defer srv.Close()
	t.Setenv("S3_AK", "AK")
	t.Setenv("S3_SK", "secret")
	s3, err := NewS3(config.BackupS3{Bucket: "bkt", Prefix: "prod/", Endpoint: srv.URL, PathStyle: true, AccessKeyEnv: "S3_AK", SecretKeyEnv: "S3_SK"})
	if err != nil {
		t.Fatal(err)
	}
	s3.partSize = 64 << 10
	if s3.String() != "s3://bkt/prod" {
		t.Fatal(s3.String())
	}

	f := newFixture(t)
	big := make([]byte, 200<<10) // random, so it doesn't compress into one part
	rng := mrand.New(mrand.NewPCG(1, 2))
	for i := range big {
		big[i] = byte(rng.Uint32())
	}
	os.WriteFile(filepath.Join(f.lib, "u1", "big.bin"), big, 0o600)
	svc := f.service(f.source(t, "sqlite", freshDSN(t, "sqlite")), s3)
	svc.IncludeWorkspaces = false
	res, err := svc.Create(ctx, svc.NewName())
	if err != nil {
		t.Fatal(err)
	}
	if fake.parts < 3 || len(fake.objects) != 1 || fake.objects["prod/"+res.Name] == nil {
		t.Fatalf("upload: parts %d objects %v", fake.parts, len(fake.objects))
	}
	objs, err := s3.List(ctx)
	if err != nil || len(objs) != 1 || objs[0].Name != res.Name || objs[0].Size != res.Bytes {
		t.Fatalf("list: %v %+v", err, objs)
	}
	file, err := s3.Open(ctx, res.Name)
	if err != nil {
		t.Fatal(err)
	}
	r, err := Restore(ctx, f.keys, file, RestoreOptions{Driver: "sqlite", DSN: freshDSN(t, "sqlite"), LibraryRoot: filepath.Join(t.TempDir(), "l"),
		WorkspaceRoot: filepath.Join(t.TempDir(), "w"), DataKeys: f.dataKeys, PepperCheck: PepperCheck(f.pepper)})
	file.Close()
	if err != nil {
		t.Fatal(err)
	}
	r.Store.Close()
	if err := s3.Delete(ctx, res.Name); err != nil || len(fake.objects) != 0 {
		t.Fatalf("delete: %v", err)
	}

	// Errors carry the status and code, never S3's message.
	s3.secret, s3.access = "x", "wrong"
	_, err = s3.List(ctx)
	if err == nil || err.Error() != "S3 answered HTTP 403 (SignatureDoesNotMatch)" {
		t.Fatalf("error: %v", err)
	}
	// A failed multipart upload is aborted.
	s3.access = "AK"
	n := 0
	_, err = s3.Put(ctx, newName(time.Now()), io.MultiReader(bytes.NewReader(make([]byte, 100<<10)), readerFunc(func(p []byte) (int, error) {
		n++
		return 0, fmt.Errorf("disk gone")
	})))
	if err == nil || fake.aborted != 1 || len(fake.uploads) != 0 {
		t.Fatalf("abort: %v %d", err, fake.aborted)
	}
}

type readerFunc func([]byte) (int, error)

func (f readerFunc) Read(p []byte) (int, error) { return f(p) }

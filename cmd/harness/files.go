package main

// Workspace file transfer commands. Everything coming from the server is
// treated as untrusted: names are printed through safeTerm, downloads never
// overwrite existing local files, and archives are extracted with the same
// confined extractor the server uses (no "..", absolute paths, symlinks or
// special files; size and entry limits).

import (
	"compress/gzip"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"path"
	"path/filepath"
	"strings"
	"time"

	"github.com/pcmerc/llm-open-harness/internal/archive"
)

// transferClient has no overall timeout: large transfers may take a while.
// Stalled connections are still bounded by the server's transfer window.
var transferClient = &http.Client{}

// raw sends body as-is and returns the response; non-2xx becomes an error.
func (cl *client) raw(method, p, contentType string, body io.Reader) (*http.Response, error) {
	req, err := http.NewRequest(method, strings.TrimRight(cl.c.Server, "/")+p, body)
	if err != nil {
		return nil, err
	}
	if contentType != "" {
		req.Header.Set("Content-Type", contentType)
	}
	if cl.c.Token != "" {
		req.Header.Set("Authorization", "Bearer "+cl.c.Token)
	}
	resp, err := transferClient.Do(req)
	if err != nil {
		return nil, err
	}
	if resp.StatusCode >= 300 {
		defer resp.Body.Close()
		data, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
		var e struct{ Error string }
		if json.Unmarshal(data, &e) != nil || e.Error == "" {
			e.Error = strings.TrimSpace(string(data))
		}
		return nil, fmt.Errorf("%s %s: %d %s", method, p, resp.StatusCode, safeTerm(e.Error))
	}
	return resp, nil
}

func sessionPath(id, suffix string, q url.Values) string {
	p := "/v1/sessions/" + url.PathEscape(id) + suffix
	if len(q) > 0 {
		p += "?" + q.Encode()
	}
	return p
}

func listFiles(cl *client, args []string) error {
	if len(args) < 1 || len(args) > 2 {
		return errors.New("usage: harness files SESSION_ID [DIR]")
	}
	q := url.Values{}
	if len(args) == 2 {
		q.Set("path", args[1])
	}
	var out struct {
		Path    string `json:"path"`
		Entries []struct {
			Name     string    `json:"name"`
			Type     string    `json:"type"`
			Size     int64     `json:"size"`
			Modified time.Time `json:"modified"`
		} `json:"entries"`
		Truncated bool `json:"truncated"`
	}
	if err := cl.do("GET", sessionPath(args[0], "/files", q), nil, &out); err != nil {
		return err
	}
	for _, e := range out.Entries {
		name := safeTerm(e.Name)
		size := fmt.Sprint(e.Size)
		switch e.Type {
		case "dir":
			name, size = name+"/", "-"
		case "other":
			name += " (not a regular file)"
		}
		fmt.Printf("%12s  %s  %s\n", size, e.Modified.Local().Format("2006-01-02 15:04"), name)
	}
	if out.Truncated {
		fmt.Println("(listing truncated)")
	}
	return nil
}

func upload(cl *client, args []string) error {
	if len(args) < 2 || len(args) > 3 {
		return errors.New("usage: harness upload SESSION_ID LOCAL_PATH [REMOTE_PATH]")
	}
	sid, local := args[0], args[1]
	info, err := os.Stat(local)
	if err != nil {
		return err
	}
	remote := filepath.Base(filepath.Clean(local))
	if len(args) == 3 {
		remote = args[2]
	}
	if !info.IsDir() {
		if !info.Mode().IsRegular() {
			return fmt.Errorf("%s is not a regular file", local)
		}
		f, err := os.Open(local)
		if err != nil {
			return err
		}
		defer f.Close()
		resp, err := cl.raw("PUT", sessionPath(sid, "/files/content", url.Values{"path": {remote}}), "application/octet-stream", f)
		if err != nil {
			return err
		}
		resp.Body.Close()
		fmt.Printf("uploaded %s (%d bytes) to %s\n", local, info.Size(), safeTerm(remote))
		return nil
	}

	// Directories travel as tar.gz. Symlinks and special files are skipped,
	// so nothing outside the directory is sent.
	root, err := os.OpenRoot(local)
	if err != nil {
		return err
	}
	defer root.Close()
	pr, pw := io.Pipe()
	counted := make(chan int, 1)
	go func() {
		zw := gzip.NewWriter(pw)
		files, err := archive.WriteTar(zw, root, 1<<40)
		if err == nil {
			err = zw.Close()
		}
		counted <- len(files)
		pw.CloseWithError(err)
	}()
	q := url.Values{}
	if remote != "." {
		q.Set("path", remote)
	}
	resp, err := cl.raw("POST", sessionPath(sid, "/archive", q), "application/gzip", pr)
	pr.Close() // unblocks the writer if the server stopped reading early
	count := <-counted
	if err != nil {
		return err
	}
	resp.Body.Close()
	fmt.Printf("uploaded %d files from %s to %s\n", count, local, safeTerm(remote))
	return nil
}

func download(cl *client, args []string) error {
	if len(args) < 2 || len(args) > 3 {
		return errors.New("usage: harness download SESSION_ID REMOTE_PATH [LOCAL_PATH]")
	}
	sid, remote := args[0], args[1]
	base := path.Base(remote)
	if base == "." || base == ".." || base == "/" {
		return errors.New("REMOTE_PATH must name a file")
	}
	local := base
	if len(args) == 3 {
		local = args[2]
		if fi, err := os.Stat(local); err == nil && fi.IsDir() {
			local = filepath.Join(local, base)
		}
	}
	resp, err := cl.raw("GET", sessionPath(sid, "/files/content", url.Values{"path": {remote}}), "", nil)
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
	fmt.Printf("downloaded %s (%d bytes)\n", local, n)
	return nil
}

func downloadAll(cl *client, args []string) error {
	fs := flag.NewFlagSet("download-all", flag.ContinueOnError)
	sub := fs.String("path", "", "workspace subdirectory to download")
	maxGB := fs.Int64("max-gb", 4, "refuse archives that expand beyond this many GiB")
	if err := fs.Parse(args); err != nil {
		return err
	}
	args = fs.Args()
	if len(args) < 1 || len(args) > 2 {
		return errors.New("usage: harness download-all [-path DIR] [-max-gb N] SESSION_ID [LOCAL_DIR]")
	}
	sid := args[0]
	dest := "workspace-" + trunc(sid, 8)
	if len(args) == 2 {
		dest = args[1]
	}
	// A fresh directory: extraction never merges into or overwrites local files.
	if err := os.Mkdir(dest, 0o755); err != nil {
		return fmt.Errorf("%w (LOCAL_DIR must not exist yet)", err)
	}
	root, err := os.OpenRoot(dest)
	if err != nil {
		return err
	}
	defer root.Close()
	q := url.Values{}
	if *sub != "" {
		q.Set("path", *sub)
	}
	resp, err := cl.raw("GET", sessionPath(sid, "/archive", q), "", nil)
	if err != nil {
		os.Remove(dest)
		return err
	}
	defer resp.Body.Close()
	zr, err := gzip.NewReader(resp.Body)
	if err != nil {
		return err
	}
	files, err := archive.Extract(root, zr, archive.Limits{MaxBytes: *maxGB << 30, MaxEntries: 1_000_000})
	if err != nil {
		return fmt.Errorf("extracting into %s: %w", dest, err)
	}
	fmt.Printf("downloaded %d files into %s\n", len(files), dest)
	return nil
}

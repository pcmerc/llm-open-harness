package skills

import (
	"archive/tar"
	"archive/zip"
	"bytes"
	"compress/gzip"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"path"
	"sort"
	"strings"
)

// Import is the result of reading one skill from an archive.
type Import struct {
	// Dir is the skill's folder in the archive ("" for the top).
	Dir    string  `json:"dir"`
	Bundle *Bundle `json:"-"`
	// Skipped lists files left out (binary, links, too large).
	Skipped []string `json:"skipped,omitempty"`
	// Error says why the skill can't be used; Bundle is nil then.
	Error string `json:"error,omitempty"`
}

// maxSkipped bounds the skipped-file list reported per skill.
const maxSkipped = 50

func (im *Import) skip(p, why string) {
	if len(im.Skipped) < maxSkipped {
		im.Skipped = append(im.Skipped, p+" ("+why+")")
	}
}

// FromZip reads one skill from a zip archive. SKILL.md must be at the top
// of the archive or in its only top-level folder. The archive's own size
// claims are not trusted: every file is read through a limit.
func FromZip(data []byte, lim Limits) (*Import, error) {
	zr, err := zip.NewReader(bytes.NewReader(data), int64(len(data)))
	if err != nil {
		return nil, errors.New("not a valid zip archive")
	}
	maxEntries := lim.MaxFiles*4 + 100
	if len(zr.File) > maxEntries {
		return nil, fmt.Errorf("the archive has too many entries (%d)", len(zr.File))
	}
	// Find the skill's folder first, from names alone.
	type entry struct {
		f    *zip.File
		name string
	}
	var entries []entry
	tops := map[string]bool{}
	hasRootMain := false
	for _, f := range zr.File {
		name := strings.TrimPrefix(f.Name, "./")
		if strings.HasSuffix(name, "/") || name == "" {
			continue // a folder
		}
		if junk(name) {
			continue
		}
		cp, err := CleanPath(name)
		if err != nil {
			return nil, err
		}
		entries = append(entries, entry{f, cp})
		top, _, nested := strings.Cut(cp, "/")
		if !nested {
			top = ""
		}
		tops[top] = true
		if cp == MainFile {
			hasRootMain = true
		}
	}
	prefix := ""
	if !hasRootMain {
		if len(tops) != 1 {
			return nil, errors.New("the archive must have SKILL.md at its top or in its only folder")
		}
		for t := range tops {
			prefix = t + "/"
		}
		if prefix == "/" {
			return nil, errors.New("the archive has no SKILL.md")
		}
	}
	im := &Import{Dir: strings.TrimSuffix(prefix, "/")}
	files := map[string]string{}
	var total int64
	for _, e := range entries {
		rel, ok := strings.CutPrefix(e.name, prefix)
		if !ok {
			im.skip(e.name, "outside the skill's folder")
			continue
		}
		mode := e.f.Mode()
		if !mode.IsRegular() {
			im.skip(rel, "not a regular file")
			continue
		}
		room := lim.MaxBytes - total
		if lim.MaxBytes <= 0 {
			room = 16 << 20
		}
		rc, err := e.f.Open()
		if err != nil {
			return nil, fmt.Errorf("%s: %v", rel, err)
		}
		b, err := io.ReadAll(io.LimitReader(rc, room+1))
		rc.Close()
		if err != nil {
			return nil, fmt.Errorf("%s: %v", rel, err)
		}
		if int64(len(b)) > room {
			return nil, fmt.Errorf("the skill's files are larger than %d bytes", lim.MaxBytes)
		}
		if !IsText(b) {
			im.skip(rel, "not text")
			continue
		}
		total += int64(len(b))
		files[rel] = string(b)
	}
	bundle, err := Parse(files, lim)
	if err != nil {
		return nil, err
	}
	im.Bundle = bundle
	return im, nil
}

// TarLimits bound a repository archive.
type TarLimits struct {
	// MaxBytes bounds the archive both compressed and unpacked.
	MaxBytes int64
	// MaxEntries bounds the entries read. Default 50000.
	MaxEntries int
	// MaxSkills bounds the skills found. Default 200.
	MaxSkills int
}

// FromTarGz finds the skills in a gzipped tar of a repository (as GitHub
// serves it: one top-level folder holding the repository). Only files
// under dir (a folder in the repository, "" for all of it) are read. Each
// folder that holds a SKILL.md is a skill, which covers Claude Code
// plugins (skills/<name>/SKILL.md), marketplaces of plugins and plain
// folders of skills. Links, devices and other special entries are never
// followed or kept.
func FromTarGz(r io.Reader, dir string, tl TarLimits, lim Limits) ([]*Import, error) {
	if tl.MaxEntries <= 0 {
		tl.MaxEntries = 50000
	}
	if tl.MaxSkills <= 0 {
		tl.MaxSkills = 200
	}
	if dir != "" {
		cd, err := CleanPath(dir)
		if err != nil {
			return nil, err
		}
		dir = cd + "/"
	}
	zr, err := gzip.NewReader(io.LimitReader(r, tl.MaxBytes+1))
	if err != nil {
		return nil, errors.New("the download is not a gzip archive")
	}
	defer zr.Close()
	unpacked := &limitedReader{r: zr, n: tl.MaxBytes}
	tr := tar.NewReader(unpacked)

	type file struct {
		data    []byte
		skipped string
	}
	files := map[string]file{}
	var kept int64
	for n := 0; ; n++ {
		if n >= tl.MaxEntries {
			return nil, fmt.Errorf("the archive has more than %d entries", tl.MaxEntries)
		}
		h, err := tr.Next()
		if err == io.EOF {
			break
		}
		if err != nil {
			if unpacked.over {
				return nil, fmt.Errorf("the archive is larger than %d bytes", tl.MaxBytes)
			}
			return nil, fmt.Errorf("reading the archive: %v", err)
		}
		// Drop the archive's top folder (owner-repo-commit/).
		_, name, ok := strings.Cut(strings.TrimPrefix(h.Name, "./"), "/")
		if !ok || name == "" || strings.HasSuffix(name, "/") {
			continue
		}
		if dir != "" && !strings.HasPrefix(name, dir) {
			continue
		}
		if junk(name) {
			continue
		}
		cp, err := CleanPath(name)
		if err != nil {
			continue // a name no skill could use; it is never written anywhere
		}
		switch h.Typeflag {
		case tar.TypeReg:
		case tar.TypeSymlink, tar.TypeLink:
			files[cp] = file{skipped: "a link"}
			continue
		default:
			if h.FileInfo().Mode()&fs.ModeType != 0 {
				files[cp] = file{skipped: "not a regular file"}
			}
			continue
		}
		if h.Size > lim.MaxBytes {
			files[cp] = file{skipped: "too large"}
			continue
		}
		b, err := io.ReadAll(io.LimitReader(tr, lim.MaxBytes+1))
		if err != nil {
			if unpacked.over {
				return nil, fmt.Errorf("the archive is larger than %d bytes", tl.MaxBytes)
			}
			return nil, fmt.Errorf("reading the archive: %v", err)
		}
		if !IsText(b) {
			files[cp] = file{skipped: "not text"}
			continue
		}
		kept += int64(len(b))
		if kept > tl.MaxBytes {
			return nil, fmt.Errorf("the archive is larger than %d bytes", tl.MaxBytes)
		}
		files[cp] = file{data: b}
	}
	if unpacked.over {
		return nil, fmt.Errorf("the archive is larger than %d bytes", tl.MaxBytes)
	}

	// Skill folders: those holding a SKILL.md.
	var dirs []string
	for p, f := range files {
		if path.Base(p) == MainFile && f.skipped == "" {
			d := path.Dir(p)
			if d == "." {
				d = ""
			}
			dirs = append(dirs, d)
		}
	}
	if len(dirs) == 0 {
		return nil, errors.New("no SKILL.md found")
	}
	if len(dirs) > tl.MaxSkills {
		return nil, fmt.Errorf("found %d skills; at most %d can be read at once (choose a folder)", len(dirs), tl.MaxSkills)
	}
	// Deepest folder first, so each file belongs to its nearest skill.
	sort.Slice(dirs, func(i, j int) bool {
		if di, dj := strings.Count(dirs[i], "/"), strings.Count(dirs[j], "/"); di != dj {
			return di > dj
		}
		return dirs[i] < dirs[j]
	})
	owner := func(p string) string {
		for _, d := range dirs {
			if d == "" || strings.HasPrefix(p, d+"/") {
				return d
			}
		}
		return "\x00"
	}
	grouped := map[string]map[string]string{}
	imports := map[string]*Import{}
	for _, d := range dirs {
		grouped[d] = map[string]string{}
		imports[d] = &Import{Dir: d}
	}
	paths := make([]string, 0, len(files))
	for p := range files {
		paths = append(paths, p)
	}
	sort.Strings(paths)
	for _, p := range paths {
		d := owner(p)
		im, ok := imports[d]
		if !ok {
			continue
		}
		rel := p
		if d != "" {
			rel = strings.TrimPrefix(p, d+"/")
		}
		f := files[p]
		if f.skipped != "" {
			im.skip(rel, f.skipped)
			continue
		}
		grouped[d][rel] = string(f.data)
	}
	out := make([]*Import, 0, len(dirs))
	for _, d := range dirs {
		im := imports[d]
		b, err := Parse(grouped[d], lim)
		if err != nil {
			im.Error = err.Error()
		} else {
			im.Bundle = b
		}
		out = append(out, im)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Dir < out[j].Dir })
	return out, nil
}

// limitedReader reads at most n bytes and records whether r had more.
type limitedReader struct {
	r    io.Reader
	n    int64
	over bool
}

func (l *limitedReader) Read(p []byte) (int, error) {
	if l.n <= 0 {
		var one [1]byte
		k, err := l.r.Read(one[:])
		if k > 0 {
			l.over = true
			return 0, errors.New("archive too large")
		}
		return 0, err
	}
	if int64(len(p)) > l.n {
		p = p[:l.n]
	}
	k, err := l.r.Read(p)
	l.n -= int64(k)
	return k, err
}

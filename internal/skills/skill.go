// Package skills reads, checks and packages skills: reusable instructions
// that a model loads when a task calls for them. A skill is a folder with a
// SKILL.md (YAML front matter with a name and a description, then
// Markdown instructions) and optional text files, such as references,
// templates and scripts.
//
// Everything here treats its input as hostile: archives are read with
// size, count and path checks, nothing is ever written outside a
// confined root, only text files are kept, and scripts run only in the
// sandbox, without network.
package skills

import (
	"bytes"
	"errors"
	"fmt"
	"path"
	"regexp"
	"sort"
	"strings"
	"unicode/utf8"

	"gopkg.in/yaml.v3"
)

// MainFile is the file every skill has.
const MainFile = "SKILL.md"

// Bundle is one skill: its SKILL.md and other files, by slash path.
type Bundle struct {
	Name        string
	Description string
	// Body is SKILL.md without its front matter.
	Body  string
	Files map[string]string
}

// Size is the bytes of all files together.
func (b *Bundle) Size() int64 {
	var n int64
	for _, c := range b.Files {
		n += int64(len(c))
	}
	return n
}

// Paths lists the files, SKILL.md first, the rest sorted.
func (b *Bundle) Paths() []string {
	out := make([]string, 0, len(b.Files))
	for p := range b.Files {
		if p != MainFile {
			out = append(out, p)
		}
	}
	sort.Strings(out)
	return append([]string{MainFile}, out...)
}

// Limits bound one skill.
type Limits struct {
	MaxBytes int64
	MaxFiles int
}

const (
	maxNameLen        = 64
	maxDescriptionLen = 1024
	maxPathLen        = 400
	maxDepth          = 8
	maxFrontMatter    = 16 << 10
)

var nameRe = regexp.MustCompile(`^[a-z0-9]+(-[a-z0-9]+)*$`)

// ValidName reports whether n is a valid skill name: lowercase letters,
// digits and single hyphens, at most 64 characters.
func ValidName(n string) bool { return len(n) <= maxNameLen && nameRe.MatchString(n) }

// ErrNotText is returned for a file that isn't UTF-8 text.
var ErrNotText = errors.New("not a text file")

// IsText reports whether data is UTF-8 text without NUL bytes.
func IsText(data []byte) bool {
	return utf8.Valid(data) && bytes.IndexByte(data, 0) < 0
}

// CleanPath checks a file path inside a skill: relative, slash-separated,
// no "..", no empty or hidden-control elements, bounded length and depth.
func CleanPath(p string) (string, error) {
	if p == "" || len(p) > maxPathLen || strings.ContainsAny(p, "\\\x00") || !utf8.ValidString(p) {
		return "", fmt.Errorf("invalid file path %q", p)
	}
	if strings.HasPrefix(p, "/") {
		return "", fmt.Errorf("file path %q must be relative", p)
	}
	parts := strings.Split(p, "/")
	if len(parts) > maxDepth {
		return "", fmt.Errorf("file path %q is nested too deeply", p)
	}
	for _, e := range parts {
		if e == "" || e == "." || e == ".." || len(e) > 255 {
			return "", fmt.Errorf("invalid file path %q", p)
		}
		for _, r := range e {
			if r < 0x20 || r == 0x7f {
				return "", fmt.Errorf("invalid file path %q", p)
			}
		}
	}
	return path.Clean(p), nil
}

// junk reports files that archives carry but skills never need.
func junk(p string) bool {
	for _, e := range strings.Split(p, "/") {
		switch e {
		case "__MACOSX", ".git", ".DS_Store", "Thumbs.db", "node_modules", "__pycache__", ".svn", ".hg":
			return true
		}
	}
	return false
}

// SplitFrontMatter splits SKILL.md into its YAML front matter and body.
func SplitFrontMatter(text string) (front, body string, err error) {
	text = strings.TrimPrefix(text, "\xef\xbb\xbf")
	text = strings.ReplaceAll(text, "\r\n", "\n")
	rest, ok := strings.CutPrefix(text, "---\n")
	if !ok {
		return "", "", errors.New("SKILL.md must start with YAML front matter between --- lines")
	}
	end := strings.Index(rest, "\n---")
	if end < 0 {
		return "", "", errors.New("SKILL.md front matter has no closing --- line")
	}
	front, body = rest[:end], rest[end+4:]
	if nl := strings.IndexByte(body, '\n'); nl >= 0 && strings.TrimSpace(body[:nl]) == "" {
		body = body[nl+1:]
	} else if strings.TrimSpace(body) == "" {
		body = ""
	} else {
		return "", "", errors.New("SKILL.md front matter has no closing --- line")
	}
	body = strings.TrimLeft(body, "\n")
	if len(front) > maxFrontMatter {
		return "", "", errors.New("SKILL.md front matter is too long")
	}
	return front, body, nil
}

// Parse checks a skill's files and reads its name and description from
// SKILL.md. Paths must already be relative to the skill's folder.
func Parse(files map[string]string, lim Limits) (*Bundle, error) {
	main, ok := files[MainFile]
	if !ok {
		return nil, errors.New("the skill has no SKILL.md")
	}
	if lim.MaxFiles > 0 && len(files) > lim.MaxFiles {
		return nil, fmt.Errorf("the skill has %d files; at most %d are allowed", len(files), lim.MaxFiles)
	}
	var total int64
	clean := make(map[string]string, len(files))
	for p, c := range files {
		cp, err := CleanPath(p)
		if err != nil {
			return nil, err
		}
		if _, dup := clean[cp]; dup {
			return nil, fmt.Errorf("file %q appears twice", cp)
		}
		if !IsText([]byte(c)) {
			return nil, fmt.Errorf("%s: %w", cp, ErrNotText)
		}
		total += int64(len(c))
		clean[cp] = c
	}
	if lim.MaxBytes > 0 && total > lim.MaxBytes {
		return nil, fmt.Errorf("the skill's files are %d bytes; at most %d are allowed", total, lim.MaxBytes)
	}
	front, body, err := SplitFrontMatter(main)
	if err != nil {
		return nil, err
	}
	var meta map[string]any
	if err := yaml.Unmarshal([]byte(front), &meta); err != nil {
		return nil, fmt.Errorf("SKILL.md front matter: %v", err)
	}
	name, _ := meta["name"].(string)
	desc, _ := meta["description"].(string)
	name = strings.TrimSpace(name)
	if !ValidName(name) {
		return nil, fmt.Errorf("SKILL.md name %q must be lowercase letters, digits and hyphens (at most %d)", name, maxNameLen)
	}
	desc = strings.Join(strings.Fields(desc), " ")
	if desc == "" || len(desc) > maxDescriptionLen {
		return nil, fmt.Errorf("SKILL.md needs a description of at most %d characters", maxDescriptionLen)
	}
	if strings.TrimSpace(body) == "" {
		return nil, errors.New("SKILL.md has no instructions after its front matter")
	}
	return &Bundle{Name: name, Description: desc, Body: body, Files: clean}, nil
}

// Compose writes a SKILL.md from its parts (for skills made in the app).
func Compose(name, description, body string) string {
	front, _ := yaml.Marshal(struct {
		Name        string `yaml:"name"`
		Description string `yaml:"description"`
	}{name, strings.Join(strings.Fields(description), " ")})
	return "---\n" + string(front) + "---\n\n" + strings.TrimLeft(body, "\n")
}

// WithMain returns a copy of files with SKILL.md replaced.
func WithMain(files map[string]string, main string) map[string]string {
	out := make(map[string]string, len(files)+1)
	for p, c := range files {
		out[p] = c
	}
	out[MainFile] = main
	return out
}

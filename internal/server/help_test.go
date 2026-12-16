package server

// The in-app help (ui/help.json) must describe every feature. These tests
// fail when a route, config key, CLI command, sidebar item or help link is
// added without updating the help.

import (
	"encoding/json"
	"io/fs"
	"os"
	"path/filepath"
	"reflect"
	"regexp"
	"strings"
	"testing"

	"github.com/pcmerc/llm-open-harness/internal/config"
)

type helpBlock struct {
	P     string   `json:"p"`
	H     string   `json:"h"`
	Note  string   `json:"note"`
	Code  string   `json:"code"`
	UL    []string `json:"ul"`
	Table *struct {
		Head []string   `json:"head"`
		Rows [][]string `json:"rows"`
	} `json:"table"`
}

type helpSection struct {
	ID     string      `json:"id"`
	Title  string      `json:"title"`
	Blocks []helpBlock `json:"blocks"`
}

type helpDoc struct {
	User  []helpSection `json:"user"`
	Admin []helpSection `json:"admin"`
}

func loadHelp(t *testing.T) helpDoc {
	t.Helper()
	raw, err := uiFiles.ReadFile("ui/help.json")
	if err != nil {
		t.Fatal(err)
	}
	var h helpDoc
	dec := json.NewDecoder(strings.NewReader(string(raw)))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&h); err != nil {
		t.Fatalf("help.json: %v", err)
	}
	return h
}

// firstCells returns the first column of every table in the sections.
func firstCells(secs []helpSection) map[string]bool {
	out := map[string]bool{}
	for _, s := range secs {
		for _, b := range s.Blocks {
			if b.Table != nil {
				for _, r := range b.Table.Rows {
					if len(r) > 0 {
						out[r[0]] = true
					}
				}
			}
		}
	}
	return out
}

func TestHelpStructure(t *testing.T) {
	h := loadHelp(t)
	for name, secs := range map[string][]helpSection{"user": h.User, "admin": h.Admin} {
		seen := map[string]bool{}
		for _, s := range secs {
			if s.ID == "" || s.Title == "" || len(s.Blocks) == 0 {
				t.Errorf("%s help: incomplete section %+v", name, s)
			}
			if seen[s.ID] {
				t.Errorf("%s help: duplicate section %q", name, s.ID)
			}
			seen[s.ID] = true
			for _, b := range s.Blocks {
				if b.Table != nil {
					for _, r := range b.Table.Rows {
						if len(r) != len(b.Table.Head) {
							t.Errorf("%s help %q: row %v doesn't match header %v", name, s.ID, r, b.Table.Head)
						}
					}
				}
			}
		}
	}
}

func TestAdminHelpCoversEveryRoute(t *testing.T) {
	documented := firstCells(loadHelp(t).Admin)
	s := &Server{}
	for _, r := range s.routes() {
		key := r.method + " " + r.pattern
		if !documented[key] {
			t.Errorf("admin help (section api) doesn't describe route %q", key)
		}
		delete(documented, key)
	}
	for k := range documented {
		if regexp.MustCompile(`^(GET|POST|PUT|PATCH|DELETE) /`).MatchString(k) {
			t.Errorf("admin help describes route %q, which doesn't exist", k)
		}
	}
}

// configKeys lists every YAML key path, e.g. "sandbox.kubernetes.namespace";
// list items are written "providers[].name".
func configKeys(t reflect.Type, prefix string, out *[]string) {
	for i := 0; i < t.NumField(); i++ {
		f := t.Field(i)
		tag := strings.Split(f.Tag.Get("yaml"), ",")[0]
		if tag == "" || tag == "-" {
			continue
		}
		path := prefix + tag
		ft := f.Type
		switch {
		case ft.Kind() == reflect.Struct:
			configKeys(ft, path+".", out)
		case ft.Kind() == reflect.Slice && ft.Elem().Kind() == reflect.Struct:
			*out = append(*out, path)
			configKeys(ft.Elem(), path+"[].", out)
		default:
			*out = append(*out, path)
		}
	}
}

func TestAdminHelpCoversEveryConfigKey(t *testing.T) {
	documented := firstCells(loadHelp(t).Admin)
	var keys []string
	configKeys(reflect.TypeOf(config.Config{}), "", &keys)
	if len(keys) < 50 {
		t.Fatalf("found only %d config keys", len(keys))
	}
	valid := map[string]bool{}
	for _, k := range keys {
		valid[k] = true
		if !documented[k] {
			t.Errorf("admin help (section config) doesn't describe config key %q", k)
		}
	}
	keyLike := regexp.MustCompile(`^[a-z_]+(\[\])?(\.[a-z_]+(\[\])?)*$`)
	for k := range documented {
		if keyLike.MatchString(k) && strings.ContainsAny(k, "._") && !valid[k] {
			t.Errorf("admin help describes config key %q, which doesn't exist", k)
		}
	}
}

func TestUserHelpCoversCLI(t *testing.T) {
	src, err := os.ReadFile("../../cmd/harness/main.go")
	if err != nil {
		t.Fatal(err)
	}
	body := string(src)
	start := strings.Index(body, "func dispatch(")
	if start < 0 {
		t.Fatal("dispatch not found")
	}
	body = body[start:]
	body = body[:strings.Index(body, "\n}\n")]
	cells := firstCells(loadHelp(t).User)
	found := 0
	for _, m := range regexp.MustCompile(`case ((?:"[^"]+"(?:, )?)+):`).FindAllStringSubmatch(body, -1) {
		for _, c := range regexp.MustCompile(`"([^"]+)"`).FindAllStringSubmatch(m[1], -1) {
			cmd := c[1]
			if strings.HasPrefix(cmd, "-") || cmd == "help" {
				continue
			}
			found++
			ok := false
			for cell := range cells {
				if cell == "harness "+cmd || strings.HasPrefix(cell, "harness "+cmd+" ") {
					ok = true
				}
			}
			if !ok {
				t.Errorf("user help (section cli) doesn't describe `harness %s`", cmd)
			}
		}
	}
	if found < 20 {
		t.Fatalf("found only %d CLI commands", found)
	}
}

func TestHelpCoversSidebarAndLinks(t *testing.T) {
	h := loadHelp(t)
	ids := func(secs []helpSection) map[string]bool {
		m := map[string]bool{}
		for _, s := range secs {
			m[s.ID] = true
		}
		return m
	}
	user, admin := ids(h.User), ids(h.Admin)

	shell, err := uiFiles.ReadFile("ui/shell.js")
	if err != nil {
		t.Fatal(err)
	}
	nav := regexp.MustCompile(`\{ id: "([a-z]+)", label: "[^"]+", icon: "[a-z]+", href: "[^"]+", help: "([a-z-]+)"(?:, badge: "[A-Za-z]+")? \}`).FindAllStringSubmatch(string(shell), -1)
	if len(nav) != 15 { // 8 Code items, 7 Chat items
		t.Fatalf("expected 15 sidebar items in shell.js, found %d", len(nav))
	}
	for _, n := range nav {
		if !user[n[2]] {
			t.Errorf("sidebar item %q: user help has no section %q", n[1], n[2])
		}
	}

	files, _ := regexp.Compile(`helpLink\("([a-z-]+)"(, true)?\)`)
	views, err := fs.Glob(uiFiles, "ui/views/*.js")
	if err != nil || len(views) < 13 {
		t.Fatalf("found %d views: %v", len(views), err)
	}
	for _, f := range append([]string{"ui/shell.js", "ui/lib.js"}, views...) {
		src, err := uiFiles.ReadFile(f)
		if err != nil {
			t.Fatal(err)
		}
		for _, m := range files.FindAllStringSubmatch(string(src), -1) {
			if m[2] != "" && !admin[m[1]] {
				t.Errorf("%s links to admin help %q, which doesn't exist", f, m[1])
			} else if m[2] == "" && !user[m[1]] {
				t.Errorf("%s links to user help %q, which doesn't exist", f, m[1])
			}
		}
	}
	for _, must := range []string{"panels", "activity-panel", "side-panel", "share", "sidebar", "shortcuts", "cli", "roles",
		"chat", "chat-history", "chat-projects", "chat-assistants", "chat-memory"} {
		if !user[must] {
			t.Errorf("user help is missing section %q", must)
		}
	}
	for _, must := range []string{"config", "api", "security", "deploy", "audit"} {
		if !admin[must] {
			t.Errorf("admin help is missing section %q", must)
		}
	}
}

// TestHelpCoversAuditEvents checks that every audit action the code records
// is listed in the admin help's audit section.
func TestHelpCoversAuditEvents(t *testing.T) {
	h := loadHelp(t)
	var section []byte
	for _, s := range h.Admin {
		if s.ID == "audit" {
			section, _ = json.Marshal(s)
		}
	}
	if section == nil {
		t.Fatal("admin help has no audit section")
	}
	call := regexp.MustCompile(`[aA]udit\((?:[^"\n]*?,\s*)?"([a-z_]+(?:\.[a-z_]+)+)"`)
	found := map[string]bool{}
	for _, root := range []string{"../../internal", "../../cmd"} {
		err := filepath.WalkDir(root, func(path string, d fs.DirEntry, err error) error {
			if err != nil || d.IsDir() || !strings.HasSuffix(path, ".go") || strings.HasSuffix(path, "_test.go") {
				return err
			}
			src, err := os.ReadFile(path)
			if err != nil {
				return err
			}
			for _, m := range call.FindAllStringSubmatch(string(src), -1) {
				found[m[1]] = true
			}
			return nil
		})
		if err != nil {
			t.Fatal(err)
		}
	}
	if len(found) < 40 {
		t.Fatalf("found only %d audit actions", len(found))
	}
	for a := range found {
		if !strings.Contains(string(section), "`"+a+"`") {
			t.Errorf("admin help (section audit) doesn't list `%s`", a)
		}
	}
}

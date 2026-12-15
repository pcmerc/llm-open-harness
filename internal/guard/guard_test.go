package guard

import (
	"encoding/json"
	"fmt"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/pcmerc/llm-open-harness/internal/config"
)

// Fake secrets are built at run time so no file holds a token-shaped
// string that secret scanners would flag.
func rep(s string, n int) string { return strings.Repeat(s, n) }

var (
	ghToken   = "gh" + "p_" + rep("a1B2", 9)
	awsID     = "AK" + "IA" + rep("Z7", 8)
	awsSecret = rep("wJalrXUtnFEMIK7MDENGbPxRfiCY", 1) + rep("Ab1/", 3)
	antKey    = "sk-" + "ant-" + "api03-" + rep("x9Y8", 10)
	oaiKey    = "sk-" + "proj-" + rep("Q7w8", 10)
	slackTok  = "xo" + "xb-" + "1234567890-" + rep("aB3d", 6)
	jwt       = "ey" + "JhbGciOiJIUzI1NiJ9." + "ey" + "JzdWIiOiIxMjM0NTY3ODkwIn0." + "dozjgNryP4J3jVmNHl0w5N_XgL0n3I9PlFUP0THsR8U"
	pem       = "-----BEGIN " + "RSA PRIVATE KEY-----\nMIIEpAIBAAKCAQEA0Z3VS5JJcds3xfn/ygWyF8PbnGy0AHB7MaHk\n-----END " + "RSA PRIVATE KEY-----"
	olhKey    = "ol" + "h_k_" + rep("Zm9vYmFy", 6)
)

func mustNew(t *testing.T, c config.Guard) *Guard {
	t.Helper()
	g, err := New(c)
	if err != nil {
		t.Fatal(err)
	}
	return g
}

var slackHook = "hooks.slack" + ".com/services/T0000/B0000/" + rep("xY7z", 6)

func TestSecretRules(t *testing.T) {
	g := mustNew(t, config.Guard{})
	p := g.Global()
	found := []struct{ text, label, secret string }{
		{"token " + ghToken + " here", "GitHub token", ghToken},
		{"AWS_ACCESS_KEY_ID=" + awsID, "AWS access key", awsID},
		{"aws_secret_access_key = " + awsSecret + "\n", "AWS secret key", awsSecret},
		{"ANTHROPIC_API_KEY=" + antKey, "Anthropic API key", antKey},
		{"key: " + oaiKey, "OpenAI API key", oaiKey},
		{slackTok, "Slack token", slackTok},
		{"notify https://" + slackHook + " now", "Slack webhook", slackHook},
		{"Authorization: Bearer " + jwt, "JSON web token", jwt},
		{"key file:\n" + pem + "\nend", "private key", pem},
		{"curl -H 'Authorization: Bearer " + olhKey + "'", "harness API key", olhKey},
		{"postgres://app:s3cr3t-Pa55@db.internal:5432/app", "password in a URL", "s3cr3t-Pa55"},
		{`DB_PASSWORD="Tr0ub4dor&3"`, "password", "Tr0ub4dor&3"},
		{"password: hunter2hunter2", "password", "hunter2hunter2"},
		{"client_secret=" + rep("q8Zx", 6), "password", rep("q8Zx", 6)},
	}
	for _, c := range found {
		fs := p.Scan(c.text)
		if len(fs) != 1 {
			t.Errorf("%q: %d findings %+v, want 1", c.label, len(fs), fs)
			continue
		}
		if fs[0].Label != c.label || c.text[fs[0].Start:fs[0].End] != c.secret || fs[0].Action != Mask {
			t.Errorf("%q: got %+v (%q)", c.label, fs[0], c.text[fs[0].Start:fs[0].End])
		}
	}
	clean := []string{
		"password = request.form['password']",
		"password: ${DB_PASSWORD}",
		"secret_key = settings.SECRET_KEY",
		"api_key = os.environ.get(\"OPENAI_API_KEY\")",
		"Enter your password: ********",
		"password = changeme",
		"https://user@example.com/path and mailto:a@b.c",
		"postgres://app:${PGPASS}@db/app",
		"the key point is simple; skip-ahead to section 3",
		"risk-assessment and task-management notes",
		"func main() { token := getToken(); _ = token }",
	}
	for _, c := range clean {
		if fs := p.Scan(c); len(fs) != 0 {
			t.Errorf("%q: unexpected findings %+v", c, fs)
		}
	}
}

func TestPatternsAndActions(t *testing.T) {
	g := mustNew(t, config.Guard{Secrets: "block", Patterns: []config.GuardPattern{
		{Name: "Customer ID", Regex: `CUST-[0-9]{6}`},
		{Name: "Project Falcon", Keywords: []string{"falcon", "Project F"}, Action: "warn"},
		{Name: "Unused", Keywords: []string{"nothing"}, Action: "off"},
	}})
	p := g.Global()
	text := "Falcon update for CUST-123456 and CUST-123456, token " + ghToken + "; falconry isn't it."
	fs := p.Scan(text)
	var got []string
	for _, f := range fs {
		got = append(got, fmt.Sprintf("%s=%s:%s", f.Label, f.Action, text[f.Start:f.End]))
	}
	want := []string{"Project Falcon=warn:Falcon", "Customer ID=mask:CUST-123456", "Customer ID=mask:CUST-123456", "GitHub token=block:" + ghToken}
	if strings.Join(got, "|") != strings.Join(want, "|") {
		t.Fatalf("findings\n got %v\nwant %v", got, want)
	}

	// Block withholds the whole text.
	r := p.Apply(text, "tool output", g.NewMasker())
	if !r.Withheld || strings.Contains(r.Text, ghToken) || !strings.Contains(r.Text, "a GitHub token") || !strings.HasPrefix(r.Text, "[tool output withheld") {
		t.Fatalf("block: %+v", r)
	}

	// Mask: a value always gets the same placeholder, in any request.
	m := g.NewMasker()
	pm := g.Effective([]Override{{Secrets: Mask}})
	r = pm.Apply(text, "message", m)
	if r.Withheld || strings.Contains(r.Text, "CUST-123456") || strings.Contains(r.Text, ghToken) {
		t.Fatalf("mask: %q", r.Text)
	}
	re := regexp.MustCompile(`^Falcon update for (\[masked [0-9a-f]{8}: Customer ID\]) and (\[masked [0-9a-f]{8}: Customer ID\]), token (\[secret [0-9a-f]{8}: GitHub token\]); falconry isn't it\.$`)
	sm := re.FindStringSubmatch(r.Text)
	if sm == nil || sm[1] != sm[2] {
		t.Fatalf("mask text: %q", r.Text)
	}
	tokPlace := sm[3]
	if r2 := pm.Apply("again "+ghToken, "message", g.NewMasker()); r2.Text != "again "+tokPlace {
		t.Fatalf("another masker: %q", r2.Text)
	}
	if back := m.Restore("write " + tokPlace + " to .env; [secret 00000000: x] stays"); back != "write "+ghToken+" to .env; [secret 00000000: x] stays" {
		t.Fatalf("restore: %q", back)
	}
	if back := g.NewMasker().Restore(tokPlace); back != tokPlace {
		t.Fatal("a masker restored a value it never saw")
	}
	in, _ := json.Marshal(map[string]any{"path": ".env", "content": "KEY=" + tokPlace + "\n", "n": 3, "list": []any{tokPlace}})
	var got2 map[string]any
	if err := json.Unmarshal(m.RestoreJSON(in), &got2); err != nil || got2["content"] != "KEY="+ghToken+"\n" || got2["list"].([]any)[0] != ghToken || got2["n"] != 3.0 {
		t.Fatalf("restore json: %v %v", got2, err)
	}
	// The key decides the placeholders: another key, other placeholders.
	g2 := mustNew(t, config.Guard{})
	g2.SetKey([]byte("k1"))
	g3 := mustNew(t, config.Guard{})
	g3.SetKey([]byte("k1"))
	a := g2.Global().Apply(ghToken, "x", g2.NewMasker()).Text
	if b := g3.Global().Apply(ghToken, "x", g3.NewMasker()).Text; a != b || a == tokPlace {
		t.Fatalf("keys: %q %q %q", a, b, tokPlace)
	}

	if s := Summarize(fs); len(s) != 3 || s[1].Count != 2 || s[1].Label != "Customer ID" {
		t.Fatalf("summary: %+v", s)
	}
	if Strictest(fs) != Block {
		t.Fatal("strictest")
	}
	if d := Describe(fs[:2]); d != "text matching “Project Falcon” and text matching “Customer ID”" {
		t.Fatalf("describe: %q", d)
	}
}

func TestEffective(t *testing.T) {
	g := mustNew(t, config.Guard{Patterns: []config.GuardPattern{{Name: "A", Keywords: []string{"alpha"}, Action: "warn"}, {Name: "B", Keywords: []string{"beta"}}}})
	if g.Effective(nil) != g.Global() {
		t.Fatal("no overrides should give the global policy")
	}
	p := g.Effective([]Override{
		{Secrets: Warn, Patterns: map[string]Action{"A": Off}},
		{Patterns: map[string]Action{"A": Block, "Gone": Block}},
		{Secrets: Off},
	})
	if p.Secrets != Warn || p.Patterns["A"] != Block || p.Patterns["B"] != Mask || len(p.Patterns) != 2 {
		t.Fatalf("effective: %+v", p)
	}
	// Relaxing works when every overriding team relaxes.
	if p := g.Effective([]Override{{Secrets: Off}}); p.Secrets != Off || p.Active() == false {
		t.Fatalf("relaxed: %+v", p)
	}
	if p := g.Effective([]Override{{Secrets: Off, Patterns: map[string]Action{"A": Off, "B": Off}}}); p.Active() {
		t.Fatal("all off should be inactive")
	}
	if err := g.CheckOverride(Override{Secrets: "nope"}); err == nil {
		t.Fatal("bad action accepted")
	}
	if err := g.CheckOverride(Override{Patterns: map[string]Action{"Gone": Mask}}); err == nil {
		t.Fatal("unknown pattern accepted")
	}
	if err := g.CheckOverride(Override{Secrets: Block, Patterns: map[string]Action{"B": Warn}}); err != nil {
		t.Fatal(err)
	}
}

func TestBadConfig(t *testing.T) {
	for _, c := range []config.Guard{
		{Secrets: "maybe"},
		{Patterns: []config.GuardPattern{{Name: "x", Regex: "("}}},
		{Patterns: []config.GuardPattern{{Name: "x", Regex: "a*"}}},
		{Patterns: []config.GuardPattern{{Name: "x"}}},
		{Patterns: []config.GuardPattern{{Name: "x", Regex: "a", Keywords: []string{"b"}}}},
		{Patterns: []config.GuardPattern{{Name: "x", Regex: "a"}, {Name: "x", Regex: "b"}}},
		{Patterns: []config.GuardPattern{{Name: "", Regex: "a"}}},
		{Patterns: []config.GuardPattern{{Name: "x", Keywords: []string{" "}}}},
		{Patterns: []config.GuardPattern{{Name: "x", Regex: "a", Action: "hide"}}},
	} {
		if _, err := New(c); err == nil {
			t.Errorf("%+v accepted", c)
		}
	}
}

func TestOff(t *testing.T) {
	g := mustNew(t, config.Guard{Secrets: "off"})
	if g.Global().Active() || len(g.Global().Scan(ghToken)) != 0 {
		t.Fatal("off policy found something")
	}
}

// Scans are linear: large or hostile inputs stay fast.
// TestScanLinear checks that scanning grows linearly with the input on
// adversarial text: four times the input must take well under 16 times as
// long (what quadratic work would cost). It compares sizes rather than
// wall-clock limits, so slow machines and the race detector don't matter.
// The two sizes are timed in turn, keeping the best of each, so a burst
// of load from tests running alongside slows both rather than one.
func TestScanLinear(t *testing.T) {
	g := mustNew(t, config.Guard{Patterns: []config.GuardPattern{{Name: "K", Keywords: []string{"alpha", "beta"}}}})
	p := g.Global()
	units := []string{"password=", "a", "-----BEGIN PRIVATE KEY-----", "postgres://u:", "sk-", "eyJ.", "alpha beta "}
	timed := func(in string) time.Duration {
		start := time.Now()
		p.scan(in) // uncached
		return max(time.Since(start), time.Microsecond)
	}
	for _, u := range units {
		n := 60000 / len(u)
		in, in4 := rep(u, n), rep(u, 4*n)
		small, large := time.Duration(1<<63-1), time.Duration(1<<63-1)
		for range 5 {
			small, large = min(small, timed(in)), min(large, timed(in4))
		}
		if r := float64(large) / float64(small); r > 10 {
			t.Errorf("scan of %q×%d: 4× the input took %.1f× as long (%v → %v)", u, n, r, small, large)
		}
	}
}

func TestLRU(t *testing.T) {
	c := newLRU[int](2)
	c.put("a", 1)
	c.put("b", 2)
	c.get("a")
	c.put("c", 3)
	if _, ok := c.get("b"); ok {
		t.Fatal("b should be evicted")
	}
	if v, ok := c.get("a"); !ok || v != 1 {
		t.Fatal("a lost")
	}
	if len(c.items) != 2 {
		t.Fatal("size")
	}
}

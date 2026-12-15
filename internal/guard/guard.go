// Package guard keeps secrets and other sensitive text out of what is sent
// to models. Built-in rules find API keys, tokens, private keys and
// passwords; administrators add their own patterns. Each kind of finding is
// masked (replaced by a placeholder such as [secret 1: GitHub token]),
// blocked (the text is withheld), only warned about, or ignored, by a
// server-wide policy that teams can override.
//
// Every request to a model passes through Provider, so nothing reaches a
// model unchecked: typed messages, files, project knowledge, memories,
// fetched pages, tool output and the system prompt. Matching uses RE2
// regular expressions, so a scan takes time linear in the text.
package guard

import (
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"slices"
	"sort"
	"strings"
	"sync"

	"github.com/pcmerc/llm-open-harness/internal/config"
)

// Action is what happens to a kind of finding.
type Action string

const (
	Off   Action = "off"   // not looked for
	Warn  Action = "warn"  // sent unchanged; the user is asked first and it is audited
	Mask  Action = "mask"  // replaced by a placeholder
	Block Action = "block" // never sent: typed text is refused, other text withheld
)

func (a Action) rank() int {
	switch a {
	case Warn:
		return 1
	case Mask:
		return 2
	case Block:
		return 3
	}
	return 0
}

// ParseAction parses an action, "" giving def.
func ParseAction(s string, def Action) (Action, error) {
	switch a := Action(s); a {
	case "":
		return def, nil
	case Off, Warn, Mask, Block:
		return a, nil
	}
	return "", fmt.Errorf("unknown action %q (off, warn, mask or block)", s)
}

// Secrets is the category of the built-in rules.
const Secrets = "secrets"

// Limits on administrator patterns.
const (
	MaxPatterns      = 100
	MaxPatternName   = 64
	MaxPatternRegex  = 1000
	MaxKeywords      = 100
	MaxKeywordLength = 200
)

// pattern is an administrator's pattern, compiled.
type pattern struct {
	name     string
	re       *regexp.Regexp
	keywords bool // the match's first group is the keyword itself
}

// Guard holds the server-wide policy and the compiled patterns.
type Guard struct {
	global   *Policy
	patterns []pattern
	// RestoreInFiles puts masked values back into the files a coding
	// session's model writes.
	RestoreInFiles bool

	// Audit, when set, records findings (never their text). It is called
	// once per user, kind of finding, value and action a day.
	Audit func(userID, action string, detail map[string]any)

	key []byte // placeholder key
	// cacheKey keys the in-memory cache and audit digests (random per process).
	cacheKey []byte
	cache    *lru[[]Finding]
	seen     *lru[struct{}]
	pdfs     *lru[string]
}

// SetKey derives the placeholder key from a server secret, so placeholders
// stay the same across restarts and replicas. Without it a random key is
// used.
func (g *Guard) SetKey(secret []byte) {
	sum := sha256.Sum256(append([]byte("llm-open-harness guard placeholders\x00"), secret...))
	g.key = sum[:]
}

// Policy is the effective set of actions for one user: the server's,
// overridden by their teams.
type Policy struct {
	g       *Guard
	Secrets Action
	// Patterns maps an administrator pattern's name to its action.
	Patterns map[string]Action
	key      string
}

// Override is a team's change to the server's policy: only the categories
// it names change.
type Override struct {
	Secrets  Action            `json:"secrets,omitempty"`
	Patterns map[string]Action `json:"patterns,omitempty"`
}

// CheckPattern validates an administrator pattern; config validation uses it.
func CheckPattern(p config.GuardPattern) error {
	_, err := compilePattern(p)
	return err
}

func compilePattern(p config.GuardPattern) (pattern, error) {
	re, err := compileExpr(p)
	return pattern{name: p.Name, re: re, keywords: p.Regex == ""}, err
}

func compileExpr(p config.GuardPattern) (*regexp.Regexp, error) {
	if strings.TrimSpace(p.Name) == "" || len(p.Name) > MaxPatternName {
		return nil, fmt.Errorf("name must be 1-%d characters", MaxPatternName)
	}
	if (p.Regex == "") == (len(p.Keywords) == 0) {
		return nil, errors.New("set regex or keywords, not both")
	}
	expr := p.Regex
	if expr == "" {
		if len(p.Keywords) > MaxKeywords {
			return nil, fmt.Errorf("at most %d keywords", MaxKeywords)
		}
		alts := make([]string, 0, len(p.Keywords))
		for _, k := range p.Keywords {
			k = strings.TrimSpace(k)
			if k == "" || len(k) > MaxKeywordLength {
				return nil, fmt.Errorf("keywords must be 1-%d characters", MaxKeywordLength)
			}
			alts = append(alts, regexp.QuoteMeta(k))
		}
		// Whole words, any case. \b needs a word character at each end.
		expr = `(?i)(?:^|\b|[^\pL\pN_])(` + strings.Join(alts, "|") + `)(?:$|\b|[^\pL\pN_])`
	} else if len(expr) > MaxPatternRegex {
		return nil, fmt.Errorf("regex must be at most %d characters", MaxPatternRegex)
	}
	re, err := regexp.Compile(expr)
	if err != nil {
		return nil, fmt.Errorf("regex: %w", err)
	}
	if re.MatchString("") {
		return nil, errors.New("regex must not match empty text")
	}
	return re, nil
}

// New builds the guard from the configuration.
func New(c config.Guard) (*Guard, error) {
	g := &Guard{RestoreInFiles: c.RestoreInFiles == nil || *c.RestoreInFiles,
		cache: newLRU[[]Finding](4096), seen: newLRU[struct{}](20000), pdfs: newLRU[string](64), key: make([]byte, 32), cacheKey: make([]byte, 32)}
	if _, err := rand.Read(g.cacheKey); err != nil {
		return nil, fmt.Errorf("guard key: %w", err)
	}
	if _, err := rand.Read(g.key); err != nil {
		return nil, err
	}
	sec, err := ParseAction(c.Secrets, Mask)
	if err != nil {
		return nil, fmt.Errorf("guard.secrets: %w", err)
	}
	if len(c.Patterns) > MaxPatterns {
		return nil, fmt.Errorf("guard.patterns: at most %d", MaxPatterns)
	}
	pol := &Policy{g: g, Secrets: sec, Patterns: map[string]Action{}}
	for i, p := range c.Patterns {
		pt, err := compilePattern(p)
		if err != nil {
			return nil, fmt.Errorf("guard.patterns[%d]: %w", i, err)
		}
		if _, dup := pol.Patterns[p.Name]; dup {
			return nil, fmt.Errorf("guard.patterns[%d]: name %q is used twice", i, p.Name)
		}
		a, err := ParseAction(p.Action, Mask)
		if err != nil {
			return nil, fmt.Errorf("guard.patterns[%d]: %w", i, err)
		}
		pol.Patterns[p.Name] = a
		g.patterns = append(g.patterns, pt)
	}
	pol.key = pol.fingerprint()
	g.global = pol
	return g, nil
}

// Global is the server-wide policy.
func (g *Guard) Global() *Policy { return g.global }

// PatternNames lists the administrator patterns in configuration order.
func (g *Guard) PatternNames() []string {
	out := make([]string, len(g.patterns))
	for i, p := range g.patterns {
		out[i] = p.name
	}
	return out
}

// CheckOverride validates a team override against the configured patterns.
func (g *Guard) CheckOverride(o Override) error {
	if o.Secrets != "" {
		if _, err := ParseAction(string(o.Secrets), ""); err != nil {
			return fmt.Errorf("secrets: %w", err)
		}
	}
	for name, a := range o.Patterns {
		if _, ok := g.global.Patterns[name]; !ok {
			return fmt.Errorf("there is no pattern named %q", name)
		}
		if _, err := ParseAction(string(a), ""); err != nil || a == "" {
			return fmt.Errorf("pattern %q: unknown action %q", name, a)
		}
	}
	return nil
}

// Effective combines the server's policy with the overrides of a user's
// teams. Where several teams override the same category the strictest
// wins; categories no team overrides keep the server's action. Overrides
// naming patterns that no longer exist are ignored.
func (g *Guard) Effective(overrides []Override) *Policy {
	if len(overrides) == 0 {
		return g.global
	}
	p := &Policy{g: g, Secrets: g.global.Secrets, Patterns: map[string]Action{}}
	pick := func(cur Action, set bool, a Action) (Action, bool) {
		if !set || a.rank() > cur.rank() {
			return a, true
		}
		return cur, true
	}
	var secSet bool
	patSet := map[string]bool{}
	for _, o := range overrides {
		if o.Secrets != "" {
			p.Secrets, secSet = pick(p.Secrets, secSet, o.Secrets)
		}
		for name, a := range o.Patterns {
			if _, ok := g.global.Patterns[name]; !ok || a == "" {
				continue
			}
			var set bool
			p.Patterns[name], set = pick(p.Patterns[name], patSet[name], a)
			patSet[name] = set
		}
	}
	for name, a := range g.global.Patterns {
		if !patSet[name] {
			p.Patterns[name] = a
		}
	}
	p.key = p.fingerprint()
	return p
}

func (p *Policy) fingerprint() string {
	var b strings.Builder
	b.WriteString(string(p.Secrets))
	for _, pt := range p.g.patterns {
		b.WriteString("|" + pt.name + "=" + string(p.Patterns[pt.name]))
	}
	return b.String()
}

// Active reports whether the policy looks for anything.
func (p *Policy) Active() bool {
	if p == nil {
		return false
	}
	if p.Secrets != Off {
		return true
	}
	for _, a := range p.Patterns {
		if a != Off {
			return true
		}
	}
	return false
}

// Finding is one match: Text[Start:End] is the sensitive part.
type Finding struct {
	Start, End int
	Category   string // Secrets or a pattern's name
	Label      string // what was found, for people: "GitHub token"
	Action     Action
}

// Scan finds what the policy looks for in text. Findings don't overlap and
// are in text order.
func (p *Policy) Scan(text string) []Finding {
	if !p.Active() || text == "" {
		return nil
	}
	key := p.key + "\x00" + p.g.digest([]byte(text))
	if f, ok := p.g.cache.get(key); ok {
		return f
	}
	f := p.scan(text)
	p.g.cache.put(key, f)
	return f
}

func (p *Policy) scan(text string) []Finding {
	var all []Finding
	order := map[int]int{} // index in all -> rule order, for ties
	add := func(f Finding, rank int) {
		order[len(all)] = rank
		all = append(all, f)
	}
	if p.Secrets != Off {
		lower := strings.ToLower(text)
		for ri, r := range secretRules {
			if !slices.ContainsFunc(r.keywords, func(k string) bool { return strings.Contains(lower, k) }) {
				continue
			}
			for _, m := range r.re.FindAllStringSubmatchIndex(text, -1) {
				s, e := m[2*r.group], m[2*r.group+1]
				if s < 0 || e <= s || (r.check != nil && !r.check(text[s:e])) {
					continue
				}
				add(Finding{Start: s, End: e, Category: Secrets, Label: r.label, Action: p.Secrets}, ri)
			}
		}
	}
	for pi, pt := range p.g.patterns {
		a := p.Patterns[pt.name]
		if a == Off {
			continue
		}
		for _, m := range pt.re.FindAllStringSubmatchIndex(text, -1) {
			s, e := m[0], m[1]
			if pt.keywords && len(m) >= 4 && m[2] >= 0 {
				s, e = m[2], m[3] // the keyword, not its neighbours
			}
			if e <= s {
				continue
			}
			add(Finding{Start: s, End: e, Category: pt.name, Label: pt.name, Action: a}, len(secretRules)+pi)
		}
	}
	if len(all) == 0 {
		return nil
	}
	idx := make([]int, len(all))
	for i := range idx {
		idx[i] = i
	}
	sort.SliceStable(idx, func(a, b int) bool {
		x, y := all[idx[a]], all[idx[b]]
		if x.Start != y.Start {
			return x.Start < y.Start
		}
		if x.End-x.Start != y.End-y.Start {
			return x.End-x.Start > y.End-y.Start
		}
		return order[idx[a]] < order[idx[b]]
	})
	out := make([]Finding, 0, len(all))
	end := -1
	for _, i := range idx {
		if f := all[i]; f.Start >= end {
			out = append(out, f)
			end = f.End
		}
	}
	return out
}

// Masker replaces values with placeholders and remembers them, so
// placeholders can be put back where that is allowed. A placeholder is
// derived from the value with a keyed hash (HMAC-SHA256 under the guard's
// key), so a value always gets the same placeholder, in every request and
// turn, and the placeholder reveals nothing about the value to anyone
// without the key. Safe for concurrent use.
type Masker struct {
	key    []byte
	mu     sync.Mutex
	places map[string]string // placeholder -> value
}

// NewMasker returns an empty masker using the guard's key.
func (g *Guard) NewMasker() *Masker {
	return &Masker{key: g.key, places: map[string]string{}}
}

func (m *Masker) placeholder(f Finding, value string) string {
	mac := hmac.New(sha256.New, m.key)
	mac.Write([]byte(value))
	id := hex.EncodeToString(mac.Sum(nil)[:4])
	p := "[masked " + id + ": " + f.Label + "]"
	if f.Category == Secrets {
		p = "[secret " + id + ": " + f.Label + "]"
	}
	m.mu.Lock()
	if len(m.places) < maxRemembered {
		m.places[p] = value
	}
	m.mu.Unlock()
	return p
}

// maxRemembered bounds what one masker keeps for Restore.
const maxRemembered = 10000

// Len is how many values the masker remembers.
func (m *Masker) Len() int {
	m.mu.Lock()
	defer m.mu.Unlock()
	return len(m.places)
}

// Restore puts remembered values back into text. Placeholders it doesn't
// know stay as they are.
func (m *Masker) Restore(text string) string {
	if m == nil || !strings.Contains(text, "[") {
		return text
	}
	m.mu.Lock()
	pairs := make([]string, 0, 2*len(m.places))
	for p, v := range m.places {
		if strings.Contains(text, p) {
			pairs = append(pairs, p, v)
		}
	}
	m.mu.Unlock()
	if len(pairs) == 0 {
		return text
	}
	return strings.NewReplacer(pairs...).Replace(text)
}

// RestoreJSON puts remembered values back into every string in a JSON
// value, such as a tool call's input. Invalid JSON comes back unchanged.
func (m *Masker) RestoreJSON(raw json.RawMessage) json.RawMessage {
	if m == nil || !strings.Contains(string(raw), "[") {
		return raw
	}
	var v any
	if err := json.Unmarshal(raw, &v); err != nil {
		return raw
	}
	var walk func(any) any
	walk = func(x any) any {
		switch t := x.(type) {
		case string:
			return m.Restore(t)
		case []any:
			for i := range t {
				t[i] = walk(t[i])
			}
		case map[string]any:
			for k := range t {
				t[k] = walk(t[k])
			}
		}
		return x
	}
	out, err := json.Marshal(walk(v))
	if err != nil {
		return raw
	}
	return out
}

// Result is what applying the policy to some text found.
type Result struct {
	Findings []Finding
	Text     string // the text to send: masked, withheld or unchanged
	Withheld bool
}

// Withheld is the text sent in place of text that holds blocked content.
func Withheld(what string, blocked []Finding) string {
	return fmt.Sprintf("[%s withheld by this server's sensitive-data policy: it contains %s, which isn't sent to models]", what, Describe(blocked))
}

// Apply scans text and returns what to send: blocked content withholds the
// whole text (what names it in the notice: "tool output", "file"), masked
// content becomes placeholders, and warned content is left as it is.
func (p *Policy) Apply(text, what string, m *Masker) Result {
	fs := p.Scan(text)
	if len(fs) == 0 {
		return Result{Text: text}
	}
	var blocked []Finding
	for _, f := range fs {
		if f.Action == Block {
			blocked = append(blocked, f)
		}
	}
	if len(blocked) > 0 {
		return Result{Findings: fs, Text: Withheld(what, blocked), Withheld: true}
	}
	var b strings.Builder
	last := 0
	for _, f := range fs {
		if f.Action != Mask {
			continue
		}
		b.WriteString(text[last:f.Start])
		b.WriteString(m.placeholder(f, text[f.Start:f.End]))
		last = f.End
	}
	b.WriteString(text[last:])
	return Result{Findings: fs, Text: b.String()}
}

// Summary counts findings by label and action, for people and the audit
// log; it never includes the text found.
type Summary struct {
	Label  string `json:"label"`
	Action Action `json:"action"`
	Count  int    `json:"count"`
}

// Summarize groups findings by label and action, in order of first appearance.
func Summarize(fs []Finding) []Summary {
	var out []Summary
	for _, f := range fs {
		i := slices.IndexFunc(out, func(s Summary) bool { return s.Label == f.Label && s.Action == f.Action })
		if i < 0 {
			out = append(out, Summary{Label: f.Label, Action: f.Action, Count: 1})
		} else {
			out[i].Count++
		}
	}
	return out
}

// Strictest returns the strictest action among findings.
func Strictest(fs []Finding) Action {
	a := Off
	for _, f := range fs {
		if f.Action.rank() > a.rank() {
			a = f.Action
		}
	}
	return a
}

// Describe names what findings are, for people: "a GitHub token and text
// matching “Project Falcon”".
func Describe(fs []Finding) string {
	var uniq []string
	for _, f := range fs {
		d := article(f.Label)
		if f.Category != Secrets {
			d = "text matching “" + f.Label + "”"
		}
		if !slices.Contains(uniq, d) {
			uniq = append(uniq, d)
		}
	}
	switch len(uniq) {
	case 0:
		return "sensitive text"
	case 1:
		return uniq[0]
	}
	return strings.Join(uniq[:len(uniq)-1], ", ") + " and " + uniq[len(uniq)-1]
}

func article(label string) string {
	if label == "" {
		return label
	}
	if strings.ContainsAny(label[:1], "aeioAEIO") {
		return "an " + label
	}
	return "a " + label
}

// digest is a keyed hash of parts (each length-prefixed), used for the
// in-memory cache and audit keys: without this process's random key, a
// cache key can't be matched to the text it stands for.
func (g *Guard) digest(parts ...[]byte) string {
	mac := hmac.New(sha256.New, g.cacheKey)
	var n [8]byte
	for _, p := range parts {
		binary.BigEndian.PutUint64(n[:], uint64(len(p)))
		mac.Write(n[:])
		mac.Write(p)
	}
	return string(mac.Sum(nil))
}

// audit records a finding once per user, label, value and action.
func (g *Guard) audit(userID, surface string, f Finding, value string) {
	if g.Audit == nil {
		return
	}
	key := g.digest([]byte(userID), []byte(f.Label), []byte(f.Action), []byte(value))
	if _, ok := g.seen.get(key); ok {
		return
	}
	g.seen.put(key, struct{}{})
	g.Audit(userID, "guard."+string(f.Action), map[string]any{"category": f.Category, "label": f.Label, "where": surface})
}

// lru is a small bounded cache.
type lru[V any] struct {
	mu    sync.Mutex
	max   int
	items map[string]*entry[V]
	head  *entry[V] // most recent
	tail  *entry[V]
}

type entry[V any] struct {
	key        string
	val        V
	prev, next *entry[V]
}

func newLRU[V any](max int) *lru[V] { return &lru[V]{max: max, items: map[string]*entry[V]{}} }

func (c *lru[V]) get(k string) (V, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	e, ok := c.items[k]
	if !ok {
		var zero V
		return zero, false
	}
	c.front(e)
	return e.val, true
}

func (c *lru[V]) put(k string, v V) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if e, ok := c.items[k]; ok {
		e.val = v
		c.front(e)
		return
	}
	e := &entry[V]{key: k, val: v}
	c.items[k] = e
	c.front(e)
	if len(c.items) > c.max {
		old := c.tail
		c.unlink(old)
		delete(c.items, old.key)
	}
}

func (c *lru[V]) unlink(e *entry[V]) {
	if e.prev != nil {
		e.prev.next = e.next
	} else if c.head == e {
		c.head = e.next
	}
	if e.next != nil {
		e.next.prev = e.prev
	} else if c.tail == e {
		c.tail = e.prev
	}
	e.prev, e.next = nil, nil
}

func (c *lru[V]) front(e *entry[V]) {
	if c.head == e {
		return
	}
	c.unlink(e)
	e.next = c.head
	if c.head != nil {
		c.head.prev = e
	}
	c.head = e
	if c.tail == nil {
		c.tail = e
	}
}

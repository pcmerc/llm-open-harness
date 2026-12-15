// Package office writes Word, Excel, PowerPoint and PDF files from the
// artifacts a chat makes: Markdown documents, spreadsheets and slides. It is
// pure Go with no dependencies and runs no external programs. Nothing it
// writes runs code or loads anything when opened: links are written only for
// http, https and mailto addresses, images in Markdown become their alt
// text, and spreadsheet formulas are limited to an allowlist of functions.
package office

import (
	"strconv"
	"strings"
	"unicode"
	"unicode/utf8"
)

// BlockKind is the kind of a Markdown block.
type BlockKind int

const (
	BlockPara BlockKind = iota
	BlockHeading
	BlockList
	BlockCode
	BlockQuote
	BlockTable
	BlockRule
)

// Align is a table column's alignment.
type Align int

const (
	AlignNone Align = iota
	AlignLeft
	AlignCenter
	AlignRight
)

// Block is one block of a Markdown document.
type Block struct {
	Kind  BlockKind
	Level int    // heading level, 1–6
	Spans []Span // paragraph and heading text

	Ordered bool // list
	Start   int
	Items   []Item

	Lang string // code
	Text string

	Children []Block // quote

	Align  []Align    // table
	Header [][]Span   // table header cells
	Rows   [][][]Span // table rows of cells
}

// Item is a list item. Task is 0 for an ordinary item, 1 for an open
// task ("[ ]") and 2 for a done one ("[x]").
type Item struct {
	Blocks []Block
	Task   int
}

// Span is a run of text in one style. Break is a line break (no text).
type Span struct {
	Text   string
	Bold   bool
	Italic bool
	Code   bool
	Strike bool
	Link   string
	Break  bool
}

// maxDepth bounds nested lists and quotes; deeper ones become text.
const maxDepth = 12

// ParseMarkdown parses Markdown (CommonMark with tables, task lists and
// strikethrough; no raw HTML) into blocks.
func ParseMarkdown(src string) []Block {
	src = strings.ReplaceAll(src, "\r\n", "\n")
	src = strings.ReplaceAll(src, "\r", "\n")
	src = strings.ToValidUTF8(src, "\ufffd")
	src = strings.ReplaceAll(src, "\x00", "\ufffd")
	lines := strings.Split(src, "\n")
	for i, l := range lines {
		lines[i] = expandTabs(l)
	}
	return parseBlocks(lines, 0)
}

// expandTabs turns tabs in a line's indent into spaces (stops of 4).
func expandTabs(l string) string {
	if !strings.Contains(l, "\t") {
		return l
	}
	var b strings.Builder
	col := 0
	for i, r := range l {
		switch r {
		case '\t':
			n := 4 - col%4
			b.WriteString(strings.Repeat(" ", n))
			col += n
		case ' ':
			b.WriteByte(' ')
			col++
		default:
			b.WriteString(l[i:])
			return b.String()
		}
	}
	return b.String()
}

func indentOf(l string) int {
	n := 0
	for n < len(l) && l[n] == ' ' {
		n++
	}
	return n
}

func blank(l string) bool { return strings.TrimSpace(l) == "" }

// fenceOpen reports a code fence: its marker run and info string.
func fenceOpen(l string) (string, string, bool) {
	if indentOf(l) > 3 {
		return "", "", false
	}
	t := strings.TrimLeft(l, " ")
	if len(t) < 3 || (t[0] != '`' && t[0] != '~') {
		return "", "", false
	}
	n := 0
	for n < len(t) && t[n] == t[0] {
		n++
	}
	if n < 3 {
		return "", "", false
	}
	info := strings.TrimSpace(t[n:])
	if t[0] == '`' && strings.Contains(info, "`") {
		return "", "", false
	}
	return t[:n], info, true
}

func fenceClose(l, fence string) bool {
	if indentOf(l) > 3 {
		return false
	}
	t := strings.TrimSpace(l)
	return len(t) >= len(fence) && strings.Trim(t, fence[:1]) == ""
}

func isRule(l string) bool {
	if indentOf(l) > 3 {
		return false
	}
	t := strings.ReplaceAll(strings.TrimSpace(l), " ", "")
	if len(t) < 3 {
		return false
	}
	c := t[0]
	return (c == '-' || c == '*' || c == '_') && strings.Trim(t, string(c)) == ""
}

func atxHeading(l string) (int, string, bool) {
	if indentOf(l) > 3 {
		return 0, "", false
	}
	t := strings.TrimLeft(l, " ")
	n := 0
	for n < len(t) && t[n] == '#' {
		n++
	}
	if n == 0 || n > 6 || (n < len(t) && t[n] != ' ') {
		return 0, "", false
	}
	text := strings.TrimSpace(t[n:])
	// A closing run of #s preceded by a space is dropped.
	if k := strings.TrimRight(text, "#"); k != text && (k == "" || strings.HasSuffix(k, " ")) {
		text = strings.TrimSpace(k)
	}
	return n, text, true
}

// listMarker reports a list item's marker: ordered or not, its number, and
// the column its content starts at.
func listMarker(l string) (ordered bool, num, content int, ok bool) {
	ind := indentOf(l)
	t := l[ind:]
	if t == "" {
		return false, 0, 0, false
	}
	w := 0
	switch {
	case t[0] == '-' || t[0] == '*' || t[0] == '+':
		w = 1
	default:
		d := 0
		for d < len(t) && d < 9 && t[d] >= '0' && t[d] <= '9' {
			d++
		}
		if d == 0 || d >= len(t) || (t[d] != '.' && t[d] != ')') {
			return false, 0, 0, false
		}
		num, _ = strconv.Atoi(t[:d])
		ordered, w = true, d+1
	}
	rest := t[w:]
	if rest != "" && rest[0] != ' ' {
		return false, 0, 0, false
	}
	sp := indentOf(rest)
	if rest == "" || blank(rest) {
		sp = 1
	} else if sp > 4 {
		sp = 1
	}
	return ordered, num, ind + w + sp, true
}

var delimRow = func(l string) ([]Align, bool) {
	t := strings.TrimSpace(l)
	if !strings.Contains(t, "-") || strings.Trim(t, "|-: ") != "" {
		return nil, false
	}
	t = strings.TrimPrefix(strings.TrimSuffix(t, "|"), "|")
	var out []Align
	for _, c := range strings.Split(t, "|") {
		c = strings.TrimSpace(c)
		if c == "" || strings.Trim(c, ":") == "" || strings.Trim(c, "-:") != "" {
			return nil, false
		}
		a := AlignNone
		switch {
		case strings.HasPrefix(c, ":") && strings.HasSuffix(c, ":"):
			a = AlignCenter
		case strings.HasSuffix(c, ":"):
			a = AlignRight
		case strings.HasPrefix(c, ":"):
			a = AlignLeft
		}
		out = append(out, a)
	}
	return out, true
}

// splitRow splits a table row into its cells (\| is a literal bar).
func splitRow(l string) []string {
	t := strings.TrimSpace(l)
	t = strings.TrimPrefix(t, "|")
	if strings.HasSuffix(t, "|") && !strings.HasSuffix(t, `\|`) {
		t = t[:len(t)-1]
	}
	var cells []string
	var b strings.Builder
	for i := 0; i < len(t); i++ {
		switch {
		case t[i] == '\\' && i+1 < len(t) && t[i+1] == '|':
			b.WriteByte('|')
			i++
		case t[i] == '|':
			cells = append(cells, strings.TrimSpace(b.String()))
			b.Reset()
		default:
			b.WriteByte(t[i])
		}
	}
	return append(cells, strings.TrimSpace(b.String()))
}

func tableStart(lines []string, i int) ([]Align, bool) {
	if i+1 >= len(lines) || !strings.Contains(lines[i], "|") || indentOf(lines[i]) > 3 {
		return nil, false
	}
	al, ok := delimRow(lines[i+1])
	if !ok || len(al) != len(splitRow(lines[i])) {
		return nil, false
	}
	return al, true
}

// interrupts reports a line that ends a paragraph.
func interrupts(lines []string, i int) bool {
	l := lines[i]
	if blank(l) || isRule(l) {
		return true
	}
	if _, _, ok := atxHeading(l); ok {
		return true
	}
	if _, _, ok := fenceOpen(l); ok {
		return true
	}
	if t := strings.TrimLeft(l, " "); strings.HasPrefix(t, ">") && indentOf(l) <= 3 {
		return true
	}
	if ord, n, _, ok := listMarker(l); ok && indentOf(l) <= 3 && !blank(l[indentOf(l):][1:]) && (!ord || n == 1) {
		return true
	}
	_, ok := tableStart(lines, i)
	return ok
}

func parseBlocks(lines []string, depth int) []Block {
	var out []Block
	for i := 0; i < len(lines); {
		l := lines[i]
		if blank(l) {
			i++
			continue
		}
		if fence, info, ok := fenceOpen(l); ok {
			ind := indentOf(l)
			var body []string
			j := i + 1
			for ; j < len(lines) && !fenceClose(lines[j], fence); j++ {
				x := lines[j]
				k := min(indentOf(x), ind)
				body = append(body, x[k:])
			}
			lang := strings.Fields(info)
			b := Block{Kind: BlockCode, Text: strings.Join(body, "\n")}
			if len(lang) > 0 {
				b.Lang = lang[0]
			}
			out = append(out, b)
			i = j + 1
			continue
		}
		if lvl, text, ok := atxHeading(l); ok {
			out = append(out, Block{Kind: BlockHeading, Level: lvl, Spans: ParseInline(text)})
			i++
			continue
		}
		if isRule(l) {
			out = append(out, Block{Kind: BlockRule})
			i++
			continue
		}
		if t := strings.TrimLeft(l, " "); strings.HasPrefix(t, ">") && indentOf(l) <= 3 {
			var inner []string
			j := i
			for ; j < len(lines); j++ {
				x := strings.TrimLeft(lines[j], " ")
				if strings.HasPrefix(x, ">") {
					x = strings.TrimPrefix(x[1:], " ")
					inner = append(inner, x)
					continue
				}
				// A lazy continuation line carries on the quote's paragraph.
				if !blank(lines[j]) && len(inner) > 0 && !blank(inner[len(inner)-1]) && !interrupts(lines, j) {
					inner = append(inner, lines[j])
					continue
				}
				break
			}
			if depth >= maxDepth {
				out = append(out, Block{Kind: BlockPara, Spans: []Span{{Text: strings.Join(inner, " ")}}})
			} else {
				out = append(out, Block{Kind: BlockQuote, Children: parseBlocks(inner, depth+1)})
			}
			i = j
			continue
		}
		if al, ok := tableStart(lines, i); ok {
			t := Block{Kind: BlockTable, Align: al}
			for _, c := range padCells(splitRow(l), len(al)) {
				t.Header = append(t.Header, ParseInline(c))
			}
			j := i + 2
			for ; j < len(lines) && !blank(lines[j]) && strings.Contains(lines[j], "|"); j++ {
				var row [][]Span
				for _, c := range padCells(splitRow(lines[j]), len(al)) {
					row = append(row, ParseInline(c))
				}
				t.Rows = append(t.Rows, row)
			}
			out = append(out, t)
			i = j
			continue
		}
		if ord, num, _, ok := listMarker(l); ok && indentOf(l) <= 3 {
			b, j := parseList(lines, i, ord, num, depth)
			out = append(out, b)
			i = j
			continue
		}
		// A paragraph, or a setext heading.
		j := i + 1
		para := []string{strings.TrimLeft(l, " ")}
		for ; j < len(lines); j++ {
			x := strings.TrimSpace(lines[j])
			if x != "" && strings.Trim(x, "=") == "" {
				out = append(out, Block{Kind: BlockHeading, Level: 1, Spans: ParseInline(strings.Join(para, "\n"))})
				para = nil
				j++
				break
			}
			if x != "" && strings.Trim(x, "-") == "" && indentOf(lines[j]) <= 3 {
				out = append(out, Block{Kind: BlockHeading, Level: 2, Spans: ParseInline(strings.Join(para, "\n"))})
				para = nil
				j++
				break
			}
			if interrupts(lines, j) {
				break
			}
			para = append(para, strings.TrimLeft(lines[j], " "))
		}
		if para != nil {
			// Keep two trailing spaces (a hard break) on all but the last line.
			out = append(out, Block{Kind: BlockPara, Spans: ParseInline(strings.Join(para, "\n"))})
		}
		i = j
	}
	return out
}

func padCells(c []string, n int) []string {
	for len(c) < n {
		c = append(c, "")
	}
	return c[:n]
}

// parseList reads a list starting at line i.
func parseList(lines []string, i int, ordered bool, start, depth int) (Block, int) {
	b := Block{Kind: BlockList, Ordered: ordered, Start: start}
	baseIndent := indentOf(lines[i])
	j := i
	for j < len(lines) {
		ord, _, content, ok := listMarker(lines[j])
		if !ok || ord != ordered || indentOf(lines[j]) > baseIndent+1 || indentOf(lines[j]) < baseIndent || isRule(lines[j]) {
			break
		}
		first := ""
		if content < len(lines[j]) {
			first = lines[j][content:]
		}
		item := []string{first}
		k := j + 1
		for ; k < len(lines); k++ {
			x := lines[k]
			if blank(x) {
				// A blank line ends the item unless more indented content follows.
				n := k + 1
				for n < len(lines) && blank(lines[n]) {
					n++
				}
				if n < len(lines) && indentOf(lines[n]) >= content {
					for ; k < n; k++ {
						item = append(item, "")
					}
					k--
					continue
				}
				break
			}
			if indentOf(x) >= content {
				item = append(item, x[content:])
				continue
			}
			// A lazy continuation of the item's paragraph.
			if !interrupts(lines, k) && len(item) > 0 && !blank(item[len(item)-1]) {
				if _, _, _, ok := listMarker(x); !ok {
					item = append(item, strings.TrimLeft(x, " "))
					continue
				}
			}
			break
		}
		it := Item{}
		if t := strings.TrimLeft(item[0], " "); len(t) >= 3 && t[0] == '[' && t[2] == ']' && (len(t) == 3 || t[3] == ' ') {
			switch t[1] {
			case ' ':
				it.Task = 1
			case 'x', 'X':
				it.Task = 2
			}
			if it.Task != 0 {
				item[0] = strings.TrimLeft(t[3:], " ")
			}
		}
		if depth >= maxDepth {
			it.Blocks = []Block{{Kind: BlockPara, Spans: []Span{{Text: strings.Join(item, " ")}}}}
		} else {
			it.Blocks = parseBlocks(item, depth+1)
		}
		b.Items = append(b.Items, it)
		j = k
		// Blank lines between items keep the list going.
		n := j
		for n < len(lines) && blank(lines[n]) {
			n++
		}
		if n < len(lines) && n > j {
			if o, _, _, ok := listMarker(lines[n]); ok && o == ordered && indentOf(lines[n]) == baseIndent {
				j = n
			}
		}
	}
	return b, j
}

// ---------- inline ----------

type tokKind int

const (
	tText tokKind = iota
	tCode
	tBreak
	tDelim
	tSpans // a link or image, already parsed
)

type tok struct {
	kind   tokKind
	text   string
	ch     byte
	n      int // delimiter chars left
	open   bool
	close  bool
	opens  []int // emphasis this opener starts: 1 italic, 2 bold, 3 strike
	closes []int
	spans  []Span
}

// ParseInline parses Markdown inline text into styled spans.
func ParseInline(s string) []Span {
	return parseInline(s, 0)
}

func parseInline(s string, depth int) []Span {
	toks := tokenize(s, depth)
	matchEmphasis(toks)
	return flatten(toks)
}

func isPunct(r rune) bool { return unicode.IsPunct(r) || unicode.IsSymbol(r) }

// codeSpans finds the code spans in s: a map from each opening run's
// position to the end of its closing run.
func codeSpans(s string) map[int]int {
	out := map[int]int{}
	type run struct{ pos, n int }
	var runs []run
	for i := 0; i < len(s); {
		if s[i] == '\\' {
			i += 2
			continue
		}
		if s[i] != '`' {
			i++
			continue
		}
		j := i
		for j < len(s) && s[j] == '`' {
			j++
		}
		runs = append(runs, run{i, j - i})
		i = j
	}
	// Pair each run with the next run of the same length.
	next := map[int][]int{}
	for k := len(runs) - 1; k >= 0; k-- {
		next[runs[k].n] = append(next[runs[k].n], k)
	}
	used := make([]bool, len(runs))
	for k, r := range runs {
		if used[k] {
			continue
		}
		lst := next[r.n]
		for len(lst) > 0 && lst[len(lst)-1] <= k {
			lst = lst[:len(lst)-1]
		}
		next[r.n] = lst
		if len(lst) == 0 {
			continue
		}
		m := lst[len(lst)-1]
		next[r.n] = lst[:len(lst)-1]
		used[k], used[m] = true, true
		out[r.pos] = runs[m].pos + runs[m].n
		// Runs between the pair are inside the span.
		for q := k + 1; q < m; q++ {
			used[q] = true
		}
	}
	return out
}

// brackets pairs [ and ] (outside code spans and escapes).
func brackets(s string, code map[int]int) map[int]int {
	out := map[int]int{}
	var stack []int
	for i := 0; i < len(s); i++ {
		switch s[i] {
		case '\\':
			i++
		case '`':
			if end, ok := code[i]; ok {
				i = end - 1
			}
		case '[':
			stack = append(stack, i)
		case ']':
			if len(stack) > 0 {
				out[stack[len(stack)-1]] = i
				stack = stack[:len(stack)-1]
			}
		}
	}
	return out
}

// maxURL bounds a link's address and title, so a malformed link can't
// make parsing slow.
const maxURL = 2048

// linkDest parses "(url "title")" at s[i:], returning the URL and the end.
func linkDest(s string, i int) (string, int, bool) {
	if i >= len(s) || s[i] != '(' {
		return "", 0, false
	}
	j := i + 1
	for j < len(s) && (s[j] == ' ' || s[j] == '\n') {
		j++
	}
	var dest string
	if j < len(s) && s[j] == '<' {
		k := strings.IndexAny(s[j+1:min(len(s), j+1+maxURL)], ">\n")
		if k < 0 || s[j+1+k] != '>' {
			return "", 0, false
		}
		dest = s[j+1 : j+1+k]
		j += k + 2
	} else {
		depth := 0
		k := j
		for ; k < len(s) && k-j <= maxURL; k++ {
			c := s[k]
			if c == '\\' && k+1 < len(s) {
				k++
				continue
			}
			if c == ' ' || c == '\n' || c < 0x20 {
				break
			}
			if c == '(' {
				depth++
			} else if c == ')' {
				if depth == 0 {
					break
				}
				depth--
			}
		}
		dest = s[j:k]
		j = k
	}
	for j < len(s) && (s[j] == ' ' || s[j] == '\n') {
		j++
	}
	if j < len(s) && (s[j] == '"' || s[j] == '\'') {
		q := s[j]
		k := strings.IndexByte(s[j+1:min(len(s), j+1+maxURL)], q)
		if k < 0 {
			return "", 0, false
		}
		j += k + 2
		for j < len(s) && (s[j] == ' ' || s[j] == '\n') {
			j++
		}
	}
	if j >= len(s) || s[j] != ')' {
		return "", 0, false
	}
	return unescape(dest), j + 1, true
}

func unescape(s string) string {
	if !strings.ContainsAny(s, `\&`) {
		return s
	}
	var b strings.Builder
	for i := 0; i < len(s); i++ {
		if s[i] == '\\' && i+1 < len(s) && isASCIIPunct(s[i+1]) {
			b.WriteByte(s[i+1])
			i++
			continue
		}
		if s[i] == '&' {
			if r, n := entity(s[i:]); n > 0 {
				b.WriteString(r)
				i += n - 1
				continue
			}
		}
		b.WriteByte(s[i])
	}
	return b.String()
}

func isASCIIPunct(c byte) bool {
	return c >= '!' && c <= '/' || c >= ':' && c <= '@' || c >= '[' && c <= '`' || c >= '{' && c <= '~'
}

var entities = map[string]string{"amp": "&", "lt": "<", "gt": ">", "quot": `"`, "apos": "'", "nbsp": "\u00a0",
	"copy": "©", "reg": "®", "trade": "™", "mdash": "—", "ndash": "–", "hellip": "…", "laquo": "«", "raquo": "»",
	"euro": "€", "pound": "£", "yen": "¥", "deg": "°", "times": "×", "divide": "÷", "middot": "·", "bull": "•",
	"larr": "←", "rarr": "→", "uarr": "↑", "darr": "↓", "check": "✓"}

// entity decodes an HTML entity at the start of s.
func entity(s string) (string, int) {
	end := strings.IndexByte(s, ';')
	if end < 2 || end > 10 {
		return "", 0
	}
	name := s[1:end]
	if name[0] == '#' {
		var n uint64
		var err error
		if len(name) > 1 && (name[1] == 'x' || name[1] == 'X') {
			n, err = strconv.ParseUint(name[2:], 16, 32)
		} else {
			n, err = strconv.ParseUint(name[1:], 10, 32)
		}
		if err != nil || n == 0 || n > unicode.MaxRune || (n >= 0xD800 && n <= 0xDFFF) {
			return "", 0
		}
		return string(rune(n)), end + 1
	}
	if r, ok := entities[name]; ok {
		return r, end + 1
	}
	return "", 0
}

// bareURL is the length of an http(s) URL at s[i:], or 0.
func bareURL(s string, i int) int {
	if !strings.HasPrefix(s[i:], "http://") && !strings.HasPrefix(s[i:], "https://") {
		return 0
	}
	if i > 0 {
		if r, _ := utf8.DecodeLastRuneInString(s[:i]); unicode.IsLetter(r) || unicode.IsDigit(r) {
			return 0
		}
	}
	j := i
	for j < len(s) && s[j] > ' ' && s[j] != '<' && s[j] != '>' && s[j] != '`' {
		j++
	}
	u := s[i:j]
	for len(u) > 0 {
		c := u[len(u)-1]
		if strings.IndexByte("?!.,:;*_~'\"", c) >= 0 {
			u = u[:len(u)-1]
			continue
		}
		if c == ')' && strings.Count(u, "(") < strings.Count(u, ")") {
			u = u[:len(u)-1]
			continue
		}
		break
	}
	if len(u) <= len("https://") {
		return 0
	}
	return len(u)
}

func tokenize(s string, depth int) []tok {
	code := codeSpans(s)
	br := brackets(s, code)
	var toks []tok
	var text strings.Builder
	flush := func() {
		if text.Len() > 0 {
			toks = append(toks, tok{kind: tText, text: text.String()})
			text.Reset()
		}
	}
	for i := 0; i < len(s); {
		c := s[i]
		switch {
		case c == '\\' && i+1 < len(s) && s[i+1] == '\n':
			flush()
			toks = append(toks, tok{kind: tBreak})
			i += 2
		case c == '\\' && i+1 < len(s) && isASCIIPunct(s[i+1]):
			text.WriteByte(s[i+1])
			i += 2
		case c == '`':
			if end, ok := code[i]; ok {
				n := 0
				for s[i+n] == '`' {
					n++
				}
				body := strings.ReplaceAll(s[i+n:end-n], "\n", " ")
				if len(body) >= 2 && body[0] == ' ' && body[len(body)-1] == ' ' && strings.Trim(body, " ") != "" {
					body = body[1 : len(body)-1]
				}
				flush()
				toks = append(toks, tok{kind: tCode, text: body})
				i = end
				continue
			}
			j := i
			for j < len(s) && s[j] == '`' {
				j++
			}
			text.WriteString(s[i:j])
			i = j
		case c == '\n':
			// Two trailing spaces make a hard break; otherwise a space.
			t := text.String()
			if strings.HasSuffix(t, "  ") {
				text.Reset()
				text.WriteString(strings.TrimRight(t, " "))
				flush()
				toks = append(toks, tok{kind: tBreak})
			} else {
				text.Reset()
				text.WriteString(strings.TrimRight(t, " "))
				text.WriteByte(' ')
			}
			i++
			for i < len(s) && s[i] == ' ' {
				i++
			}
		case c == '&':
			if r, n := entity(s[i:]); n > 0 {
				text.WriteString(r)
				i += n
			} else {
				text.WriteByte(c)
				i++
			}
		case c == '<':
			// An autolink: <https://…> or <mailto:…>.
			if k := strings.IndexByte(s[i:], '>'); k > 0 {
				u := s[i+1 : i+k]
				if !strings.ContainsAny(u, " <\n") && (strings.HasPrefix(u, "http://") || strings.HasPrefix(u, "https://") || strings.HasPrefix(u, "mailto:")) {
					flush()
					toks = append(toks, tok{kind: tSpans, spans: []Span{{Text: strings.TrimPrefix(u, "mailto:"), Link: u}}})
					i += k + 1
					continue
				}
				// Inline HTML such as <br> is a break; other tags are dropped.
				tag := strings.ToLower(strings.TrimSpace(u))
				if tag == "br" || tag == "br/" || tag == "br /" {
					flush()
					toks = append(toks, tok{kind: tBreak})
					i += k + 1
					continue
				}
			}
			text.WriteByte(c)
			i++
		case c == '[' || (c == '!' && i+1 < len(s) && s[i+1] == '['):
			img := c == '!'
			o := i
			if img {
				o++
			}
			if cl, ok := br[o]; ok && depth < 4 {
				if dest, end, ok := linkDest(s, cl+1); ok {
					inner := s[o+1 : cl]
					flush()
					if img {
						alt := plainText(parseInline(inner, depth+1))
						if alt == "" {
							alt = "image"
						}
						toks = append(toks, tok{kind: tSpans, spans: []Span{{Text: "[" + alt + "]", Italic: true}}})
					} else {
						sp := parseInline(inner, depth+1)
						for k := range sp {
							if sp[k].Link == "" {
								sp[k].Link = dest
							}
						}
						toks = append(toks, tok{kind: tSpans, spans: sp})
					}
					i = end
					continue
				}
			}
			text.WriteByte(c)
			i++
		case c == '*' || c == '_' || c == '~':
			j := i
			for j < len(s) && s[j] == c {
				j++
			}
			n := j - i
			if c == '~' && n != 2 {
				text.WriteString(s[i:j])
				i = j
				continue
			}
			prev, next := ' ', ' '
			if i > 0 {
				prev, _ = utf8.DecodeLastRuneInString(s[:i])
			}
			if j < len(s) {
				next, _ = utf8.DecodeRuneInString(s[j:])
			}
			left := !unicode.IsSpace(next) && (!isPunct(next) || unicode.IsSpace(prev) || isPunct(prev))
			right := !unicode.IsSpace(prev) && (!isPunct(prev) || unicode.IsSpace(next) || isPunct(next))
			open, close := left, right
			if c == '_' {
				open = left && (!right || isPunct(prev))
				close = right && (!left || isPunct(next))
			}
			flush()
			toks = append(toks, tok{kind: tDelim, ch: c, n: n, open: open, close: close})
			i = j
		case c == 'h':
			if n := bareURL(s, i); n > 0 {
				flush()
				toks = append(toks, tok{kind: tSpans, spans: []Span{{Text: s[i : i+n], Link: s[i : i+n]}}})
				i += n
				continue
			}
			text.WriteByte(c)
			i++
		default:
			text.WriteByte(c)
			i++
		}
	}
	flush()
	// Trailing spaces at the end of the text are dropped.
	if n := len(toks); n > 0 && toks[n-1].kind == tText {
		toks[n-1].text = strings.TrimRight(toks[n-1].text, " ")
	}
	return toks
}

// matchEmphasis pairs emphasis delimiters (CommonMark's algorithm, without
// the "multiple of 3" rule), in linear time.
func matchEmphasis(toks []tok) {
	var stack []int // indices of open delimiters
	bottom := map[byte]int{}
	for i := range toks {
		t := &toks[i]
		if t.kind != tDelim {
			continue
		}
		if t.close {
			for t.n > 0 {
				found := -1
				for k := len(stack) - 1; k >= bottom[t.ch]; k-- {
					o := &toks[stack[k]]
					if o.ch == t.ch && o.n > 0 {
						found = k
						break
					}
				}
				if found < 0 {
					bottom[t.ch] = len(stack)
					break
				}
				o := &toks[stack[found]]
				use, kind := 1, 1
				if t.ch == '~' {
					use, kind = 2, 3
				} else if o.n >= 2 && t.n >= 2 {
					use, kind = 2, 2
				}
				o.n -= use
				t.n -= use
				o.opens = append(o.opens, kind)
				t.closes = append(t.closes, kind)
				// Delimiters between the pair can no longer match.
				stack = stack[:found+1]
				if o.n == 0 {
					stack = stack[:found]
				}
				for c, b := range bottom {
					if b > len(stack) {
						bottom[c] = len(stack)
					}
				}
			}
		}
		if t.open && t.n > 0 {
			stack = append(stack, i)
		}
	}
}

func flatten(toks []tok) []Span {
	var out []Span
	var bold, italic, strike int
	// Text of the same style is gathered in buf and joined once.
	var cur Span
	var buf strings.Builder
	have := false
	flush := func() {
		if have {
			cur.Text = buf.String()
			out = append(out, cur)
			buf.Reset()
			have = false
		}
	}
	add := func(sp Span) {
		if sp.Break {
			flush()
			out = append(out, sp)
			return
		}
		if sp.Text == "" {
			return
		}
		if have && sameStyle(cur, sp) {
			buf.WriteString(sp.Text)
			return
		}
		flush()
		cur, have = sp, true
		buf.WriteString(sp.Text)
	}
	style := func(sp Span) Span {
		sp.Bold = sp.Bold || bold > 0
		sp.Italic = sp.Italic || italic > 0
		sp.Strike = sp.Strike || strike > 0
		return sp
	}
	mark := func(kind, d int) {
		switch kind {
		case 1:
			italic += d
		case 2:
			bold += d
		case 3:
			strike += d
		}
	}
	for _, t := range toks {
		switch t.kind {
		case tText:
			add(style(Span{Text: t.text}))
		case tCode:
			add(style(Span{Text: t.text, Code: true}))
		case tBreak:
			add(Span{Break: true})
		case tSpans:
			for _, sp := range t.spans {
				add(style(sp))
			}
		case tDelim:
			for _, k := range t.closes {
				mark(k, -1)
			}
			if t.n > 0 {
				add(style(Span{Text: strings.Repeat(string(t.ch), t.n)}))
			}
			for k := len(t.opens) - 1; k >= 0; k-- {
				mark(t.opens[k], 1)
			}
		}
	}
	flush()
	return out
}

func sameStyle(a, b Span) bool {
	return a.Bold == b.Bold && a.Italic == b.Italic && a.Code == b.Code && a.Strike == b.Strike && a.Link == b.Link
}

// plainText is the text of spans, with breaks as spaces.
func plainText(sp []Span) string {
	var b strings.Builder
	for _, s := range sp {
		if s.Break {
			b.WriteByte(' ')
			continue
		}
		b.WriteString(s.Text)
	}
	return b.String()
}

// PlainText is the text of spans, with breaks as spaces.
func PlainText(sp []Span) string { return plainText(sp) }

// SafeLink returns u when it is an http, https or mailto address (the
// only links written into files), else "".
func SafeLink(u string) string {
	u = strings.TrimSpace(u)
	if len(u) > 2048 || strings.ContainsAny(u, " \n\r\t\x00") {
		return ""
	}
	l := strings.ToLower(u)
	if strings.HasPrefix(l, "http://") || strings.HasPrefix(l, "https://") || strings.HasPrefix(l, "mailto:") {
		return u
	}
	return ""
}

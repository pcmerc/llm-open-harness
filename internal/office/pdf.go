package office

import (
	"bytes"
	"compress/zlib"
	"crypto/sha256"
	"errors"
	"fmt"
	"io"
	"math"
	"sort"
	"strconv"
	"strings"
	"time"
	"unicode"
	"unicode/utf16"
	"unicode/utf8"
)

// PDFOptions sets up a PDF.
type PDFOptions struct {
	Title    string
	PageSize string // "a4" (default) or "letter"
	Font     *Font  // optional: text the built-in fonts can't show
}

// ErrTooLong is returned for a document too long to lay out as a PDF.
var ErrTooLong = errors.New("the document is too long for a PDF")

// maxPages bounds a PDF.
const maxPages = 3000

var winAnsiByRune = func() map[rune]byte {
	m := map[rune]byte{}
	for c, r := range winAnsiRune {
		if r != 0 {
			m[rune(r)] = byte(c)
		}
	}
	return m
}()

// fallbacks are stand-ins for common characters the built-in fonts lack.
var fallbacks = map[rune]string{
	'‐': "-", '‑': "-", '‒': "-", '−': "-", '―': "—",
	'\u2002': " ", '\u2003': " ", '\u2009': " ", '\u202f': " ", '\u2007': " ", '\u3000': " ",
	'→': "->", '←': "<-", '↔': "<->", '⇒': "=>", '≤': "<=", '≥': ">=", '≠': "!=",
	'≈': "~", '′': "'", '″': "\"", '✓': "v", '✔': "v", '✗': "x", '✘': "x",
	'●': "•", '◦': "-", '∙': "·", '·': "·", '⁃': "-", '▪': "•", '■': "•",
	'‛': "'", '‟': "\"", '∕': "/", '⁄': "/",
}

// Text styles. Fonts 0–7 are the built-in ones (Helvetica and Courier, in
// regular, bold, oblique and bold oblique); 8 is the embedded font.
type tstyle struct {
	size   float64
	bold   bool
	italic bool
	mono   bool
	strike bool
	codeBG bool
	gray   float64 // text colour, 0 black
	link   string
}

func (s tstyle) coreFont() int {
	f := 0
	if s.mono {
		f = 4
	}
	if s.bold {
		f++
	}
	if s.italic {
		f += 2
	}
	return f
}

var coreNames = [8]string{"Helvetica", "Helvetica-Bold", "Helvetica-Oblique", "Helvetica-BoldOblique",
	"Courier", "Courier-Bold", "Courier-Oblique", "Courier-BoldOblique"}

// run is text in one font: WinAnsi bytes (core) or glyph numbers (ttf).
type run struct {
	ttf     bool
	data    []byte
	glyphs  []uint16
	runes   []rune // for ttf: each glyph's character, for copying text
	w       float64
	missing int
}

type pdfPage struct {
	w, h  float64
	buf   bytes.Buffer
	links []pdfLink
}

type pdfLink struct {
	x0, y0, x1, y1 float64
	url            string
}

type outline struct {
	title string
	level int
	page  int
	y     float64
}

type pdfDoc struct {
	font      *Font
	pages     []*pdfPage
	usedCore  [8]bool
	glyphs    map[uint16]rune
	missing   int
	outlines  []outline
	measuring bool // laying out only to measure: nothing is counted
}

func newPDFDoc(font *Font) *pdfDoc { return &pdfDoc{font: font, glyphs: map[uint16]rune{}} }

// runs splits text into runs by the font that can show each character.
func (d *pdfDoc) runs(s string, st tstyle) []run {
	var out []run
	var cur *run
	push := func(ttf bool) *run {
		if cur == nil || cur.ttf != ttf {
			out = append(out, run{ttf: ttf})
			cur = &out[len(out)-1]
		}
		return cur
	}
	cf := st.coreFont()
	var addRune func(r rune, depth int)
	addRune = func(r rune, depth int) {
		switch r {
		case '\u200b', '\u200c', '\u200d', '\ufeff', '\u00ad', '\u2060':
			return
		case '\t':
			r = ' '
		}
		if b, ok := winAnsiByRune[r]; ok {
			c := push(false)
			c.data = append(c.data, b)
			c.w += coreWidth(cf, b) * st.size / 1000
			return
		}
		if d.font != nil {
			if g, ok := d.font.Glyph(r); ok {
				c := push(true)
				c.glyphs = append(c.glyphs, g)
				c.runes = append(c.runes, r)
				c.w += d.font.Advance(g) * st.size / 1000
				return
			}
		}
		if fb, ok := fallbacks[r]; ok && depth == 0 {
			for _, x := range fb {
				addRune(x, 1)
			}
			return
		}
		if unicode.IsControl(r) || unicode.Is(unicode.Mn, r) {
			return
		}
		c := push(false)
		c.data = append(c.data, '?')
		c.w += coreWidth(cf, '?') * st.size / 1000
		c.missing++
	}
	for _, r := range s {
		addRune(r, 0)
	}
	return out
}

func coreWidth(font int, b byte) float64 {
	switch {
	case font >= 4:
		return 600
	case font == 1 || font == 3:
		return float64(helveticaBoldWidths[b])
	default:
		return float64(helveticaWidths[b])
	}
}

func (d *pdfDoc) width(s string, st tstyle) float64 {
	w := 0.0
	for _, r := range d.runs(s, st) {
		w += r.w
	}
	return w
}

// text draws s at (x, y) on page p and returns its width.
func (d *pdfDoc) text(p *pdfPage, x, y float64, s string, st tstyle) float64 {
	start := x
	for _, r := range d.runs(s, st) {
		if !d.measuring {
			d.missing += r.missing
		}
		if r.ttf {
			for i, g := range r.glyphs {
				d.glyphs[g] = r.runes[i]
			}
			fmt.Fprintf(&p.buf, "BT /FU %s Tf ", num(st.size))
			if st.bold {
				fmt.Fprintf(&p.buf, "2 Tr %s w ", num(st.size*0.03))
			}
			skew := 0.0
			if st.italic {
				skew = 0.2
			}
			fmt.Fprintf(&p.buf, "1 0 %s 1 %s %s Tm <", num(skew), num(x), num(y))
			for _, g := range r.glyphs {
				fmt.Fprintf(&p.buf, "%04X", g)
			}
			p.buf.WriteString("> Tj ET\n")
		} else {
			f := st.coreFont()
			d.usedCore[f] = true
			fmt.Fprintf(&p.buf, "BT /F%d %s Tf %s %s Td <%X> Tj ET\n", f+1, num(st.size), num(x), num(y), r.data)
		}
		x += r.w
	}
	return x - start
}

func num(v float64) string {
	if math.IsNaN(v) || math.IsInf(v, 0) {
		v = 0
	}
	s := strconv.FormatFloat(v, 'f', 2, 64)
	s = strings.TrimRight(strings.TrimRight(s, "0"), ".")
	if s == "" || s == "-" || s == "-0" {
		return "0"
	}
	return s
}

// ---------- line breaking ----------

// frag is styled text to lay out (or a line break).
type frag struct {
	text string
	st   tstyle
	br   bool
}

type lineItem struct {
	text string
	st   tstyle
	w    float64
}

type textLine struct {
	items []lineItem
	w     float64 // without trailing spaces
	size  float64 // largest text size
}

func isCJK(r rune) bool {
	return unicode.In(r, unicode.Han, unicode.Hiragana, unicode.Katakana, unicode.Hangul) ||
		r >= 0x3000 && r <= 0x303F || r >= 0xFF00 && r <= 0xFFEF
}

// pieces splits text where a line may break: after spaces, hyphens and
// slashes, and around CJK characters.
func pieces(s string) []string {
	var out []string
	start := 0
	prevCJK := false
	for i, r := range s {
		cjk := isCJK(r)
		if i > start && (cjk || prevCJK) {
			out = append(out, s[start:i])
			start = i
		}
		prevCJK = cjk
		n := i + utf8.RuneLen(r)
		if r == ' ' || r == '-' || r == '/' {
			// Keep a run of spaces together.
			if r == ' ' && n < len(s) && s[n] == ' ' {
				continue
			}
			out = append(out, s[start:n])
			start = n
		}
	}
	if start < len(s) {
		out = append(out, s[start:])
	}
	return out
}

// breakLines fills lines of at most width.
func (d *pdfDoc) breakLines(frags []frag, width float64) []textLine {
	var lines []textLine
	var cur textLine
	trail := 0.0 // width of trailing spaces on cur
	push := func() {
		cur.w -= trail
		if len(cur.items) > 0 {
			last := &cur.items[len(cur.items)-1]
			t := strings.TrimRight(last.text, " ")
			last.w -= trail
			last.text = t
		}
		lines = append(lines, cur)
		cur, trail = textLine{}, 0
	}
	add := func(text string, st tstyle, w float64) {
		if n := len(cur.items); n > 0 && cur.items[n-1].st == st {
			cur.items[n-1].text += text
			cur.items[n-1].w += w
		} else {
			cur.items = append(cur.items, lineItem{text, st, w})
		}
		cur.w += w
		if st.size > cur.size {
			cur.size = st.size
		}
		if strings.TrimRight(text, " ") == "" {
			trail += w
		} else {
			tw := strings.TrimRight(text, " ")
			trail = w - d.width(tw, st)
		}
	}
	for _, f := range frags {
		if f.br {
			if cur.size == 0 {
				cur.size = f.st.size
			}
			push()
			continue
		}
		for _, p := range pieces(f.text) {
			w := d.width(p, f.st)
			core := strings.TrimRight(p, " ")
			cw := w
			if core != p {
				cw = d.width(core, f.st)
			}
			if len(cur.items) > 0 && cur.w-trail+cw > width {
				push()
			}
			if len(cur.items) == 0 && core == "" {
				continue // no spaces at the start of a line
			}
			if cw > width {
				// A word wider than the line: break it anywhere.
				var b strings.Builder
				bw := 0.0
				for _, r := range p {
					rw := d.width(string(r), f.st)
					if bw+rw > width && b.Len() > 0 {
						add(b.String(), f.st, bw)
						push()
						b.Reset()
						bw = 0
					}
					b.WriteRune(r)
					bw += rw
				}
				if b.Len() > 0 {
					add(b.String(), f.st, bw)
				}
				continue
			}
			add(p, f.st, w)
		}
	}
	if len(cur.items) > 0 || len(lines) == 0 {
		push()
	}
	return lines
}

// ---------- layout ----------

type bar struct {
	x     float64
	top   float64
	page  int
	color float64
}

// layout places blocks on pages.
type layout struct {
	d                      *pdfDoc
	pw, ph                 float64
	ml, mr, mt, mb         float64
	y                      float64 // top of the next line
	scale                  float64
	bars                   []*bar
	marker                 func(baseline float64) // drawn with the next line
	onPage                 func(*layout)          // after a new page starts
	keepOnOnePage          bool                   // measuring slides: no new pages
	overflow               bool
	bodySize, headingScale float64
}

func (l *layout) page() *pdfPage { return l.d.pages[len(l.d.pages)-1] }

func (l *layout) newPage() error {
	if l.keepOnOnePage {
		l.overflow = true
		l.y = l.ph - l.mt
		return nil
	}
	if len(l.d.pages) >= maxPages {
		return ErrTooLong
	}
	// Quote bars continue on the next page.
	if len(l.d.pages) > 0 {
		for _, b := range l.bars {
			l.drawBar(b, l.mb)
		}
	}
	l.d.pages = append(l.d.pages, &pdfPage{w: l.pw, h: l.ph})
	l.y = l.ph - l.mt
	for _, b := range l.bars {
		b.top, b.page = l.y, len(l.d.pages)-1
	}
	if l.onPage != nil {
		l.onPage(l)
	}
	return nil
}

func (l *layout) drawBar(b *bar, bottom float64) {
	if b.top-bottom <= 0 {
		return
	}
	p := l.d.pages[b.page]
	fmt.Fprintf(&p.buf, "%s g %s %s %s %s re f\n", num(b.color), num(b.x), num(bottom), num(2.5*l.scale), num(b.top-bottom))
}

// room makes sure h points fit below the cursor, starting a page if not.
func (l *layout) room(h float64) error {
	if l.y-h < l.mb && l.y < l.ph-l.mt-0.5 {
		return l.newPage()
	}
	return nil
}

func (l *layout) width() float64 { return l.pw - l.ml - l.mr }

// spansToFrags styles Markdown spans on top of base.
func spansToFrags(sp []Span, base tstyle) []frag {
	var out []frag
	for _, s := range sp {
		if s.Break {
			out = append(out, frag{br: true, st: base})
			continue
		}
		st := base
		st.bold = st.bold || s.Bold
		st.italic = st.italic || s.Italic
		st.strike = s.Strike
		if s.Code {
			st.mono, st.codeBG = true, true
			st.size = base.size * 0.92
		}
		if u := SafeLink(s.Link); u != "" {
			st.link = u
		}
		out = append(out, frag{text: s.Text, st: st})
	}
	return out
}

// lineHeight is a line's height for its largest text.
func lineHeight(size, lead float64) float64 { return size * lead }

// drawLine draws a line with its baseline at y, from x, aligned in width.
func (l *layout) drawLine(ln textLine, x, y, width float64, align Align) {
	p := l.page()
	switch align {
	case AlignCenter:
		x += (width - ln.w) / 2
	case AlignRight:
		x += width - ln.w
	}
	for _, it := range ln.items {
		if it.st.codeBG && strings.TrimSpace(it.text) != "" {
			fmt.Fprintf(&p.buf, "0.93 g %s %s %s %s re f\n", num(x-1), num(y-it.st.size*0.28), num(it.w+2), num(it.st.size*1.2))
		}
		gray := it.st.gray
		if it.st.link != "" {
			p.buf.WriteString("0.05 0.35 0.75 rg 0.05 0.35 0.75 RG\n")
		} else {
			fmt.Fprintf(&p.buf, "%s g %s G\n", num(gray), num(gray))
		}
		w := l.d.text(p, x, y, it.text, it.st)
		if it.st.link != "" {
			fmt.Fprintf(&p.buf, "0.05 0.35 0.75 RG 0.5 w %s %s m %s %s l S\n", num(x), num(y-it.st.size*0.13), num(x+w), num(y-it.st.size*0.13))
			if !l.d.measuring {
				p.links = append(p.links, pdfLink{x, y - it.st.size*0.25, x + w, y + it.st.size*0.9, it.st.link})
			}
		}
		if it.st.strike {
			fmt.Fprintf(&p.buf, "%s G 0.6 w %s %s m %s %s l S\n", num(gray), num(x), num(y+it.st.size*0.3), num(x+w), num(y+it.st.size*0.3))
		}
		x += w
	}
	p.buf.WriteString("0 g 0 G\n")
}

// para lays out text in lines from x across width.
func (l *layout) para(frags []frag, x, width, lead float64, align Align) error {
	lines := l.d.breakLines(frags, width)
	for _, ln := range lines {
		size := ln.size
		if size == 0 {
			size = l.bodySize
		}
		h := lineHeight(size, lead)
		if err := l.room(h); err != nil {
			return err
		}
		base := l.y - h + (h-size)/2 + size*0.22
		if l.marker != nil {
			l.marker(base)
			l.marker = nil
		}
		l.drawLine(ln, x, base, width, align)
		l.y -= h
	}
	return nil
}

func (l *layout) gap(h float64) {
	l.y -= h
}

var headingSizes = [7]float64{0, 1.8, 1.45, 1.22, 1.08, 1, 0.95}

func (l *layout) blocks(bs []Block, x, width float64, tight bool, gray float64) error {
	for i, b := range bs {
		if err := l.block(b, x, width, tight, gray, i == len(bs)-1); err != nil {
			return err
		}
	}
	return nil
}

func (l *layout) block(b Block, x, width float64, tight bool, gray float64, last bool) error {
	body := tstyle{size: l.bodySize, gray: gray}
	after := l.bodySize * 0.75
	if tight {
		after = l.bodySize * 0.3
	}
	switch b.Kind {
	case BlockPara:
		if err := l.para(spansToFrags(b.Spans, body), x, width, 1.4, AlignNone); err != nil {
			return err
		}
		l.gap(after)
	case BlockHeading:
		st := body
		st.size = l.bodySize * headingSizes[b.Level] * l.headingScale
		st.bold = true
		if b.Level >= 5 {
			st.gray = 0.25
		}
		// Keep a heading with the start of what follows it.
		if l.y < l.ph-l.mt-1 {
			l.gap(st.size * 0.6)
			if err := l.room(st.size*1.3 + l.bodySize*3); err != nil {
				return err
			}
		}
		if !l.d.measuring {
			l.d.outlines = append(l.d.outlines, outline{title: PlainText(b.Spans), level: b.Level, page: len(l.d.pages) - 1, y: l.y})
		}
		if err := l.para(spansToFrags(b.Spans, st), x, width, 1.25, AlignNone); err != nil {
			return err
		}
		if b.Level <= 2 && l.headingScale == 1 {
			p := l.page()
			fmt.Fprintf(&p.buf, "0.85 G 0.6 w %s %s m %s %s l S 0 G\n", num(x), num(l.y-2), num(x+width), num(l.y-2))
			l.gap(4)
		}
		l.gap(st.size * 0.35)
	case BlockRule:
		if err := l.room(14); err != nil {
			return err
		}
		p := l.page()
		fmt.Fprintf(&p.buf, "0.75 G 0.8 w %s %s m %s %s l S 0 G\n", num(x), num(l.y-7), num(x+width), num(l.y-7))
		l.gap(14)
	case BlockCode:
		if err := l.code(b.Text, x, width); err != nil {
			return err
		}
		l.gap(after)
	case BlockQuote:
		br := &bar{x: x, top: l.y, page: len(l.d.pages) - 1, color: 0.75}
		l.bars = append(l.bars, br)
		indent := 12 * l.scale
		if err := l.blocks(b.Children, x+indent, width-indent, tight, 0.35); err != nil {
			return err
		}
		l.bars = l.bars[:len(l.bars)-1]
		// The gap below the last block isn't part of the quote.
		l.drawBar(br, l.y+l.bodySize*0.5)
		l.gap(l.bodySize * 0.2)
	case BlockList:
		if err := l.list(b, x, width, gray, 0); err != nil {
			return err
		}
		if !tight || last {
			l.gap(after * 0.5)
		}
	case BlockTable:
		if err := l.table(b, x, width); err != nil {
			return err
		}
		l.gap(after)
	}
	return nil
}

func (l *layout) list(b Block, x, width, gray float64, depth int) error {
	indent := 18 * l.scale
	n := b.Start
	for _, it := range b.Items {
		mark := "•"
		if depth%2 == 1 {
			mark = "–"
		}
		if b.Ordered {
			mark = strconv.Itoa(n) + "."
			n++
		}
		st := tstyle{size: l.bodySize, gray: gray}
		task := it.Task
		l.marker = func(base float64) {
			p := l.page()
			if task != 0 {
				s := l.bodySize * 0.72
				bx, by := x+indent-s-5*l.scale, base-s*0.1
				fmt.Fprintf(&p.buf, "0.4 G 0.7 w %s %s %s %s re S\n", num(bx), num(by), num(s), num(s))
				if task == 2 {
					fmt.Fprintf(&p.buf, "0.1 G 1.2 w %s %s m %s %s l %s %s l S\n", num(bx+s*0.2), num(by+s*0.5), num(bx+s*0.42), num(by+s*0.2), num(bx+s*0.85), num(by+s*0.85))
				}
				p.buf.WriteString("0 G\n")
				return
			}
			w := l.d.width(mark, st)
			fmt.Fprintf(&p.buf, "%s g\n", num(gray))
			l.d.text(p, x+indent-w-5*l.scale, base, mark, st)
			p.buf.WriteString("0 g\n")
		}
		for i, c := range it.Blocks {
			var err error
			if c.Kind == BlockList {
				err = l.list(c, x+indent, width-indent, gray, depth+1)
			} else {
				err = l.block(c, x+indent, width-indent, true, gray, i == len(it.Blocks)-1)
			}
			if err != nil {
				return err
			}
		}
		if l.marker != nil { // an empty item
			if err := l.para([]frag{{text: " ", st: st}}, x+indent, width-indent, 1.4, AlignNone); err != nil {
				return err
			}
		}
	}
	return nil
}

func (l *layout) code(text string, x, width float64) error {
	st := tstyle{size: l.bodySize * 0.82, mono: true, gray: 0.1}
	pad := 6 * l.scale
	text = strings.ReplaceAll(text, "\t", "    ")
	var lines []textLine
	for _, src := range strings.Split(text, "\n") {
		if src == "" {
			lines = append(lines, textLine{size: st.size})
			continue
		}
		lines = append(lines, l.d.breakCode(src, st, width-2*pad)...)
	}
	h := lineHeight(st.size, 1.3)
	for len(lines) > 0 {
		avail := l.y - l.mb - 2*pad
		n := int(avail / h)
		if n < 1 || (n < len(lines) && n < 3 && l.y < l.ph-l.mt-1) {
			if err := l.newPage(); err != nil {
				return err
			}
			if l.keepOnOnePage {
				return nil
			}
			continue
		}
		n = min(n, len(lines))
		p := l.page()
		boxH := float64(n)*h + 2*pad
		fmt.Fprintf(&p.buf, "0.955 g %s %s %s %s re f 0 g\n", num(x), num(l.y-boxH), num(width), num(boxH))
		y := l.y - pad
		for i := 0; i < n; i++ {
			base := y - h + (h-st.size)/2 + st.size*0.22
			if l.marker != nil {
				l.marker(base)
				l.marker = nil
			}
			l.drawLine(lines[i], x+pad, base, width-2*pad, AlignNone)
			y -= h
		}
		l.y -= boxH
		lines = lines[n:]
	}
	return nil
}

// breakCode breaks a line of code at the width, anywhere.
func (d *pdfDoc) breakCode(src string, st tstyle, width float64) []textLine {
	var out []textLine
	var b strings.Builder
	w := 0.0
	for _, r := range src {
		rw := d.width(string(r), st)
		if w+rw > width && b.Len() > 0 {
			out = append(out, textLine{items: []lineItem{{b.String(), st, w}}, w: w, size: st.size})
			b.Reset()
			w = 0
		}
		b.WriteRune(r)
		w += rw
	}
	return append(out, textLine{items: []lineItem{{b.String(), st, w}}, w: w, size: st.size})
}

func (l *layout) table(b Block, x, width float64) error {
	cols := len(b.Header)
	if cols == 0 {
		return nil
	}
	pad := 4 * l.scale
	base := tstyle{size: l.bodySize * 0.86}
	head := base
	head.bold = true
	all := append([][][]Span{b.Header}, b.Rows...)
	natural := make([]float64, cols)
	minW := make([]float64, cols)
	for r, row := range all {
		st := base
		if r == 0 {
			st = head
		}
		for c := 0; c < cols && c < len(row); c++ {
			w := 0.0
			for _, f := range spansToFrags(row[c], st) {
				if f.br {
					continue
				}
				w += l.d.width(f.text, f.st)
				for _, p := range pieces(f.text) {
					minW[c] = math.Max(minW[c], l.d.width(strings.TrimRight(p, " "), f.st))
				}
			}
			natural[c] = math.Max(natural[c], w)
		}
	}
	widths := make([]float64, cols)
	total, totalMin := 0.0, 0.0
	for c := range natural {
		natural[c] += 2*pad + 1
		minW[c] = math.Min(minW[c]+2*pad+1, width*0.35)
		total += natural[c]
		totalMin += minW[c]
	}
	switch {
	case total <= width:
		copy(widths, natural)
	case totalMin >= width:
		for c := range widths {
			widths[c] = minW[c] * width / totalMin
		}
	default:
		extra := width - totalMin
		for c := range widths {
			widths[c] = minW[c] + extra*(natural[c]-minW[c])/(total-totalMin)
		}
	}
	tableW := 0.0
	for _, w := range widths {
		tableW += w
	}
	h := lineHeight(base.size, 1.35)
	cellLines := func(row [][]Span, st tstyle) [][]textLine {
		out := make([][]textLine, cols)
		for c := 0; c < cols; c++ {
			var sp []Span
			if c < len(row) {
				sp = row[c]
			}
			out[c] = l.d.breakLines(spansToFrags(sp, st), widths[c]-2*pad)
		}
		return out
	}
	headLines := cellLines(b.Header, head)
	drawRow := func(lines [][]textLine, from []int, n int, header bool) {
		p := l.page()
		rowH := float64(n)*h + 2*pad
		if header {
			fmt.Fprintf(&p.buf, "0.93 g %s %s %s %s re f 0 g\n", num(x), num(l.y-rowH), num(tableW), num(rowH))
		}
		cx := x
		for c := 0; c < cols; c++ {
			y := l.y - pad
			for i := from[c]; i < len(lines[c]) && i < from[c]+n; i++ {
				basel := y - h + (h-base.size)/2 + base.size*0.22
				if l.marker != nil {
					l.marker(basel)
					l.marker = nil
				}
				al := AlignNone
				if c < len(b.Align) {
					al = b.Align[c]
				}
				l.drawLine(lines[c][i], cx+pad, basel, widths[c]-2*pad, al)
				y -= h
			}
			cx += widths[c]
		}
		// Borders: the row's box and its column lines.
		fmt.Fprintf(&p.buf, "0.7 G 0.5 w %s %s %s %s re S\n", num(x), num(l.y-rowH), num(tableW), num(rowH))
		cx = x
		for c := 0; c < cols-1; c++ {
			cx += widths[c]
			fmt.Fprintf(&p.buf, "%s %s m %s %s l S\n", num(cx), num(l.y), num(cx), num(l.y-rowH))
		}
		p.buf.WriteString("0 G\n")
		l.y -= rowH
	}
	rowsOf := func(lines [][]textLine) int {
		n := 1
		for _, c := range lines {
			n = max(n, len(c))
		}
		return n
	}
	headN := rowsOf(headLines)
	header := func() error {
		if err := l.room(float64(headN)*h + 2*pad + h + 2*pad); err != nil {
			return err
		}
		drawRow(headLines, make([]int, cols), headN, true)
		return nil
	}
	if err := header(); err != nil || l.overflow {
		return err
	}
	for _, row := range b.Rows {
		lines := cellLines(row, base)
		total := rowsOf(lines)
		from := make([]int, cols)
		done := 0
		for done < total {
			avail := l.y - l.mb - 2*pad
			n := int(avail / h)
			fresh := l.ph - l.mt - l.mb - 2*pad - float64(headN)*h - 2*pad
			if n < 1 || (n < total-done && float64(total-done)*h <= fresh) {
				if err := l.newPage(); err != nil || l.overflow {
					return err
				}
				if err := header(); err != nil {
					return err
				}
				continue
			}
			n = min(n, total-done)
			drawRow(lines, from, n, false)
			for c := range from {
				from[c] += n
			}
			done += n
		}
	}
	return nil
}

// ---------- documents ----------

func pageSize(name string) (float64, float64) {
	if strings.EqualFold(name, "letter") {
		return 612, 792
	}
	return 595.28, 841.89
}

// WritePDF writes a Markdown document as a PDF.
func WritePDF(w io.Writer, blocks []Block, opt PDFOptions) error {
	d := newPDFDoc(opt.Font)
	pw, ph := pageSize(opt.PageSize)
	l := &layout{d: d, pw: pw, ph: ph, ml: 60, mr: 60, mt: 64, mb: 64, scale: 1, bodySize: 10.5, headingScale: 1}
	if err := l.newPage(); err != nil {
		return err
	}
	if err := l.blocks(blocks, l.ml, l.width(), false, 0); err != nil {
		return err
	}
	if d.missing > 0 {
		verb := "appear"
		if d.missing == 1 {
			verb = "appears"
		}
		note := fmt.Sprintf("Note: %d character%s couldn't be shown with this PDF's fonts and %s as \"?\". The Word download shows them.", d.missing, plural(d.missing), verb)
		l.gap(l.bodySize)
		if err := l.para([]frag{{text: note, st: tstyle{size: 8.5, italic: true, gray: 0.4}}}, l.ml, l.width(), 1.4, AlignNone); err != nil {
			return err
		}
	}
	// Page numbers.
	if len(d.pages) > 1 {
		for i, p := range d.pages {
			s := fmt.Sprintf("%d / %d", i+1, len(d.pages))
			st := tstyle{size: 8.5, gray: 0.45}
			fmt.Fprintf(&p.buf, "%s g\n", num(st.gray))
			d.text(p, (pw-d.width(s, st))/2, 34, s, st)
		}
	}
	return d.write(w, opt.Title)
}

func plural(n int) string {
	if n == 1 {
		return ""
	}
	return "s"
}

// ---------- writing the file ----------

type pdfWriter struct {
	objs [][]byte
}

func (pw *pdfWriter) reserve() int {
	pw.objs = append(pw.objs, nil)
	return len(pw.objs)
}

func (pw *pdfWriter) set(n int, body string) { pw.objs[n-1] = []byte(body) }

func (pw *pdfWriter) add(body string) int {
	n := pw.reserve()
	pw.set(n, body)
	return n
}

// stream adds a compressed stream object.
func (pw *pdfWriter) stream(dict string, data []byte) int {
	var z bytes.Buffer
	zw, _ := zlib.NewWriterLevel(&z, zlib.BestCompression)
	_, _ = zw.Write(data)
	_ = zw.Close()
	n := pw.reserve()
	var b bytes.Buffer
	fmt.Fprintf(&b, "<< %s /Filter /FlateDecode /Length %d >>\nstream\n", dict, z.Len())
	b.Write(z.Bytes())
	b.WriteString("\nendstream")
	pw.objs[n-1] = b.Bytes()
	return n
}

// pdfText is a text string: ASCII as a literal, anything else UTF-16BE.
func pdfText(s string) string {
	ascii := true
	for _, r := range s {
		if r < 0x20 || r > 0x7e {
			ascii = false
			break
		}
	}
	if ascii {
		r := strings.NewReplacer(`\`, `\\`, `(`, `\(`, `)`, `\)`)
		return "(" + r.Replace(s) + ")"
	}
	var b strings.Builder
	b.WriteString("<FEFF")
	for _, u := range utf16.Encode([]rune(s)) {
		fmt.Fprintf(&b, "%04X", u)
	}
	b.WriteString(">")
	return b.String()
}

// pdfURI writes a URI as a literal string, percent-encoding other bytes.
func pdfURI(u string) string {
	var b strings.Builder
	b.WriteByte('(')
	for i := 0; i < len(u); i++ {
		c := u[i]
		switch {
		case c == '(' || c == ')' || c == '\\':
			b.WriteByte('\\')
			b.WriteByte(c)
		case c <= 0x20 || c >= 0x7f:
			fmt.Fprintf(&b, "%%%02X", c)
		default:
			b.WriteByte(c)
		}
	}
	b.WriteByte(')')
	return b.String()
}

func (d *pdfDoc) write(w io.Writer, title string) error {
	pw := &pdfWriter{}
	catalog := pw.reserve()
	pages := pw.reserve()
	var fonts []string
	for i, used := range d.usedCore {
		if used {
			n := pw.add(fmt.Sprintf("<< /Type /Font /Subtype /Type1 /BaseFont /%s /Encoding /WinAnsiEncoding >>", coreNames[i]))
			fonts = append(fonts, fmt.Sprintf("/F%d %d 0 R", i+1, n))
		}
	}
	if len(d.glyphs) > 0 && d.font != nil {
		fonts = append(fonts, fmt.Sprintf("/FU %d 0 R", d.embedFont(pw)))
	}
	resources := fmt.Sprintf("<< /Font << %s >> >>", strings.Join(fonts, " "))
	pageIDs := make([]int, len(d.pages))
	for i := range d.pages {
		pageIDs[i] = pw.reserve()
	}
	for i, p := range d.pages {
		content := pw.stream("", p.buf.Bytes())
		var annots []string
		for _, ln := range p.links {
			a := pw.add(fmt.Sprintf("<< /Type /Annot /Subtype /Link /Rect [%s %s %s %s] /Border [0 0 0] /A << /S /URI /URI %s >> >>",
				num(ln.x0), num(ln.y0), num(ln.x1), num(ln.y1), pdfURI(ln.url)))
			annots = append(annots, fmt.Sprintf("%d 0 R", a))
		}
		extra := ""
		if len(annots) > 0 {
			extra = " /Annots [" + strings.Join(annots, " ") + "]"
		}
		pw.set(pageIDs[i], fmt.Sprintf("<< /Type /Page /Parent %d 0 R /MediaBox [0 0 %s %s] /Resources %s /Contents %d 0 R%s >>",
			pages, num(p.w), num(p.h), resources, content, extra))
	}
	kids := make([]string, len(pageIDs))
	for i, id := range pageIDs {
		kids[i] = fmt.Sprintf("%d 0 R", id)
	}
	pw.set(pages, fmt.Sprintf("<< /Type /Pages /Kids [%s] /Count %d >>", strings.Join(kids, " "), len(pageIDs)))
	cat := fmt.Sprintf("<< /Type /Catalog /Pages %d 0 R", pages)
	if root := d.writeOutlines(pw, pageIDs); root > 0 {
		cat += fmt.Sprintf(" /Outlines %d 0 R /PageMode /UseOutlines", root)
	}
	pw.set(catalog, cat+" >>")
	info := pw.add(fmt.Sprintf("<< /Title %s /Producer (llm-open-harness) /CreationDate (D:%s) >>",
		pdfText(title), time.Now().UTC().Format("20060102150405Z")))

	var out bytes.Buffer
	out.WriteString("%PDF-1.7\n%\xe2\xe3\xcf\xd3\n")
	offsets := make([]int, len(pw.objs))
	for i, o := range pw.objs {
		offsets[i] = out.Len()
		fmt.Fprintf(&out, "%d 0 obj\n", i+1)
		out.Write(o)
		out.WriteString("\nendobj\n")
	}
	xref := out.Len()
	fmt.Fprintf(&out, "xref\n0 %d\n0000000000 65535 f \n", len(pw.objs)+1)
	for _, off := range offsets {
		fmt.Fprintf(&out, "%010d 00000 n \n", off)
	}
	id := sha256.Sum256(out.Bytes())
	fmt.Fprintf(&out, "trailer\n<< /Size %d /Root %d 0 R /Info %d 0 R /ID [<%X> <%X>] >>\nstartxref\n%d\n%%%%EOF\n",
		len(pw.objs)+1, catalog, info, id[:16], id[:16], xref)
	_, err := w.Write(out.Bytes())
	return err
}

// embedFont writes the embedded font, subset to the glyphs used.
func (d *pdfDoc) embedFont(pw *pdfWriter) int {
	f := d.font
	used := map[uint16]bool{}
	gids := make([]int, 0, len(d.glyphs))
	for g := range d.glyphs {
		used[g] = true
		gids = append(gids, int(g))
	}
	sort.Ints(gids)
	sum := sha256.New()
	for _, g := range gids {
		fmt.Fprintf(sum, "%d,", g)
	}
	h := sum.Sum(nil)
	tag := make([]byte, 6)
	for i := range tag {
		tag[i] = 'A' + h[i]%26
	}
	name := string(tag) + "+" + f.psName
	data := f.Subset(used)
	file := pw.stream(fmt.Sprintf("/Length1 %d", len(data)), data)
	desc := pw.add(fmt.Sprintf("<< /Type /FontDescriptor /FontName /%s /Flags 4 /FontBBox [%d %d %d %d] /ItalicAngle 0 /Ascent %d /Descent %d /CapHeight %d /StemV 80 /FontFile2 %d 0 R >>",
		name, f.scale(f.bbox[0]), f.scale(f.bbox[1]), f.scale(f.bbox[2]), f.scale(f.bbox[3]), f.scale(f.ascent), f.scale(f.descent), f.scale(f.capHeight), file))
	var wd strings.Builder
	for _, g := range gids {
		fmt.Fprintf(&wd, "%d [%d] ", g, int(math.Round(f.Advance(uint16(g)))))
	}
	cid := pw.add(fmt.Sprintf("<< /Type /Font /Subtype /CIDFontType2 /BaseFont /%s /CIDSystemInfo << /Registry (Adobe) /Ordering (Identity) /Supplement 0 >> /FontDescriptor %d 0 R /DW 1000 /W [%s] /CIDToGIDMap /Identity >>",
		name, desc, wd.String()))
	var cm strings.Builder
	cm.WriteString("/CIDInit /ProcSet findresource begin\n12 dict begin\nbegincmap\n/CIDSystemInfo << /Registry (Adobe) /Ordering (UCS) /Supplement 0 >> def\n/CMapName /Adobe-Identity-UCS def\n/CMapType 2 def\n1 begincodespacerange\n<0000> <FFFF>\nendcodespacerange\n")
	for i := 0; i < len(gids); i += 100 {
		chunk := gids[i:min(i+100, len(gids))]
		fmt.Fprintf(&cm, "%d beginbfchar\n", len(chunk))
		for _, g := range chunk {
			fmt.Fprintf(&cm, "<%04X> <", g)
			for _, u := range utf16.Encode([]rune{d.glyphs[uint16(g)]}) {
				fmt.Fprintf(&cm, "%04X", u)
			}
			cm.WriteString(">\n")
		}
		cm.WriteString("endbfchar\n")
	}
	cm.WriteString("endcmap\nCMapName currentdict /CMap defineresource pop\nend\nend\n")
	toU := pw.stream("", []byte(cm.String()))
	return pw.add(fmt.Sprintf("<< /Type /Font /Subtype /Type0 /BaseFont /%s /Encoding /Identity-H /DescendantFonts [%d 0 R] /ToUnicode %d 0 R >>", name, cid, toU))
}

// writeOutlines writes the headings as bookmarks; it returns the root.
func (d *pdfDoc) writeOutlines(pw *pdfWriter, pageIDs []int) int {
	if len(d.outlines) == 0 || len(d.outlines) > 5000 {
		return 0
	}
	type node struct {
		o        outline
		id       int
		children []*node
		parent   *node
	}
	root := &node{o: outline{level: 0}}
	root.id = pw.reserve()
	stack := []*node{root}
	all := []*node{}
	for _, o := range d.outlines {
		if strings.TrimSpace(o.title) == "" {
			continue
		}
		for len(stack) > 1 && stack[len(stack)-1].o.level >= o.level {
			stack = stack[:len(stack)-1]
		}
		n := &node{o: o, parent: stack[len(stack)-1]}
		n.id = pw.reserve()
		n.parent.children = append(n.parent.children, n)
		stack = append(stack, n)
		all = append(all, n)
	}
	if len(all) == 0 {
		return 0
	}
	for _, n := range all {
		sibs := n.parent.children
		idx := 0
		for i, s := range sibs {
			if s == n {
				idx = i
			}
		}
		var b strings.Builder
		title := n.o.title
		if r := []rune(title); len(r) > 200 {
			title = string(r[:200])
		}
		fmt.Fprintf(&b, "<< /Title %s /Parent %d 0 R /Dest [%d 0 R /XYZ 0 %s 0]", pdfText(title), n.parent.id, pageIDs[n.o.page], num(n.o.y))
		if idx > 0 {
			fmt.Fprintf(&b, " /Prev %d 0 R", sibs[idx-1].id)
		}
		if idx < len(sibs)-1 {
			fmt.Fprintf(&b, " /Next %d 0 R", sibs[idx+1].id)
		}
		if len(n.children) > 0 {
			fmt.Fprintf(&b, " /First %d 0 R /Last %d 0 R /Count %d", n.children[0].id, n.children[len(n.children)-1].id, -len(n.children))
		}
		b.WriteString(" >>")
		pw.set(n.id, b.String())
	}
	pw.set(root.id, fmt.Sprintf("<< /Type /Outlines /First %d 0 R /Last %d 0 R /Count %d >>",
		root.children[0].id, root.children[len(root.children)-1].id, len(root.children)))
	return root.id
}

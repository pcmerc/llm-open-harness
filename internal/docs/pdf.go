package docs

// A small PDF text reader: enough for documents made by word processors,
// browsers and office suites. It finds every object (including those packed
// in object streams), walks the page tree, and reads the text-showing
// operators of each page's content, mapping character codes to Unicode with
// the font's ToUnicode map or its encoding. Scanned pages (pictures of text)
// and encrypted PDFs have no text to give.

import (
	"bytes"
	"compress/zlib"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"math"
	"regexp"
	"strconv"
	"strings"
	"unicode"
	"unicode/utf16"
)

const (
	maxPDFObjects = 200_000
	maxStreamOut  = 32 << 20
	maxPages      = 3000
)

type pdfName string

type pdfRef struct{ num, gen int }

type pdfDict map[pdfName]any

type pdfStream struct {
	dict pdfDict
	raw  []byte
}

type pdfReader struct {
	objs    map[int]any // object number -> value
	decoded map[*pdfStream][]byte
	budget  int // bytes left to decompress
	fonts   map[any]*pdfFont
}

var objStartRe = regexp.MustCompile(`(\d+)\s+(\d+)\s+obj\b`)

func readPDF(data []byte) ([]string, error) {
	r := &pdfReader{objs: map[int]any{}, decoded: map[*pdfStream][]byte{}, budget: 256 << 20, fonts: map[any]*pdfFont{}}
	var trailers []pdfDict
	for _, m := range objStartRe.FindAllSubmatchIndex(data, maxPDFObjects) {
		num, _ := strconv.Atoi(string(data[m[2]:m[3]]))
		p := &pdfParser{b: data, pos: m[1]}
		v, err := p.object()
		if err != nil {
			continue
		}
		if d, ok := v.(pdfDict); ok {
			// A stream follows its dictionary.
			p.skipSpace()
			if bytes.HasPrefix(data[p.pos:], []byte("stream")) {
				start := p.pos + len("stream")
				if start < len(data) && data[start] == '\r' {
					start++
				}
				if start < len(data) && data[start] == '\n' {
					start++
				}
				end := -1
				if n, ok := d["Length"].(int); ok && n >= 0 && start+n <= len(data) &&
					bytes.Contains(data[start+n:min(len(data), start+n+32)], []byte("endstream")) {
					end = start + n
				} else if i := bytes.Index(data[start:], []byte("endstream")); i >= 0 {
					end = start + i
				}
				if end < 0 {
					continue
				}
				v = &pdfStream{dict: d, raw: data[start:end]}
				if d["Type"] == pdfName("XRef") {
					trailers = append(trailers, d)
				}
			}
		}
		r.objs[num] = v // a later definition (an update) wins
	}
	for _, m := range regexp.MustCompile(`trailer\s*<<`).FindAllIndex(data, -1) {
		p := &pdfParser{b: data, pos: m[1] - 2}
		if v, err := p.object(); err == nil {
			if d, ok := v.(pdfDict); ok {
				trailers = append(trailers, d)
			}
		}
	}
	for _, t := range trailers {
		if t["Encrypt"] != nil {
			return nil, errors.New("this PDF is encrypted, so its text can't be read")
		}
	}
	// Objects packed in object streams.
	for num, v := range r.objs {
		s, ok := v.(*pdfStream)
		if !ok || s.dict["Type"] != pdfName("ObjStm") {
			continue
		}
		r.unpackObjStm(s, num)
	}
	// The page tree, from the catalog.
	var root any
	for i := len(trailers) - 1; i >= 0 && root == nil; i-- {
		root = trailers[i]["Root"]
	}
	if root == nil {
		for _, v := range r.objs {
			if d, ok := v.(pdfDict); ok && d["Type"] == pdfName("Catalog") {
				root = d
				break
			}
		}
	}
	cat, _ := r.resolve(root).(pdfDict)
	var pages []pdfDict
	if cat != nil {
		r.collectPages(r.resolve(cat["Pages"]), nil, &pages, 0)
	}
	if len(pages) == 0 { // no usable tree: every page object, in file order
		nums := make([]int, 0)
		for n, v := range r.objs {
			if d, ok := v.(pdfDict); ok && d["Type"] == pdfName("Page") {
				nums = append(nums, n)
			}
		}
		sortInts(nums)
		for _, n := range nums {
			pages = append(pages, r.objs[n].(pdfDict))
		}
	}
	if len(pages) == 0 {
		return nil, errors.New("couldn't find any pages in this PDF")
	}
	out := make([]string, 0, len(pages))
	for _, pg := range pages {
		out = append(out, r.pageText(pg))
	}
	return out, nil
}

func sortInts(a []int) {
	for i := 1; i < len(a); i++ {
		for j := i; j > 0 && a[j] < a[j-1]; j-- {
			a[j], a[j-1] = a[j-1], a[j]
		}
	}
}

func (r *pdfReader) unpackObjStm(s *pdfStream, _ int) {
	b, err := r.decode(s)
	if err != nil {
		return
	}
	n, _ := s.dict["N"].(int)
	first, _ := s.dict["First"].(int)
	if n <= 0 || first <= 0 || first > len(b) || n > maxPDFObjects {
		return
	}
	hp := &pdfParser{b: b[:first]}
	type entry struct{ num, off int }
	var entries []entry
	for i := 0; i < n; i++ {
		a, err1 := hp.object()
		c, err2 := hp.object()
		num, ok1 := a.(int)
		off, ok2 := c.(int)
		if err1 != nil || err2 != nil || !ok1 || !ok2 {
			break
		}
		entries = append(entries, entry{num, off})
	}
	for _, e := range entries {
		if _, have := r.objs[e.num]; have || first+e.off >= len(b) {
			continue
		}
		p := &pdfParser{b: b, pos: first + e.off}
		if v, err := p.object(); err == nil {
			r.objs[e.num] = v
		}
	}
}

func (r *pdfReader) resolve(v any) any {
	for i := 0; i < 32; i++ {
		ref, ok := v.(pdfRef)
		if !ok {
			return v
		}
		v = r.objs[ref.num]
	}
	return nil
}

func (r *pdfReader) collectPages(node any, inherited pdfDict, out *[]pdfDict, depth int) {
	d, ok := node.(pdfDict)
	if !ok || depth > 64 || len(*out) >= maxPages {
		return
	}
	// Resources can be inherited from the page tree.
	res := inherited
	if v := d["Resources"]; v != nil {
		res = pdfDict{"Resources": v}
	}
	if d["Type"] == pdfName("Page") || (d["Kids"] == nil && d["Contents"] != nil) {
		if d["Resources"] == nil && res != nil {
			cp := pdfDict{}
			for k, v := range d {
				cp[k] = v
			}
			cp["Resources"] = res["Resources"]
			d = cp
		}
		*out = append(*out, d)
		return
	}
	kids, _ := r.resolve(d["Kids"]).([]any)
	for _, k := range kids {
		r.collectPages(r.resolve(k), res, out, depth+1)
	}
}

// decode undoes a stream's filters.
func (r *pdfReader) decode(s *pdfStream) ([]byte, error) {
	if b, ok := r.decoded[s]; ok {
		return b, nil
	}
	b := s.raw
	var filters []any
	switch f := r.resolve(s.dict["Filter"]).(type) {
	case pdfName:
		filters = []any{f}
	case []any:
		filters = f
	}
	parms := r.resolve(s.dict["DecodeParms"])
	for i, f := range filters {
		var err error
		switch r.resolve(f) {
		case pdfName("FlateDecode"), pdfName("Fl"):
			b, err = r.inflate(b)
			if err == nil {
				var p pdfDict
				switch pv := parms.(type) {
				case pdfDict:
					p = pv
				case []any:
					if i < len(pv) {
						p, _ = r.resolve(pv[i]).(pdfDict)
					}
				}
				if pred, _ := p["Predictor"].(int); pred >= 10 {
					cols, _ := p["Columns"].(int)
					b = unpredictPNG(b, max(cols, 1))
				}
			}
		case pdfName("ASCIIHexDecode"), pdfName("AHx"):
			b, err = asciiHex(b)
		case pdfName("ASCII85Decode"), pdfName("A85"):
			b, err = ascii85(b)
		default:
			return nil, fmt.Errorf("unsupported filter %v", f) // pictures (DCT, JBIG2…) aren't text
		}
		if err != nil {
			return nil, err
		}
	}
	r.decoded[s] = b
	return b, nil
}

func (r *pdfReader) inflate(b []byte) ([]byte, error) {
	if r.budget <= 0 {
		return nil, errors.New("too much compressed data")
	}
	zr, err := zlib.NewReader(bytes.NewReader(b))
	if err != nil {
		return nil, err
	}
	limit := min(r.budget, maxStreamOut)
	out, err := io.ReadAll(io.LimitReader(zr, int64(limit)))
	r.budget -= len(out)
	if err != nil && len(out) == 0 {
		return nil, err
	}
	return out, nil // a truncated stream still gives its text so far
}

func unpredictPNG(b []byte, cols int) []byte {
	// Columns comes from the file: without a whole row there's nothing to
	// do, and a forged one mustn't size the buffer below.
	if cols < 1 || cols >= len(b) {
		return nil
	}
	var out []byte
	prev := make([]byte, cols)
	for len(b) >= cols+1 {
		ft, row := b[0], append([]byte(nil), b[1:cols+1]...)
		b = b[cols+1:]
		for i := range row {
			var left, up, ul byte
			if i > 0 {
				left, ul = row[i-1], prev[i-1]
			}
			up = prev[i]
			switch ft {
			case 1:
				row[i] += left
			case 2:
				row[i] += up
			case 3:
				row[i] += byte((int(left) + int(up)) / 2)
			case 4:
				p := int(left) + int(up) - int(ul)
				pa, pb, pc := abs(p-int(left)), abs(p-int(up)), abs(p-int(ul))
				switch {
				case pa <= pb && pa <= pc:
					row[i] += left
				case pb <= pc:
					row[i] += up
				default:
					row[i] += ul
				}
			}
		}
		out = append(out, row...)
		prev = row
	}
	return out
}

func abs(x int) int {
	if x < 0 {
		return -x
	}
	return x
}

func asciiHex(b []byte) ([]byte, error) {
	var clean []byte
	for _, c := range b {
		if c == '>' {
			break
		}
		if isHex(c) {
			clean = append(clean, c)
		}
	}
	if len(clean)%2 == 1 {
		clean = append(clean, '0')
	}
	return hex.DecodeString(string(clean))
}

func ascii85(b []byte) ([]byte, error) {
	var out []byte
	var group [5]byte
	n := 0
	for _, c := range b {
		switch {
		case c == '~':
			goto done
		case c == 'z' && n == 0:
			out = append(out, 0, 0, 0, 0)
		case c >= '!' && c <= 'u':
			group[n] = c - '!'
			n++
			if n == 5 {
				v := uint32(0)
				for _, g := range group {
					v = v*85 + uint32(g)
				}
				out = append(out, byte(v>>24), byte(v>>16), byte(v>>8), byte(v))
				n = 0
			}
		}
	}
done:
	if n > 1 {
		for i := n; i < 5; i++ {
			group[i] = 84
		}
		v := uint32(0)
		for _, g := range group {
			v = v*85 + uint32(g)
		}
		tail := []byte{byte(v >> 24), byte(v >> 16), byte(v >> 8), byte(v)}
		out = append(out, tail[:n-1]...)
	}
	return out, nil
}

func isHex(c byte) bool {
	return (c >= '0' && c <= '9') || (c >= 'a' && c <= 'f') || (c >= 'A' && c <= 'F')
}

// ---------------------------------------------------------------- objects

type pdfParser struct {
	b   []byte
	pos int
}

func isPDFSpace(c byte) bool {
	return c == ' ' || c == '\n' || c == '\r' || c == '\t' || c == '\f' || c == 0
}

func isDelim(c byte) bool {
	return strings.IndexByte("()<>[]{}/%", c) >= 0
}

func (p *pdfParser) skipSpace() {
	for p.pos < len(p.b) {
		c := p.b[p.pos]
		if isPDFSpace(c) {
			p.pos++
		} else if c == '%' {
			for p.pos < len(p.b) && p.b[p.pos] != '\n' && p.b[p.pos] != '\r' {
				p.pos++
			}
		} else {
			return
		}
	}
}

var errPDF = errors.New("bad PDF syntax")

// keyword is a bare word (an operator in content streams).
type keyword string

func (p *pdfParser) object() (any, error) {
	return p.objectDepth(0)
}

func (p *pdfParser) objectDepth(depth int) (any, error) {
	if depth > 100 {
		return nil, errPDF
	}
	p.skipSpace()
	if p.pos >= len(p.b) {
		return nil, io.EOF
	}
	c := p.b[p.pos]
	switch {
	case c == '/':
		p.pos++
		start := p.pos
		for p.pos < len(p.b) && !isPDFSpace(p.b[p.pos]) && !isDelim(p.b[p.pos]) {
			p.pos++
		}
		return pdfName(unescapeName(p.b[start:p.pos])), nil
	case c == '(':
		return p.literal()
	case c == '<' && p.pos+1 < len(p.b) && p.b[p.pos+1] == '<':
		p.pos += 2
		d := pdfDict{}
		for {
			p.skipSpace()
			if p.pos+1 < len(p.b) && p.b[p.pos] == '>' && p.b[p.pos+1] == '>' {
				p.pos += 2
				return d, nil
			}
			k, err := p.objectDepth(depth + 1)
			if err != nil {
				return nil, err
			}
			name, ok := k.(pdfName)
			if !ok {
				return nil, errPDF
			}
			v, err := p.objectDepth(depth + 1)
			if err != nil {
				return nil, err
			}
			d[name] = v
		}
	case c == '<':
		p.pos++
		start := p.pos
		for p.pos < len(p.b) && p.b[p.pos] != '>' {
			p.pos++
		}
		b, _ := asciiHex(p.b[start:p.pos])
		p.pos++
		return string(b), nil
	case c == '[':
		p.pos++
		var arr []any
		for {
			p.skipSpace()
			if p.pos < len(p.b) && p.b[p.pos] == ']' {
				p.pos++
				return arr, nil
			}
			v, err := p.objectDepth(depth + 1)
			if err != nil {
				return nil, err
			}
			arr = append(arr, v)
		}
	case c == '+' || c == '-' || c == '.' || (c >= '0' && c <= '9'):
		start := p.pos
		p.pos++
		for p.pos < len(p.b) && (p.b[p.pos] == '.' || (p.b[p.pos] >= '0' && p.b[p.pos] <= '9')) {
			p.pos++
		}
		tok := string(p.b[start:p.pos])
		if !strings.ContainsAny(tok, ".") {
			n, err := strconv.Atoi(tok)
			if err != nil {
				return 0, nil
			}
			// "12 0 R" is a reference.
			save := p.pos
			p.skipSpace()
			gs := p.pos
			for p.pos < len(p.b) && p.b[p.pos] >= '0' && p.b[p.pos] <= '9' {
				p.pos++
			}
			if p.pos > gs {
				gen, _ := strconv.Atoi(string(p.b[gs:p.pos]))
				p.skipSpace()
				if p.pos < len(p.b) && p.b[p.pos] == 'R' && (p.pos+1 >= len(p.b) || isPDFSpace(p.b[p.pos+1]) || isDelim(p.b[p.pos+1])) {
					p.pos++
					return pdfRef{n, gen}, nil
				}
			}
			p.pos = save
			return n, nil
		}
		f, _ := strconv.ParseFloat(tok, 64)
		return f, nil
	case c == ')' || c == '>' || c == ']' || c == '{' || c == '}':
		p.pos++
		return keyword(string(c)), nil
	default:
		start := p.pos
		for p.pos < len(p.b) && !isPDFSpace(p.b[p.pos]) && !isDelim(p.b[p.pos]) {
			p.pos++
		}
		if p.pos == start {
			p.pos++
			return nil, errPDF
		}
		switch w := string(p.b[start:p.pos]); w {
		case "true":
			return true, nil
		case "false":
			return false, nil
		case "null":
			return nil, nil
		default:
			return keyword(w), nil
		}
	}
}

func unescapeName(b []byte) string {
	if bytes.IndexByte(b, '#') < 0 {
		return string(b)
	}
	var out []byte
	for i := 0; i < len(b); i++ {
		if b[i] == '#' && i+2 < len(b) && isHex(b[i+1]) && isHex(b[i+2]) {
			v, _ := strconv.ParseUint(string(b[i+1:i+3]), 16, 8)
			out = append(out, byte(v))
			i += 2
		} else {
			out = append(out, b[i])
		}
	}
	return string(out)
}

func (p *pdfParser) literal() (any, error) {
	p.pos++ // (
	var out []byte
	depth := 1
	for p.pos < len(p.b) {
		c := p.b[p.pos]
		p.pos++
		switch c {
		case '(':
			depth++
			out = append(out, c)
		case ')':
			depth--
			if depth == 0 {
				return string(out), nil
			}
			out = append(out, c)
		case '\\':
			if p.pos >= len(p.b) {
				break
			}
			e := p.b[p.pos]
			p.pos++
			switch e {
			case 'n':
				out = append(out, '\n')
			case 'r':
				out = append(out, '\r')
			case 't':
				out = append(out, '\t')
			case 'b':
				out = append(out, '\b')
			case 'f':
				out = append(out, '\f')
			case '\r':
				if p.pos < len(p.b) && p.b[p.pos] == '\n' {
					p.pos++
				}
			case '\n':
			default:
				if e >= '0' && e <= '7' {
					v := int(e - '0')
					for k := 0; k < 2 && p.pos < len(p.b) && p.b[p.pos] >= '0' && p.b[p.pos] <= '7'; k++ {
						v = v*8 + int(p.b[p.pos]-'0')
						p.pos++
					}
					out = append(out, byte(v))
				} else {
					out = append(out, e)
				}
			}
		default:
			out = append(out, c)
		}
	}
	return string(out), nil
}

// ---------------------------------------------------------------- fonts

type pdfFont struct {
	twoByte bool
	cmap    map[string]string // code bytes -> text
	codeLen []int             // code lengths in the ToUnicode map, longest first
	simple  [256]rune         // single-byte encoding
	widths  map[int]float64   // code -> width in 1/1000 of the font size
	dw      float64           // default width
}

// width of a code (1/1000 of the font size).
func (f *pdfFont) width(code int) float64 {
	if f == nil {
		return 550
	}
	if w, ok := f.widths[code]; ok {
		return w
	}
	return f.dw
}

// advance is how far showing s moves the pen, in 1/1000 of the font size.
func (f *pdfFont) advance(s string) float64 {
	total := 0.0
	if f != nil && f.twoByte {
		for i := 0; i+1 < len(s); i += 2 {
			total += f.width(int(s[i])<<8 | int(s[i+1]))
		}
		return total
	}
	for i := 0; i < len(s); i++ {
		total += f.width(int(s[i]))
	}
	return total
}

func (r *pdfReader) readWidths(f *pdfFont, d pdfDict) {
	f.widths, f.dw = map[int]float64{}, 550
	if f.twoByte {
		f.dw = 1000
		kids, _ := r.resolve(d["DescendantFonts"]).([]any)
		if len(kids) == 0 {
			return
		}
		cid, _ := r.resolve(kids[0]).(pdfDict)
		if v, ok := r.resolve(cid["DW"]).(int); ok {
			f.dw = float64(v)
		} else if v, ok := r.resolve(cid["DW"]).(float64); ok {
			f.dw = v
		}
		w, _ := r.resolve(cid["W"]).([]any)
		for i := 0; i < len(w) && len(f.widths) < 1<<16; {
			first, ok := r.resolve(w[i]).(int)
			if !ok || i+1 >= len(w) {
				break
			}
			switch next := r.resolve(w[i+1]).(type) {
			case []any:
				for j, x := range next {
					f.widths[first+j] = num(r.resolve(x))
				}
				i += 2
			default:
				if i+2 >= len(w) {
					return
				}
				last, _ := next.(int)
				wv := num(r.resolve(w[i+2]))
				for c := first; c <= last && c-first < 1<<16; c++ {
					f.widths[c] = wv
				}
				i += 3
			}
		}
		return
	}
	first, _ := r.resolve(d["FirstChar"]).(int)
	ws, _ := r.resolve(d["Widths"]).([]any)
	for i, x := range ws {
		f.widths[first+i] = num(r.resolve(x))
	}
	if fd, ok := r.resolve(d["FontDescriptor"]).(pdfDict); ok {
		if mw := num(r.resolve(fd["MissingWidth"])); mw > 0 {
			f.dw = mw
		}
	}
}

func (r *pdfReader) font(v any) *pdfFont {
	key := v
	if _, ok := v.(pdfRef); !ok {
		key = fmt.Sprintf("%p", v) // a direct dictionary
	}
	if f, ok := r.fonts[key]; ok {
		return f
	}
	f := &pdfFont{}
	r.fonts[key] = f
	d, _ := r.resolve(v).(pdfDict)
	f.simple = winAnsi
	if d == nil {
		return f
	}
	if d["Subtype"] == pdfName("Type0") {
		f.twoByte = true
	}
	switch enc := r.resolve(d["Encoding"]).(type) {
	case pdfName:
		switch enc {
		case "MacRomanEncoding":
			f.simple = macRoman
		case "Identity-H", "Identity-V":
			f.twoByte = true
		}
	case pdfDict:
		if base, ok := enc["BaseEncoding"].(pdfName); ok && base == "MacRomanEncoding" {
			f.simple = macRoman
		}
		if diffs, ok := r.resolve(enc["Differences"]).([]any); ok {
			code := 0
			for _, item := range diffs {
				switch x := r.resolve(item).(type) {
				case int:
					code = x
				case pdfName:
					if code >= 0 && code < 256 {
						if rr := glyphRune(string(x)); rr != 0 {
							f.simple[code] = rr
						}
					}
					code++
				}
			}
		}
	}
	r.readWidths(f, d)
	if s, ok := r.resolve(d["ToUnicode"]).(*pdfStream); ok {
		if b, err := r.decode(s); err == nil {
			f.cmap = parseCMap(b)
			seen := map[int]bool{}
			for k := range f.cmap {
				seen[len(k)] = true
			}
			for n := 4; n >= 1; n-- {
				if seen[n] {
					f.codeLen = append(f.codeLen, n)
				}
			}
		}
	}
	return f
}

func (f *pdfFont) decode(s string) string {
	if f == nil {
		return latin(s)
	}
	var sb strings.Builder
	if f.cmap != nil {
		for i := 0; i < len(s); {
			matched := false
			for _, n := range f.codeLen {
				if i+n <= len(s) {
					if t, ok := f.cmap[s[i:i+n]]; ok {
						sb.WriteString(t)
						i += n
						matched = true
						break
					}
				}
			}
			if !matched {
				if f.twoByte {
					i += 2
				} else {
					sb.WriteRune(f.simple[s[i]])
					i++
				}
			}
		}
		return sb.String()
	}
	if f.twoByte {
		return "" // CID font without a map: no way to know the characters
	}
	for i := 0; i < len(s); i++ {
		if rr := f.simple[s[i]]; rr != 0 {
			sb.WriteRune(rr)
		}
	}
	return sb.String()
}

func latin(s string) string {
	var sb strings.Builder
	for i := 0; i < len(s); i++ {
		sb.WriteRune(winAnsi[s[i]])
	}
	return sb.String()
}

// parseCMap reads the bfchar and bfrange sections of a ToUnicode map.
func parseCMap(b []byte) map[string]string {
	out := map[string]string{}
	p := &pdfParser{b: b}
	var ops []any
	for len(out) < 1<<17 {
		v, err := p.object()
		if err != nil {
			break
		}
		kw, isKw := v.(keyword)
		if !isKw {
			ops = append(ops, v)
			continue
		}
		switch kw {
		case "endbfchar":
			for i := 0; i+1 < len(ops); i += 2 {
				src, ok1 := ops[i].(string)
				dst, ok2 := ops[i+1].(string)
				if ok1 && ok2 {
					out[src] = utf16BE(dst)
				}
			}
		case "endbfrange":
			for i := 0; i+2 < len(ops); i += 3 {
				lo, ok1 := ops[i].(string)
				hi, ok2 := ops[i+1].(string)
				if !ok1 || !ok2 || len(lo) != len(hi) || len(lo) == 0 || len(lo) > 4 {
					continue
				}
				a, b := codeNum(lo), codeNum(hi)
				if b < a || b-a > 0xFFFF {
					continue
				}
				switch dst := ops[i+2].(type) {
				case string:
					base := []rune(utf16BE(dst))
					if len(base) == 0 {
						continue
					}
					for c := a; c <= b; c++ {
						rs := append([]rune(nil), base...)
						rs[len(rs)-1] += rune(c - a)
						out[codeStr(c, len(lo))] = string(rs)
					}
				case []any:
					for j, item := range dst {
						if s, ok := item.(string); ok && a+j <= b {
							out[codeStr(a+j, len(lo))] = utf16BE(s)
						}
					}
				}
			}
		}
		ops = ops[:0]
	}
	return out
}

func codeNum(s string) int {
	n := 0
	for i := 0; i < len(s); i++ {
		n = n<<8 | int(s[i])
	}
	return n
}

func codeStr(n, size int) string {
	b := make([]byte, size)
	for i := size - 1; i >= 0; i-- {
		b[i] = byte(n)
		n >>= 8
	}
	return string(b)
}

func utf16BE(s string) string {
	if len(s)%2 == 1 {
		return latin(s)
	}
	u := make([]uint16, len(s)/2)
	for i := range u {
		u[i] = uint16(s[2*i])<<8 | uint16(s[2*i+1])
	}
	return string(utf16.Decode(u))
}

// ---------------------------------------------------------------- page content

type textState struct {
	r      *pdfReader
	sb     strings.Builder
	font   *pdfFont
	fonts  pdfDict
	xobjs  pdfDict
	size   float64    // font size (Tf)
	tm     [6]float64 // text matrix
	line   [6]float64 // text line matrix
	lead   float64    // TL
	penX   float64    // where the last text ended (device-ish units)
	penY   float64
	have   bool
	depth  int
	seenXO map[any]bool
}

func (r *pdfReader) pageText(pg pdfDict) string {
	t := &textState{r: r, seenXO: map[any]bool{}, size: 12}
	t.setResources(r.resolve(pg["Resources"]))
	var content []byte
	switch c := r.resolve(pg["Contents"]).(type) {
	case *pdfStream:
		content, _ = r.decode(c)
	case []any:
		for _, part := range c {
			if s, ok := r.resolve(part).(*pdfStream); ok {
				if b, err := r.decode(s); err == nil {
					content = append(content, b...)
					content = append(content, '\n')
				}
			}
		}
	}
	t.run(content)
	return t.sb.String()
}

func (t *textState) setResources(v any) {
	res, _ := v.(pdfDict)
	t.fonts, _ = t.r.resolve(res["Font"]).(pdfDict)
	t.xobjs, _ = t.r.resolve(res["XObject"]).(pdfDict)
}

func (t *textState) ends(suffix string) bool {
	s := t.sb.String()
	return len(s) == 0 || strings.HasSuffix(s, suffix) || strings.HasSuffix(s, "\n")
}

func (t *textState) newline() {
	if !t.ends("\n") {
		t.sb.WriteByte('\n')
	}
}

func (t *textState) space() {
	if !t.ends(" ") {
		t.sb.WriteByte(' ')
	}
}

// scale is how big one text-space unit is on the page.
func (t *textState) scale() float64 {
	sx := math.Hypot(t.tm[0], t.tm[1])
	if sx == 0 {
		sx = 1
	}
	return sx
}

func (t *textState) em() float64 { return math.Max(math.Abs(t.size)*t.scale(), 0.01) }

// show writes text at the current position, with a space or a new line
// before it when it doesn't follow on from the last text.
func (t *textState) show(s string) {
	x, y := t.tm[4], t.tm[5]
	if t.have {
		em := t.em()
		switch {
		case math.Abs(y-t.penY) > 0.5*em:
			t.newline()
		case x-t.penX > 0.2*em || x < t.penX-3*em:
			t.space()
		}
	}
	t.sb.WriteString(t.font.decode(s))
	adv := t.font.advance(s) / 1000 * t.size
	t.tm[4] += adv * t.tm[0]
	t.tm[5] += adv * t.tm[1]
	t.penX, t.penY, t.have = t.tm[4], t.tm[5], true
}

func (t *textState) moveLine(tx, ty float64) {
	l := t.line
	t.line[4] = tx*l[0] + ty*l[2] + l[4]
	t.line[5] = tx*l[1] + ty*l[3] + l[5]
	t.tm = t.line
}

func num(v any) float64 {
	switch x := v.(type) {
	case int:
		return float64(x)
	case float64:
		return x
	}
	return 0
}

func (t *textState) run(content []byte) {
	if t.depth > 4 || t.sb.Len() > MaxText {
		return
	}
	p := &pdfParser{b: content}
	var operands []any
	last := func(n int) []any {
		if len(operands) < n {
			return nil
		}
		return operands[len(operands)-n:]
	}
	for t.sb.Len() < MaxText {
		v, err := p.object()
		if err == io.EOF {
			return
		}
		if err != nil {
			operands = operands[:0]
			continue
		}
		kw, isKw := v.(keyword)
		if !isKw {
			operands = append(operands, v)
			if len(operands) > 64 {
				operands = operands[len(operands)-64:]
			}
			continue
		}
		switch kw {
		case "BI": // inline picture: skip to EI
			if i := bytes.Index(content[p.pos:], []byte("EI")); i >= 0 {
				p.pos += i + 2
			} else {
				return
			}
		case "BT":
			t.tm = [6]float64{1, 0, 0, 1, 0, 0}
			t.line = t.tm
		case "Tf":
			if o := last(2); o != nil {
				if name, ok := o[0].(pdfName); ok && t.fonts != nil {
					t.font = t.r.font(t.fonts[name])
				}
				if sz := num(o[1]); sz != 0 {
					t.size = sz
				}
			}
		case "TL":
			if o := last(1); o != nil {
				t.lead = num(o[0])
			}
		case "Td":
			if o := last(2); o != nil {
				t.moveLine(num(o[0]), num(o[1]))
			}
		case "TD":
			if o := last(2); o != nil {
				t.lead = -num(o[1])
				t.moveLine(num(o[0]), num(o[1]))
			}
		case "Tm":
			if o := last(6); o != nil {
				for i := range 6 {
					t.line[i] = num(o[i])
				}
				t.tm = t.line
			}
		case "T*":
			t.moveLine(0, -t.lead)
			t.newline()
		case "Tj":
			if o := last(1); o != nil {
				if s, ok := o[0].(string); ok {
					t.show(s)
				}
			}
		case "'", "\"":
			t.moveLine(0, -t.lead)
			t.newline()
			if o := last(1); o != nil {
				if s, ok := o[0].(string); ok {
					t.show(s)
				}
			}
		case "TJ":
			if o := last(1); o != nil {
				if arr, ok := o[0].([]any); ok {
					for _, item := range arr {
						switch x := item.(type) {
						case string:
							t.show(x)
						case int, float64:
							adv := -num(x) / 1000 * t.size
							t.tm[4] += adv * t.tm[0]
							t.tm[5] += adv * t.tm[1]
						}
					}
				}
			}
		case "Do":
			if o := last(1); o != nil && t.xobjs != nil {
				if name, ok := o[0].(pdfName); ok {
					ref := t.xobjs[name]
					if s, ok := t.r.resolve(ref).(*pdfStream); ok && s.dict["Subtype"] == pdfName("Form") && !t.seenXO[ref] {
						t.seenXO[ref] = true
						if b, err := t.r.decode(s); err == nil {
							fonts, xobjs, font := t.fonts, t.xobjs, t.font
							if res := t.r.resolve(s.dict["Resources"]); res != nil {
								t.setResources(res)
							}
							t.depth++
							t.newline()
							t.have = false
							t.run(b)
							t.depth--
							t.fonts, t.xobjs, t.font = fonts, xobjs, font
						}
					}
				}
			}
		}
		operands = operands[:0]
	}
}

// ---------------------------------------------------------------- encodings

var winAnsi, macRoman [256]rune

func init() {
	for i := 0; i < 256; i++ {
		winAnsi[i] = rune(i)
		macRoman[i] = rune(i)
	}
	for i, r := range []rune{0x20AC, 0, 0x201A, 0x0192, 0x201E, 0x2026, 0x2020, 0x2021, 0x02C6, 0x2030, 0x0160, 0x2039, 0x0152, 0, 0x017D, 0,
		0, 0x2018, 0x2019, 0x201C, 0x201D, 0x2022, 0x2013, 0x2014, 0x02DC, 0x2122, 0x0161, 0x203A, 0x0153, 0, 0x017E, 0x0178} {
		winAnsi[128+i] = r
	}
	mac := []rune("ÄÅÇÉÑÖÜáàâäãåçéèêëíìîïñóòôöõúùûü†°¢£§•¶ß®©™´¨≠ÆØ∞±≤≥¥µ∂∑∏π∫ªºΩæø¿¡¬√ƒ≈∆«»… ÀÃÕŒœ–—“”‘’÷◊ÿŸ⁄€‹›ﬁﬂ‡·‚„‰ÂÊÁËÈÍÎÏÌÓÔÒÚÛÙıˆ˜¯˘˙˚¸˝˛ˇ")
	for i, r := range mac {
		if 128+i < 256 {
			macRoman[128+i] = r
		}
	}
	for i := 0; i < 32; i++ {
		if i != '\t' && i != '\n' && i != '\r' {
			winAnsi[i], macRoman[i] = 0, 0
		}
	}
}

var glyphNames = map[string]rune{
	"space": ' ', "exclam": '!', "quotedbl": '"', "numbersign": '#', "dollar": '$', "percent": '%', "ampersand": '&',
	"quotesingle": '\'', "quoteright": '’', "quoteleft": '‘', "parenleft": '(', "parenright": ')', "asterisk": '*', "plus": '+',
	"comma": ',', "hyphen": '-', "minus": '−', "period": '.', "slash": '/', "zero": '0', "one": '1', "two": '2', "three": '3',
	"four": '4', "five": '5', "six": '6', "seven": '7', "eight": '8', "nine": '9', "colon": ':', "semicolon": ';', "less": '<',
	"equal": '=', "greater": '>', "question": '?', "at": '@', "bracketleft": '[', "backslash": '\\', "bracketright": ']',
	"asciicircum": '^', "underscore": '_', "grave": '`', "braceleft": '{', "bar": '|', "braceright": '}', "asciitilde": '~',
	"quotedblleft": '“', "quotedblright": '”', "endash": '–', "emdash": '—', "bullet": '•', "ellipsis": '…', "fi": 'ﬁ', "fl": 'ﬂ',
	"ff": 'ﬀ', "ffi": 'ﬃ', "ffl": 'ﬄ', "trademark": '™', "copyright": '©', "registered": '®', "degree": '°', "section": '§',
	"paragraph": '¶', "dagger": '†', "daggerdbl": '‡', "Euro": '€', "sterling": '£', "yen": '¥', "cent": '¢', "nbspace": ' ',
	"periodcentered": '·', "multiply": '×', "divide": '÷', "plusminus": '±', "eacute": 'é', "egrave": 'è', "aacute": 'á',
	"agrave": 'à', "ccedilla": 'ç', "udieresis": 'ü', "odieresis": 'ö', "adieresis": 'ä', "ntilde": 'ñ', "germandbls": 'ß',
	"quotesinglbase": '‚', "quotedblbase": '„', "guillemotleft": '«', "guillemotright": '»', "dotlessi": 'ı',
}

func glyphRune(name string) rune {
	if r, ok := glyphNames[name]; ok {
		return r
	}
	if len(name) == 1 {
		return rune(name[0])
	}
	if strings.HasPrefix(name, "uni") && len(name) == 7 {
		if v, err := strconv.ParseUint(name[3:], 16, 32); err == nil && v <= unicode.MaxRune {
			return rune(v)
		}
	}
	if len(name) > 1 && name[0] == 'u' && len(name) <= 7 {
		if v, err := strconv.ParseUint(name[1:], 16, 32); err == nil && v <= unicode.MaxRune {
			return rune(v)
		}
	}
	return 0
}

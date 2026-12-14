package docs

import (
	"encoding/binary"
	"errors"
	"fmt"
	"math"
	"sort"
	"strconv"
	"strings"
	"time"
	"unicode/utf16"

	"golang.org/x/text/encoding/charmap"
)

// Readers for the binary Office formats of Office 97-2003 (.doc, .xls,
// .ppt) and Outlook .msg files, all stored in a compound file (cfb.go).
// They read text only: macros, embedded objects and pictures are never
// opened. Files are recognised by the streams they hold, not their name.

var errEncrypted = errors.New("this file is password-protected, so it can't be read")

// extractCFB reads a compound file by what it holds.
func extractCFB(data []byte) (Result, error) {
	c, err := openCFB(data)
	if err != nil {
		return Result{}, err
	}
	switch {
	case c.has("EncryptedPackage"):
		return Result{}, errEncrypted // a password-protected .docx/.xlsx/.pptx
	case c.has("WordDocument"):
		return docText(c)
	case c.has("Workbook"):
		return xlsText(c)
	case c.has("Book"):
		return Result{}, errors.New("this Excel file is older than Excel 97, so it can't be read; save it as .xlsx")
	case c.has("PowerPoint Document"):
		return pptText(c)
	case c.has("__properties_version1.0"):
		return msgText(c)
	}
	return Result{}, ErrNotDocument
}

func cp1252(b []byte) string {
	s, err := charmap.Windows1252.NewDecoder().Bytes(b)
	if err != nil {
		return string(b)
	}
	return string(s)
}

func utf16le(b []byte) string {
	u := make([]uint16, len(b)/2)
	for i := range u {
		u[i] = binary.LittleEndian.Uint16(b[2*i:])
	}
	return string(utf16.Decode(u))
}

// ---------------------------------------------------------------- Word 97-2003

func docText(c *cfb) (Result, error) {
	wd, err := c.stream("WordDocument")
	if err != nil || len(wd) < 154 {
		return Result{}, errCFB
	}
	le := binary.LittleEndian
	if le.Uint16(wd[0:]) != 0xA5EC {
		return Result{}, errors.New("this Word file is older than Word 97, so it can't be read; save it as .docx")
	}
	flags := le.Uint16(wd[10:])
	if flags&0x0100 != 0 {
		return Result{}, errEncrypted
	}
	table := "0Table"
	if flags&0x0200 != 0 {
		table = "1Table"
	}
	// FibBase (32 bytes), then fibRgW, fibRgLw and fibRgFcLcb, each with
	// its own count.
	off := 32
	csw := int(le.Uint16(wd[off:]))
	off += 2 + csw*2
	if off+2 > len(wd) {
		return Result{}, errCFB
	}
	cslw := int(le.Uint16(wd[off:]))
	lw := off + 2
	off = lw + cslw*4
	if off+2 > len(wd) || cslw < 11 {
		return Result{}, errCFB
	}
	// Text lengths in characters: main text, footnotes, headers, macros,
	// comments, endnotes, text boxes, header text boxes.
	total := 0
	for _, i := range []int{3, 4, 5, 6, 7, 8, 9, 10} {
		total += int(int32(le.Uint32(wd[lw+4*i:])))
	}
	cb := int(le.Uint16(wd[off:]))
	pairs := off + 2
	if cb < 34 || pairs+34*8 > len(wd) {
		return Result{}, errCFB
	}
	fcClx := int(le.Uint32(wd[pairs+33*8:]))
	lcbClx := int(le.Uint32(wd[pairs+33*8+4:]))
	tbl, err := c.stream(table)
	if err != nil || fcClx < 0 || lcbClx <= 0 || fcClx+lcbClx > len(tbl) || fcClx+lcbClx < fcClx {
		return Result{}, errCFB
	}
	clx := tbl[fcClx : fcClx+lcbClx]
	// Skip Prc entries (formatting) to the piece table (Pcdt).
	i := 0
	for i < len(clx) && clx[i] == 0x01 {
		if i+3 > len(clx) {
			return Result{}, errCFB
		}
		i += 3 + int(int16(le.Uint16(clx[i+1:])))
	}
	if i+5 > len(clx) || clx[i] != 0x02 {
		return Result{}, errCFB
	}
	n := int(le.Uint32(clx[i+1:]))
	plc := clx[i+5:]
	if n > len(plc) || (n-4)%12 != 0 || n < 16 {
		return Result{}, errCFB
	}
	plc = plc[:n]
	pieces := (n - 4) / 12
	var sb strings.Builder
	chars := 0
	for p := 0; p < pieces && chars < MaxText; p++ {
		cp0 := int(le.Uint32(plc[4*p:]))
		cp1 := int(le.Uint32(plc[4*(p+1):]))
		pcd := plc[4*(pieces+1)+8*p:]
		fc := le.Uint32(pcd[2:])
		count := cp1 - cp0
		if count <= 0 || count > MaxText {
			continue
		}
		if total > 0 && chars+count > total {
			count = total - chars
			if count <= 0 {
				break
			}
		}
		if fc&0x40000000 != 0 { // 8-bit text at half the offset
			start := int(fc&0x3FFFFFFF) / 2
			if start+count > len(wd) {
				return Result{}, errCFB
			}
			sb.WriteString(cp1252(wd[start : start+count]))
		} else {
			start := int(fc)
			if start+2*count > len(wd) || start < 0 {
				return Result{}, errCFB
			}
			sb.WriteString(utf16le(wd[start : start+2*count]))
		}
		chars += count
	}
	return Result{Kind: "doc", Text: wordChars(sb.String())}, nil
}

// wordChars turns Word's special characters into plain text: paragraph and
// cell marks become line breaks and tabs, and field codes are dropped
// (their results are kept).
func wordChars(s string) string {
	var sb strings.Builder
	var inCode []bool // per open field: still in its code part
	for _, r := range s {
		switch r {
		case 0x13: // field begin
			if len(inCode) < 64 {
				inCode = append(inCode, true)
			}
			continue
		case 0x14: // field separator: the result follows
			if n := len(inCode); n > 0 {
				inCode[n-1] = false
			}
			continue
		case 0x15: // field end
			if n := len(inCode); n > 0 {
				inCode = inCode[:n-1]
			}
			continue
		}
		if len(inCode) > 0 && inCode[len(inCode)-1] {
			continue
		}
		switch r {
		case '\r', 0x0B, 0x0C, 0x0E:
			sb.WriteByte('\n')
		case 0x07: // cell or row end
			sb.WriteByte('\t')
		case 0x1E:
			sb.WriteByte('-')
		case 0xA0:
			sb.WriteByte(' ')
		case '\t', '\n':
			sb.WriteRune(r)
		default:
			if r >= 0x20 {
				sb.WriteRune(r)
			}
		}
	}
	// A row ends with a cell mark and a row mark: tidy the tabs.
	lines := strings.Split(sb.String(), "\n")
	for i, l := range lines {
		lines[i] = strings.TrimRight(l, "\t ")
	}
	return strings.Join(lines, "\n")
}

// ---------------------------------------------------------------- Excel 97-2003

const (
	maxSheetRows  = 20000
	maxSheetCols  = 1000
	maxSheetCells = 1_000_000
)

type xlsRecord struct {
	typ  uint16
	data []byte
	off  int
}

func xlsRecords(b []byte) []xlsRecord {
	var out []xlsRecord
	for off := 0; off+4 <= len(b); {
		typ := binary.LittleEndian.Uint16(b[off:])
		n := int(binary.LittleEndian.Uint16(b[off+2:]))
		if off+4+n > len(b) {
			break
		}
		out = append(out, xlsRecord{typ: typ, data: b[off+4 : off+4+n], off: off})
		off += 4 + n
	}
	return out
}

// xlsString reads an XLUnicodeString-like string of cch characters
// starting at its flags byte, across CONTINUE records (segs[k][pos:]).
type xlsReader struct {
	segs [][]byte
	k    int
	pos  int
}

func (r *xlsReader) left() int {
	if r.k >= len(r.segs) {
		return 0
	}
	return len(r.segs[r.k]) - r.pos
}

func (r *xlsReader) bytes(n int) ([]byte, bool) {
	var out []byte
	for n > 0 {
		if r.left() == 0 {
			r.k++
			r.pos = 0
			if r.k >= len(r.segs) {
				return nil, false
			}
			continue
		}
		m := min(n, r.left())
		out = append(out, r.segs[r.k][r.pos:r.pos+m]...)
		r.pos += m
		n -= m
	}
	return out, true
}

func (r *xlsReader) u16() (int, bool) {
	b, ok := r.bytes(2)
	if !ok {
		return 0, false
	}
	return int(binary.LittleEndian.Uint16(b)), true
}

// str reads cch characters; a CONTINUE boundary inside the characters
// starts with a new flags byte (8- or 16-bit).
func (r *xlsReader) str(cch int, flags byte) (string, bool) {
	var sb strings.Builder
	high := flags&1 != 0
	for cch > 0 {
		if r.left() == 0 {
			r.k++
			r.pos = 0
			if r.k >= len(r.segs) || len(r.segs[r.k]) == 0 {
				return sb.String(), false
			}
			high = r.segs[r.k][0]&1 != 0
			r.pos = 1
			continue
		}
		w := 1
		if high {
			w = 2
		}
		n := min(cch, r.left()/w)
		if n == 0 {
			return sb.String(), false
		}
		chunk := r.segs[r.k][r.pos : r.pos+n*w]
		if high {
			sb.WriteString(utf16le(chunk))
		} else {
			sb.WriteString(cp1252(chunk))
		}
		r.pos += n * w
		cch -= n
	}
	return sb.String(), true
}

// unicodeString reads cch (u16), flags and characters, skipping rich-text
// runs and phonetic data.
func (r *xlsReader) unicodeString(cchBytes int) (string, bool) {
	var cch int
	if cchBytes == 1 {
		b, ok := r.bytes(1)
		if !ok {
			return "", false
		}
		cch = int(b[0])
	} else {
		var ok bool
		if cch, ok = r.u16(); !ok {
			return "", false
		}
	}
	fb, ok := r.bytes(1)
	if !ok {
		return "", false
	}
	flags := fb[0]
	runs, ext := 0, 0
	if flags&0x08 != 0 {
		if runs, ok = r.u16(); !ok {
			return "", false
		}
	}
	if flags&0x04 != 0 {
		b, ok := r.bytes(4)
		if !ok {
			return "", false
		}
		ext = int(binary.LittleEndian.Uint32(b))
	}
	s, ok := r.str(cch, flags)
	if !ok {
		return s, false
	}
	if runs*4+ext > 0 {
		if _, ok := r.bytes(runs*4 + ext); !ok {
			return s, false
		}
	}
	return s, true
}

func rkValue(rk uint32) float64 {
	var v float64
	if rk&2 != 0 {
		v = float64(int32(rk) >> 2)
	} else {
		v = math.Float64frombits(uint64(rk&0xFFFFFFFC) << 32)
	}
	if rk&1 != 0 {
		v /= 100
	}
	return v
}

func cellNum(v float64) string {
	if math.IsNaN(v) || math.IsInf(v, 0) {
		return ""
	}
	return strconv.FormatFloat(v, 'f', -1, 64)
}

type xlsSheet struct {
	name  string
	cells map[int]map[int]string
	count int
}

func (s *xlsSheet) set(row, col int, v string) {
	if row >= maxSheetRows || col >= maxSheetCols || s.count >= maxSheetCells || v == "" {
		return
	}
	if s.cells[row] == nil {
		s.cells[row] = map[int]string{}
	}
	s.cells[row][col] = v
	s.count++
}

func xlsText(c *cfb) (Result, error) {
	wb, err := c.stream("Workbook")
	if err != nil {
		return Result{}, err
	}
	recs := xlsRecords(wb)
	le := binary.LittleEndian
	if len(recs) == 0 || recs[0].typ != 0x0809 || len(recs[0].data) < 2 || le.Uint16(recs[0].data) != 0x0600 {
		return Result{}, errors.New("this Excel file is older than Excel 97, so it can't be read; save it as .xlsx")
	}
	names := map[int]string{}
	var sst []string
	var sheets []*xlsSheet
	var cur *xlsSheet
	pendingString := [2]int{-1, -1} // a FORMULA's string result comes in the next STRING record
	for i := 0; i < len(recs); i++ {
		rc := recs[i]
		d := rc.data
		switch rc.typ {
		case 0x002F: // FILEPASS
			if cur == nil {
				return Result{}, errEncrypted
			}
		case 0x0085: // BOUNDSHEET
			if len(d) >= 8 && d[5] == 0 { // a worksheet
				r := &xlsReader{segs: [][]byte{d[6:]}}
				if name, ok := r.unicodeString(1); ok {
					names[int(le.Uint32(d))] = name
				}
			}
		case 0x00FC: // SST, continued by CONTINUE records
			segs := [][]byte{d}
			for i+1 < len(recs) && recs[i+1].typ == 0x003C {
				i++
				segs = append(segs, recs[i].data)
			}
			if len(d) < 8 {
				continue
			}
			unique := int(le.Uint32(d[4:]))
			r := &xlsReader{segs: segs, pos: 8}
			for n := 0; n < unique && n < 1_000_000; n++ {
				s, ok := r.unicodeString(2)
				if !ok {
					break
				}
				sst = append(sst, s)
			}
		case 0x0809: // BOF
			if len(d) >= 4 && le.Uint16(d[2:]) == 0x0010 {
				name, ok := names[rc.off]
				if !ok {
					name = fmt.Sprintf("Sheet %d", len(sheets)+1)
				}
				cur = &xlsSheet{name: name, cells: map[int]map[int]string{}}
				sheets = append(sheets, cur)
			}
		case 0x000A: // EOF
			cur = nil
		}
		if cur == nil || len(d) < 6 {
			continue
		}
		row, col := int(le.Uint16(d)), int(le.Uint16(d[2:]))
		switch rc.typ {
		case 0x00FD: // LABELSST
			if len(d) >= 10 {
				if n := int(le.Uint32(d[6:])); n < len(sst) {
					cur.set(row, col, sst[n])
				}
			}
		case 0x0204: // LABEL
			r := &xlsReader{segs: [][]byte{d[6:]}}
			if s, ok := r.unicodeString(2); ok {
				cur.set(row, col, s)
			}
		case 0x0203: // NUMBER
			if len(d) >= 14 {
				cur.set(row, col, cellNum(math.Float64frombits(le.Uint64(d[6:]))))
			}
		case 0x027E: // RK
			if len(d) >= 10 {
				cur.set(row, col, cellNum(rkValue(le.Uint32(d[6:]))))
			}
		case 0x00BD: // MULRK
			for j, c := 0, col; 4+j*6+6 <= len(d)-2; j, c = j+1, c+1 {
				cur.set(row, c, cellNum(rkValue(le.Uint32(d[4+j*6+2:]))))
			}
		case 0x0205: // BOOLERR
			if len(d) >= 8 && d[7] == 0 {
				cur.set(row, col, map[bool]string{true: "TRUE", false: "FALSE"}[d[6] != 0])
			}
		case 0x0006: // FORMULA: its last value
			if len(d) < 14 {
				continue
			}
			v := d[6:14]
			if v[6] == 0xFF && v[7] == 0xFF {
				switch v[0] {
				case 0:
					pendingString = [2]int{row, col}
				case 1:
					cur.set(row, col, map[bool]string{true: "TRUE", false: "FALSE"}[v[2] != 0])
				}
			} else {
				cur.set(row, col, cellNum(math.Float64frombits(le.Uint64(v))))
			}
		case 0x0207: // STRING
			if pendingString[0] >= 0 {
				r := &xlsReader{segs: [][]byte{d}}
				if s, ok := r.unicodeString(2); ok {
					cur.set(pendingString[0], pendingString[1], s)
				}
				pendingString = [2]int{-1, -1}
			}
		}
	}
	var pages []string
	for _, s := range sheets {
		pages = append(pages, s.text())
	}
	return Result{Kind: "xls", Text: strings.Join(pages, PageBreak), Pages: len(pages)}, nil
}

func (s *xlsSheet) text() string {
	var sb strings.Builder
	sb.WriteString("Sheet: " + s.name + "\n")
	rows := make([]int, 0, len(s.cells))
	for r := range s.cells {
		rows = append(rows, r)
	}
	sort.Ints(rows)
	for _, r := range rows {
		last := 0
		for c := range s.cells[r] {
			last = max(last, c)
		}
		cells := make([]string, last+1)
		for c, v := range s.cells[r] {
			cells[c] = strings.Join(strings.Fields(v), " ")
		}
		sb.WriteString(strings.Join(cells, "\t") + "\n")
	}
	return sb.String()
}

// ---------------------------------------------------------------- PowerPoint 97-2003

func pptText(c *cfb) (Result, error) {
	b, err := c.stream("PowerPoint Document")
	if err != nil {
		return Result{}, err
	}
	if c.has("EncryptedSummary") {
		return Result{}, errEncrypted
	}
	type slide struct{ text, notes []string }
	var fromSlides []*slide // text in each Slide container (shapes)
	var fromList []*slide   // text in the slide list (outline)
	var notes [][]string
	var walk func(b []byte, depth int, in string)
	walk = func(b []byte, depth int, in string) {
		for off := 0; off+8 <= len(b) && depth < 32; {
			verInst := binary.LittleEndian.Uint16(b[off:])
			typ := binary.LittleEndian.Uint16(b[off+2:])
			n := int(binary.LittleEndian.Uint32(b[off+4:]))
			if n < 0 || off+8+n > len(b) {
				return
			}
			body := b[off+8 : off+8+n]
			off += 8 + n
			text := ""
			switch typ {
			case 0x03F8, 0x0FC9: // main master, handout: template text
				continue
			case 0x03EE: // Slide
				fromSlides = append(fromSlides, &slide{})
				walk(body, depth+1, "slide")
				continue
			case 0x03F0: // Notes
				notes = append(notes, nil)
				walk(body, depth+1, "notes")
				continue
			case 0x0FF0: // SlideListWithText; instance 0 lists slides
				if verInst>>4 == 0 {
					walk(body, depth+1, "list")
				}
				continue
			case 0x03F3: // SlidePersistAtom: the next slide in the list
				if in == "list" {
					fromList = append(fromList, &slide{})
				}
				continue
			case 0x0FA0: // TextCharsAtom
				text = utf16le(body)
			case 0x0FA8: // TextBytesAtom
				text = cp1252(body)
			case 0x0FBA: // CString (names, not slide text)
				continue
			}
			if text == "" {
				if verInst&0x0F == 0x0F { // a container
					walk(body, depth+1, in)
				}
				continue
			}
			text = strings.ReplaceAll(strings.ReplaceAll(text, "\r", "\n"), "\v", "\n")
			switch {
			case in == "slide" && len(fromSlides) > 0:
				s := fromSlides[len(fromSlides)-1]
				s.text = append(s.text, text)
			case in == "list" && len(fromList) > 0:
				s := fromList[len(fromList)-1]
				s.text = append(s.text, text)
			case in == "notes" && len(notes) > 0:
				notes[len(notes)-1] = append(notes[len(notes)-1], text)
			}
		}
	}
	walk(b, 0, "")
	slides := fromSlides
	hasText := func(ss []*slide) bool {
		for _, s := range ss {
			if len(s.text) > 0 {
				return true
			}
		}
		return false
	}
	if !hasText(slides) {
		slides = fromList
	}
	var pages []string
	for i, s := range slides {
		var sb strings.Builder
		fmt.Fprintf(&sb, "Slide %d\n", i+1)
		for _, t := range s.text {
			if strings.TrimSpace(t) != "*" { // footer and number fields
				sb.WriteString(strings.TrimSpace(t) + "\n")
			}
		}
		if i < len(notes) {
			var ns []string
			for _, t := range notes[i] {
				if t = strings.TrimSpace(t); t != "" && t != "*" {
					ns = append(ns, t)
				}
			}
			if len(ns) > 0 {
				sb.WriteString("Notes: " + strings.Join(ns, " ") + "\n")
			}
		}
		pages = append(pages, sb.String())
	}
	return Result{Kind: "ppt", Text: strings.Join(pages, PageBreak), Pages: len(pages)}, nil
}

// ---------------------------------------------------------------- Outlook .msg

// msgString reads a string property stream of a storage ("" = the message).
func msgString(c *cfb, storage string, id uint16) string {
	pre := ""
	if storage != "" {
		pre = storage + "/"
	}
	if b, err := c.stream(fmt.Sprintf("%s__substg1.0_%04X001F", pre, id)); err == nil {
		return strings.TrimRight(utf16le(b), "\x00")
	}
	if b, err := c.stream(fmt.Sprintf("%s__substg1.0_%04X001E", pre, id)); err == nil {
		return strings.TrimRight(cp1252(b), "\x00")
	}
	return ""
}

func msgText(c *cfb) (Result, error) {
	var sb strings.Builder
	head := func(k, v string) {
		if v = strings.Join(strings.Fields(v), " "); v != "" {
			fmt.Fprintf(&sb, "%s: %s\n", k, v)
		}
	}
	from := msgString(c, "", 0x0C1A)
	if addr := msgString(c, "", 0x5D01); addr != "" {
		from = strings.TrimSpace(from + " <" + addr + ">")
	}
	head("From", from)
	head("To", msgString(c, "", 0x0E04))
	head("Cc", msgString(c, "", 0x0E03))
	head("Date", msgDate(c))
	head("Subject", msgString(c, "", 0x0037))
	sb.WriteString("\n")
	body := msgString(c, "", 0x1000)
	if strings.TrimSpace(body) == "" {
		if h, err := c.stream("__substg1.0_10130102"); err == nil {
			body = htmlText(string(h))
		} else if h := msgString(c, "", 0x1013); h != "" {
			body = htmlText(h)
		}
	}
	sb.WriteString(strings.TrimSpace(body))
	var atts []string
	for _, p := range c.children("") {
		if !strings.HasPrefix(strings.ToLower(p), "__attach_version1.0_") {
			continue
		}
		name := msgString(c, p, 0x3707)
		if name == "" {
			name = msgString(c, p, 0x3704)
		}
		if name == "" {
			name = msgString(c, p, 0x3001)
		}
		if name != "" {
			atts = append(atts, strings.Join(strings.Fields(name), " "))
		}
	}
	sort.Strings(atts)
	if len(atts) > 0 {
		fmt.Fprintf(&sb, "\n\nAttachments (not read): %s", strings.Join(atts, ", "))
	}
	return Result{Kind: "msg", Text: sb.String()}, nil
}

// msgDate reads the sent time (or delivery time) from the property stream.
func msgDate(c *cfb) string {
	b, err := c.stream("__properties_version1.0")
	if err != nil || len(b) < 32 {
		return ""
	}
	var sent, delivered uint64
	for off := 32; off+16 <= len(b); off += 16 {
		tag := binary.LittleEndian.Uint32(b[off:])
		v := binary.LittleEndian.Uint64(b[off+8:])
		switch tag {
		case 0x00390040:
			sent = v
		case 0x0E060040:
			delivered = v
		}
	}
	ft := sent
	if ft == 0 {
		ft = delivered
	}
	if ft == 0 {
		return ""
	}
	// FILETIME: 100 ns ticks since 1601.
	const epochDiff = 116444736000000000
	if ft < epochDiff {
		return ""
	}
	t := time.Unix(0, 0).Add(time.Duration((ft-epochDiff)/10000) * time.Millisecond)
	return t.UTC().Format(time.RFC1123Z)
}

package office

import (
	"bytes"
	"encoding/binary"
	"errors"
	"fmt"
	"os"
	"sort"
	"strings"
)

// Font is a TrueType font embedded in PDFs (subset to the glyphs used) for
// text the built-in PDF fonts can't show, such as Greek, Cyrillic or CJK.
// Only TrueType outlines (glyf) are supported, not CFF (.otf) outlines.
type Font struct {
	psName     string
	unitsPerEm int
	numGlyphs  int
	ascent     int
	descent    int
	capHeight  int
	bbox       [4]int
	advances   []uint16 // by glyph; glyphs past the table use the last one
	loca       []uint32 // numGlyphs+1 offsets into glyf
	tables     map[string][]byte
	cmap       []byte // the chosen cmap subtable
	cmapFormat int
}

// MaxFontBytes bounds a font file.
const MaxFontBytes = 30 << 20

// LoadFont reads a TrueType font file (.ttf, or the first font of a .ttc).
func LoadFont(path string) (*Font, error) {
	st, err := os.Stat(path)
	if err != nil {
		return nil, err
	}
	if st.Size() > MaxFontBytes {
		return nil, fmt.Errorf("font file is %d bytes; at most %d", st.Size(), MaxFontBytes)
	}
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	return ParseFont(data)
}

var errFont = errors.New("not a valid TrueType font")

func u16(b []byte, off int) (int, bool) {
	if off < 0 || off+2 > len(b) {
		return 0, false
	}
	return int(binary.BigEndian.Uint16(b[off:])), true
}

func u32(b []byte, off int) (uint32, bool) {
	if off < 0 || off+4 > len(b) {
		return 0, false
	}
	return binary.BigEndian.Uint32(b[off:]), true
}

func i16(b []byte, off int) int {
	v, _ := u16(b, off)
	return int(int16(uint16(v)))
}

// ParseFont parses TrueType font data.
func ParseFont(data []byte) (*Font, error) {
	if len(data) > MaxFontBytes {
		return nil, errors.New("font is too large")
	}
	base := 0
	tag, ok := u32(data, 0)
	if !ok {
		return nil, errFont
	}
	switch tag {
	case 0x74746366: // "ttcf": use the first font
		off, ok := u32(data, 12)
		if !ok {
			return nil, errFont
		}
		base = int(off)
		if tag, ok = u32(data, base); !ok {
			return nil, errFont
		}
	}
	switch tag {
	case 0x00010000, 0x74727565: // TrueType
	case 0x4F54544F: // "OTTO"
		return nil, errors.New("this font has CFF (PostScript) outlines; use a TrueType (.ttf) font")
	default:
		return nil, errFont
	}
	n, ok := u16(data, base+4)
	if !ok || n == 0 || n > 200 {
		return nil, errFont
	}
	f := &Font{tables: map[string][]byte{}}
	for i := 0; i < n; i++ {
		rec := base + 12 + 16*i
		if rec+16 > len(data) {
			return nil, errFont
		}
		name := string(data[rec : rec+4])
		off, _ := u32(data, rec+8)
		ln, _ := u32(data, rec+12)
		if uint64(off)+uint64(ln) > uint64(len(data)) {
			return nil, fmt.Errorf("font table %q is outside the file", strings.TrimSpace(name))
		}
		f.tables[name] = data[off : off+ln]
	}
	for _, t := range []string{"head", "hhea", "maxp", "hmtx", "loca", "glyf", "cmap"} {
		if f.tables[t] == nil {
			if t == "glyf" || t == "loca" {
				return nil, errors.New("this font has no TrueType outlines; use a TrueType (.ttf) font")
			}
			return nil, fmt.Errorf("font has no %s table", t)
		}
	}
	head := f.tables["head"]
	if len(head) < 54 {
		return nil, errFont
	}
	f.unitsPerEm, _ = u16(head, 18)
	if f.unitsPerEm < 16 || f.unitsPerEm > 16384 {
		return nil, errFont
	}
	f.bbox = [4]int{i16(head, 36), i16(head, 38), i16(head, 40), i16(head, 42)}
	longLoca := i16(head, 50) == 1
	f.numGlyphs, _ = u16(f.tables["maxp"], 4)
	if f.numGlyphs == 0 {
		return nil, errFont
	}
	hhea := f.tables["hhea"]
	if len(hhea) < 36 {
		return nil, errFont
	}
	f.ascent, f.descent = i16(hhea, 4), i16(hhea, 6)
	nh, _ := u16(hhea, 34)
	hmtx := f.tables["hmtx"]
	if nh == 0 || nh*4 > len(hmtx) {
		return nil, errFont
	}
	f.advances = make([]uint16, nh)
	for i := range f.advances {
		v, _ := u16(hmtx, 4*i)
		f.advances[i] = uint16(v)
	}
	loca := f.tables["loca"]
	glyfLen := uint32(len(f.tables["glyf"]))
	f.loca = make([]uint32, f.numGlyphs+1)
	for i := range f.loca {
		var v uint32
		if longLoca {
			v, ok = u32(loca, 4*i)
		} else {
			var s int
			s, ok = u16(loca, 2*i)
			v = uint32(s) * 2
		}
		if !ok || v > glyfLen || (i > 0 && v < f.loca[i-1]) {
			return nil, errors.New("font's glyph index (loca) is damaged")
		}
		f.loca[i] = v
	}
	f.capHeight = f.ascent * 7 / 10
	if os2 := f.tables["OS/2"]; len(os2) >= 10 {
		fsType, _ := u16(os2, 8)
		switch {
		case fsType&0x000F == 0x0002:
			return nil, errors.New("this font's license doesn't allow embedding it in documents")
		case fsType&0x0100 != 0:
			return nil, errors.New("this font's license doesn't allow embedding part of it")
		case fsType&0x0200 != 0:
			return nil, errors.New("this font's license allows embedding only bitmaps")
		}
		if len(os2) >= 90 {
			if v, _ := u16(os2, 0); v >= 2 {
				if c := i16(os2, 88); c > 0 {
					f.capHeight = c
				}
			}
		}
	}
	if err := f.pickCmap(); err != nil {
		return nil, err
	}
	f.psName = postScriptName(f.tables["name"])
	return f, nil
}

// pickCmap chooses the Unicode cmap subtable: format 12 (all planes) or 4.
func (f *Font) pickCmap() error {
	c := f.tables["cmap"]
	n, ok := u16(c, 2)
	if !ok {
		return errFont
	}
	best, bestScore := -1, 0
	for i := 0; i < n; i++ {
		pid, _ := u16(c, 4+8*i)
		eid, _ := u16(c, 6+8*i)
		off, ok := u32(c, 8+8*i)
		if !ok || int(off) >= len(c) {
			continue
		}
		format, _ := u16(c, int(off))
		score := 0
		switch {
		case format == 12 && (pid == 3 && eid == 10 || pid == 0):
			score = 3
		case format == 4 && (pid == 3 && eid == 1 || pid == 0):
			score = 2
		}
		if score > bestScore {
			best, bestScore = int(off), score
		}
	}
	if best < 0 {
		return errors.New("font has no Unicode character map")
	}
	f.cmapFormat, _ = u16(c, best)
	var ln int
	if f.cmapFormat == 12 {
		l, ok := u32(c, best+4)
		if !ok {
			return errFont
		}
		ln = int(l)
	} else {
		ln, _ = u16(c, best+2)
	}
	if ln < 12 || best+ln > len(c) {
		return errFont
	}
	f.cmap = c[best : best+ln]
	return nil
}

// Glyph returns the glyph for r, or false when the font lacks it.
func (f *Font) Glyph(r rune) (uint16, bool) {
	c := f.cmap
	var g int
	if f.cmapFormat == 12 {
		n, _ := u32(c, 12)
		lo, hi := 0, int(n)-1
		for lo <= hi {
			m := (lo + hi) / 2
			s, ok1 := u32(c, 16+12*m)
			e, ok2 := u32(c, 20+12*m)
			if !ok1 || !ok2 {
				return 0, false
			}
			switch {
			case uint32(r) < s:
				hi = m - 1
			case uint32(r) > e:
				lo = m + 1
			default:
				sg, _ := u32(c, 24+12*m)
				g = int(sg + uint32(r) - s)
				lo = hi + 1
			}
		}
	} else {
		if r > 0xFFFF {
			return 0, false
		}
		segX2, _ := u16(c, 6)
		segs := segX2 / 2
		lo, hi := 0, segs-1
		for lo <= hi {
			m := (lo + hi) / 2
			end, ok := u16(c, 14+2*m)
			if !ok {
				return 0, false
			}
			start, _ := u16(c, 16+segX2+2*m)
			switch {
			case int(r) > end:
				lo = m + 1
			case int(r) < start:
				hi = m - 1
			default:
				delta, _ := u16(c, 16+2*segX2+2*m)
				roOff := 16 + 3*segX2 + 2*m
				ro, _ := u16(c, roOff)
				if ro == 0 {
					g = (int(r) + delta) & 0xFFFF
				} else {
					v, ok := u16(c, roOff+ro+2*(int(r)-start))
					if !ok || v == 0 {
						return 0, false
					}
					g = (v + delta) & 0xFFFF
				}
				lo = hi + 1
			}
		}
	}
	if g <= 0 || g >= f.numGlyphs {
		return 0, false
	}
	return uint16(g), true
}

// Advance is a glyph's width in 1/1000 em.
func (f *Font) Advance(g uint16) float64 {
	i := int(g)
	if i >= len(f.advances) {
		i = len(f.advances) - 1
	}
	return float64(f.advances[i]) * 1000 / float64(f.unitsPerEm)
}

func (f *Font) scale(v int) int { return v * 1000 / f.unitsPerEm }

// postScriptName reads name ID 6, keeping only safe characters.
func postScriptName(name []byte) string {
	out := "EmbeddedFont"
	n, ok := u16(name, 2)
	if !ok {
		return out
	}
	strOff, _ := u16(name, 4)
	for i := 0; i < n; i++ {
		rec := 6 + 12*i
		pid, _ := u16(name, rec)
		nid, ok := u16(name, rec+6)
		ln, _ := u16(name, rec+8)
		off, _ := u16(name, rec+10)
		if !ok || nid != 6 || strOff+off+ln > len(name) {
			continue
		}
		raw := name[strOff+off : strOff+off+ln]
		var b strings.Builder
		for j := 0; j < len(raw); j++ {
			c := raw[j]
			if pid == 3 || pid == 0 { // UTF-16BE: keep the low bytes of ASCII
				if j%2 == 0 {
					continue
				}
			}
			if c >= 'A' && c <= 'Z' || c >= 'a' && c <= 'z' || c >= '0' && c <= '9' || c == '-' {
				b.WriteByte(c)
			}
		}
		if s := b.String(); s != "" && len(s) <= 63 {
			return s
		}
	}
	return out
}

// glyph returns a glyph's outline data.
func (f *Font) glyph(g int) []byte {
	if g < 0 || g >= f.numGlyphs {
		return nil
	}
	return f.tables["glyf"][f.loca[g]:f.loca[g+1]]
}

// Subset returns a font file with only the given glyphs' outlines (and the
// glyphs composite ones are made of); glyph numbers are unchanged.
func (f *Font) Subset(used map[uint16]bool) []byte {
	keep := map[int]bool{0: true}
	var add func(g, depth int)
	add = func(g, depth int) {
		if keep[g] && g != 0 || depth > 8 || g >= f.numGlyphs {
			return
		}
		keep[g] = true
		d := f.glyph(g)
		if len(d) < 10 || i16(d, 0) >= 0 {
			return
		}
		// A composite glyph: add its components.
		p := 10
		for i := 0; i < 1000; i++ {
			flags, ok := u16(d, p)
			comp, ok2 := u16(d, p+2)
			if !ok || !ok2 {
				return
			}
			add(comp, depth+1)
			p += 4
			if flags&0x0001 != 0 {
				p += 4
			} else {
				p += 2
			}
			switch {
			case flags&0x0008 != 0:
				p += 2
			case flags&0x0040 != 0:
				p += 4
			case flags&0x0080 != 0:
				p += 8
			}
			if flags&0x0020 == 0 {
				return
			}
		}
	}
	for g := range used {
		add(int(g), 0)
	}
	var glyf bytes.Buffer
	loca := make([]byte, 4*(f.numGlyphs+1))
	for g := 0; g < f.numGlyphs; g++ {
		binary.BigEndian.PutUint32(loca[4*g:], uint32(glyf.Len()))
		if keep[g] {
			glyf.Write(f.glyph(g))
			for glyf.Len()%4 != 0 {
				glyf.WriteByte(0)
			}
		}
	}
	binary.BigEndian.PutUint32(loca[4*f.numGlyphs:], uint32(glyf.Len()))
	head := append([]byte(nil), f.tables["head"]...)
	binary.BigEndian.PutUint32(head[8:], 0)  // checkSumAdjustment
	binary.BigEndian.PutUint16(head[50:], 1) // long loca
	tables := map[string][]byte{"head": head, "hhea": f.tables["hhea"], "maxp": f.tables["maxp"], "hmtx": f.tables["hmtx"],
		"loca": loca, "glyf": glyf.Bytes()}
	for _, t := range []string{"cvt ", "fpgm", "prep", "cmap"} {
		if d := f.tables[t]; d != nil {
			tables[t] = d
		}
	}
	return sfnt(tables)
}

// sfnt writes a font file from its tables.
func sfnt(tables map[string][]byte) []byte {
	tags := make([]string, 0, len(tables))
	for t := range tables {
		tags = append(tags, t)
	}
	sort.Strings(tags)
	n := len(tags)
	var out bytes.Buffer
	es := 0
	for 1<<(es+1) <= n {
		es++
	}
	hdr := make([]byte, 12)
	binary.BigEndian.PutUint32(hdr, 0x00010000)
	binary.BigEndian.PutUint16(hdr[4:], uint16(n))
	binary.BigEndian.PutUint16(hdr[6:], uint16(16<<es))
	binary.BigEndian.PutUint16(hdr[8:], uint16(es))
	binary.BigEndian.PutUint16(hdr[10:], uint16(n*16-16<<es))
	out.Write(hdr)
	off := 12 + 16*n
	for _, t := range tags {
		d := tables[t]
		rec := make([]byte, 16)
		copy(rec, t)
		binary.BigEndian.PutUint32(rec[4:], checksum(d))
		binary.BigEndian.PutUint32(rec[8:], uint32(off))
		binary.BigEndian.PutUint32(rec[12:], uint32(len(d)))
		out.Write(rec)
		off += (len(d) + 3) &^ 3
	}
	for _, t := range tags {
		d := tables[t]
		out.Write(d)
		for i := len(d); i%4 != 0; i++ {
			out.WriteByte(0)
		}
	}
	return out.Bytes()
}

func checksum(d []byte) uint32 {
	var s uint32
	for i := 0; i < len(d); i += 4 {
		var w [4]byte
		copy(w[:], d[i:])
		s += binary.BigEndian.Uint32(w[:])
	}
	return s
}

package docs

import (
	"bytes"
	"encoding/binary"
	"errors"
	"strings"
	"unicode/utf16"
)

// A Compound File Binary (OLE2) container holds the streams of the older
// Office formats (.doc, .xls, .ppt) and Outlook .msg files. This reader is
// written for untrusted files: every sector chain is bounded by the file's
// own size and checked for loops, and the directory tree walk is bounded.

var cfbMagic = []byte{0xD0, 0xCF, 0x11, 0xE0, 0xA1, 0xB1, 0x1A, 0xE1}

const (
	cfbFree       = 0xFFFFFFFF
	cfbEndOfChain = 0xFFFFFFFE
	cfbMaxRegSect = 0xFFFFFFFA
	cfbMaxEntries = 100_000
)

var errCFB = errors.New("this Office file is damaged or isn't a kind this server can read")

type cfbEntry struct {
	name   string
	typ    byte // 1 storage, 2 stream, 5 root
	left   uint32
	right  uint32
	child  uint32
	start  uint32
	size   uint64
	parent string // path of the storage holding it ("" = root)
}

type cfb struct {
	data     []byte
	ss       int // sector size
	fat      []uint32
	minifat  []uint32
	ministrm []byte
	cutoff   uint64
	entries  []cfbEntry
	byPath   map[string]int
	nsectors int
}

func isCFB(b []byte) bool { return bytes.HasPrefix(b, cfbMagic) }

func openCFB(data []byte) (*cfb, error) {
	if len(data) < 512 || !isCFB(data) {
		return nil, errCFB
	}
	le := binary.LittleEndian
	shift := le.Uint16(data[30:])
	if shift != 9 && shift != 12 || le.Uint16(data[28:]) != 0xFFFE || le.Uint16(data[32:]) != 6 {
		return nil, errCFB
	}
	c := &cfb{data: data, ss: 1 << shift, byPath: map[string]int{}}
	c.nsectors = (len(data) - c.ss) / c.ss
	if c.nsectors <= 0 {
		return nil, errCFB
	}
	c.cutoff = uint64(le.Uint32(data[56:]))

	// FAT sectors are listed in the header (109) and the DIFAT chain.
	var fatSects []uint32
	for i := 0; i < 109; i++ {
		if s := le.Uint32(data[76+4*i:]); s <= cfbMaxRegSect {
			fatSects = append(fatSects, s)
		}
	}
	next := le.Uint32(data[68:])
	for steps := 0; next <= cfbMaxRegSect; steps++ {
		sec, ok := c.sector(next)
		if !ok || steps > c.nsectors {
			return nil, errCFB
		}
		n := c.ss/4 - 1
		for i := 0; i < n; i++ {
			if s := le.Uint32(sec[4*i:]); s <= cfbMaxRegSect {
				fatSects = append(fatSects, s)
			}
		}
		next = le.Uint32(sec[4*n:])
	}
	if len(fatSects) > c.nsectors {
		return nil, errCFB
	}
	for _, s := range fatSects {
		sec, ok := c.sector(s)
		if !ok {
			return nil, errCFB
		}
		for i := 0; i < c.ss/4; i++ {
			c.fat = append(c.fat, le.Uint32(sec[4*i:]))
		}
	}

	dir, err := c.chain(le.Uint32(data[48:]), c.fat, c.nsectors, c.sector, 0)
	if err != nil {
		return nil, err
	}
	for off := 0; off+128 <= len(dir) && len(c.entries) < cfbMaxEntries; off += 128 {
		e := dir[off : off+128]
		n := int(le.Uint16(e[64:]))
		name := ""
		if n >= 2 && n <= 64 {
			u := make([]uint16, n/2-1)
			for i := range u {
				u[i] = le.Uint16(e[2*i:])
			}
			name = string(utf16.Decode(u))
		}
		size := le.Uint64(e[120:])
		if c.ss == 512 {
			size &= 0xFFFFFFFF // version 3 files only use the low half
		}
		c.entries = append(c.entries, cfbEntry{name: name, typ: e[66], left: le.Uint32(e[68:]), right: le.Uint32(e[72:]),
			child: le.Uint32(e[76:]), start: le.Uint32(e[116:]), size: size})
	}
	if len(c.entries) == 0 || c.entries[0].typ != 5 {
		return nil, errCFB
	}
	c.walk(c.entries[0].child, "", 0, map[uint32]bool{})

	// The mini stream (small streams) is the root entry's stream.
	if mf := le.Uint32(data[60:]); mf <= cfbMaxRegSect {
		b, err := c.chain(mf, c.fat, c.nsectors, c.sector, 0)
		if err != nil {
			return nil, err
		}
		for i := 0; i+4 <= len(b); i += 4 {
			c.minifat = append(c.minifat, le.Uint32(b[i:]))
		}
	}
	root := c.entries[0]
	if root.start <= cfbMaxRegSect {
		if c.ministrm, err = c.chain(root.start, c.fat, c.nsectors, c.sector, root.size); err != nil {
			return nil, err
		}
	}
	return c, nil
}

// sector returns regular sector n.
func (c *cfb) sector(n uint32) ([]byte, bool) {
	off := (int64(n) + 1) * int64(c.ss)
	if n > cfbMaxRegSect || off+int64(c.ss) > int64(len(c.data)) {
		return nil, false
	}
	return c.data[off : off+int64(c.ss)], true
}

func (c *cfb) miniSector(n uint32) ([]byte, bool) {
	off := int64(n) * 64
	if n > cfbMaxRegSect || off+64 > int64(len(c.ministrm)) {
		return nil, false
	}
	return c.ministrm[off : off+64], true
}

// chain reads a sector chain of at most limit sectors (the sectors that
// exist), so a looping or overlong chain can't read more than the file
// holds. size > 0 cuts the result.
func (c *cfb) chain(start uint32, table []uint32, limit int, get func(uint32) ([]byte, bool), size uint64) ([]byte, error) {
	var out []byte
	for s, n := start, 0; s != cfbEndOfChain; n++ {
		if n >= limit || int64(s) >= int64(len(table)) {
			return nil, errCFB
		}
		sec, ok := get(s)
		if !ok {
			return nil, errCFB
		}
		out = append(out, sec...)
		if size > 0 && uint64(len(out)) >= size {
			break
		}
		s = table[s]
	}
	if size > 0 && uint64(len(out)) > size {
		out = out[:size]
	}
	return out, nil
}

// walk records the paths of the entries under a storage (a red-black tree
// of siblings, each storage with its own child tree).
func (c *cfb) walk(id uint32, parent string, depth int, seen map[uint32]bool) {
	if id >= uint32(len(c.entries)) || seen[id] || depth > 64 || len(seen) > cfbMaxEntries {
		return
	}
	seen[id] = true
	e := &c.entries[id]
	e.parent = parent
	path := e.name
	if parent != "" {
		path = parent + "/" + e.name
	}
	if _, dup := c.byPath[path]; !dup {
		c.byPath[path] = int(id)
	}
	c.walk(e.left, parent, depth+1, seen)
	c.walk(e.right, parent, depth+1, seen)
	if e.typ == 1 {
		c.walk(e.child, path, depth+1, seen)
	}
}

// has reports whether a stream or storage exists (names compare without case).
func (c *cfb) has(path string) bool {
	_, ok := c.find(path)
	return ok
}

func (c *cfb) find(path string) (int, bool) {
	if i, ok := c.byPath[path]; ok {
		return i, true
	}
	for p, i := range c.byPath {
		if strings.EqualFold(p, path) {
			return i, true
		}
	}
	return 0, false
}

// stream returns a stream's bytes.
func (c *cfb) stream(path string) ([]byte, error) {
	i, ok := c.find(path)
	if !ok || c.entries[i].typ != 2 {
		return nil, errCFB
	}
	e := c.entries[i]
	if e.size == 0 {
		return nil, nil
	}
	if e.size < c.cutoff {
		return c.chain(e.start, c.minifat, len(c.ministrm)/64, c.miniSector, e.size)
	}
	return c.chain(e.start, c.fat, c.nsectors, c.sector, e.size)
}

// children lists the paths directly under a storage ("" = root).
func (c *cfb) children(parent string) []string {
	var out []string
	for p, i := range c.byPath {
		if strings.EqualFold(c.entries[i].parent, parent) {
			out = append(out, p)
		}
	}
	return out
}

package docs

import (
	"bytes"
	"compress/gzip"
	"context"
	"encoding/binary"
	"io"
	"math/rand"
	"os"
	"strings"
	"testing"
	"time"
	"unicode/utf16"
)

func fixture(t *testing.T, name string) []byte {
	t.Helper()
	b, err := os.ReadFile("testdata/" + name)
	if err != nil {
		t.Fatal(err)
	}
	if strings.HasSuffix(name, ".gz") {
		zr, err := gzip.NewReader(bytes.NewReader(b))
		if err != nil {
			t.Fatal(err)
		}
		if b, err = io.ReadAll(zr); err != nil {
			t.Fatal(err)
		}
	}
	return b
}

// The fixtures were made with LibreOffice from the .docx/.pptx fixtures
// and a small CSV.
func TestLegacyAndMoreFormats(t *testing.T) {
	for _, tc := range []struct {
		file, name, kind string
		pages            int
		want             []string
	}{
		{"handbook.doc", "handbook.doc", "doc", 0, []string{"Employee Handbook", "15 days of paid leave", "Plan\tGold"}},
		{"handbook.rtf", "handbook.rtf", "rtf", 0, []string{"Employee Handbook", "15 days of paid leave", "Plan\tGold"}},
		{"budget.xls", "budget.xls", "xls", 1, []string{"Sheet: ", "Region\tQ1\tQ2", "North\t120\t135.5", "South\tCafé ünïcode\t42"}},
		{"budget.ods", "budget.ods", "ods", 1, []string{"Sheet: ", "Region\tQ1\tQ2", "North\t120\t135.5", "South\tCafé ünïcode\t42"}},
		{"mini.ppt.gz", "mini.ppt", "ppt", 2, []string{"Slide 1", "Quarterly results", "Revenue grew 12 percent", "Notes: Mention the new office", "Slide 2", "hire 3 engineers"}},
		{"mini.odp", "mini.odp", "odp", 2, []string{"Slide 1", "Quarterly results", "Revenue grew 12 percent", "Notes: Mention the new office", "Slide 2", "hire 3 engineers"}},
		// Macro-enabled and template Office files share the .docx layout;
		// they are read as text and their macros never run.
		{"handbook.docx", "handbook.docm", "docx", 0, []string{"Employee Handbook"}},
		{"deck.pptx", "deck.potx", "pptx", 1, []string{"Quarterly results"}},
	} {
		data := fixture(t, tc.file)
		if !Looks(tc.name, data[:min(len(data), 512)]) {
			t.Errorf("%s: not recognised", tc.name)
		}
		r, err := Extract(context.Background(), tc.name, data)
		if err != nil {
			t.Errorf("%s: %v", tc.name, err)
			continue
		}
		if r.Kind != tc.kind || r.Pages != tc.pages {
			t.Errorf("%s: kind %s pages %d", tc.name, r.Kind, r.Pages)
		}
		for _, w := range tc.want {
			if !strings.Contains(r.Text, w) {
				t.Errorf("%s: missing %q in:\n%s", tc.name, w, r.Text)
			}
		}
		if strings.ContainsAny(r.Text, "\x00\x01\x07\x13\x14\x15") {
			t.Errorf("%s: control characters left in %q", tc.name, r.Text)
		}
	}
	for _, ext := range []string{".doc", ".xls", ".ppt", ".rtf", ".msg", ".ods", ".odp", ".docm", ".xltx", ".pptm"} {
		found := false
		for _, e := range Extensions() {
			found = found || e == ext
		}
		if !found {
			t.Errorf("Extensions lacks %s", ext)
		}
	}
}

// uEsc is RTF's \u escape for the euro sign, built so no tool rewrites it.
var uEsc = string([]byte{'\\', 'u'}) + "8364"

func TestRTF(t *testing.T) {
	in := `{\rtf1\ansi\ansicpg1252{\fonttbl{\f0 Times;}}{\colortbl;\red0\green0\blue0;}{\*\generator Evil;}` +
		`{\info{\title Secret title}}\pard Caf\'e9 ` + uEsc + `?5\par{\field{\*\fldinst HYPERLINK "https://x.example"}{\fldrslt Link text}}` +
		`\par Tab\tab end\{\}\\ {\pict\pngblip 89504e47}{\object\objdata 0102}\bin3 abc done}`
	got, err := rtfText([]byte(in))
	if err != nil {
		t.Fatal(err)
	}
	for _, w := range []string{"Café €5\n", "Link text\n", "Tab\tend{}\\", "done"} {
		if !strings.Contains(got, w) {
			t.Errorf("missing %q in %q", w, got)
		}
	}
	for _, bad := range []string{"Times", "Evil", "Secret title", "HYPERLINK", "89504e47", "0102", "abc"} {
		if strings.Contains(got, bad) {
			t.Errorf("%q leaked into %q", bad, got)
		}
	}
	if _, err := rtfText([]byte(`{\rtf1` + strings.Repeat("{", 10000))); err == nil {
		t.Error("deep nesting accepted")
	}

	// Out-of-range parameters: \u beyond 16 bits is U+FFFD rather than a
	// truncated character, and a huge \bin skips to the end without
	// overflowing.
	odd := "{\\rtf1\\uc0 a\\u-10179 b\\u65601 c\\u99999999999 d\\u-99999999999 e\\bin99999999999 zzz}"
	got, err = rtfText([]byte(odd))
	if err != nil {
		t.Fatal(err)
	}
	if want := "a�b�c�d�e"; !strings.HasPrefix(got, want) || strings.Contains(got, "zzz") {
		t.Errorf("got %q, want %q and no zzz", got, want)
	}
	if strings.Contains(got, "A") {
		t.Errorf("65601 was truncated to 'A': %q", got)
	}
}

// buildCFB writes a minimal compound file (version 3) with the given
// streams at the root and one storage with streams of its own. Every
// stream is kept in regular sectors (mini stream cutoff 0).
func buildCFB(root map[string][]byte, storage string, inner map[string][]byte) []byte {
	type ent struct {
		name     string
		typ      byte
		data     []byte
		child    uint32
		right    uint32
		start    uint32
		children []int
	}
	ents := []*ent{{name: "Root Entry", typ: 5, child: cfbFree, right: cfbFree, start: cfbEndOfChain}}
	link := func(parent int, kids map[string][]byte) {
		prev := -1
		for name, d := range kids {
			ents = append(ents, &ent{name: name, typ: 2, data: d, child: cfbFree, right: cfbFree})
			id := len(ents) - 1
			if prev < 0 {
				ents[parent].child = uint32(id)
			} else {
				ents[prev].right = uint32(id)
			}
			prev = id
		}
	}
	link(0, root)
	if storage != "" {
		ents = append(ents, &ent{name: storage, typ: 1, child: cfbFree, right: ents[0].child})
		ents[0].child = uint32(len(ents) - 1)
		link(len(ents)-1, inner)
	}
	sectors := func(n int) int { return (n + 511) / 512 }
	dirSecs := sectors(len(ents) * 128)
	data := 0
	for _, e := range ents {
		data += sectors(len(e.data))
	}
	fatSecs := 1
	for fatSecs*128 < fatSecs+dirSecs+data {
		fatSecs++
	}
	total := fatSecs + dirSecs + data
	fat := make([]uint32, fatSecs*128)
	for i := range fat {
		fat[i] = cfbFree
	}
	for i := 0; i < fatSecs; i++ {
		fat[i] = 0xFFFFFFFD
	}
	chain := func(start, n int) {
		for i := 0; i < n; i++ {
			fat[start+i] = uint32(start + i + 1)
		}
		fat[start+n-1] = cfbEndOfChain
	}
	chain(fatSecs, dirSecs)
	next := fatSecs + dirSecs
	for _, e := range ents {
		if n := sectors(len(e.data)); n > 0 {
			e.start = uint32(next)
			chain(next, n)
			next += n
		} else if e.typ == 2 {
			e.start = cfbEndOfChain
		}
	}
	out := make([]byte, 512*(1+total))
	le := binary.LittleEndian
	copy(out, cfbMagic)
	le.PutUint16(out[24:], 0x3E)
	le.PutUint16(out[26:], 3)
	le.PutUint16(out[28:], 0xFFFE)
	le.PutUint16(out[30:], 9)
	le.PutUint16(out[32:], 6)
	le.PutUint32(out[44:], uint32(fatSecs))
	le.PutUint32(out[48:], uint32(fatSecs))
	le.PutUint32(out[56:], 0) // mini stream cutoff
	le.PutUint32(out[60:], cfbEndOfChain)
	le.PutUint32(out[68:], cfbEndOfChain)
	for i := 0; i < 109; i++ {
		v := uint32(cfbFree)
		if i < fatSecs {
			v = uint32(i)
		}
		le.PutUint32(out[76+4*i:], v)
	}
	for i, v := range fat {
		le.PutUint32(out[512+4*i:], v)
	}
	for i, e := range ents {
		d := out[512*(1+fatSecs)+128*i:]
		u := utf16.Encode([]rune(e.name))
		for j, c := range u {
			le.PutUint16(d[2*j:], c)
		}
		le.PutUint16(d[64:], uint16(2*len(u)+2))
		d[66] = e.typ
		le.PutUint32(d[68:], cfbFree)
		le.PutUint32(d[72:], e.right)
		le.PutUint32(d[76:], e.child)
		le.PutUint32(d[116:], e.start)
		le.PutUint32(d[120:], uint32(len(e.data)))
		if e.start <= cfbMaxRegSect && len(e.data) > 0 {
			copy(out[512*(1+int(e.start)):], e.data)
		}
	}
	return out
}

func u16(s string) []byte {
	var b []byte
	for _, c := range utf16.Encode([]rune(s)) {
		b = binary.LittleEndian.AppendUint16(b, c)
	}
	return b
}

func TestOutlookMsg(t *testing.T) {
	props := make([]byte, 32+16)
	binary.LittleEndian.PutUint32(props[32:], 0x00390040)
	binary.LittleEndian.PutUint64(props[40:], 133800000000000000) // 2025
	msg := buildCFB(map[string][]byte{
		"__properties_version1.0": props,
		"__substg1.0_0037001F":    u16("Quarterly numbers"),
		"__substg1.0_0C1A001F":    u16("José Ruiz"),
		"__substg1.0_5D01001F":    u16("jose@example.com"),
		"__substg1.0_0E04001F":    u16("Ada Lovelace"),
		"__substg1.0_1000001F":    u16("Hi Ada,\r\nthe numbers are attached.\r\n"),
	}, "__attach_version1.0_#00000000", map[string][]byte{
		"__substg1.0_3707001F": u16("numbers.xlsx"),
		"__substg1.0_37010102": []byte("PK not opened"),
	})
	if !Looks("mail.msg", msg[:512]) {
		t.Fatal("not recognised")
	}
	r, err := Extract(context.Background(), "mail.msg", msg)
	if err != nil {
		t.Fatal(err)
	}
	for _, w := range []string{"From: José Ruiz <jose@example.com>", "To: Ada Lovelace", "Subject: Quarterly numbers", "Date: ", "Dec 2024",
		"the numbers are attached.", "Attachments (not read): numbers.xlsx"} {
		if !strings.Contains(r.Text, w) {
			t.Errorf("missing %q in:\n%s", w, r.Text)
		}
	}
	if r.Kind != "msg" || strings.Contains(r.Text, "PK not opened") {
		t.Fatalf("%+v", r)
	}

	// A compound file that is none of the known kinds.
	if _, err := Extract(context.Background(), "x.doc", buildCFB(map[string][]byte{"Other": []byte("x")}, "", nil)); err != ErrNotDocument {
		t.Fatalf("unknown compound file: %v", err)
	}
	// Password-protected .docx files are compound files too.
	if _, err := Extract(context.Background(), "x.docx", buildCFB(map[string][]byte{"EncryptedPackage": []byte("x")}, "", nil)); err != errEncrypted {
		t.Fatalf("encrypted: %v", err)
	}
}

// Damaged files must fail cleanly: no panic, no runaway memory.
func TestDamagedFiles(t *testing.T) {
	rng := rand.New(rand.NewSource(1))
	for _, name := range []string{"handbook.doc", "budget.xls", "mini.ppt.gz", "handbook.rtf", "budget.ods", "mini.odp"} {
		orig := fixture(t, name)
		name = strings.TrimSuffix(name, ".gz")
		for i := 0; i < 300; i++ {
			b := bytes.Clone(orig)
			switch i % 3 {
			case 0: // flip bytes
				for j := 0; j < 1+rng.Intn(20); j++ {
					b[rng.Intn(len(b))] = byte(rng.Intn(256))
				}
			case 1: // cut short
				b = b[:rng.Intn(len(b))]
			case 2: // overwrite a 4-byte value with a large one
				if len(b) > 8 {
					binary.LittleEndian.PutUint32(b[rng.Intn(len(b)-4):], uint32(rng.Intn(1<<31)))
				}
			}
			_, _ = ExtractLoose(context.Background(), name, b)
		}
	}
}

func TestLibreOffice(t *testing.T) {
	office := NewOffice(2 * time.Minute)
	if office == nil {
		t.Skip("LibreOffice isn't installed")
	}
	for name, want := range map[string]string{"handbook.doc": "15 days of paid leave", "budget.xls": "North\t120\t135.5", "mini.ppt.gz": "Revenue grew 12 percent"} {
		data := fixture(t, name)
		kind := cfbKind(data)
		conv, err := office.convert(context.Background(), data, kind)
		if err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		if !bytes.HasPrefix(conv, []byte("PK")) {
			t.Fatalf("%s: not converted", name)
		}
		r, err := ExtractLooseWith(context.Background(), strings.TrimSuffix(name, ".gz"), data, office)
		if err != nil || r.Kind != kind || !strings.Contains(r.Text, want) {
			t.Fatalf("%s: %+v %v", name, r, err)
		}
	}
	// Garbage falls back to the built-in readers' error.
	if _, err := ExtractLooseWith(context.Background(), "x.doc", []byte("not a document"), office); err == nil {
		t.Fatal("garbage accepted")
	}
}

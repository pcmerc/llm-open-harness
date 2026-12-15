package office

import (
	"archive/zip"
	"bytes"
	"context"
	"encoding/binary"
	"encoding/xml"
	"io"
	"strings"
	"testing"

	"github.com/pcmerc/llm-open-harness/internal/docs"
)

const sampleMD = "# Report title\n\nIntro with **bold**, a [safe link](https://example.com/a?b=1&c=2) and a [bad link](javascript:alert(1)).\n\n" +
	"## Section\n\n- one\n- two\n  - nested\n- [x] done\n\n1. first\n2. second\n\n> quoted text\n\n```go\nfunc main() {}\n```\n\n" +
	"| Name | Amount |\n|:--|--:|\n| Rent | 1,200 |\n| <b>Food</b> & more | 300 |\n\n---\n\nCafé “quotes” €5 \x01control\n"

// checkPackage checks every XML part of an Office file parses, and returns
// the parts.
func checkPackage(t *testing.T, data []byte) map[string]string {
	t.Helper()
	zr, err := zip.NewReader(bytes.NewReader(data), int64(len(data)))
	if err != nil {
		t.Fatal(err)
	}
	parts := map[string]string{}
	for _, f := range zr.File {
		rc, err := f.Open()
		if err != nil {
			t.Fatal(err)
		}
		b, _ := io.ReadAll(rc)
		rc.Close()
		parts[f.Name] = string(b)
		d := xml.NewDecoder(bytes.NewReader(b))
		for {
			_, err := d.Token()
			if err == io.EOF {
				break
			}
			if err != nil {
				t.Fatalf("%s isn't well-formed XML: %v", f.Name, err)
			}
		}
	}
	if parts["[Content_Types].xml"] == "" || parts["_rels/.rels"] == "" {
		t.Fatal("package lacks content types or relationships")
	}
	return parts
}

func extract(t *testing.T, name string, data []byte) string {
	t.Helper()
	r, err := docs.Extract(context.Background(), name, data)
	if err != nil {
		t.Fatalf("extract %s: %v", name, err)
	}
	return r.Text
}

func TestWriteDOCX(t *testing.T) {
	var buf bytes.Buffer
	if err := WriteDOCX(&buf, ParseMarkdown(sampleMD), "Report <title>"); err != nil {
		t.Fatal(err)
	}
	parts := checkPackage(t, buf.Bytes())
	rels := parts["word/_rels/document.xml.rels"]
	if !strings.Contains(rels, `Target="https://example.com/a?b=1&amp;c=2" TargetMode="External"`) {
		t.Errorf("safe link missing: %s", rels)
	}
	if strings.Contains(rels, "javascript") || strings.Contains(parts["word/document.xml"], "javascript") {
		t.Error("a javascript: link was written")
	}
	if !strings.Contains(parts["docProps/core.xml"], "Report &lt;title&gt;") {
		t.Error("title not escaped into core properties")
	}
	text := extract(t, "a.docx", buf.Bytes())
	for _, want := range []string{"Report title", "bold", "nested", "func main() {}", "Rent", "<b>Food</b> & more", "Café “quotes” €5 control"} {
		if !strings.Contains(text, want) {
			t.Errorf("docx text lacks %q:\n%s", want, text)
		}
	}
}

func TestWritePDF(t *testing.T) {
	var buf bytes.Buffer
	if err := WritePDF(&buf, ParseMarkdown(sampleMD+"\nGreek αβ\n"), PDFOptions{Title: "Report é", PageSize: "letter"}); err != nil {
		t.Fatal(err)
	}
	pdf := buf.String()
	if !strings.HasPrefix(pdf, "%PDF-1.7") || !strings.HasSuffix(pdf, "%%EOF\n") {
		t.Fatal("not a PDF")
	}
	if !strings.Contains(pdf, "/URI (https://example.com/a?b=1&c=2)") || strings.Contains(pdf, "javascript") {
		t.Error("links: want only the safe one")
	}
	if !strings.Contains(pdf, "/MediaBox [0 0 612 792]") {
		t.Error("letter page size not used")
	}
	text := extract(t, "a.pdf", buf.Bytes())
	for _, want := range []string{"Report title", "bold", "nested", "func main() {}", "Rent", "1,200", "Café", "Greek ??", "2 characters couldn't be shown"} {
		if !strings.Contains(text, want) {
			t.Errorf("pdf text lacks %q:\n%s", want, text)
		}
	}
}

// testFont is a tiny TrueType font with glyphs for α (1) and Ω (2).
func testFont(fsType uint16) []byte {
	be16 := func(v ...int) []byte {
		b := make([]byte, 2*len(v))
		for i, x := range v {
			binary.BigEndian.PutUint16(b[2*i:], uint16(x))
		}
		return b
	}
	head := make([]byte, 54)
	binary.BigEndian.PutUint32(head, 0x00010000)
	binary.BigEndian.PutUint32(head[12:], 0x5F0F3CF5)
	binary.BigEndian.PutUint16(head[18:], 1000)
	copy(head[36:], be16(0, -200, 800, 800))
	hhea := make([]byte, 36)
	binary.BigEndian.PutUint32(hhea, 0x00010000)
	copy(hhea[4:], be16(800, -200))
	binary.BigEndian.PutUint16(hhea[34:], 3)
	maxp := append(be16(0, 0x5000), be16(3)...)
	hmtx := be16(500, 0, 600, 0, 700, 0)
	square := append(be16(1, 0, 0, 400, 400, 3, 0), 1, 1, 1, 1)
	square = append(square, be16(0, 400, 0, -400, 0, 0, 400, 0)...)
	square = append(square, 0, 0) // pad to an even length
	glyf := append(append([]byte{}, square...), square...)
	loca := be16(0, 0, len(square)/2, len(square))
	cmap := be16(0, 1, 3, 1, 0, 12)
	cmap = append(cmap, be16(4, 40, 0, 6, 4, 1, 2, 0x3A9, 0x3B1, 0xFFFF, 0, 0x3A9, 0x3B1, 0xFFFF, 2-0x3A9, 1-0x3B1, 1, 0, 0, 0)...)
	tables := map[string][]byte{"head": head, "hhea": hhea, "maxp": maxp, "hmtx": hmtx, "glyf": glyf, "loca": loca, "cmap": cmap}
	if fsType != 0 {
		os2 := make([]byte, 10)
		binary.BigEndian.PutUint16(os2[8:], fsType)
		tables["OS/2"] = os2
	}
	return sfnt(tables)
}

func TestEmbeddedFont(t *testing.T) {
	f, err := ParseFont(testFont(0))
	if err != nil {
		t.Fatal(err)
	}
	if g, ok := f.Glyph('α'); !ok || g != 1 {
		t.Fatalf("α = %d %v", g, ok)
	}
	if _, ok := f.Glyph('β'); ok {
		t.Fatal("β has no glyph")
	}
	if f.Advance(2) != 700 {
		t.Errorf("advance = %v", f.Advance(2))
	}
	var buf bytes.Buffer
	if err := WritePDF(&buf, ParseMarkdown("Greek **αΩ** and β"), PDFOptions{Font: f}); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(buf.String(), "/CIDFontType2") || !strings.Contains(buf.String(), "/FontFile2") {
		t.Error("font not embedded")
	}
	text := extract(t, "a.pdf", buf.Bytes())
	if !strings.Contains(text, "Greek αΩ and ?") || !strings.Contains(text, "1 character couldn't be shown") {
		t.Errorf("text = %q", text)
	}
	// The subset keeps the glyphs used and empties the rest.
	sub, err := ParseFont(f.Subset(map[uint16]bool{2: true}))
	if err != nil {
		t.Fatal(err)
	}
	if len(sub.glyph(1)) != 0 || len(sub.glyph(2)) == 0 {
		t.Error("subset kept the wrong glyphs")
	}

	for name, data := range map[string][]byte{
		"restricted": testFont(0x0002), "no subsetting": testFont(0x0100), "cff": append([]byte("OTTO"), make([]byte, 20)...),
		"short": []byte{0, 1, 0}, "junk": bytes.Repeat([]byte{0xff}, 100),
	} {
		if _, err := ParseFont(data); err == nil {
			t.Errorf("%s font accepted", name)
		}
	}
	// Damaged fonts are refused or survive lookups without panicking.
	good := testFont(0)
	for i := 12; i < len(good); i += 7 {
		bad := append([]byte(nil), good...)
		bad[i] ^= 0xA5
		if f, err := ParseFont(bad); err == nil {
			for _, r := range "αΩβA" {
				if g, ok := f.Glyph(r); ok {
					f.Advance(g)
				}
			}
			f.Subset(map[uint16]bool{1: true, 2: true, 500: true})
		}
	}
}

func TestSheets(t *testing.T) {
	src := `{"sheets":[{"name":"Budget: 2026?","formats":{"B":"currency","D":"0.0%"},"rows":[["Item","Cost","When","Share"],` +
		`["Rent",1200,"2026-01-31",0.6],["Food",800.5,"2026-02-01 10:30",0.4],["'=literal","=SUM(b2:B3)",true,null],` +
		`["Next","=xlookup(\"Food\",A2:A3,B2:B3)","=SUM(C:C)","=Data!A2*2"]]},{"name":"Data","header":false,"rows":[["=1+1"],["-5 items"]]},{"name":"data","rows":[]}]}`
	wb, err := ParseSheet(src)
	if err != nil {
		t.Fatal(err)
	}
	if got := []string{wb.Sheets[0].Name, wb.Sheets[1].Name, wb.Sheets[2].Name}; got[0] != "Budget- 2026" || got[1] != "Data" || got[2] != "data (2)" {
		t.Errorf("sheet names = %q", got)
	}
	s := wb.Sheets[0]
	if c := s.Rows[1][2]; c.Kind != CellDate || c.Num != 46053 {
		t.Errorf("date = %+v", c)
	}
	if c := s.Rows[3][1]; c.Kind != CellFormula || c.Text != "SUM(B2:B3)" {
		t.Errorf("formula = %+v", c)
	}
	if c := s.Rows[4][1]; c.Text != `_xlfn.XLOOKUP("Food",A2:A3,B2:B3)` {
		t.Errorf("new function = %+v", c)
	}
	if c := s.Rows[3][0]; c.Kind != CellText || c.Text != "=literal" {
		t.Errorf("escaped text = %+v", c)
	}
	var buf bytes.Buffer
	if err := WriteXLSX(&buf, wb, "Budget"); err != nil {
		t.Fatal(err)
	}
	parts := checkPackage(t, buf.Bytes())
	sheet := parts["xl/worksheets/sheet1.xml"]
	for _, want := range []string{`<f>SUM(B2:B3)</f>`, `t="inlineStr"><is><t xml:space="preserve">=literal</t>`, `<v>46053</v>`, `state="frozen"`} {
		if !strings.Contains(sheet, want) {
			t.Errorf("sheet1 lacks %s", want)
		}
	}
	if !strings.Contains(parts["xl/workbook.xml"], `name="Budget- 2026"`) || !strings.Contains(parts["xl/styles.xml"], `formatCode="&quot;$&quot;#,##0.00"`) {
		t.Error("workbook or styles wrong")
	}
	text := extract(t, "a.xlsx", buf.Bytes())
	if !strings.Contains(text, "Rent") || !strings.Contains(text, "-5 items") {
		t.Errorf("xlsx text = %q", text)
	}

	// CSV: formulas stay formulas; text that looks like one is guarded.
	buf.Reset()
	if err := WriteCSV(&buf, wb.Sheets[1]); err != nil {
		t.Fatal(err)
	}
	if buf.String() != "=1+1\n'-5 items\n" {
		t.Errorf("csv = %q", buf.String())
	}

	// CSV in.
	wb, err = ParseSheet("Name,Amount,Share,Paid\nRent,\"1,200.50\",12%,$5\nFood,300,,\n")
	if err != nil {
		t.Fatal(err)
	}
	r := wb.Sheets[0].Rows[1]
	if !wb.CSV || !wb.Sheets[0].Header || r[1].Num != 1200.5 || r[2].Num != 0.12 || r[3].Num != 5 || r[3].Format == "" {
		t.Errorf("csv parse = %+v", r)
	}
	if wb, err = ParseSheet("a\tb\n1\t2\n"); err != nil || wb.Sheets[0].Cols != 2 {
		t.Errorf("tsv = %v %v", wb, err)
	}
	if wb, err = ParseSheet(`[["a","b"],[1,2]]`); err != nil || len(wb.Sheets[0].Rows) != 2 {
		t.Errorf("bare rows = %v", err)
	}
	for _, bad := range []string{`{"sheets":[]}`, `{"sheets":[{"rows":[[{"x":1}]]}]}`, `{"sheets":[{"formats":{"B1":"currency"},"rows":[]}]}`, `{"sheets": [`} {
		if _, err := ParseSheet(bad); err == nil {
			t.Errorf("%s accepted", bad)
		}
	}
}

func TestFormulas(t *testing.T) {
	for _, ok := range []string{"SUM(A1:A9)", "A1*2+$B$3", "IF(A1>0,\"yes \"\"q\"\"\",\"no\")", "'My Sheet'!A1+Sheet2!B2", "SUM(A:A)", "SUM(2:2)",
		"ROUND(AVERAGE(B2:B9),2)", "TRUE", "1.5*2", "TEXTJOIN(\", \",TRUE,A1:A3)", "-A1%"} {
		if _, err := checkFormula(ok); err != nil {
			t.Errorf("%s: %v", ok, err)
		}
	}
	for _, bad := range []string{`WEBSERVICE("http://x")`, `cmd|' /C calc'!A0`, `[book.xlsx]Sheet1!A1`, `HYPERLINK("http://x")`, `SUM(A1`, `SUM(A1))`,
		`foo`, `cmd`, `@A1`, `INDIRECT("A1")`, `CALL("x")`, `RTD("x")`, `"unclosed`, `{1,2}`, `A1;B1`, "A1\nB1", `'a[b]'!A1`, `INFO("osversion")`} {
		if _, err := checkFormula(bad); err == nil {
			t.Errorf("%q accepted", bad)
		}
	}
}

func TestSlides(t *testing.T) {
	src := "# Deck\nSubtitle here\n\n---\n\n## Points\n\n- a\n- b\n\n```\n---\nnot a break\n```\n\nNotes: say hello\nand more\n\n---\n\n## Table\n\n| a | b |\n|---|---|\n| 1 | 2 |\n\n---\n\n"
	slides, err := ParseSlides(src)
	if err != nil {
		t.Fatal(err)
	}
	if len(slides) != 3 || !slides[0].TitleSlide || slides[1].TitleSlide || PlainText(slides[1].Title) != "Points" ||
		slides[1].Notes != "say hello\nand more" || len(slides[1].Body) != 2 || !strings.Contains(slides[1].Body[1].Text, "not a break") {
		t.Fatalf("slides = %+v", slides)
	}
	var buf bytes.Buffer
	if err := WritePPTX(&buf, slides, "Deck", nil); err != nil {
		t.Fatal(err)
	}
	parts := checkPackage(t, buf.Bytes())
	if parts["ppt/notesSlides/notesSlide2.xml"] == "" || parts["ppt/notesMasters/notesMaster1.xml"] == "" || !strings.Contains(parts["ppt/slides/slide3.xml"], "<a:tbl>") {
		t.Error("pptx lacks notes or the table")
	}
	text := extract(t, "a.pptx", buf.Bytes())
	for _, want := range []string{"Deck", "Subtitle here", "Points", "not a break"} {
		if !strings.Contains(text, want) {
			t.Errorf("pptx text lacks %q: %s", want, text)
		}
	}
	buf.Reset()
	if err := WriteSlidesPDF(&buf, slides, PDFOptions{Title: "Deck"}); err != nil {
		t.Fatal(err)
	}
	if n := strings.Count(buf.String(), "/Type /Page "); n != 3 {
		t.Errorf("slides PDF has %d pages", n)
	}
	if _, err := ParseSlides(strings.Repeat("# s\n---\n", MaxSlides+1)); err == nil {
		t.Error("too many slides accepted")
	}
	if _, err := ParseSlides("---\n\n---\n"); err == nil {
		t.Error("an empty deck accepted")
	}
}

// Big documents lay out in reasonable time and page counts are bounded.
func TestPDFLimits(t *testing.T) {
	var buf bytes.Buffer
	huge := strings.Repeat("| a | b |\n|---|---|\n"+strings.Repeat("| x | "+strings.Repeat("word ", 50)+"|\n", 50)+"\n", 40)
	if err := WritePDF(&buf, ParseMarkdown(huge), PDFOptions{}); err != nil {
		t.Fatal(err)
	}
	long := strings.Repeat("para\n\n", 200000)
	if err := WritePDF(io.Discard, ParseMarkdown(long), PDFOptions{}); err != ErrTooLong {
		t.Errorf("err = %v, want ErrTooLong", err)
	}
}

func FuzzMarkdown(f *testing.F) {
	f.Add(sampleMD)
	f.Add("- [x] a\n  > b\n  ```\n  c\n| a |\n|---|\n**_~~x~~_**")
	f.Fuzz(func(t *testing.T, s string) {
		bs := ParseMarkdown(s)
		_ = WriteDOCX(io.Discard, bs, s)
		_ = WritePDF(io.Discard, bs, PDFOptions{})
		if sl, err := ParseSlides(s); err == nil {
			_ = WritePPTX(io.Discard, sl, s, nil)
		}
	})
}

func FuzzSheet(f *testing.F) {
	f.Add(`{"sheets":[{"rows":[["a","=SUM(A1:A2)"],[1,"2026-01-01"]]}]}`)
	f.Add("a,b\n1,=A1*2\n")
	f.Fuzz(func(t *testing.T, s string) {
		if wb, err := ParseSheet(s); err == nil {
			_ = WriteXLSX(io.Discard, wb, s)
			_ = WriteCSV(io.Discard, wb.Sheets[0])
		}
	})
}

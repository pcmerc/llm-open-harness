package office

import (
	"archive/zip"
	"fmt"
	"io"
	"strings"
	"time"
)

// Package files are written with a fixed time, so a file's bytes depend
// only on its content.
var zipTime = time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)

// ooxml writes the parts of an Office Open XML package.
type ooxml struct {
	zw  *zip.Writer
	err error
}

func newOOXML(w io.Writer) *ooxml { return &ooxml{zw: zip.NewWriter(w)} }

func (o *ooxml) file(name, content string) {
	if o.err != nil {
		return
	}
	f, err := o.zw.CreateHeader(&zip.FileHeader{Name: name, Method: zip.Deflate, Modified: zipTime})
	if err != nil {
		o.err = err
		return
	}
	_, o.err = io.WriteString(f, content)
}

func (o *ooxml) close() error {
	if o.err != nil {
		return o.err
	}
	return o.zw.Close()
}

const xmlHead = `<?xml version="1.0" encoding="UTF-8" standalone="yes"?>` + "\n"

// xmlText escapes text for XML, dropping characters XML 1.0 can't hold.
func xmlText(s string) string {
	var b strings.Builder
	for _, r := range s {
		switch {
		case r == '&':
			b.WriteString("&amp;")
		case r == '<':
			b.WriteString("&lt;")
		case r == '>':
			b.WriteString("&gt;")
		case r == '"':
			b.WriteString("&quot;")
		case r == '\t' || r == '\n' || r == '\r':
			b.WriteRune(r)
		case r < 0x20 || r == 0xFFFE || r == 0xFFFF || (r >= 0xD800 && r <= 0xDFFF):
			// not allowed in XML
		default:
			b.WriteRune(r)
		}
	}
	return b.String()
}

func coreProps(title string) string {
	now := time.Now().UTC().Format("2006-01-02T15:04:05Z")
	return xmlHead + `<cp:coreProperties xmlns:cp="http://schemas.openxmlformats.org/package/2006/metadata/core-properties" xmlns:dc="http://purl.org/dc/elements/1.1/" xmlns:dcterms="http://purl.org/dc/terms/" xmlns:dcmitype="http://purl.org/dc/dcmitype/" xmlns:xsi="http://www.w3.org/2001/XMLSchema-instance">` +
		`<dc:title>` + xmlText(title) + `</dc:title><dc:creator>llm-open-harness</dc:creator>` +
		`<dcterms:created xsi:type="dcterms:W3CDTF">` + now + `</dcterms:created><dcterms:modified xsi:type="dcterms:W3CDTF">` + now + `</dcterms:modified></cp:coreProperties>`
}

func appProps() string {
	return xmlHead + `<Properties xmlns="http://schemas.openxmlformats.org/officeDocument/2006/extended-properties"><Application>llm-open-harness</Application></Properties>`
}

const rootRels = xmlHead + `<Relationships xmlns="http://schemas.openxmlformats.org/package/2006/relationships">` +
	`<Relationship Id="rId1" Type="http://schemas.openxmlformats.org/officeDocument/2006/relationships/officeDocument" Target="%s"/>` +
	`<Relationship Id="rId2" Type="http://schemas.openxmlformats.org/package/2006/relationships/metadata/core-properties" Target="docProps/core.xml"/>` +
	`<Relationship Id="rId3" Type="http://schemas.openxmlformats.org/officeDocument/2006/relationships/extended-properties" Target="docProps/app.xml"/>` +
	`</Relationships>`

const nsW = `xmlns:w="http://schemas.openxmlformats.org/wordprocessingml/2006/main" xmlns:r="http://schemas.openxmlformats.org/officeDocument/2006/relationships"`

// docxWriter builds word/document.xml.
type docxWriter struct {
	b     strings.Builder
	links []string // hyperlink targets, rId = "rIdL<n>"
	nums  []bool   // numbering instances: true for ordered lists
}

func (d *docxWriter) link(u string) string {
	d.links = append(d.links, u)
	return fmt.Sprintf("rIdL%d", len(d.links))
}

// runs writes styled spans as runs.
func (d *docxWriter) runs(sp []Span, extra string) {
	for _, s := range sp {
		if s.Break {
			d.b.WriteString("<w:r><w:br/></w:r>")
			continue
		}
		var rpr strings.Builder
		if s.Code {
			rpr.WriteString(`<w:rStyle w:val="CodeChar"/>`)
		} else if SafeLink(s.Link) != "" {
			rpr.WriteString(`<w:rStyle w:val="Hyperlink"/>`)
		}
		if s.Bold {
			rpr.WriteString("<w:b/>")
		}
		if s.Italic {
			rpr.WriteString("<w:i/>")
		}
		if s.Strike {
			rpr.WriteString("<w:strike/>")
		}
		rpr.WriteString(extra)
		run := "<w:r>"
		if rpr.Len() > 0 {
			run += "<w:rPr>" + rpr.String() + "</w:rPr>"
		}
		var text strings.Builder
		for i, part := range strings.Split(s.Text, "\t") {
			if i > 0 {
				text.WriteString("<w:tab/>")
			}
			if part != "" {
				text.WriteString(`<w:t xml:space="preserve">` + xmlText(part) + "</w:t>")
			}
		}
		run += text.String() + "</w:r>"
		if u := SafeLink(s.Link); u != "" {
			run = `<w:hyperlink r:id="` + d.link(u) + `">` + run + "</w:hyperlink>"
		}
		d.b.WriteString(run)
	}
}

func (d *docxWriter) para(style string, ppr string, sp []Span, rpr string) {
	d.b.WriteString("<w:p>")
	if style != "" || ppr != "" {
		d.b.WriteString("<w:pPr>")
		if style != "" {
			d.b.WriteString(`<w:pStyle w:val="` + style + `"/>`)
		}
		d.b.WriteString(ppr)
		d.b.WriteString("</w:pPr>")
	}
	d.runs(sp, rpr)
	d.b.WriteString("</w:p>")
}

func (d *docxWriter) blocks(bs []Block, quote int, list *listCtx) {
	for _, b := range bs {
		d.block(b, quote, list)
	}
}

type listCtx struct {
	num   int // numbering instance
	level int
	first bool // the next paragraph starts the item
}

func (d *docxWriter) block(b Block, quote int, list *listCtx) {
	ppr := ""
	if quote > 0 {
		ppr = fmt.Sprintf(`<w:ind w:left="%d"/>`, 567*quote)
	}
	style := ""
	if quote > 0 {
		style = "Quote"
	}
	if list != nil {
		if list.first {
			ppr = fmt.Sprintf(`<w:numPr><w:ilvl w:val="%d"/><w:numId w:val="%d"/></w:numPr>`, list.level, list.num)
			list.first = false
		} else {
			ppr = fmt.Sprintf(`<w:ind w:left="%d"/>`, 720*(list.level+1)+567*quote)
		}
		style = "ListParagraph"
	}
	switch b.Kind {
	case BlockPara:
		d.para(style, ppr, b.Spans, "")
	case BlockHeading:
		d.para(fmt.Sprintf("Heading%d", b.Level), "", b.Spans, "")
	case BlockRule:
		d.b.WriteString(`<w:p><w:pPr><w:pBdr><w:bottom w:val="single" w:sz="6" w:space="1" w:color="BFBFBF"/></w:pBdr></w:pPr></w:p>`)
	case BlockCode:
		for _, ln := range strings.Split(b.Text, "\n") {
			d.para("Code", ppr, []Span{{Text: ln}}, "")
			if list != nil {
				ppr = fmt.Sprintf(`<w:ind w:left="%d"/>`, 720*(list.level+1))
			}
		}
	case BlockQuote:
		d.blocks(b.Children, quote+1, list)
	case BlockList:
		d.nums = append(d.nums, b.Ordered)
		id := len(d.nums)
		level := 0
		if list != nil {
			level = min(list.level+1, 8)
		}
		for _, it := range b.Items {
			lc := &listCtx{num: id, level: level, first: true}
			bs := it.Blocks
			if it.Task != 0 {
				box := "☐ "
				if it.Task == 2 {
					box = "☑ "
				}
				if len(bs) > 0 && (bs[0].Kind == BlockPara) {
					first := bs[0]
					first.Spans = append([]Span{{Text: box}}, first.Spans...)
					bs = append([]Block{first}, bs[1:]...)
				} else {
					bs = append([]Block{{Kind: BlockPara, Spans: []Span{{Text: box}}}}, bs...)
				}
			}
			if len(bs) == 0 {
				bs = []Block{{Kind: BlockPara}}
			}
			for _, c := range bs {
				d.block(c, quote, lc)
			}
		}
	case BlockTable:
		d.table(b)
	}
}

func (d *docxWriter) table(b Block) {
	cols := len(b.Header)
	if cols == 0 {
		return
	}
	d.b.WriteString(`<w:tbl><w:tblPr><w:tblStyle w:val="TableGrid"/><w:tblW w:w="5000" w:type="pct"/><w:tblLook w:val="04A0" w:firstRow="1" w:lastRow="0" w:firstColumn="0" w:lastColumn="0" w:noHBand="0" w:noVBand="1"/></w:tblPr><w:tblGrid>`)
	for i := 0; i < cols; i++ {
		fmt.Fprintf(&d.b, `<w:gridCol w:w="%d"/>`, 9000/cols)
	}
	d.b.WriteString("</w:tblGrid>")
	row := func(cells [][]Span, header bool) {
		d.b.WriteString("<w:tr>")
		if header {
			d.b.WriteString(`<w:trPr><w:tblHeader/></w:trPr>`)
		}
		for c := 0; c < cols; c++ {
			var sp []Span
			if c < len(cells) {
				sp = cells[c]
			}
			d.b.WriteString(`<w:tc><w:tcPr><w:tcW w:w="0" w:type="auto"/>`)
			if header {
				d.b.WriteString(`<w:shd w:val="clear" w:color="auto" w:fill="EDEDED"/>`)
			}
			d.b.WriteString("</w:tcPr>")
			ppr := `<w:spacing w:before="40" w:after="40"/>`
			if c < len(b.Align) {
				switch b.Align[c] {
				case AlignCenter:
					ppr += `<w:jc w:val="center"/>`
				case AlignRight:
					ppr += `<w:jc w:val="right"/>`
				}
			}
			if header {
				sp = append([]Span(nil), sp...)
				for i := range sp {
					sp[i].Bold = true
				}
			}
			d.para("", ppr, sp, "")
			d.b.WriteString("</w:tc>")
		}
		d.b.WriteString("</w:tr>")
	}
	row(b.Header, true)
	for _, r := range b.Rows {
		row(r, false)
	}
	d.b.WriteString("</w:tbl>")
	// A table must be followed by a paragraph.
	d.b.WriteString(`<w:p><w:pPr><w:spacing w:after="0"/></w:pPr></w:p>`)
}

func docxNumbering(nums []bool) string {
	var b strings.Builder
	b.WriteString(xmlHead + `<w:numbering ` + nsW + `>`)
	bullets := []string{"•", "◦", "▪"}
	for a, ordered := range []bool{false, true} {
		fmt.Fprintf(&b, `<w:abstractNum w:abstractNumId="%d"><w:multiLevelType w:val="hybridMultilevel"/>`, a)
		for l := 0; l < 9; l++ {
			fmt.Fprintf(&b, `<w:lvl w:ilvl="%d"><w:start w:val="1"/>`, l)
			if ordered {
				format := []string{"decimal", "lowerLetter", "lowerRoman"}[l%3]
				fmt.Fprintf(&b, `<w:numFmt w:val="%s"/><w:lvlText w:val="%%%d."/>`, format, l+1)
			} else {
				fmt.Fprintf(&b, `<w:numFmt w:val="bullet"/><w:lvlText w:val="%s"/>`, bullets[l%3])
			}
			fmt.Fprintf(&b, `<w:lvlJc w:val="left"/><w:pPr><w:ind w:left="%d" w:hanging="360"/></w:pPr>`, 720*(l+1))
			if !ordered {
				b.WriteString(`<w:rPr><w:rFonts w:ascii="Arial" w:hAnsi="Arial" w:cs="Arial" w:hint="default"/></w:rPr>`)
			}
			b.WriteString("</w:lvl>")
		}
		b.WriteString("</w:abstractNum>")
	}
	for i, ordered := range nums {
		a := 0
		if ordered {
			a = 1
		}
		// Each ordered list restarts its numbering.
		fmt.Fprintf(&b, `<w:num w:numId="%d"><w:abstractNumId w:val="%d"/>`, i+1, a)
		if ordered {
			for l := 0; l < 9; l++ {
				fmt.Fprintf(&b, `<w:lvlOverride w:ilvl="%d"><w:startOverride w:val="1"/></w:lvlOverride>`, l)
			}
		}
		b.WriteString("</w:num>")
	}
	b.WriteString("</w:numbering>")
	return b.String()
}

const docxStyles = xmlHead + `<w:styles ` + nsW + `>` +
	`<w:docDefaults><w:rPrDefault><w:rPr><w:rFonts w:ascii="Calibri" w:hAnsi="Calibri" w:eastAsia="Calibri" w:cs="Calibri"/><w:sz w:val="22"/><w:szCs w:val="22"/><w:lang w:val="en-US"/></w:rPr></w:rPrDefault>` +
	`<w:pPrDefault><w:pPr><w:spacing w:after="160" w:line="276" w:lineRule="auto"/></w:pPr></w:pPrDefault></w:docDefaults>` +
	`<w:style w:type="paragraph" w:default="1" w:styleId="Normal"><w:name w:val="Normal"/><w:qFormat/></w:style>` +
	`<w:style w:type="paragraph" w:styleId="Title"><w:name w:val="Title"/><w:basedOn w:val="Normal"/><w:next w:val="Normal"/><w:qFormat/><w:pPr><w:spacing w:after="240"/></w:pPr><w:rPr><w:sz w:val="52"/><w:szCs w:val="52"/></w:rPr></w:style>` +
	`%s` +
	`<w:style w:type="paragraph" w:styleId="ListParagraph"><w:name w:val="List Paragraph"/><w:basedOn w:val="Normal"/><w:qFormat/><w:pPr><w:spacing w:after="60"/><w:contextualSpacing/></w:pPr></w:style>` +
	`<w:style w:type="paragraph" w:styleId="Quote"><w:name w:val="Quote"/><w:basedOn w:val="Normal"/><w:qFormat/><w:pPr><w:pBdr><w:left w:val="single" w:sz="18" w:space="8" w:color="BFBFBF"/></w:pBdr></w:pPr><w:rPr><w:color w:val="595959"/></w:rPr></w:style>` +
	`<w:style w:type="paragraph" w:styleId="Code"><w:name w:val="Code"/><w:basedOn w:val="Normal"/><w:qFormat/><w:pPr><w:shd w:val="clear" w:color="auto" w:fill="F2F2F2"/><w:spacing w:after="0" w:line="240" w:lineRule="auto"/></w:pPr><w:rPr><w:rFonts w:ascii="Consolas" w:hAnsi="Consolas" w:cs="Consolas"/><w:sz w:val="19"/><w:szCs w:val="19"/></w:rPr></w:style>` +
	`<w:style w:type="character" w:default="1" w:styleId="DefaultParagraphFont"><w:name w:val="Default Paragraph Font"/><w:uiPriority w:val="1"/><w:semiHidden/></w:style>` +
	`<w:style w:type="character" w:styleId="CodeChar"><w:name w:val="Inline Code"/><w:rPr><w:rFonts w:ascii="Consolas" w:hAnsi="Consolas" w:cs="Consolas"/><w:shd w:val="clear" w:color="auto" w:fill="F2F2F2"/></w:rPr></w:style>` +
	`<w:style w:type="character" w:styleId="Hyperlink"><w:name w:val="Hyperlink"/><w:rPr><w:color w:val="0563C1"/><w:u w:val="single"/></w:rPr></w:style>` +
	`<w:style w:type="table" w:default="1" w:styleId="TableNormal"><w:name w:val="Normal Table"/><w:semiHidden/><w:tblPr><w:tblInd w:w="0" w:type="dxa"/><w:tblCellMar><w:top w:w="0" w:type="dxa"/><w:left w:w="108" w:type="dxa"/><w:bottom w:w="0" w:type="dxa"/><w:right w:w="108" w:type="dxa"/></w:tblCellMar></w:tblPr></w:style>` +
	`<w:style w:type="table" w:styleId="TableGrid"><w:name w:val="Table Grid"/><w:basedOn w:val="TableNormal"/><w:pPr><w:spacing w:after="0" w:line="240" w:lineRule="auto"/></w:pPr><w:tblPr><w:tblBorders><w:top w:val="single" w:sz="4" w:space="0" w:color="A6A6A6"/><w:left w:val="single" w:sz="4" w:space="0" w:color="A6A6A6"/><w:bottom w:val="single" w:sz="4" w:space="0" w:color="A6A6A6"/><w:right w:val="single" w:sz="4" w:space="0" w:color="A6A6A6"/><w:insideH w:val="single" w:sz="4" w:space="0" w:color="A6A6A6"/><w:insideV w:val="single" w:sz="4" w:space="0" w:color="A6A6A6"/></w:tblBorders></w:tblPr></w:style>` +
	`</w:styles>`

func headingStyles() string {
	sizes := []int{0, 32, 26, 24, 22, 22, 22}
	var b strings.Builder
	for l := 1; l <= 6; l++ {
		fmt.Fprintf(&b, `<w:style w:type="paragraph" w:styleId="Heading%d"><w:name w:val="heading %d"/><w:basedOn w:val="Normal"/><w:next w:val="Normal"/><w:uiPriority w:val="9"/><w:qFormat/>`+
			`<w:pPr><w:keepNext/><w:keepLines/><w:spacing w:before="%d" w:after="80"/><w:outlineLvl w:val="%d"/></w:pPr><w:rPr><w:b/><w:color w:val="1F3864"/><w:sz w:val="%d"/><w:szCs w:val="%d"/></w:rPr></w:style>`,
			l, l, 360-40*l, l-1, sizes[l], sizes[l])
	}
	return b.String()
}

// WriteDOCX writes a Markdown document as a Word document.
func WriteDOCX(w io.Writer, blocks []Block, title string) error {
	d := &docxWriter{}
	d.blocks(blocks, 0, nil)
	if len(blocks) == 0 {
		d.b.WriteString("<w:p/>")
	}
	doc := xmlHead + `<w:document ` + nsW + `><w:body>` + d.b.String() +
		`<w:sectPr><w:pgSz w:w="11906" w:h="16838"/><w:pgMar w:top="1440" w:right="1304" w:bottom="1440" w:left="1304" w:header="709" w:footer="709" w:gutter="0"/></w:sectPr></w:body></w:document>`

	var rels strings.Builder
	rels.WriteString(xmlHead + `<Relationships xmlns="http://schemas.openxmlformats.org/package/2006/relationships">` +
		`<Relationship Id="rId1" Type="http://schemas.openxmlformats.org/officeDocument/2006/relationships/styles" Target="styles.xml"/>` +
		`<Relationship Id="rId2" Type="http://schemas.openxmlformats.org/officeDocument/2006/relationships/numbering" Target="numbering.xml"/>`)
	for i, u := range d.links {
		fmt.Fprintf(&rels, `<Relationship Id="rIdL%d" Type="http://schemas.openxmlformats.org/officeDocument/2006/relationships/hyperlink" Target="%s" TargetMode="External"/>`, i+1, xmlText(u))
	}
	rels.WriteString("</Relationships>")

	o := newOOXML(w)
	o.file("[Content_Types].xml", xmlHead+`<Types xmlns="http://schemas.openxmlformats.org/package/2006/content-types">`+
		`<Default Extension="rels" ContentType="application/vnd.openxmlformats-package.relationships+xml"/><Default Extension="xml" ContentType="application/xml"/>`+
		`<Override PartName="/word/document.xml" ContentType="application/vnd.openxmlformats-officedocument.wordprocessingml.document.main+xml"/>`+
		`<Override PartName="/word/styles.xml" ContentType="application/vnd.openxmlformats-officedocument.wordprocessingml.styles+xml"/>`+
		`<Override PartName="/word/numbering.xml" ContentType="application/vnd.openxmlformats-officedocument.wordprocessingml.numbering+xml"/>`+
		`<Override PartName="/docProps/core.xml" ContentType="application/vnd.openxmlformats-package.core-properties+xml"/>`+
		`<Override PartName="/docProps/app.xml" ContentType="application/vnd.openxmlformats-officedocument.extended-properties+xml"/></Types>`)
	o.file("_rels/.rels", fmt.Sprintf(rootRels, "word/document.xml"))
	o.file("word/document.xml", doc)
	o.file("word/_rels/document.xml.rels", rels.String())
	o.file("word/styles.xml", fmt.Sprintf(docxStyles, headingStyles()))
	o.file("word/numbering.xml", docxNumbering(d.nums))
	o.file("docProps/core.xml", coreProps(title))
	o.file("docProps/app.xml", appProps())
	return o.close()
}

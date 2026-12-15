package office

import (
	"fmt"
	"io"
	"strings"
)

// PowerPoint sizes are in EMU: 12700 per point.
const emu = 12700

func pt(v float64) int { return int(v * emu) }

const nsP = `xmlns:a="http://schemas.openxmlformats.org/drawingml/2006/main" xmlns:r="http://schemas.openxmlformats.org/officeDocument/2006/relationships" xmlns:p="http://schemas.openxmlformats.org/presentationml/2006/main"`

const grpSp = `<p:nvGrpSpPr><p:cNvPr id="1" name=""/><p:cNvGrpSpPr/><p:nvPr/></p:nvGrpSpPr><p:grpSpPr><a:xfrm><a:off x="0" y="0"/><a:ext cx="0" cy="0"/><a:chOff x="0" y="0"/><a:chExt cx="0" cy="0"/></a:xfrm></p:grpSpPr>`

// measureHeight is the height blocks take at a scale and width.
func measureHeight(font *Font, blocks []Block, scale, width float64) float64 {
	d := newPDFDoc(font)
	d.measuring = true
	d.pages = []*pdfPage{{w: width, h: 1e7}}
	l := &layout{d: d, pw: width, ph: 1e7, scale: scale, bodySize: bodySize * scale, headingScale: 0.75}
	l.y = 1e7
	_ = l.blocks(blocks, 0, width, false, 0)
	return 1e7 - l.y
}

// pptxSlide builds one slide's XML.
type pptxSlide struct {
	b     strings.Builder
	links []string
	id    int
}

func (s *pptxSlide) nextID() int {
	s.id++
	return s.id
}

func (s *pptxSlide) link(u string) string {
	s.links = append(s.links, u)
	return fmt.Sprintf("rIdL%d", len(s.links))
}

// runs writes spans as text runs of a size (in points).
func (s *pptxSlide) runs(sp []Span, size float64, extra string) {
	for _, r := range sp {
		if r.Break {
			fmt.Fprintf(&s.b, `<a:br><a:rPr lang="en-US" sz="%d"/></a:br>`, int(size*100))
			continue
		}
		attrs := fmt.Sprintf(` sz="%d"`, int(size*100))
		if r.Bold {
			attrs += ` b="1"`
		}
		if r.Italic {
			attrs += ` i="1"`
		}
		if r.Strike {
			attrs += ` strike="sngStrike"`
		}
		var inner strings.Builder
		inner.WriteString(extra)
		if r.Code {
			inner.WriteString(`<a:latin typeface="Consolas"/><a:cs typeface="Consolas"/>`)
		}
		if u := SafeLink(r.Link); u != "" {
			fmt.Fprintf(&inner, `<a:hlinkClick r:id="%s"/>`, s.link(u))
		}
		fmt.Fprintf(&s.b, `<a:r><a:rPr lang="en-US"%s dirty="0">%s</a:rPr><a:t>%s</a:t></a:r>`, attrs, inner.String(), xmlText(r.Text))
	}
}

func (s *pptxSlide) para(ppr string, sp []Span, size float64, extra string) {
	s.b.WriteString("<a:p>")
	if ppr != "" {
		s.b.WriteString(ppr)
	}
	s.runs(sp, size, extra)
	fmt.Fprintf(&s.b, `<a:endParaRPr lang="en-US" sz="%d" dirty="0"/></a:p>`, int(size*100))
}

const grayFill = `<a:solidFill><a:srgbClr val="595959"/></a:solidFill>`

// textBlocks writes blocks as paragraphs of a text body.
func (s *pptxSlide) textBlocks(bs []Block, scale float64, level int, gray bool) {
	size := bodySize * scale
	extra := ""
	if gray {
		extra = grayFill
	}
	plain := func(lvl int, before float64) string {
		return fmt.Sprintf(`<a:pPr marL="%d" indent="0"><a:spcBef><a:spcPts val="%d"/></a:spcBef><a:buNone/></a:pPr>`, pt(22*float64(lvl)*scale), int(before*100))
	}
	for _, b := range bs {
		switch b.Kind {
		case BlockPara:
			s.para(plain(level, size*0.5), b.Spans, size, extra)
		case BlockHeading:
			sp := append([]Span(nil), b.Spans...)
			for i := range sp {
				sp[i].Bold = true
			}
			s.para(plain(level, size*0.7), sp, size*headingSizes[b.Level]*0.75, extra)
		case BlockCode:
			for i, ln := range strings.Split(b.Text, "\n") {
				before := 0.0
				if i == 0 {
					before = size * 0.5
				}
				s.para(plain(level, before), []Span{{Text: ln, Code: true}}, size*0.82, extra)
			}
		case BlockQuote:
			s.textBlocks(b.Children, scale, level+1, true)
		case BlockList:
			n := b.Start
			for _, it := range b.Items {
				bullet := `<a:buFont typeface="Arial"/><a:buChar char="•"/>`
				if b.Ordered {
					bullet = fmt.Sprintf(`<a:buFont typeface="+mj-lt"/><a:buAutoNum type="arabicPeriod" startAt="%d"/>`, n)
					n++
				} else if level%2 == 1 {
					bullet = `<a:buFont typeface="Arial"/><a:buChar char="–"/>`
				}
				marL := pt(22 * float64(level+1) * scale)
				ppr := fmt.Sprintf(`<a:pPr marL="%d" indent="%d"><a:spcBef><a:spcPts val="%d"/></a:spcBef>%s</a:pPr>`, marL, -pt(18*scale), int(size*30), bullet)
				blocks := it.Blocks
				var first []Span
				if len(blocks) > 0 && blocks[0].Kind == BlockPara {
					first, blocks = blocks[0].Spans, blocks[1:]
				}
				switch it.Task {
				case 1:
					first = append([]Span{{Text: "☐ "}}, first...)
				case 2:
					first = append([]Span{{Text: "☑ "}}, first...)
				}
				s.para(ppr, first, size, extra)
				s.textBlocks(blocks, scale, level+1, gray)
			}
		}
	}
}

// shape writes a text box.
func (s *pptxSlide) shape(name string, x, y, w, h float64, ph string, body string, anchor string) {
	id := s.nextID()
	nv := `<p:cNvSpPr txBox="1"/><p:nvPr/>`
	if ph != "" {
		nv = `<p:cNvSpPr><a:spLocks noGrp="1"/></p:cNvSpPr><p:nvPr>` + ph + `</p:nvPr>`
	}
	fmt.Fprintf(&s.b, `<p:sp><p:nvSpPr><p:cNvPr id="%d" name="%s %d"/>%s</p:nvSpPr><p:spPr><a:xfrm><a:off x="%d" y="%d"/><a:ext cx="%d" cy="%d"/></a:xfrm><a:prstGeom prst="rect"><a:avLst/></a:prstGeom><a:noFill/></p:spPr>`,
		id, name, id-1, nv, pt(x), pt(y), pt(w), pt(h))
	fmt.Fprintf(&s.b, `<p:txBody><a:bodyPr wrap="square" lIns="0" tIns="0" rIns="0" bIns="0" anchor="%s"><a:normAutofit/></a:bodyPr><a:lstStyle/>%s</p:txBody></p:sp>`, anchor, body)
}

func (s *pptxSlide) textBody(f func()) string {
	saved := s.b.String()
	s.b.Reset()
	f()
	body := s.b.String()
	s.b.Reset()
	s.b.WriteString(saved)
	return body
}

// table writes a table as a graphic frame.
func (s *pptxSlide) table(b Block, x, y, w, h, scale float64) {
	cols := len(b.Header)
	if cols == 0 {
		return
	}
	id := s.nextID()
	rows := 1 + len(b.Rows)
	size := bodySize * scale * 0.8
	fmt.Fprintf(&s.b, `<p:graphicFrame><p:nvGraphicFramePr><p:cNvPr id="%d" name="Table %d"/><p:cNvGraphicFramePr><a:graphicFrameLocks noGrp="1"/></p:cNvGraphicFramePr><p:nvPr/></p:nvGraphicFramePr>`+
		`<p:xfrm><a:off x="%d" y="%d"/><a:ext cx="%d" cy="%d"/></p:xfrm><a:graphic><a:graphicData uri="http://schemas.openxmlformats.org/drawingml/2006/table"><a:tbl><a:tblPr firstRow="1"/><a:tblGrid>`,
		id, id-1, pt(x), pt(y), pt(w), pt(h))
	for c := 0; c < cols; c++ {
		fmt.Fprintf(&s.b, `<a:gridCol w="%d"/>`, pt(w/float64(cols)))
	}
	s.b.WriteString("</a:tblGrid>")
	line := `<a:ln%s w="6350"><a:solidFill><a:srgbClr val="A6A6A6"/></a:solidFill></a:ln%s>`
	row := func(cells [][]Span, header bool) {
		fmt.Fprintf(&s.b, `<a:tr h="%d">`, pt(h/float64(rows)))
		for c := 0; c < cols; c++ {
			var sp []Span
			if c < len(cells) {
				sp = append([]Span(nil), cells[c]...)
			}
			if header {
				for i := range sp {
					sp[i].Bold = true
				}
			}
			algn := ""
			if c < len(b.Align) {
				switch b.Align[c] {
				case AlignCenter:
					algn = ` algn="ctr"`
				case AlignRight:
					algn = ` algn="r"`
				}
			}
			s.b.WriteString(`<a:tc><a:txBody><a:bodyPr/><a:lstStyle/>`)
			s.para(`<a:pPr`+algn+`><a:buNone/></a:pPr>`, sp, size, "")
			fmt.Fprintf(&s.b, `</a:txBody><a:tcPr marL="%d" marR="%d" marT="%d" marB="%d">`, pt(5), pt(5), pt(3), pt(3))
			for _, side := range []string{"L", "R", "T", "B"} {
				fmt.Fprintf(&s.b, line, side, side)
			}
			if header {
				s.b.WriteString(`<a:solidFill><a:srgbClr val="EDEDED"/></a:solidFill>`)
			} else {
				s.b.WriteString(`<a:noFill/>`)
			}
			s.b.WriteString("</a:tcPr></a:tc>")
		}
		s.b.WriteString("</a:tr>")
	}
	row(b.Header, true)
	for _, r := range b.Rows {
		row(r, false)
	}
	s.b.WriteString(`</a:tbl></a:graphicData></a:graphic></p:graphicFrame>`)
}

func (s *pptxSlide) build(sl Slide, font *Font) string {
	s.id = 1
	var shapes strings.Builder
	title := func(x, y, w, h, size float64, align string) {
		body := s.textBody(func() {
			sp := sl.Title
			if len(sp) == 0 {
				sp = []Span{{Text: ""}}
			}
			s.para(`<a:pPr`+align+`/>`, sp, size, "")
		})
		s.shape("Title", x, y, w, h, `<p:ph type="title"/>`, body, "b")
	}
	if sl.TitleSlide {
		title(80, 150, slideW-160, 120, 44, ` algn="ctr"`)
		if len(sl.Body) > 0 {
			body := s.textBody(func() {
				for _, b := range sl.Body {
					s.para(`<a:pPr algn="ctr"><a:buNone/></a:pPr>`, b.Spans, 22, grayFill)
				}
			})
			s.shape("Subtitle", 80, 290, slideW-160, 100, "", body, "t")
		}
	} else {
		if len(sl.Title) > 0 {
			title(slideMargin, titleTop, slideW-2*slideMargin, titleH, titleSize, "")
		}
		top := bodyTop
		if len(sl.Title) == 0 {
			top = slideMargin
		}
		avail := slideH - top - slideMargin
		width := slideW - 2*slideMargin
		scale := fitScale(font, sl.Body, avail)
		// Text and tables are stacked: each run of text is a text box.
		var groups [][]Block
		for _, b := range sl.Body {
			if b.Kind == BlockRule {
				continue
			}
			if b.Kind == BlockTable || len(groups) == 0 || groups[len(groups)-1][0].Kind == BlockTable {
				groups = append(groups, nil)
			}
			groups[len(groups)-1] = append(groups[len(groups)-1], b)
		}
		y := top
		for _, g := range groups {
			h := measureHeight(font, g, scale, width)
			if g[0].Kind == BlockTable {
				h -= bodySize * scale * 0.75 // the gap after it
				s.table(g[0], slideMargin, y, width, h, scale)
			} else {
				body := s.textBody(func() { s.textBlocks(g, scale, 0, false) })
				s.shape("Content", slideMargin, y, width, h, "", body, "t")
			}
			y += h + 8*scale
		}
	}
	shapes.WriteString(s.b.String())
	return xmlHead + `<p:sld ` + nsP + `><p:cSld><p:spTree>` + grpSp + shapes.String() + `</p:spTree></p:cSld><p:clrMapOvr><a:masterClrMapping/></p:clrMapOvr></p:sld>`
}

// WritePPTX writes a deck as a PowerPoint file, with speaker notes.
func WritePPTX(w io.Writer, slides []Slide, title string, font *Font) error {
	o := newOOXML(w)
	notes := false
	for _, s := range slides {
		if s.Notes != "" {
			notes = true
		}
	}
	var types, presRels, sldIDs strings.Builder
	types.WriteString(xmlHead + `<Types xmlns="http://schemas.openxmlformats.org/package/2006/content-types"><Default Extension="rels" ContentType="application/vnd.openxmlformats-package.relationships+xml"/><Default Extension="xml" ContentType="application/xml"/>` +
		`<Override PartName="/ppt/presentation.xml" ContentType="application/vnd.openxmlformats-officedocument.presentationml.presentation.main+xml"/>` +
		`<Override PartName="/ppt/slideMasters/slideMaster1.xml" ContentType="application/vnd.openxmlformats-officedocument.presentationml.slideMaster+xml"/>` +
		`<Override PartName="/ppt/slideLayouts/slideLayout1.xml" ContentType="application/vnd.openxmlformats-officedocument.presentationml.slideLayout+xml"/>` +
		`<Override PartName="/ppt/theme/theme1.xml" ContentType="application/vnd.openxmlformats-officedocument.theme+xml"/>` +
		`<Override PartName="/ppt/presProps.xml" ContentType="application/vnd.openxmlformats-officedocument.presentationml.presProps+xml"/>` +
		`<Override PartName="/ppt/viewProps.xml" ContentType="application/vnd.openxmlformats-officedocument.presentationml.viewProps+xml"/>` +
		`<Override PartName="/ppt/tableStyles.xml" ContentType="application/vnd.openxmlformats-officedocument.presentationml.tableStyles+xml"/>` +
		`<Override PartName="/docProps/core.xml" ContentType="application/vnd.openxmlformats-package.core-properties+xml"/>` +
		`<Override PartName="/docProps/app.xml" ContentType="application/vnd.openxmlformats-officedocument.extended-properties+xml"/>`)
	presRels.WriteString(xmlHead + `<Relationships xmlns="http://schemas.openxmlformats.org/package/2006/relationships">` +
		`<Relationship Id="rId1" Type="http://schemas.openxmlformats.org/officeDocument/2006/relationships/slideMaster" Target="slideMasters/slideMaster1.xml"/>` +
		`<Relationship Id="rIdT" Type="http://schemas.openxmlformats.org/officeDocument/2006/relationships/theme" Target="theme/theme1.xml"/>` +
		`<Relationship Id="rIdP" Type="http://schemas.openxmlformats.org/officeDocument/2006/relationships/presProps" Target="presProps.xml"/>` +
		`<Relationship Id="rIdV" Type="http://schemas.openxmlformats.org/officeDocument/2006/relationships/viewProps" Target="viewProps.xml"/>` +
		`<Relationship Id="rIdS" Type="http://schemas.openxmlformats.org/officeDocument/2006/relationships/tableStyles" Target="tableStyles.xml"/>`)
	if notes {
		types.WriteString(`<Override PartName="/ppt/notesMasters/notesMaster1.xml" ContentType="application/vnd.openxmlformats-officedocument.presentationml.notesMaster+xml"/>` +
			`<Override PartName="/ppt/theme/theme2.xml" ContentType="application/vnd.openxmlformats-officedocument.theme+xml"/>`)
		presRels.WriteString(`<Relationship Id="rIdN" Type="http://schemas.openxmlformats.org/officeDocument/2006/relationships/notesMaster" Target="notesMasters/notesMaster1.xml"/>`)
	}
	for i, sl := range slides {
		n := i + 1
		ps := &pptxSlide{}
		x := ps.build(sl, font)
		o.file(fmt.Sprintf("ppt/slides/slide%d.xml", n), x)
		var rels strings.Builder
		rels.WriteString(xmlHead + `<Relationships xmlns="http://schemas.openxmlformats.org/package/2006/relationships"><Relationship Id="rId1" Type="http://schemas.openxmlformats.org/officeDocument/2006/relationships/slideLayout" Target="../slideLayouts/slideLayout1.xml"/>`)
		for j, u := range ps.links {
			fmt.Fprintf(&rels, `<Relationship Id="rIdL%d" Type="http://schemas.openxmlformats.org/officeDocument/2006/relationships/hyperlink" Target="%s" TargetMode="External"/>`, j+1, xmlText(u))
		}
		if sl.Notes != "" {
			fmt.Fprintf(&rels, `<Relationship Id="rId2" Type="http://schemas.openxmlformats.org/officeDocument/2006/relationships/notesSlide" Target="../notesSlides/notesSlide%d.xml"/>`, n)
			o.file(fmt.Sprintf("ppt/notesSlides/notesSlide%d.xml", n), notesSlide(sl.Notes))
			o.file(fmt.Sprintf("ppt/notesSlides/_rels/notesSlide%d.xml.rels", n), xmlHead+`<Relationships xmlns="http://schemas.openxmlformats.org/package/2006/relationships">`+
				`<Relationship Id="rId1" Type="http://schemas.openxmlformats.org/officeDocument/2006/relationships/notesMaster" Target="../notesMasters/notesMaster1.xml"/>`+
				fmt.Sprintf(`<Relationship Id="rId2" Type="http://schemas.openxmlformats.org/officeDocument/2006/relationships/slide" Target="../slides/slide%d.xml"/></Relationships>`, n))
			fmt.Fprintf(&types, `<Override PartName="/ppt/notesSlides/notesSlide%d.xml" ContentType="application/vnd.openxmlformats-officedocument.presentationml.notesSlide+xml"/>`, n)
		}
		rels.WriteString("</Relationships>")
		o.file(fmt.Sprintf("ppt/slides/_rels/slide%d.xml.rels", n), rels.String())
		fmt.Fprintf(&types, `<Override PartName="/ppt/slides/slide%d.xml" ContentType="application/vnd.openxmlformats-officedocument.presentationml.slide+xml"/>`, n)
		fmt.Fprintf(&presRels, `<Relationship Id="rId%d" Type="http://schemas.openxmlformats.org/officeDocument/2006/relationships/slide" Target="slides/slide%d.xml"/>`, n+1, n)
		fmt.Fprintf(&sldIDs, `<p:sldId id="%d" r:id="rId%d"/>`, 255+n, n+1)
	}
	types.WriteString("</Types>")
	presRels.WriteString("</Relationships>")
	pres := xmlHead + `<p:presentation ` + nsP + ` saveSubsetFonts="1"><p:sldMasterIdLst><p:sldMasterId id="2147483648" r:id="rId1"/></p:sldMasterIdLst>`
	if notes {
		pres += `<p:notesMasterIdLst><p:notesMasterId r:id="rIdN"/></p:notesMasterIdLst>`
	}
	pres += `<p:sldIdLst>` + sldIDs.String() + fmt.Sprintf(`</p:sldIdLst><p:sldSz cx="%d" cy="%d"/><p:notesSz cx="6858000" cy="9144000"/></p:presentation>`, pt(slideW), pt(slideH))

	o.file("[Content_Types].xml", types.String())
	o.file("_rels/.rels", fmt.Sprintf(rootRels, "ppt/presentation.xml"))
	o.file("ppt/presentation.xml", pres)
	o.file("ppt/_rels/presentation.xml.rels", presRels.String())
	o.file("ppt/slideMasters/slideMaster1.xml", slideMaster)
	o.file("ppt/slideMasters/_rels/slideMaster1.xml.rels", xmlHead+`<Relationships xmlns="http://schemas.openxmlformats.org/package/2006/relationships">`+
		`<Relationship Id="rId1" Type="http://schemas.openxmlformats.org/officeDocument/2006/relationships/slideLayout" Target="../slideLayouts/slideLayout1.xml"/>`+
		`<Relationship Id="rId2" Type="http://schemas.openxmlformats.org/officeDocument/2006/relationships/theme" Target="../theme/theme1.xml"/></Relationships>`)
	o.file("ppt/slideLayouts/slideLayout1.xml", slideLayoutXML)
	o.file("ppt/slideLayouts/_rels/slideLayout1.xml.rels", xmlHead+`<Relationships xmlns="http://schemas.openxmlformats.org/package/2006/relationships">`+
		`<Relationship Id="rId1" Type="http://schemas.openxmlformats.org/officeDocument/2006/relationships/slideMaster" Target="../slideMasters/slideMaster1.xml"/></Relationships>`)
	o.file("ppt/theme/theme1.xml", themeXML)
	o.file("ppt/presProps.xml", xmlHead+`<p:presentationPr `+nsP+`/>`)
	o.file("ppt/viewProps.xml", xmlHead+`<p:viewPr `+nsP+`><p:normalViewPr><p:restoredLeft sz="15620"/><p:restoredTop sz="94660"/></p:normalViewPr><p:gridSpacing cx="76200" cy="76200"/></p:viewPr>`)
	o.file("ppt/tableStyles.xml", xmlHead+`<a:tblStyleLst xmlns:a="http://schemas.openxmlformats.org/drawingml/2006/main" def="{5C22544A-7EE6-4342-B048-85BDC9FD1C3A}"/>`)
	if notes {
		o.file("ppt/notesMasters/notesMaster1.xml", notesMaster)
		o.file("ppt/notesMasters/_rels/notesMaster1.xml.rels", xmlHead+`<Relationships xmlns="http://schemas.openxmlformats.org/package/2006/relationships">`+
			`<Relationship Id="rId1" Type="http://schemas.openxmlformats.org/officeDocument/2006/relationships/theme" Target="../theme/theme2.xml"/></Relationships>`)
		o.file("ppt/theme/theme2.xml", themeXML)
	}
	o.file("docProps/core.xml", coreProps(title))
	o.file("docProps/app.xml", appProps())
	return o.close()
}

func notesSlide(text string) string {
	var b strings.Builder
	for _, ln := range strings.Split(text, "\n") {
		fmt.Fprintf(&b, `<a:p><a:r><a:rPr lang="en-US" dirty="0"/><a:t>%s</a:t></a:r></a:p>`, xmlText(ln))
	}
	return xmlHead + `<p:notes ` + nsP + `><p:cSld><p:spTree>` + grpSp +
		`<p:sp><p:nvSpPr><p:cNvPr id="2" name="Slide Image Placeholder 1"/><p:cNvSpPr><a:spLocks noGrp="1" noRot="1" noChangeAspect="1"/></p:cNvSpPr><p:nvPr><p:ph type="sldImg"/></p:nvPr></p:nvSpPr><p:spPr/></p:sp>` +
		`<p:sp><p:nvSpPr><p:cNvPr id="3" name="Notes Placeholder 2"/><p:cNvSpPr><a:spLocks noGrp="1"/></p:cNvSpPr><p:nvPr><p:ph type="body" idx="1"/></p:nvPr></p:nvSpPr><p:spPr/><p:txBody><a:bodyPr/><a:lstStyle/>` + b.String() + `</p:txBody></p:sp>` +
		`</p:spTree></p:cSld><p:clrMapOvr><a:masterClrMapping/></p:clrMapOvr></p:notes>`
}

const clrMap = `<p:clrMap bg1="lt1" tx1="dk1" bg2="lt2" tx2="dk2" accent1="accent1" accent2="accent2" accent3="accent3" accent4="accent4" accent5="accent5" accent6="accent6" hlink="hlink" folHlink="folHlink"/>`

func phShape(id int, name, ph string, x, y, w, h float64) string {
	return fmt.Sprintf(`<p:sp><p:nvSpPr><p:cNvPr id="%d" name="%s"/><p:cNvSpPr><a:spLocks noGrp="1"/></p:cNvSpPr><p:nvPr>%s</p:nvPr></p:nvSpPr><p:spPr><a:xfrm><a:off x="%d" y="%d"/><a:ext cx="%d" cy="%d"/></a:xfrm><a:prstGeom prst="rect"><a:avLst/></a:prstGeom></p:spPr><p:txBody><a:bodyPr/><a:lstStyle/><a:p><a:endParaRPr lang="en-US"/></a:p></p:txBody></p:sp>`,
		id, name, ph, pt(x), pt(y), pt(w), pt(h))
}

var slideMaster = xmlHead + `<p:sldMaster ` + nsP + `><p:cSld><p:bg><p:bgRef idx="1001"><a:schemeClr val="bg1"/></p:bgRef></p:bg><p:spTree>` + grpSp +
	phShape(2, "Title Placeholder 1", `<p:ph type="title"/>`, slideMargin, titleTop, slideW-2*slideMargin, titleH) +
	phShape(3, "Text Placeholder 2", `<p:ph type="body" idx="1"/>`, slideMargin, bodyTop, slideW-2*slideMargin, slideH-bodyTop-slideMargin) +
	`</p:spTree></p:cSld>` + clrMap + `<p:sldLayoutIdLst><p:sldLayoutId id="2147483649" r:id="rId1"/></p:sldLayoutIdLst>` +
	`<p:txStyles><p:titleStyle><a:lvl1pPr algn="l"><a:defRPr sz="3200" b="1"><a:solidFill><a:schemeClr val="tx1"/></a:solidFill><a:latin typeface="+mj-lt"/><a:ea typeface="+mj-ea"/><a:cs typeface="+mj-cs"/></a:defRPr></a:lvl1pPr></p:titleStyle>` +
	`<p:bodyStyle><a:lvl1pPr marL="0" indent="0"><a:buNone/><a:defRPr sz="2000"><a:solidFill><a:schemeClr val="tx1"/></a:solidFill><a:latin typeface="+mn-lt"/><a:ea typeface="+mn-ea"/><a:cs typeface="+mn-cs"/></a:defRPr></a:lvl1pPr></p:bodyStyle>` +
	`<p:otherStyle><a:lvl1pPr><a:defRPr sz="1800"><a:solidFill><a:schemeClr val="tx1"/></a:solidFill><a:latin typeface="+mn-lt"/><a:ea typeface="+mn-ea"/><a:cs typeface="+mn-cs"/></a:defRPr></a:lvl1pPr></p:otherStyle></p:txStyles></p:sldMaster>`

var slideLayoutXML = xmlHead + `<p:sldLayout ` + nsP + ` type="obj" preserve="1"><p:cSld name="Title and Content"><p:spTree>` + grpSp +
	`<p:sp><p:nvSpPr><p:cNvPr id="2" name="Title 1"/><p:cNvSpPr><a:spLocks noGrp="1"/></p:cNvSpPr><p:nvPr><p:ph type="title"/></p:nvPr></p:nvSpPr><p:spPr/><p:txBody><a:bodyPr/><a:lstStyle/><a:p><a:endParaRPr lang="en-US"/></a:p></p:txBody></p:sp>` +
	`<p:sp><p:nvSpPr><p:cNvPr id="3" name="Content Placeholder 2"/><p:cNvSpPr><a:spLocks noGrp="1"/></p:cNvSpPr><p:nvPr><p:ph idx="1"/></p:nvPr></p:nvSpPr><p:spPr/><p:txBody><a:bodyPr/><a:lstStyle/><a:p><a:endParaRPr lang="en-US"/></a:p></p:txBody></p:sp>` +
	`</p:spTree></p:cSld><p:clrMapOvr><a:masterClrMapping/></p:clrMapOvr></p:sldLayout>`

var notesMaster = xmlHead + `<p:notesMaster ` + nsP + `><p:cSld><p:bg><p:bgRef idx="1001"><a:schemeClr val="bg1"/></p:bgRef></p:bg><p:spTree>` + grpSp +
	phShape(2, "Slide Image Placeholder 1", `<p:ph type="sldImg" idx="2"/>`, 54, 54, 432, 243) +
	phShape(3, "Notes Placeholder 2", `<p:ph type="body" idx="1"/>`, 54, 324, 432, 360) +
	`</p:spTree></p:cSld>` + clrMap + `<p:notesStyle><a:lvl1pPr><a:defRPr sz="1200"><a:solidFill><a:schemeClr val="tx1"/></a:solidFill><a:latin typeface="+mn-lt"/><a:ea typeface="+mn-ea"/><a:cs typeface="+mn-cs"/></a:defRPr></a:lvl1pPr></p:notesStyle></p:notesMaster>`

const themeXML = xmlHead + `<a:theme xmlns:a="http://schemas.openxmlformats.org/drawingml/2006/main" name="Office Theme"><a:themeElements>` +
	`<a:clrScheme name="Office"><a:dk1><a:srgbClr val="1F1F1F"/></a:dk1><a:lt1><a:srgbClr val="FFFFFF"/></a:lt1><a:dk2><a:srgbClr val="1F3864"/></a:dk2><a:lt2><a:srgbClr val="E7E6E6"/></a:lt2>` +
	`<a:accent1><a:srgbClr val="4472C4"/></a:accent1><a:accent2><a:srgbClr val="ED7D31"/></a:accent2><a:accent3><a:srgbClr val="A5A5A5"/></a:accent3><a:accent4><a:srgbClr val="FFC000"/></a:accent4>` +
	`<a:accent5><a:srgbClr val="5B9BD5"/></a:accent5><a:accent6><a:srgbClr val="70AD47"/></a:accent6><a:hlink><a:srgbClr val="0563C1"/></a:hlink><a:folHlink><a:srgbClr val="954F72"/></a:folHlink></a:clrScheme>` +
	`<a:fontScheme name="Office"><a:majorFont><a:latin typeface="Calibri"/><a:ea typeface=""/><a:cs typeface=""/></a:majorFont><a:minorFont><a:latin typeface="Calibri"/><a:ea typeface=""/><a:cs typeface=""/></a:minorFont></a:fontScheme>` +
	`<a:fmtScheme name="Office"><a:fillStyleLst><a:solidFill><a:schemeClr val="phClr"/></a:solidFill><a:solidFill><a:schemeClr val="phClr"/></a:solidFill><a:solidFill><a:schemeClr val="phClr"/></a:solidFill></a:fillStyleLst>` +
	`<a:lnStyleLst><a:ln w="6350"><a:solidFill><a:schemeClr val="phClr"/></a:solidFill></a:ln><a:ln w="12700"><a:solidFill><a:schemeClr val="phClr"/></a:solidFill></a:ln><a:ln w="19050"><a:solidFill><a:schemeClr val="phClr"/></a:solidFill></a:ln></a:lnStyleLst>` +
	`<a:effectStyleLst><a:effectStyle><a:effectLst/></a:effectStyle><a:effectStyle><a:effectLst/></a:effectStyle><a:effectStyle><a:effectLst/></a:effectStyle></a:effectStyleLst>` +
	`<a:bgFillStyleLst><a:solidFill><a:schemeClr val="phClr"/></a:solidFill><a:solidFill><a:schemeClr val="phClr"/></a:solidFill><a:solidFill><a:schemeClr val="phClr"/></a:solidFill></a:bgFillStyleLst></a:fmtScheme>` +
	`</a:themeElements><a:objectDefaults/><a:extraClrSchemeLst/></a:theme>`

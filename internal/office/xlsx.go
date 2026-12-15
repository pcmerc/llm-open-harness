package office

import (
	"fmt"
	"io"
	"math"
	"strconv"
	"strings"
	"unicode/utf8"
)

// builtinFormats are Excel's built-in number formats.
var builtinFormats = map[string]int{"": 0, "0": 1, "0.00": 2, "#,##0": 3, "#,##0.00": 4, "0%": 9, "0.00%": 10, "0.00E+00": 11, "@": 49}

type xfKey struct {
	format string
	bold   bool
}

type xlsxStyles struct {
	custom map[string]int // format code → id (164+)
	codes  []string
	xfs    map[xfKey]int
	order  []xfKey
}

func (st *xlsxStyles) xf(format string, bold bool) int {
	k := xfKey{format, bold}
	if i, ok := st.xfs[k]; ok {
		return i
	}
	if _, ok := builtinFormats[format]; !ok {
		if _, ok := st.custom[format]; !ok {
			st.custom[format] = 164 + len(st.codes)
			st.codes = append(st.codes, format)
		}
	}
	st.xfs[k] = len(st.order)
	st.order = append(st.order, k)
	return st.xfs[k]
}

func (st *xlsxStyles) xml() string {
	var b strings.Builder
	b.WriteString(xmlHead + `<styleSheet xmlns="http://schemas.openxmlformats.org/spreadsheetml/2006/main">`)
	if len(st.codes) > 0 {
		fmt.Fprintf(&b, `<numFmts count="%d">`, len(st.codes))
		for _, c := range st.codes {
			fmt.Fprintf(&b, `<numFmt numFmtId="%d" formatCode="%s"/>`, st.custom[c], xmlText(c))
		}
		b.WriteString("</numFmts>")
	}
	b.WriteString(`<fonts count="2"><font><sz val="11"/><name val="Calibri"/><family val="2"/></font><font><b/><sz val="11"/><name val="Calibri"/><family val="2"/></font></fonts>`)
	b.WriteString(`<fills count="3"><fill><patternFill patternType="none"/></fill><fill><patternFill patternType="gray125"/></fill><fill><patternFill patternType="solid"><fgColor rgb="FFEDEDED"/><bgColor indexed="64"/></patternFill></fill></fills>`)
	b.WriteString(`<borders count="2"><border><left/><right/><top/><bottom/><diagonal/></border><border><left/><right/><top/><bottom style="thin"><color rgb="FFA6A6A6"/></bottom><diagonal/></border></borders>`)
	b.WriteString(`<cellStyleXfs count="1"><xf numFmtId="0" fontId="0" fillId="0" borderId="0"/></cellStyleXfs>`)
	fmt.Fprintf(&b, `<cellXfs count="%d">`, len(st.order))
	for _, k := range st.order {
		id, ok := builtinFormats[k.format]
		if !ok {
			id = st.custom[k.format]
		}
		font, fill, border := 0, 0, 0
		if k.bold {
			font, fill, border = 1, 2, 1
		}
		fmt.Fprintf(&b, `<xf numFmtId="%d" fontId="%d" fillId="%d" borderId="%d" xfId="0"`, id, font, fill, border)
		if id != 0 {
			b.WriteString(` applyNumberFormat="1"`)
		}
		if k.bold {
			b.WriteString(` applyFont="1" applyFill="1" applyBorder="1"`)
		}
		b.WriteString("/>")
	}
	b.WriteString(`</cellXfs><cellStyles count="1"><cellStyle name="Normal" xfId="0" builtinId="0"/></cellStyles></styleSheet>`)
	return b.String()
}

func xlsxNum(v float64) string {
	if math.IsNaN(v) || math.IsInf(v, 0) {
		return "0"
	}
	return strconv.FormatFloat(v, 'g', -1, 64)
}

func (st *xlsxStyles) sheetXML(s *Sheet, first bool) string {
	var b strings.Builder
	b.WriteString(xmlHead + `<worksheet xmlns="http://schemas.openxmlformats.org/spreadsheetml/2006/main" xmlns:r="http://schemas.openxmlformats.org/officeDocument/2006/relationships">`)
	if len(s.Rows) > 0 && s.Cols > 0 {
		fmt.Fprintf(&b, `<dimension ref="A1:%s%d"/>`, ColName(s.Cols-1), len(s.Rows))
	}
	b.WriteString(`<sheetViews><sheetView workbookViewId="0"`)
	if first {
		b.WriteString(` tabSelected="1"`)
	}
	if s.Header && len(s.Rows) > 1 {
		b.WriteString(`><pane ySplit="1" topLeftCell="A2" activePane="bottomLeft" state="frozen"/><selection pane="bottomLeft" activeCell="A2" sqref="A2"/></sheetView></sheetViews>`)
	} else {
		b.WriteString(`/></sheetViews>`)
	}
	b.WriteString(`<sheetFormatPr defaultRowHeight="15"/>`)
	// Column widths from the longest text in each (within limits).
	if s.Cols > 0 {
		widths := make([]int, s.Cols)
		for _, row := range s.Rows {
			for c, cell := range row {
				n := utf8.RuneCountInString(CellString(cell, false))
				switch cell.Kind {
				case CellFormula:
					n = 10
				case CellNumber:
					n = min(n, 12) + 3
				case CellDate:
					n = len(cell.Format) + 1
				}
				widths[c] = max(widths[c], n)
			}
		}
		b.WriteString("<cols>")
		for c, w := range widths {
			fmt.Fprintf(&b, `<col min="%d" max="%d" width="%d" customWidth="1"/>`, c+1, c+1, min(max(w+2, 8), 60))
		}
		b.WriteString("</cols>")
	}
	b.WriteString("<sheetData>")
	for r, row := range s.Rows {
		fmt.Fprintf(&b, `<row r="%d">`, r+1)
		header := s.Header && r == 0
		for c, cell := range row {
			if cell.Kind == CellEmpty && !header {
				continue
			}
			format := cell.Format
			if f, ok := s.Formats[c]; ok && !header {
				format = f
			}
			ref := ColName(c) + strconv.Itoa(r+1)
			style := ""
			if x := st.xf(format, header); x != 0 {
				style = fmt.Sprintf(` s="%d"`, x)
			}
			switch cell.Kind {
			case CellEmpty:
				fmt.Fprintf(&b, `<c r="%s"%s/>`, ref, style)
			case CellNumber, CellDate:
				fmt.Fprintf(&b, `<c r="%s"%s><v>%s</v></c>`, ref, style, xlsxNum(cell.Num))
			case CellBool:
				v := 0
				if cell.Bool {
					v = 1
				}
				fmt.Fprintf(&b, `<c r="%s"%s t="b"><v>%d</v></c>`, ref, style, v)
			case CellFormula:
				fmt.Fprintf(&b, `<c r="%s"%s><f>%s</f></c>`, ref, style, xmlText(cell.Text))
			case CellText:
				fmt.Fprintf(&b, `<c r="%s"%s t="inlineStr"><is><t xml:space="preserve">%s</t></is></c>`, ref, style, xmlText(cell.Text))
			}
		}
		b.WriteString("</row>")
	}
	b.WriteString(`</sheetData><pageMargins left="0.7" right="0.7" top="0.75" bottom="0.75" header="0.3" footer="0.3"/></worksheet>`)
	return b.String()
}

// WriteXLSX writes a workbook as an Excel file. Formulas are stored
// without results; Excel and LibreOffice calculate them when opening it.
func WriteXLSX(w io.Writer, wb *Workbook, title string) error {
	st := &xlsxStyles{custom: map[string]int{}, xfs: map[xfKey]int{}}
	st.xf("", false) // xf 0: the default
	sheets := make([]string, len(wb.Sheets))
	for i, s := range wb.Sheets {
		sheets[i] = st.sheetXML(s, i == 0)
	}
	var wbx, rels, types strings.Builder
	wbx.WriteString(xmlHead + `<workbook xmlns="http://schemas.openxmlformats.org/spreadsheetml/2006/main" xmlns:r="http://schemas.openxmlformats.org/officeDocument/2006/relationships"><bookViews><workbookView/></bookViews><sheets>`)
	rels.WriteString(xmlHead + `<Relationships xmlns="http://schemas.openxmlformats.org/package/2006/relationships">`)
	types.WriteString(xmlHead + `<Types xmlns="http://schemas.openxmlformats.org/package/2006/content-types"><Default Extension="rels" ContentType="application/vnd.openxmlformats-package.relationships+xml"/><Default Extension="xml" ContentType="application/xml"/>` +
		`<Override PartName="/xl/workbook.xml" ContentType="application/vnd.openxmlformats-officedocument.spreadsheetml.sheet.main+xml"/>` +
		`<Override PartName="/xl/styles.xml" ContentType="application/vnd.openxmlformats-officedocument.spreadsheetml.styles+xml"/>` +
		`<Override PartName="/docProps/core.xml" ContentType="application/vnd.openxmlformats-package.core-properties+xml"/>` +
		`<Override PartName="/docProps/app.xml" ContentType="application/vnd.openxmlformats-officedocument.extended-properties+xml"/>`)
	for i, s := range wb.Sheets {
		fmt.Fprintf(&wbx, `<sheet name="%s" sheetId="%d" r:id="rId%d"/>`, xmlText(s.Name), i+1, i+1)
		fmt.Fprintf(&rels, `<Relationship Id="rId%d" Type="http://schemas.openxmlformats.org/officeDocument/2006/relationships/worksheet" Target="worksheets/sheet%d.xml"/>`, i+1, i+1)
		fmt.Fprintf(&types, `<Override PartName="/xl/worksheets/sheet%d.xml" ContentType="application/vnd.openxmlformats-officedocument.spreadsheetml.worksheet+xml"/>`, i+1)
	}
	wbx.WriteString(`</sheets><calcPr calcId="191029" fullCalcOnLoad="1"/></workbook>`)
	fmt.Fprintf(&rels, `<Relationship Id="rId%d" Type="http://schemas.openxmlformats.org/officeDocument/2006/relationships/styles" Target="styles.xml"/></Relationships>`, len(wb.Sheets)+1)
	types.WriteString("</Types>")

	o := newOOXML(w)
	o.file("[Content_Types].xml", types.String())
	o.file("_rels/.rels", fmt.Sprintf(rootRels, "xl/workbook.xml"))
	o.file("xl/workbook.xml", wbx.String())
	o.file("xl/_rels/workbook.xml.rels", rels.String())
	o.file("xl/styles.xml", st.xml())
	for i, s := range sheets {
		o.file(fmt.Sprintf("xl/worksheets/sheet%d.xml", i+1), s)
	}
	o.file("docProps/core.xml", coreProps(title))
	o.file("docProps/app.xml", appProps())
	return o.close()
}

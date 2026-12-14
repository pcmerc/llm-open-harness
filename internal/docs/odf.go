package docs

import (
	"encoding/xml"
	"fmt"
	"strconv"
	"strings"
)

// OpenDocument spreadsheets (.ods) and presentations (.odp). Repeated
// cells and rows (a sheet often says "16384 empty cells") are bounded.

const maxRepeat = 100

func repeatAttr(t xml.StartElement, name string) int {
	for _, a := range t.Attr {
		if a.Name.Local == name {
			if n, err := strconv.Atoi(a.Value); err == nil && n > 1 {
				return n
			}
		}
	}
	return 1
}

func attrValue(t xml.StartElement, name string) string {
	for _, a := range t.Attr {
		if a.Name.Local == name {
			return a.Value
		}
	}
	return ""
}

func odsText(b []byte) Result {
	var pages []string
	var sheet strings.Builder
	var row []string
	var cell strings.Builder
	inCell, inSheet := false, false
	cellRepeat, rowRepeat, rows, paras := 1, 1, 0, 0
	walkXML(b, func(tok xml.Token) {
		switch t := tok.(type) {
		case xml.StartElement:
			switch t.Name.Local {
			case "table":
				if t.Name.Space == "table" {
					inSheet = true
					rows = 0
					sheet.Reset()
					name := attrValue(t, "name")
					if name == "" {
						name = fmt.Sprintf("%d", len(pages)+1)
					}
					sheet.WriteString("Sheet: " + name + "\n")
				}
			case "table-row":
				row = row[:0]
				rowRepeat = repeatAttr(t, "number-rows-repeated")
			case "table-cell", "covered-table-cell":
				inCell, paras = true, 0
				cell.Reset()
				cellRepeat = repeatAttr(t, "number-columns-repeated")
			case "p":
				if inCell && paras > 0 {
					cell.WriteByte(' ')
				}
				paras++
			case "s", "tab", "line-break":
				if inCell {
					cell.WriteByte(' ')
				}
			}
		case xml.EndElement:
			switch t.Name.Local {
			case "table-cell", "covered-table-cell":
				inCell = false
				v := strings.Join(strings.Fields(cell.String()), " ")
				n := cellRepeat
				if v == "" {
					n = min(n, maxRepeat) // trailing empties are trimmed below
				} else {
					n = min(n, maxRepeat)
				}
				for i := 0; i < n && len(row) < maxSheetCols; i++ {
					row = append(row, v)
				}
			case "table-row":
				for len(row) > 0 && row[len(row)-1] == "" {
					row = row[:len(row)-1]
				}
				if len(row) > 0 {
					line := strings.Join(row, "\t") + "\n"
					for i := 0; i < min(rowRepeat, maxRepeat) && rows < maxSheetRows; i++ {
						sheet.WriteString(line)
						rows++
					}
				}
			case "table":
				if t.Name.Space == "table" && inSheet {
					inSheet = false
					pages = append(pages, sheet.String())
				}
			}
		case xml.CharData:
			if inCell {
				cell.Write(t)
			}
		}
	})
	return Result{Kind: "ods", Text: strings.Join(pages, PageBreak), Pages: len(pages)}
}

func odpText(b []byte) Result {
	var pages []string
	var cur, notes strings.Builder
	inPage, inNotes := false, false
	paraOpen := false
	walkXML(b, func(tok xml.Token) {
		switch t := tok.(type) {
		case xml.StartElement:
			switch t.Name.Local {
			case "page":
				if t.Name.Space == "draw" {
					inPage = true
					cur.Reset()
					notes.Reset()
					fmt.Fprintf(&cur, "Slide %d\n", len(pages)+1)
				}
			case "notes":
				inNotes = true
			case "p", "h":
				paraOpen = true
			case "s", "tab":
				if inPage {
					w := &cur
					if inNotes {
						w = &notes
					}
					w.WriteByte(' ')
				}
			case "line-break":
				if inPage && !inNotes {
					cur.WriteByte('\n')
				}
			}
		case xml.EndElement:
			switch t.Name.Local {
			case "p", "h":
				if inPage && paraOpen {
					if inNotes {
						notes.WriteByte(' ')
					} else {
						cur.WriteByte('\n')
					}
				}
				paraOpen = false
			case "notes":
				inNotes = false
			case "page":
				if t.Name.Space == "draw" && inPage {
					inPage = false
					if n := strings.Join(strings.Fields(notes.String()), " "); n != "" {
						cur.WriteString("Notes: " + n + "\n")
					}
					pages = append(pages, cur.String())
				}
			}
		case xml.CharData:
			if inPage && paraOpen {
				if inNotes {
					notes.Write(t)
				} else {
					cur.Write(t)
				}
			}
		}
	})
	return Result{Kind: "odp", Text: strings.Join(pages, PageBreak), Pages: len(pages)}
}

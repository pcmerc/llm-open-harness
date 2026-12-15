package office

import (
	"encoding/csv"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"regexp"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"
)

// A spreadsheet artifact is JSON:
//
//	{"sheets": [{"name": "Budget", "header": true,
//	  "formats": {"B": "currency"},
//	  "rows": [["Item", "Cost"], ["Rent", 1200], ["Total", "=SUM(B2:B2)"]]}]}
//
// or CSV for a single sheet. Strings starting with "=" are formulas, which
// may use only the functions in formulaFuncs; "yyyy-mm-dd" strings are
// dates.

// CellKind is the kind of a spreadsheet cell.
type CellKind int

const (
	CellEmpty CellKind = iota
	CellNumber
	CellText
	CellBool
	CellFormula
	CellDate
)

// Cell is one spreadsheet cell.
type Cell struct {
	Kind   CellKind
	Num    float64 // number, or a date's serial
	Text   string  // text, or a formula without its "="
	Bool   bool
	Format string // number format code; "" for the default
}

// Sheet is one worksheet.
type Sheet struct {
	Name    string
	Header  bool
	Formats map[int]string // column index → format code
	Rows    [][]Cell
	Cols    int
}

// Workbook is a spreadsheet artifact, parsed.
type Workbook struct {
	Sheets []*Sheet
	CSV    bool // the source was CSV
}

// Limits on a spreadsheet.
const (
	MaxSheets     = 50
	MaxSheetRows  = 100000
	MaxSheetCols  = 1000
	MaxSheetCells = 500000
	maxCellText   = 32767
	maxFormula    = 8000
)

// SheetError is a problem with a spreadsheet the model or user must fix.
type SheetError struct{ Msg string }

func (e *SheetError) Error() string { return e.Msg }

func sheetErr(format string, a ...any) error { return &SheetError{fmt.Sprintf(format, a...)} }

var namedFormats = map[string]string{
	"currency": `"$"#,##0.00`, "dollars": `"$"#,##0.00`, "euro": `#,##0.00 "€"`, "integer": "#,##0", "number": "#,##0.00",
	"decimal": "#,##0.00", "percent": "0.0%", "percentage": "0.0%", "date": "yyyy-mm-dd", "datetime": "yyyy-mm-dd hh:mm",
	"time": "hh:mm", "text": "@", "general": "",
}

// formatCode turns a format name or code into a code.
func formatCode(f string) (string, error) {
	f = strings.TrimSpace(f)
	if c, ok := namedFormats[strings.ToLower(f)]; ok {
		return c, nil
	}
	if len(f) > 100 || !utf8.ValidString(f) {
		return "", sheetErr("number format %q is too long", trunc(f, 20))
	}
	for _, r := range f {
		if r < 0x20 {
			return "", sheetErr("number format %q has control characters", trunc(f, 20))
		}
	}
	return f, nil
}

func trunc(s string, n int) string {
	if r := []rune(s); len(r) > n {
		return string(r[:n]) + "…"
	}
	return s
}

// ColName is a column's letters: 0 → A, 26 → AA.
func ColName(c int) string {
	s := ""
	for c++; c > 0; c = (c - 1) / 26 {
		s = string(rune('A'+(c-1)%26)) + s
	}
	return s
}

func colIndex(s string) (int, bool) {
	s = strings.ToUpper(strings.TrimSpace(s))
	if s == "" || len(s) > 3 {
		return 0, false
	}
	n := 0
	for _, r := range s {
		if r < 'A' || r > 'Z' {
			return 0, false
		}
		n = n*26 + int(r-'A'+1)
	}
	return n - 1, true
}

// ParseSheet parses a spreadsheet artifact (JSON or CSV).
func ParseSheet(content string) (*Workbook, error) {
	t := strings.TrimSpace(content)
	var wb *Workbook
	var err error
	if strings.HasPrefix(t, "{") || strings.HasPrefix(t, "[") {
		wb, err = parseSheetJSON(t)
	} else {
		wb, err = parseSheetCSV(content)
	}
	if err != nil {
		return nil, err
	}
	return wb, wb.check()
}

type jsonSheet struct {
	Name    string            `json:"name"`
	Header  *bool             `json:"header"`
	Formats map[string]string `json:"formats"`
	Rows    [][]any           `json:"rows"`
}

func parseSheetJSON(t string) (*Workbook, error) {
	var in struct {
		Sheets []jsonSheet `json:"sheets"`
		jsonSheet
	}
	d := json.NewDecoder(strings.NewReader(t))
	d.UseNumber()
	if strings.HasPrefix(t, "[") {
		// Just rows.
		var rows [][]any
		if err := d.Decode(&rows); err != nil {
			return nil, sheetErr("the spreadsheet isn't valid JSON: %v", jsonMsg(err))
		}
		in.Sheets = []jsonSheet{{Rows: rows}}
	} else {
		if err := d.Decode(&in); err != nil {
			return nil, sheetErr("the spreadsheet isn't valid JSON: %v", jsonMsg(err))
		}
		if len(in.Sheets) == 0 && in.Rows != nil {
			in.Sheets = []jsonSheet{in.jsonSheet}
		}
	}
	if len(in.Sheets) == 0 {
		return nil, sheetErr(`the spreadsheet has no sheets: give {"sheets": [{"name": "…", "rows": [[…], …]}]}`)
	}
	if len(in.Sheets) > MaxSheets {
		return nil, sheetErr("the spreadsheet has %d sheets; at most %d", len(in.Sheets), MaxSheets)
	}
	wb := &Workbook{}
	for i, js := range in.Sheets {
		s := &Sheet{Name: js.Name, Header: js.Header == nil || *js.Header, Formats: map[int]string{}}
		if s.Name == "" {
			s.Name = fmt.Sprintf("Sheet%d", i+1)
		}
		for col, f := range js.Formats {
			c, ok := colIndex(col)
			if !ok {
				return nil, sheetErr("sheet %q: formats are keyed by column letters such as \"B\", not %q", s.Name, trunc(col, 10))
			}
			code, err := formatCode(f)
			if err != nil {
				return nil, err
			}
			s.Formats[c] = code
		}
		if len(js.Rows) > MaxSheetRows {
			return nil, sheetErr("sheet %q has %d rows; at most %d", s.Name, len(js.Rows), MaxSheetRows)
		}
		for r, row := range js.Rows {
			if len(row) > MaxSheetCols {
				return nil, sheetErr("sheet %q row %d has %d columns; at most %d", s.Name, r+1, len(row), MaxSheetCols)
			}
			cells := make([]Cell, len(row))
			for c, v := range row {
				cell, err := jsonCell(v)
				if err != nil {
					return nil, sheetErr("sheet %q cell %s%d: %v", s.Name, ColName(c), r+1, err)
				}
				cells[c] = cell
			}
			s.Rows = append(s.Rows, cells)
		}
		wb.Sheets = append(wb.Sheets, s)
	}
	return wb, nil
}

func jsonMsg(err error) string {
	var se *json.SyntaxError
	if errors.As(err, &se) {
		return fmt.Sprintf("%v (at byte %d)", se, se.Offset)
	}
	var te *json.UnmarshalTypeError
	if errors.As(err, &te) {
		return fmt.Sprintf("%q should be %s", te.Field, te.Type)
	}
	return err.Error()
}

func jsonCell(v any) (Cell, error) {
	switch x := v.(type) {
	case nil:
		return Cell{}, nil
	case bool:
		return Cell{Kind: CellBool, Bool: x}, nil
	case json.Number:
		f, err := x.Float64()
		if err != nil || math.IsInf(f, 0) || math.IsNaN(f) {
			return Cell{}, errors.New("number out of range")
		}
		return Cell{Kind: CellNumber, Num: f}, nil
	case string:
		return textCell(x, false)
	default:
		return Cell{}, errors.New("cells must be text, numbers, true/false or null")
	}
}

var (
	dateRE    = regexp.MustCompile(`^(\d{4})-(\d{2})-(\d{2})(?:[T ](\d{2}):(\d{2})(?::(\d{2}))?)?$`)
	numRE     = regexp.MustCompile(`^[-+]?(?:\d+|\d{1,3}(?:,\d{3})+)(?:\.\d+)?$`)
	excelZero = time.Date(1899, 12, 30, 0, 0, 0, 0, time.UTC)
)

// textCell makes a cell from text: a formula, a date or text. From CSV,
// numbers, percentages and amounts are recognised too.
func textCell(s string, fromCSV bool) (Cell, error) {
	if utf8.RuneCountInString(s) > maxCellText {
		return Cell{}, fmt.Errorf("text is longer than %d characters", maxCellText)
	}
	switch {
	case strings.HasPrefix(s, "'"):
		// A leading apostrophe keeps text as text.
		return Cell{Kind: CellText, Text: s[1:]}, nil
	case len(s) > 1 && s[0] == '=':
		f, err := checkFormula(s[1:])
		if err != nil {
			return Cell{}, err
		}
		return Cell{Kind: CellFormula, Text: f}, nil
	}
	if m := dateRE.FindStringSubmatch(s); m != nil {
		if c, ok := dateCell(m); ok {
			return c, nil
		}
	}
	if fromCSV {
		t := strings.TrimSpace(s)
		switch {
		case t == "":
			return Cell{}, nil
		case numRE.MatchString(t):
			if f, err := strconv.ParseFloat(strings.ReplaceAll(t, ",", ""), 64); err == nil {
				return Cell{Kind: CellNumber, Num: f}, nil
			}
		case strings.HasSuffix(t, "%") && numRE.MatchString(t[:len(t)-1]):
			if f, err := strconv.ParseFloat(strings.ReplaceAll(t[:len(t)-1], ",", ""), 64); err == nil {
				return Cell{Kind: CellNumber, Num: f / 100, Format: "0.0%"}, nil
			}
		case (strings.HasPrefix(t, "$") || strings.HasPrefix(t, "-$")) && numRE.MatchString(strings.Replace(t, "$", "", 1)):
			if f, err := strconv.ParseFloat(strings.ReplaceAll(strings.Replace(t, "$", "", 1), ",", ""), 64); err == nil {
				return Cell{Kind: CellNumber, Num: f, Format: namedFormats["currency"]}, nil
			}
		}
	}
	if s == "" {
		return Cell{}, nil
	}
	return Cell{Kind: CellText, Text: s}, nil
}

func dateCell(m []string) (Cell, bool) {
	y, _ := strconv.Atoi(m[1])
	mo, _ := strconv.Atoi(m[2])
	d, _ := strconv.Atoi(m[3])
	h, mi, sec := 0, 0, 0
	if m[4] != "" {
		h, _ = strconv.Atoi(m[4])
		mi, _ = strconv.Atoi(m[5])
		if m[6] != "" {
			sec, _ = strconv.Atoi(m[6])
		}
	}
	t := time.Date(y, time.Month(mo), d, h, mi, sec, 0, time.UTC)
	if y < 1900 || y > 9999 || t.Month() != time.Month(mo) || t.Day() != d || h > 23 || mi > 59 || sec > 59 {
		return Cell{}, false
	}
	serial := t.Sub(excelZero).Hours() / 24
	f := "yyyy-mm-dd"
	if m[4] != "" {
		f = "yyyy-mm-dd hh:mm"
	}
	return Cell{Kind: CellDate, Num: serial, Format: f}, true
}

func parseSheetCSV(content string) (*Workbook, error) {
	r := csv.NewReader(strings.NewReader(content))
	r.FieldsPerRecord = -1
	r.LazyQuotes = true
	// Tab-separated text is read as such.
	if first, _, _ := strings.Cut(content, "\n"); strings.Count(first, "\t") > strings.Count(first, ",") {
		r.Comma = '\t'
	}
	s := &Sheet{Name: "Sheet1", Header: true, Formats: map[int]string{}}
	for {
		rec, err := r.Read()
		if err == io.EOF {
			break
		}
		if err != nil {
			return nil, sheetErr("the spreadsheet isn't valid CSV: %v", err)
		}
		if len(s.Rows) >= MaxSheetRows {
			return nil, sheetErr("the spreadsheet has more than %d rows", MaxSheetRows)
		}
		if len(rec) > MaxSheetCols {
			return nil, sheetErr("row %d has %d columns; at most %d", len(s.Rows)+1, len(rec), MaxSheetCols)
		}
		cells := make([]Cell, len(rec))
		for c, v := range rec {
			cell, err := textCell(v, true)
			if err != nil {
				return nil, sheetErr("cell %s%d: %v", ColName(c), len(s.Rows)+1, err)
			}
			cells[c] = cell
		}
		s.Rows = append(s.Rows, cells)
	}
	// The first row is a header when it is all text.
	if len(s.Rows) > 0 {
		for _, c := range s.Rows[0] {
			if c.Kind != CellText && c.Kind != CellEmpty {
				s.Header = false
			}
		}
	}
	return &Workbook{Sheets: []*Sheet{s}, CSV: true}, nil
}

var badSheetChars = strings.NewReplacer("[", "(", "]", ")", ":", "-", "*", "-", "?", "", "/", "-", `\`, "-")

// check applies the limits and makes sheet names valid and unique.
func (wb *Workbook) check() error {
	cells := 0
	seen := map[string]bool{}
	for i, s := range wb.Sheets {
		name := strings.Trim(badSheetChars.Replace(strings.Join(strings.Fields(s.Name), " ")), "'")
		if r := []rune(name); len(r) > 31 {
			name = string(r[:31])
		}
		if name == "" || strings.EqualFold(name, "History") {
			name = fmt.Sprintf("Sheet%d", i+1)
		}
		base := name
		for n := 2; seen[strings.ToLower(name)]; n++ {
			suffix := fmt.Sprintf(" (%d)", n)
			r := []rune(base)
			if len(r)+len(suffix) > 31 {
				r = r[:31-len(suffix)]
			}
			name = string(r) + suffix
		}
		seen[strings.ToLower(name)] = true
		s.Name = name
		for _, row := range s.Rows {
			cells += len(row)
			s.Cols = max(s.Cols, len(row))
		}
		if cells > MaxSheetCells {
			return sheetErr("the spreadsheet has more than %d cells", MaxSheetCells)
		}
	}
	return nil
}

// ---------- formulas ----------

// formulaFuncs are the functions formulas may use. Functions that reach
// outside the workbook (WEBSERVICE, HYPERLINK, RTD, CALL, INDIRECT, INFO,
// CELL and the like) are not allowed. The value is the name written to the
// file (newer functions carry Excel's _xlfn. prefix).
var formulaFuncs = func() map[string]string {
	m := map[string]string{}
	for _, f := range strings.Fields(`SUM AVERAGE MIN MAX COUNT COUNTA COUNTBLANK COUNTIF COUNTIFS SUMIF SUMIFS AVERAGEIF AVERAGEIFS
		IF IFERROR IFNA AND OR NOT XOR TRUE FALSE ROUND ROUNDUP ROUNDDOWN ABS INT MOD POWER SQRT PRODUCT MEDIAN MODE STDEV STDEVP VAR VARP
		LEN LEFT RIGHT MID UPPER LOWER PROPER TRIM CONCATENATE TEXT VALUE REPT SUBSTITUTE REPLACE FIND SEARCH EXACT CHAR CODE CLEAN
		DATE YEAR MONTH DAY HOUR MINUTE SECOND TIME TODAY NOW EDATE EOMONTH DATEDIF NETWORKDAYS WORKDAY WEEKDAY WEEKNUM DATEVALUE YEARFRAC DAYS360
		VLOOKUP HLOOKUP LOOKUP INDEX MATCH CHOOSE ROW ROWS COLUMN COLUMNS TRANSPOSE
		PMT FV PV NPV IRR XNPV XIRR RATE NPER IPMT PPMT SLN DB DDB EFFECT NOMINAL
		RANK LARGE SMALL PERCENTILE QUARTILE SUMPRODUCT SUMSQ ISBLANK ISNUMBER ISTEXT ISERROR ISNA ISLOGICAL ISEVEN ISODD
		CEILING FLOOR SIGN PI EXP LN LOG LOG10 RAND RANDBETWEEN FACT GCD LCM MROUND TRUNC EVEN ODD DEGREES RADIANS
		SIN COS TAN ASIN ACOS ATAN ATAN2 CORREL FORECAST SLOPE INTERCEPT TREND GROWTH N T DOLLAR FIXED`) {
		m[f] = f
	}
	for _, f := range strings.Fields(`CONCAT TEXTJOIN IFS SWITCH MAXIFS MINIFS XLOOKUP XMATCH UNIQUE SORT FILTER SEQUENCE
		STDEV.S STDEV.P VAR.S VAR.P RANK.EQ RANK.AVG PERCENTILE.INC QUARTILE.INC CEILING.MATH FLOOR.MATH DAYS ISOWEEKNUM`) {
		m[f] = "_xlfn." + f
	}
	return m
}()

var (
	cellRefRE = regexp.MustCompile(`^\$?[A-Z]{1,3}\$?[0-9]{1,7}$`)
	colRefRE  = regexp.MustCompile(`^\$?[A-Z]{1,3}$`)
	rowRefRE  = regexp.MustCompile(`^\$?[0-9]{1,7}$`)
	numberRE  = regexp.MustCompile(`^[0-9]+(\.[0-9]*)?([eE][-+]?[0-9]+)?$|^\.[0-9]+$`)
)

// checkFormula checks a formula (without its "=") and returns it as it is
// written to a file: function names upper-cased, with Excel's prefixes.
func checkFormula(f string) (string, error) {
	if len(f) > maxFormula {
		return "", fmt.Errorf("formula is longer than %d characters", maxFormula)
	}
	var out strings.Builder
	depth := 0
	for i := 0; i < len(f); {
		c := f[i]
		switch {
		case c == '"':
			// A text literal; "" is a quote inside it.
			j := i + 1
			for {
				k := strings.IndexByte(f[j:], '"')
				if k < 0 {
					return "", errors.New("formula has an unclosed \"")
				}
				j += k + 1
				if j < len(f) && f[j] == '"' {
					j++
					continue
				}
				break
			}
			out.WriteString(f[i:j])
			i = j
		case c == '\'':
			// A quoted sheet name, followed by "!".
			k := strings.IndexByte(f[i+1:], '\'')
			if k < 0 || i+k+2 >= len(f) || f[i+k+2] != '!' {
				return "", errors.New("formula has a quoted name that isn't a sheet reference ('Sheet name'!A1)")
			}
			name := f[i+1 : i+k+1]
			if strings.ContainsAny(name, "[]:*?/\\") {
				return "", errors.New("formula refers to another file; only this workbook's sheets can be used")
			}
			out.WriteString(f[i : i+k+3])
			i += k + 3
		case c == '(':
			depth++
			out.WriteByte(c)
			i++
		case c == ')':
			depth--
			if depth < 0 {
				return "", errors.New("formula has an unmatched )")
			}
			out.WriteByte(c)
			i++
		case strings.IndexByte(" ,:!+-*/^&%<>=", c) >= 0:
			out.WriteByte(c)
			i++
		case c == '$' || c == '_' || c == '.' || c >= '0' && c <= '9' || c >= 'A' && c <= 'Z' || c >= 'a' && c <= 'z':
			j := i
			for j < len(f) && (f[j] == '$' || f[j] == '_' || f[j] == '.' || f[j] >= '0' && f[j] <= '9' || f[j] >= 'A' && f[j] <= 'Z' || f[j] >= 'a' && f[j] <= 'z') {
				j++
			}
			word := f[i:j]
			up := strings.ToUpper(word)
			next := byte(0)
			if j < len(f) {
				next = f[j]
			}
			switch {
			case next == '(':
				name, ok := formulaFuncs[up]
				if !ok {
					return "", fmt.Errorf("formula uses %s, which isn't allowed here", trunc(up, 30))
				}
				out.WriteString(name)
			case next == '!':
				out.WriteString(word) // a sheet name
			case up == "TRUE" || up == "FALSE" || numberRE.MatchString(word) || cellRefRE.MatchString(up):
				out.WriteString(up)
			case (colRefRE.MatchString(up) || rowRefRE.MatchString(up)) && (next == ':' || i > 0 && f[i-1] == ':'):
				// A whole column or row, in a range such as A:A or 2:2.
				out.WriteString(up)
			default:
				return "", fmt.Errorf("formula has an unknown name %q; use cell references such as B2 or B2:B9", trunc(word, 30))
			}
			i = j
		default:
			return "", fmt.Errorf("formula can't contain %q", string(rune(c)))
		}
	}
	if depth != 0 {
		return "", errors.New("formula has an unclosed (")
	}
	return out.String(), nil
}

// ---------- CSV ----------

// WriteCSV writes one sheet as CSV. Text that a spreadsheet program would
// read as a formula is written with a leading apostrophe.
func WriteCSV(w io.Writer, s *Sheet) error {
	cw := csv.NewWriter(w)
	for _, row := range s.Rows {
		rec := make([]string, len(row))
		for i, c := range row {
			rec[i] = CellString(c, true)
		}
		if err := cw.Write(rec); err != nil {
			return err
		}
	}
	cw.Flush()
	return cw.Error()
}

// CellString is a cell as text: formulas with their "=", dates as ISO dates.
// For CSV (forCSV), text that would be read as a formula is guarded.
func CellString(c Cell, forCSV bool) string {
	switch c.Kind {
	case CellNumber:
		return strconv.FormatFloat(c.Num, 'f', -1, 64)
	case CellBool:
		if c.Bool {
			return "TRUE"
		}
		return "FALSE"
	case CellFormula:
		return "=" + strings.ReplaceAll(c.Text, "_xlfn.", "")
	case CellDate:
		t := excelZero.Add(time.Duration(c.Num * 24 * float64(time.Hour))).Round(time.Second)
		if c.Num == math.Trunc(c.Num) {
			return t.Format("2006-01-02")
		}
		return t.Format("2006-01-02 15:04")
	case CellText:
		if forCSV && c.Text != "" && strings.IndexByte("=+-@\t\r", c.Text[0]) >= 0 {
			return "'" + c.Text
		}
		return c.Text
	}
	return ""
}

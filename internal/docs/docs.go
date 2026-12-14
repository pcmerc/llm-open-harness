// Package docs turns documents people share (PDF; Word, Excel and
// PowerPoint, current and 97-2003; OpenDocument; RTF; EPUB; email and
// Outlook .msg; web pages and plain text) into text models can read, and
// finds the passages that answer a question.
//
// Everything is parsed here in Go: files are only read, never run (macros,
// embedded objects and pictures are ignored), and every size is bounded (a
// 20 MB file, 64 MB unpacked from a zip, 2 million characters of text). No
// external program parses an uploaded file, except headless LibreOffice for
// 97-2003 Office files when an administrator turns it on (libreoffice.go).
//
// Partly ported from pcmerc/lounge-mcp-server (MIT, same author).
package docs

import (
	"archive/zip"
	"bytes"
	"context"
	"encoding/xml"
	"errors"
	"fmt"
	"html"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"sort"
	"strconv"
	"strings"
	"unicode"
	"unicode/utf16"
	"unicode/utf8"
)

const (
	MaxFile     = 20 << 20 // bytes per document
	MaxText     = 2_000_000
	maxUnzipped = 64 << 20
	PageBreak   = "\f" // between pages in extracted text
)

// ErrNotDocument: not a kind of file this package reads.
var ErrNotDocument = errors.New("not a document this server can read (PDF, Word, Excel, PowerPoint, OpenDocument, RTF, EPUB, email, web page or text)")

// Kinds and their download types.
var types = map[string]string{
	"pdf":  "application/pdf",
	"docx": "application/vnd.openxmlformats-officedocument.wordprocessingml.document",
	"xlsx": "application/vnd.openxmlformats-officedocument.spreadsheetml.sheet",
	"pptx": "application/vnd.openxmlformats-officedocument.presentationml.presentation",
	"odt":  "application/vnd.oasis.opendocument.text",
	"ods":  "application/vnd.oasis.opendocument.spreadsheet",
	"odp":  "application/vnd.oasis.opendocument.presentation",
	"html": "text/html",
	"txt":  "text/plain",
	"md":   "text/markdown",
	"csv":  "text/csv",
	"json": "application/json",
	"epub": "application/epub+zip",
	"eml":  "message/rfc822",
	"msg":  "application/vnd.ms-outlook",
	"doc":  "application/msword",
	"xls":  "application/vnd.ms-excel",
	"ppt":  "application/vnd.ms-powerpoint",
	"rtf":  "application/rtf",
	"png":  "image/png",
	"jpg":  "image/jpeg",
	"tiff": "image/tiff",
	"webp": "image/webp",
	"heic": "image/heic",
}

// docExts are the document file extensions read here (besides textExts).
var docExts = []string{"pdf", "docx", "docm", "dotx", "dotm", "xlsx", "xlsm", "xltx", "xltm", "pptx", "pptm", "potx", "potm",
	"ppsx", "ppsm", "odt", "ods", "odp", "rtf", "doc", "dot", "xls", "xlt", "ppt", "pot", "pps", "msg", "html", "htm", "epub", "eml"}

// Type is the download type for a kind (always sent as an attachment).
func Type(kind string) string {
	if t, ok := types[kind]; ok {
		return t
	}
	return "text/plain"
}

// textExts are read as plain text (kept as "txt" unless listed in types).
var textExts = map[string]string{
	"txt": "txt", "text": "txt", "log": "txt", "md": "md", "markdown": "md", "csv": "csv", "tsv": "csv", "json": "json",
	"xml": "txt", "yaml": "txt", "yml": "txt", "ini": "txt", "toml": "txt", "conf": "txt", "cfg": "txt", "sql": "txt",
	"py": "txt", "js": "txt", "ts": "txt", "go": "txt", "java": "txt", "c": "txt", "h": "txt", "cpp": "txt", "cs": "txt",
	"rb": "txt", "php": "txt", "sh": "txt", "ps1": "txt", "css": "txt", "rs": "txt", "kt": "txt", "swift": "txt", "srt": "txt", "vtt": "txt",
}

// Result is what Extract found.
type Result struct {
	Kind  string // pdf, docx, xlsx, pptx, odt, ods, odp, doc, xls, ppt, rtf, msg, epub, eml, html, txt, md, csv, json
	Text  string // pages are separated by PageBreak
	Pages int    // PDF pages, slides or sheets; 0 when it has none
}

// Looks reports whether a file name or its first bytes look like a document
// (and not a picture), so uploads can be sorted.
func Looks(name string, head []byte) bool {
	ext := strings.ToLower(strings.TrimPrefix(filepath.Ext(name), "."))
	if bytes.HasPrefix(head, []byte("%PDF-")) {
		return true
	}
	if isCFB(head) || isRTF(head) || slices.Contains(docExts, ext) {
		return true
	}
	_, ok := textExts[ext]
	return ok
}

// Extract reads a document's text.
func Extract(ctx context.Context, name string, data []byte) (Result, error) {
	r, err := ExtractLoose(ctx, name, data)
	if err != nil {
		return Result{}, err
	}
	return finish(r)
}

// finish refuses a result without text.
func finish(r Result) (Result, error) {
	if strings.TrimSpace(strings.ReplaceAll(r.Text, PageBreak, "")) == "" {
		if r.Kind == "pdf" {
			return Result{}, errors.New("no text found in this PDF (it may be scanned pictures of pages)")
		}
		return Result{}, errors.New("no text found in this document")
	}
	return r, nil
}

// ExtractLoose is Extract without the check that there's any text: a
// scanned PDF comes back with its pages, empty, for a reader to fill.
func ExtractLoose(ctx context.Context, name string, data []byte) (Result, error) {
	if len(data) > MaxFile {
		return Result{}, fmt.Errorf("documents can be up to %d MB", MaxFile>>20)
	}
	ext := strings.ToLower(strings.TrimPrefix(filepath.Ext(name), "."))
	var r Result
	var err error
	switch {
	case bytes.HasPrefix(data, []byte("%PDF-")):
		r, err = extractPDF(ctx, data)
	case bytes.HasPrefix(data, []byte("PK\x03\x04")):
		r, err = extractZip(data, ext)
	case isCFB(data):
		r, err = extractCFB(data)
	case isRTF(data):
		var t string
		if t, err = rtfText(data); err == nil {
			r = Result{Kind: "rtf", Text: t}
		}
	case ext == "eml":
		r, err = extractEmail(ctx, data)
	case ext == "html" || ext == "htm" || (ext == "" && looksHTML(data)):
		var t string
		if t, err = decodeText(data); err == nil {
			r = Result{Kind: "html", Text: htmlText(t)}
		}
	default:
		kind, ok := textExts[ext]
		if !ok {
			return Result{}, ErrNotDocument
		}
		var t string
		if t, err = decodeText(data); err == nil {
			r = Result{Kind: kind, Text: t}
		}
	}
	if err != nil {
		return Result{}, err
	}
	return clip(r), nil
}

// clip tidies the text and bounds it to MaxText bytes.
func clip(r Result) Result {
	r.Text = tidy(r.Text)
	if len(r.Text) > MaxText {
		cut := MaxText
		for cut > 0 && !utf8.RuneStart(r.Text[cut]) {
			cut--
		}
		r.Text = r.Text[:cut]
	}
	return r
}

func looksHTML(b []byte) bool {
	head := strings.ToLower(string(b[:min(len(b), 512)]))
	return strings.Contains(head, "<html") || strings.Contains(head, "<!doctype html")
}

// decodeText reads UTF-8, UTF-16 (with a byte order mark) or Latin-1, and
// refuses binary files.
func decodeText(b []byte) (string, error) {
	switch {
	case bytes.HasPrefix(b, []byte{0xEF, 0xBB, 0xBF}):
		b = b[3:]
	case bytes.HasPrefix(b, []byte{0xFF, 0xFE}), bytes.HasPrefix(b, []byte{0xFE, 0xFF}):
		le := b[0] == 0xFF
		b = b[2:]
		u := make([]uint16, len(b)/2)
		for i := range u {
			if le {
				u[i] = uint16(b[2*i]) | uint16(b[2*i+1])<<8
			} else {
				u[i] = uint16(b[2*i])<<8 | uint16(b[2*i+1])
			}
		}
		return string(utf16.Decode(u)), nil
	}
	if bytes.IndexByte(b[:min(len(b), 8192)], 0) >= 0 {
		return "", ErrNotDocument // binary
	}
	if utf8.Valid(b) {
		return string(b), nil
	}
	rs := make([]rune, len(b)) // Latin-1 (Windows-1252 near enough)
	for i, c := range b {
		rs[i] = rune(c)
	}
	return string(rs), nil
}

var (
	spaceRunRe = regexp.MustCompile(`[ \x{00a0}]+`)
	blankRunRe = regexp.MustCompile(`\n{3,}`)
)

// tidy drops control characters and runs of blank space.
func tidy(s string) string {
	s = strings.ReplaceAll(s, "\r\n", "\n")
	s = strings.Map(func(r rune) rune {
		switch {
		case r == '\n' || r == '\t' || r == '\f':
			return r
		case r == '\r':
			return '\n'
		case unicode.IsControl(r), r == utf8.RuneError, r >= 0x202A && r <= 0x202E, r >= 0x2066 && r <= 0x2069:
			return -1 // incl. direction overrides, which can hide text
		}
		return r
	}, s)
	lines := strings.Split(s, "\n")
	for i, l := range lines {
		lines[i] = strings.TrimRight(spaceRunRe.ReplaceAllString(l, " "), " ")
	}
	// Page breaks stay, even at the ends: a scanned first or last page is
	// still a page.
	return strings.Trim(blankRunRe.ReplaceAllString(strings.Join(lines, "\n"), "\n\n"), " \t\n")
}

// ---------------------------------------------------------------- web pages

var (
	dropTagsRe  = regexp.MustCompile(`(?is)<(script|style|noscript|template|svg|head)\b.*?</(script|style|noscript|template|svg|head)\s*>`)
	commentRe   = regexp.MustCompile(`(?s)<!--.*?-->`)
	blockTagRe  = regexp.MustCompile(`(?i)</?(p|div|br|li|ul|ol|tr|h[1-6]|section|article|header|footer|table|blockquote|pre|hr|dt|dd)\b[^>]*>`)
	cellTagRe   = regexp.MustCompile(`(?i)</?(td|th)\b[^>]*>`)
	anyTagRe    = regexp.MustCompile(`(?s)<[^>]*>`)
	titleTextRe = regexp.MustCompile(`(?is)<title[^>]*>(.*?)</title>`)
)

// HTMLText is a web page's readable text.
func HTMLText(s string) string { return htmlText(s) }

func htmlText(s string) string {
	title := ""
	if m := titleTextRe.FindStringSubmatch(s); m != nil {
		title = strings.TrimSpace(html.UnescapeString(anyTagRe.ReplaceAllString(m[1], "")))
	}
	s = commentRe.ReplaceAllString(s, "")
	s = dropTagsRe.ReplaceAllString(s, "\n")
	s = blockTagRe.ReplaceAllString(s, "\n")
	s = cellTagRe.ReplaceAllString(s, "\t")
	s = html.UnescapeString(anyTagRe.ReplaceAllString(s, ""))
	if title != "" && !strings.Contains(s[:min(len(s), 400)], title) {
		s = title + "\n\n" + s
	}
	return s
}

// ---------------------------------------------------------------- zip formats

func extractZip(data []byte, ext string) (Result, error) {
	zr, err := zip.NewReader(bytes.NewReader(data), int64(len(data)))
	if err != nil {
		return Result{}, ErrNotDocument
	}
	files := map[string]*zip.File{}
	for _, f := range zr.File {
		files[f.Name] = f
	}
	budget := int64(maxUnzipped)
	read := func(name string) ([]byte, error) {
		f := files[name]
		if f == nil {
			return nil, os.ErrNotExist
		}
		rc, err := f.Open()
		if err != nil {
			return nil, err
		}
		defer rc.Close()
		b, err := io.ReadAll(io.LimitReader(rc, budget+1))
		if err != nil {
			return nil, err
		}
		budget -= int64(len(b))
		if budget < 0 {
			return nil, errors.New("this document unpacks to too much to read")
		}
		return b, nil
	}
	switch {
	case files["word/document.xml"] != nil:
		b, err := read("word/document.xml")
		if err != nil {
			return Result{}, err
		}
		return Result{Kind: "docx", Text: wordText(b)}, nil
	case files["xl/workbook.xml"] != nil:
		return xlsxText(read, files)
	case files["ppt/presentation.xml"] != nil:
		return pptxText(read, files)
	case files["content.xml"] != nil && files["mimetype"] != nil:
		m, _ := read("mimetype")
		b, err := read("content.xml")
		if err != nil {
			return Result{}, err
		}
		switch mt := string(m); {
		case strings.Contains(mt, "opendocument.text"):
			return Result{Kind: "odt", Text: odtText(b)}, nil
		case strings.Contains(mt, "opendocument.spreadsheet"):
			return odsText(b), nil
		case strings.Contains(mt, "opendocument.presentation"):
			return odpText(b), nil
		}
		return Result{}, ErrNotDocument
	case files["EncryptedPackage"] != nil:
		return Result{}, errEncrypted
	case files["META-INF/container.xml"] != nil:
		return epubText(read)
	}
	return Result{}, ErrNotDocument
}

// walkXML calls fn for each start, end and text token (with local names).
func walkXML(b []byte, fn func(tok xml.Token)) {
	d := xml.NewDecoder(bytes.NewReader(b))
	d.Strict = false
	d.Entity = xml.HTMLEntity
	for {
		tok, err := d.RawToken()
		if err != nil {
			return
		}
		fn(tok)
	}
}

func wordText(b []byte) string {
	var sb strings.Builder
	inText := false
	walkXML(b, func(tok xml.Token) {
		switch t := tok.(type) {
		case xml.StartElement:
			switch t.Name.Local {
			case "t", "delText":
				inText = t.Name.Local == "t"
			case "tab":
				sb.WriteByte('\t')
			case "br", "cr":
				sb.WriteByte('\n')
			}
		case xml.EndElement:
			switch t.Name.Local {
			case "t", "delText":
				inText = false
			case "p":
				sb.WriteByte('\n')
			case "tc": // a table cell: its paragraphs, then a tab
				trimEnd(&sb, "\n")
				sb.WriteByte('\t')
			case "tr":
				trimEnd(&sb, "\t")
				sb.WriteByte('\n')
			}
		case xml.CharData:
			if inText {
				sb.Write(t)
			}
		}
	})
	return sb.String()
}

func odtText(b []byte) string {
	var sb strings.Builder
	depth := 0 // inside office:text
	walkXML(b, func(tok xml.Token) {
		switch t := tok.(type) {
		case xml.StartElement:
			switch t.Name.Local {
			case "text":
				if t.Name.Space == "office" {
					depth++
				}
			case "s":
				n := 1
				for _, a := range t.Attr {
					if a.Name.Local == "c" {
						n, _ = strconv.Atoi(a.Value)
					}
				}
				sb.WriteString(strings.Repeat(" ", max(1, min(n, 40))))
			case "tab":
				sb.WriteByte('\t')
			case "line-break":
				sb.WriteByte('\n')
			}
		case xml.EndElement:
			switch t.Name.Local {
			case "p", "h":
				sb.WriteByte('\n')
			case "table-cell":
				sb.WriteByte('\t')
			}
		case xml.CharData:
			if depth > 0 {
				sb.Write(t)
			}
		}
	})
	return sb.String()
}

var numRe = regexp.MustCompile(`(\d+)\.xml$`)

func numbered(files map[string]*zip.File, prefix string) []string {
	var names []string
	for n := range files {
		if strings.HasPrefix(n, prefix) && numRe.MatchString(n) && !strings.Contains(n[len(prefix):], "/") {
			names = append(names, n)
		}
	}
	sort.Slice(names, func(i, j int) bool {
		a, _ := strconv.Atoi(numRe.FindStringSubmatch(names[i])[1])
		b, _ := strconv.Atoi(numRe.FindStringSubmatch(names[j])[1])
		return a < b
	})
	return names
}

func pptxText(read func(string) ([]byte, error), files map[string]*zip.File) (Result, error) {
	slides := numbered(files, "ppt/slides/slide")
	var pages []string
	for i, name := range slides {
		b, err := read(name)
		if err != nil {
			return Result{}, err
		}
		var sb strings.Builder
		fmt.Fprintf(&sb, "Slide %d\n", i+1)
		inText := false
		walkXML(b, func(tok xml.Token) {
			switch t := tok.(type) {
			case xml.StartElement:
				switch t.Name.Local {
				case "t":
					inText = true
				case "br":
					sb.WriteByte('\n')
				}
			case xml.EndElement:
				switch t.Name.Local {
				case "t":
					inText = false
				case "p":
					sb.WriteByte('\n')
				}
			case xml.CharData:
				if inText {
					sb.Write(t)
				}
			}
		})
		if notes, err := read(strings.Replace(name, "slides/slide", "notesSlides/notesSlide", 1)); err == nil {
			if t := strings.TrimSpace(wordText(notes)); t != "" { // a:t and a:p, like Word's w:t and w:p
				sb.WriteString("Notes: " + t + "\n")
			}
		}
		pages = append(pages, sb.String())
	}
	return Result{Kind: "pptx", Text: strings.Join(pages, PageBreak), Pages: len(pages)}, nil
}

func xlsxText(read func(string) ([]byte, error), files map[string]*zip.File) (Result, error) {
	var shared []string
	if b, err := read("xl/sharedStrings.xml"); err == nil {
		var cur strings.Builder
		in, inT := false, false
		walkXML(b, func(tok xml.Token) {
			switch t := tok.(type) {
			case xml.StartElement:
				switch t.Name.Local {
				case "si":
					in = true
					cur.Reset()
				case "t":
					inT = in
				case "rPh":
					in = false // phonetic hints, not the text
				}
			case xml.EndElement:
				switch t.Name.Local {
				case "si":
					shared = append(shared, cur.String())
					in = false
				case "t":
					inT = false
				case "rPh":
					in = true
				}
			case xml.CharData:
				if inT {
					cur.Write(t)
				}
			}
		})
	}
	var sheetNames []string
	if b, err := read("xl/workbook.xml"); err == nil {
		walkXML(b, func(tok xml.Token) {
			if t, ok := tok.(xml.StartElement); ok && t.Name.Local == "sheet" {
				for _, a := range t.Attr {
					if a.Name.Local == "name" {
						sheetNames = append(sheetNames, a.Value)
					}
				}
			}
		})
	}
	sheets := numbered(files, "xl/worksheets/sheet")
	var pages []string
	for i, name := range sheets {
		b, err := read(name)
		if err != nil {
			return Result{}, err
		}
		title := fmt.Sprintf("Sheet %d", i+1)
		if i < len(sheetNames) {
			title = "Sheet: " + sheetNames[i]
		}
		var sb strings.Builder
		sb.WriteString(title + "\n")
		var row []string
		cellType, val, inV, rows := "", "", false, 0
		walkXML(b, func(tok xml.Token) {
			switch t := tok.(type) {
			case xml.StartElement:
				switch t.Name.Local {
				case "row":
					row = row[:0]
				case "c":
					cellType, val = "", ""
					for _, a := range t.Attr {
						if a.Name.Local == "t" {
							cellType = a.Value
						}
					}
				case "v", "t":
					inV = true
				}
			case xml.EndElement:
				switch t.Name.Local {
				case "v", "t":
					inV = false
				case "c":
					if cellType == "s" {
						if n, err := strconv.Atoi(strings.TrimSpace(val)); err == nil && n >= 0 && n < len(shared) {
							val = shared[n]
						}
					}
					row = append(row, strings.TrimSpace(val))
				case "row":
					if rows < 20000 && strings.TrimSpace(strings.Join(row, "")) != "" {
						sb.WriteString(strings.Join(row, "\t") + "\n")
						rows++
					}
				}
			case xml.CharData:
				if inV {
					val += string(t)
				}
			}
		})
		pages = append(pages, sb.String())
	}
	return Result{Kind: "xlsx", Text: strings.Join(pages, PageBreak), Pages: len(pages)}, nil
}

// ---------------------------------------------------------------- PDF

func extractPDF(_ context.Context, data []byte) (Result, error) {
	pages, err := readPDF(data)
	if err != nil {
		return Result{}, err
	}
	return Result{Kind: "pdf", Text: strings.Join(pages, PageBreak), Pages: len(pages)}, nil
}

func trimEnd(sb *strings.Builder, cut string) {
	s := sb.String()
	if t := strings.TrimRight(s, cut); len(t) != len(s) {
		sb.Reset()
		sb.WriteString(t)
	}
}

// Finish tidies text a document reader returned, and caps its length like
// Extract's.
func Finish(text string) string {
	text = tidy(text)
	if len(text) > MaxText {
		cut := MaxText
		for cut > 0 && !utf8.RuneStart(text[cut]) {
			cut--
		}
		text = text[:cut]
	}
	return text
}

// HasText: there's more than whitespace and page breaks.
func HasText(text string) bool {
	return strings.TrimSpace(strings.ReplaceAll(text, PageBreak, "")) != ""
}

// EmptyPages lists (1-based) the pages of a PDF's text with next to no text:
// likely scans.
func EmptyPages(r Result) []int {
	if r.Kind != "pdf" {
		return nil
	}
	var out []int
	pages := strings.Split(r.Text, PageBreak)
	for len(pages) < r.Pages {
		pages = append(pages, "")
	}
	for i, p := range pages {
		n := 0
		for _, c := range p {
			if !unicode.IsSpace(c) {
				n++
			}
		}
		if n < 20 {
			out = append(out, i+1)
		}
	}
	if r.Pages > 0 && len(out) > r.Pages {
		out = out[:r.Pages]
	}
	return out
}

// Extensions lists the file extensions read as documents, with dots, sorted.
func Extensions() []string {
	seen := map[string]bool{}
	for _, e := range docExts {
		seen[e] = true
	}
	for e := range textExts {
		seen[e] = true
	}
	out := make([]string, 0, len(seen))
	for e := range seen {
		out = append(out, "."+e)
	}
	sort.Strings(out)
	return out
}

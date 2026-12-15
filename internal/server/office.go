package server

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/pcmerc/llm-open-harness/internal/chat"
	"github.com/pcmerc/llm-open-harness/internal/office"
	"github.com/pcmerc/llm-open-harness/internal/store"
)

// Artifacts download as their source text or, for documents, spreadsheets
// and slides, as Office files and PDFs made by the office package (pure Go;
// no external programs).

// artifactFormats are the formats each kind can be converted to.
var artifactFormats = map[string][]string{
	"markdown": {"docx", "pdf"},
	"sheet":    {"xlsx", "csv"},
	"slides":   {"pptx", "pdf"},
}

var formatTypes = map[string]string{
	"docx": "application/vnd.openxmlformats-officedocument.wordprocessingml.document",
	"xlsx": "application/vnd.openxmlformats-officedocument.spreadsheetml.sheet",
	"pptx": "application/vnd.openxmlformats-officedocument.presentationml.presentation",
	"pdf":  "application/pdf",
	"csv":  "text/csv; charset=utf-8",
}

// artifactFile is an artifact version as a file.
type artifactFile struct {
	name  string
	ctype string
	body  []byte
}

// errArtifactFormat is a format the artifact can't be made into; its
// message is shown to the user.
type errArtifactFormat struct{ msg string }

func (e *errArtifactFormat) Error() string { return e.msg }

var errConvertBusy = errors.New("busy")

// artifactSource is a version's source text as a file. SVG is cleaned
// (opened from disk, a browser would run scripts in it) and CSV is written
// again so no text cell can be read as a formula.
func artifactSource(v *store.ArtifactVersion) (*artifactFile, error) {
	f := &artifactFile{name: chat.ArtifactFileName(v.Title, v.Kind, v.Language, v.Content), ctype: "text/plain; charset=utf-8", body: []byte(v.Content)}
	switch v.Kind {
	case "markdown", "slides":
		f.ctype = "text/markdown; charset=utf-8"
	case "svg":
		clean, err := chat.SanitizeSVG(v.Content)
		if err != nil {
			return nil, &errArtifactFormat{"this SVG can't be downloaded: " + err.Error()}
		}
		f.body, f.ctype = []byte(clean), "image/svg+xml"
	case "sheet":
		wb, err := office.ParseSheet(v.Content)
		if err != nil {
			return nil, &errArtifactFormat{"this spreadsheet can't be read: " + err.Error()}
		}
		if wb.CSV {
			var b bytes.Buffer
			if err := office.WriteCSV(&b, wb.Sheets[0]); err != nil {
				return nil, err
			}
			f.body, f.ctype = b.Bytes(), formatTypes["csv"]
		} else {
			f.ctype = "application/json"
		}
	}
	return f, nil
}

// convertArtifact makes a version into a format ("" for its source). For
// CSV, sheet picks the worksheet.
func (s *Server) convertArtifact(ctx context.Context, v *store.ArtifactVersion, format string, sheet int) (*artifactFile, error) {
	format = strings.ToLower(strings.TrimSpace(format))
	if format == "" || format == "source" {
		return artifactSource(v)
	}
	allowed := artifactFormats[v.Kind]
	ok := false
	for _, f := range allowed {
		ok = ok || f == format
	}
	if !ok {
		if len(allowed) == 0 {
			return nil, &errArtifactFormat{"this artifact downloads only as its source"}
		}
		return nil, &errArtifactFormat{fmt.Sprintf("this artifact downloads as its source or as %s", strings.Join(allowed, " or "))}
	}
	release, err := s.converting(ctx)
	if err != nil {
		return nil, err
	}
	defer release()
	start := time.Now()
	base := chat.ArtifactBaseName(v.Title)
	f := &artifactFile{name: base + "." + format, ctype: formatTypes[format]}
	var b bytes.Buffer
	pdfOpt := office.PDFOptions{Title: v.Title, PageSize: s.Cfg.Chat.Artifacts.PDFPageSize, Font: s.PDFFont}
	switch v.Kind {
	case "markdown":
		blocks := office.ParseMarkdown(v.Content)
		if format == "docx" {
			err = office.WriteDOCX(&b, blocks, v.Title)
		} else {
			err = office.WritePDF(&b, blocks, pdfOpt)
		}
	case "slides":
		var slides []office.Slide
		if slides, err = office.ParseSlides(v.Content); err != nil {
			return nil, &errArtifactFormat{"these slides can't be read: " + err.Error()}
		}
		if format == "pptx" {
			err = office.WritePPTX(&b, slides, v.Title, s.PDFFont)
		} else {
			err = office.WriteSlidesPDF(&b, slides, pdfOpt)
		}
	case "sheet":
		var wb *office.Workbook
		if wb, err = office.ParseSheet(v.Content); err != nil {
			return nil, &errArtifactFormat{"this spreadsheet can't be read: " + err.Error()}
		}
		if format == "xlsx" {
			err = office.WriteXLSX(&b, wb, v.Title)
		} else {
			if sheet < 0 || sheet >= len(wb.Sheets) {
				return nil, &errArtifactFormat{fmt.Sprintf("the spreadsheet has %d sheet(s)", len(wb.Sheets))}
			}
			if len(wb.Sheets) > 1 {
				f.name = base + " - " + chat.ArtifactBaseName(wb.Sheets[sheet].Name) + ".csv"
			}
			err = office.WriteCSV(&b, wb.Sheets[sheet])
		}
	}
	if errors.Is(err, office.ErrTooLong) {
		return nil, &errArtifactFormat{"this is too long for a PDF; download it as a Word document instead"}
	}
	if err != nil {
		return nil, err
	}
	slog.Debug("artifact converted", "artifact", v.ArtifactID, "version", v.Version, "format", format, "bytes", b.Len(), "took", time.Since(start))
	f.body = b.Bytes()
	return f, nil
}

// converting waits for a free converter (chat.artifacts.converters).
func (s *Server) converting(ctx context.Context) (func(), error) {
	t := time.NewTimer(30 * time.Second)
	defer t.Stop()
	select {
	case s.converters <- struct{}{}:
		return func() { <-s.converters }, nil
	case <-ctx.Done():
		return nil, ctx.Err()
	case <-t.C:
		return nil, errConvertBusy
	}
}

// convertErr answers a failed conversion.
func (s *Server) convertErr(w http.ResponseWriter, r *http.Request, err error) {
	var fe *errArtifactFormat
	switch {
	case errors.As(err, &fe):
		writeErr(w, 422, fe.msg)
	case errors.Is(err, errConvertBusy):
		w.Header().Set("Retry-After", "10")
		writeErr(w, 503, "the server is busy making other files; try again shortly")
	case errors.Is(err, context.Canceled):
	default:
		s.internal(w, r, err)
	}
}

// sheetParam reads ?sheet= (0 when absent).
func sheetParam(r *http.Request) (int, bool) {
	q := r.URL.Query().Get("sheet")
	if q == "" {
		return 0, true
	}
	n, err := strconv.Atoi(q)
	return n, err == nil && n >= 0 && n < office.MaxSheets
}

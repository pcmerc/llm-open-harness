package office

import (
	"fmt"
	"io"
	"regexp"
	"strings"
)

// A slides artifact is Markdown: slides are separated by lines of "---"
// (outside code blocks), a slide's first heading is its title, and a line
// starting "Notes:" begins its speaker notes.

// Slide is one slide.
type Slide struct {
	Title      []Span
	Body       []Block
	Notes      string
	TitleSlide bool // the opening slide: a title and a subtitle only
}

// MaxSlides bounds a deck.
const MaxSlides = 200

var notesRE = regexp.MustCompile(`(?i)^\s*(?:speaker\s+)?notes?\s*:\s*`)

// ParseSlides parses a slides artifact.
func ParseSlides(src string) ([]Slide, error) {
	src = strings.ReplaceAll(src, "\r\n", "\n")
	var chunks [][]string
	var cur []string
	fence := ""
	for _, l := range strings.Split(src, "\n") {
		if fence == "" {
			if f, _, ok := fenceOpen(l); ok {
				fence = f
			} else if t := strings.TrimSpace(l); len(t) >= 3 && strings.Trim(t, "-") == "" {
				chunks = append(chunks, cur)
				cur = nil
				continue
			}
		} else if fenceClose(l, fence) {
			fence = ""
		}
		cur = append(cur, l)
	}
	chunks = append(chunks, cur)
	var out []Slide
	for _, lines := range chunks {
		body, notes := lines, ""
		fence = ""
		for i, l := range lines {
			if fence == "" {
				if f, _, ok := fenceOpen(l); ok {
					fence = f
					continue
				}
				if loc := notesRE.FindStringIndex(l); loc != nil {
					body = lines[:i]
					notes = strings.TrimSpace(l[loc[1]:] + "\n" + strings.Join(lines[i+1:], "\n"))
					break
				}
			} else if fenceClose(l, fence) {
				fence = ""
			}
		}
		blocks := ParseMarkdown(strings.Join(body, "\n"))
		if len(blocks) == 0 && notes == "" {
			continue
		}
		s := Slide{Notes: notes}
		if len(blocks) > 0 && blocks[0].Kind == BlockHeading {
			s.Title = blocks[0].Spans
			blocks = blocks[1:]
		}
		s.Body = blocks
		out = append(out, s)
	}
	if len(out) > MaxSlides {
		return nil, fmt.Errorf("the deck has %d slides; at most %d", len(out), MaxSlides)
	}
	if len(out) == 0 {
		return nil, fmt.Errorf("the deck has no slides")
	}
	// An opening slide with a title and at most two short paragraphs is a
	// title slide.
	if f := &out[0]; len(f.Title) > 0 && len(f.Body) <= 2 {
		short := true
		for _, b := range f.Body {
			if b.Kind != BlockPara || len(PlainText(b.Spans)) > 200 {
				short = false
			}
		}
		f.TitleSlide = short
	}
	return out, nil
}

// SlidesText is the deck's text, for search and previews.
func SlidesText(slides []Slide) string {
	var b strings.Builder
	for i, s := range slides {
		fmt.Fprintf(&b, "Slide %d: %s\n", i+1, PlainText(s.Title))
	}
	return b.String()
}

// Slide geometry, in points (a 16:9 slide, 13.333 × 7.5 inches).
const (
	slideW      = 960.0
	slideH      = 540.0
	slideMargin = 40.0
	titleTop    = 28.0
	titleH      = 64.0
	bodyTop     = titleTop + titleH + 14
	bodySize    = 20.0
	titleSize   = 32.0
)

var slideScales = []float64{1, 0.9, 0.8, 0.72, 0.64, 0.56, 0.5}

// slideLayout lays out a slide's body on page d at a scale.
func slideLayout(d *pdfDoc, scale float64, measure bool) *layout {
	return &layout{d: d, pw: slideW, ph: slideH, ml: slideMargin, mr: slideMargin, mt: bodyTop, mb: slideMargin,
		scale: scale, bodySize: bodySize * scale, headingScale: 0.75, keepOnOnePage: measure}
}

// fitScale is the largest scale at which the blocks fit in the body area
// (the smallest scale if none fits).
func fitScale(font *Font, blocks []Block, height float64) float64 {
	for _, s := range slideScales {
		d := newPDFDoc(font)
		d.measuring = true
		d.pages = []*pdfPage{{w: slideW, h: slideH}}
		l := slideLayout(d, s, true)
		l.mt = slideH - height - l.mb
		l.y = slideH - l.mt
		if err := l.blocks(blocks, l.ml, l.width(), false, 0); err == nil && !l.overflow && l.y >= l.mb-s*8 {
			return s
		}
	}
	return slideScales[len(slideScales)-1]
}

// WriteSlidesPDF writes a deck as a PDF, a slide to a page. Slides too
// full to fit at the smallest text size continue on another page.
func WriteSlidesPDF(w io.Writer, slides []Slide, opt PDFOptions) error {
	d := newPDFDoc(opt.Font)
	for _, s := range slides {
		if s.TitleSlide {
			d.pages = append(d.pages, &pdfPage{w: slideW, h: slideH})
			l := &layout{d: d, pw: slideW, ph: slideH, ml: 80, mr: 80, mt: 170, mb: 40, scale: 1, bodySize: 22, headingScale: 1}
			l.y = slideH - l.mt
			st := tstyle{size: 40, bold: true}
			if err := l.para(spansToFrags(s.Title, st), l.ml, l.width(), 1.2, AlignCenter); err != nil {
				return err
			}
			l.gap(18)
			for _, b := range s.Body {
				if err := l.para(spansToFrags(b.Spans, tstyle{size: 22, gray: 0.35}), l.ml, l.width(), 1.35, AlignCenter); err != nil {
					return err
				}
			}
			continue
		}
		scale := fitScale(d.font, s.Body, slideH-bodyTop-slideMargin)
		l := slideLayout(d, scale, false)
		title := s.Title
		l.onPage = func(l *layout) {
			if len(title) == 0 {
				return
			}
			saved := l.y
			l.y = slideH - titleTop
			_ = l.para(spansToFrags(title, tstyle{size: titleSize, bold: true}), l.ml, l.width(), 1.15, AlignNone)
			l.y = saved
		}
		if err := l.newPage(); err != nil {
			return err
		}
		// Later pages of a slide that doesn't fit are marked as continued.
		title = append(append([]Span(nil), s.Title...), Span{Text: " (continued)", Italic: true})
		if len(s.Title) == 0 {
			title = nil
		}
		if err := l.blocks(s.Body, l.ml, l.width(), false, 0); err != nil {
			return err
		}
	}
	for i, p := range d.pages {
		st := tstyle{size: 9, gray: 0.55}
		s := fmt.Sprintf("%d", i+1)
		fmt.Fprintf(&p.buf, "%s g\n", num(st.gray))
		d.text(p, slideW-slideMargin-d.width(s, st), 16, s, st)
	}
	return d.write(w, opt.Title)
}

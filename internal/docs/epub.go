package docs

// EPUB e-books: a zip of web pages. The container names the package file,
// whose spine lists the chapters in reading order; each chapter becomes a
// "page" (PageBreak between them).

import (
	"encoding/xml"
	"errors"
	"path"
	"strings"
)

const maxChapters = 2000

func epubText(read func(string) ([]byte, error)) (Result, error) {
	c, err := read("META-INF/container.xml")
	if err != nil {
		return Result{}, err
	}
	var container struct {
		Rootfiles []struct {
			Path string `xml:"full-path,attr"`
		} `xml:"rootfiles>rootfile"`
	}
	if err := xml.Unmarshal(c, &container); err != nil || len(container.Rootfiles) == 0 {
		return Result{}, ErrNotDocument
	}
	opfPath := cleanZipPath(container.Rootfiles[0].Path)
	opf, err := read(opfPath)
	if err != nil {
		return Result{}, errors.New("this e-book's package file is missing")
	}
	var pkg struct {
		Items []struct {
			ID   string `xml:"id,attr"`
			Href string `xml:"href,attr"`
			Type string `xml:"media-type,attr"`
		} `xml:"manifest>item"`
		Spine []struct {
			IDRef string `xml:"idref,attr"`
		} `xml:"spine>itemref"`
	}
	if err := xml.Unmarshal(opf, &pkg); err != nil {
		return Result{}, errors.New("this e-book's package file can't be read")
	}
	hrefs := map[string]string{}
	for _, it := range pkg.Items {
		if strings.Contains(it.Type, "html") {
			hrefs[it.ID] = it.Href
		}
	}
	base := path.Dir(opfPath)
	var chapters []string
	for i, s := range pkg.Spine {
		if i >= maxChapters {
			break
		}
		href, ok := hrefs[s.IDRef]
		if !ok {
			continue
		}
		if j := strings.IndexByte(href, '#'); j >= 0 {
			href = href[:j]
		}
		b, err := read(cleanZipPath(path.Join(base, href)))
		if err != nil {
			if strings.Contains(err.Error(), "too much") {
				return Result{}, err
			}
			continue // a missing chapter: skip it
		}
		t, err := decodeText(b)
		if err != nil {
			continue
		}
		if t = strings.TrimSpace(htmlText(t)); t != "" {
			chapters = append(chapters, t)
		}
	}
	return Result{Kind: "epub", Text: strings.Join(chapters, PageBreak), Pages: len(chapters)}, nil
}

// cleanZipPath: a path inside the zip, never above its top.
func cleanZipPath(p string) string {
	p = path.Clean("/" + strings.ReplaceAll(p, "\\", "/"))
	return strings.TrimPrefix(p, "/")
}

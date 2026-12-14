package docs

import (
	"math"
	"sort"
	"strings"
	"unicode"
)

var stopwords = map[string]bool{}

func init() {
	for _, w := range strings.Fields(`a an and are as at be but by for from has have i in is it its
		of on or that the this to was were will with you your we our my me what which who how`) {
		stopwords[w] = true
	}
}

// Tokenize splits text into lower-case words, without stop words.
func Tokenize(text string) []string {
	fields := strings.FieldsFunc(strings.ToLower(text), func(r rune) bool {
		return !unicode.IsLetter(r) && !unicode.IsDigit(r)
	})
	out := fields[:0]
	for _, f := range fields {
		if len(f) > 1 && !stopwords[f] {
			out = append(out, f)
		}
	}
	return out
}

// Passage is a piece of a document, small enough to show a model.
type Passage struct {
	Doc   string  `json:"doc"`            // the document's name
	DocID string  `json:"doc_id"`         // its id
	Page  int     `json:"page,omitempty"` // 1-based, for documents with pages
	Text  string  `json:"text"`
	Score float64 `json:"score,omitempty"`
}

const (
	chunkSize    = 1200
	chunkOverlap = 200
)

// Chunk splits a document's text into overlapping passages, breaking at
// paragraphs, lines or sentences where it can, and noting the page.
func Chunk(docID, name, text string, paged bool) []Passage {
	var out []Passage
	pages := []string{text}
	if paged {
		pages = strings.Split(text, PageBreak)
	}
	for pi, page := range pages {
		page = strings.TrimSpace(page)
		for len(page) > 0 {
			end := len(page)
			if end > chunkSize {
				end = cutAt(page, chunkSize)
			}
			piece := strings.TrimSpace(page[:end])
			if piece != "" {
				p := Passage{Doc: name, DocID: docID, Text: piece}
				if paged {
					p.Page = pi + 1
				}
				out = append(out, p)
			}
			if end >= len(page) {
				break
			}
			next := end - chunkOverlap
			if next <= 0 {
				next = end
			}
			// start the overlap at a word
			for next < end && page[next] != ' ' && page[next] != '\n' {
				next++
			}
			page = page[next:]
		}
	}
	return out
}

// cutAt finds a good place to end a passage at or before n bytes.
func cutAt(s string, n int) int {
	window := s[:n]
	for _, sep := range []string{"\n\n", "\n", ". ", "? ", "! ", "; ", ", ", " "} {
		if i := strings.LastIndex(window, sep); i > n/2 {
			return i + len(sep)
		}
	}
	for n > 0 && n < len(s) && s[n]&0xC0 == 0x80 { // not inside a character
		n--
	}
	return n
}

// Search ranks passages against a question (BM25 over words), best first,
// keeping those that share at least one meaningful word with it.
func Search(passages []Passage, question string, limit int) []Passage {
	q := uniq(Tokenize(question))
	if len(q) == 0 || len(passages) == 0 {
		return nil
	}
	type doc struct {
		tf  map[string]int
		len int
	}
	docs := make([]doc, len(passages))
	df := map[string]int{}
	total := 0
	for i, p := range passages {
		toks := Tokenize(p.Text)
		tf := map[string]int{}
		for _, t := range toks {
			tf[t]++
		}
		for _, t := range q {
			if tf[t] > 0 {
				df[t]++
			}
		}
		docs[i] = doc{tf, len(toks)}
		total += len(toks)
	}
	avg := float64(total) / float64(len(passages))
	if avg == 0 {
		avg = 1
	}
	const k1, b = 1.2, 0.75
	n := float64(len(passages))
	var out []Passage
	for i, d := range docs {
		score := 0.0
		for _, t := range q {
			f := float64(d.tf[t])
			if f == 0 {
				continue
			}
			idf := math.Log(1 + (n-float64(df[t])+0.5)/(float64(df[t])+0.5))
			score += idf * f * (k1 + 1) / (f + k1*(1-b+b*float64(d.len)/avg))
		}
		if score > 0 {
			p := passages[i]
			p.Score = math.Round(score*100) / 100
			out = append(out, p)
		}
	}
	sort.SliceStable(out, func(i, j int) bool { return out[i].Score > out[j].Score })
	if len(out) > limit {
		out = out[:limit]
	}
	return out
}

func uniq(s []string) []string {
	seen := map[string]bool{}
	out := s[:0:0]
	for _, t := range s {
		if !seen[t] {
			seen[t] = true
			out = append(out, t)
		}
	}
	return out
}

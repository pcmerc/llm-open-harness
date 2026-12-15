package office

import (
	"strings"
	"testing"
	"time"
)

func TestParseInline(t *testing.T) {
	cases := []struct {
		in   string
		want []Span
	}{
		{"plain", []Span{{Text: "plain"}}},
		{"a **b** c", []Span{{Text: "a "}, {Text: "b", Bold: true}, {Text: " c"}}},
		{"*i* and _j_", []Span{{Text: "i", Italic: true}, {Text: " and "}, {Text: "j", Italic: true}}},
		{"***both***", []Span{{Text: "both", Bold: true, Italic: true}}},
		{"~~gone~~", []Span{{Text: "gone", Strike: true}}},
		{"use `x*y*z` here", []Span{{Text: "use "}, {Text: "x*y*z", Code: true}, {Text: " here"}}},
		{"[site](https://e.com/a_(b)) end", []Span{{Text: "site", Link: "https://e.com/a_(b)"}, {Text: " end"}}},
		{"[**bold link**](http://x.y)", []Span{{Text: "bold link", Bold: true, Link: "http://x.y"}}},
		{"see https://e.com/x. ok", []Span{{Text: "see "}, {Text: "https://e.com/x", Link: "https://e.com/x"}, {Text: ". ok"}}},
		{"![a cat](cat.png)", []Span{{Text: "[a cat]", Italic: true}}},
		{"snake_case_name", []Span{{Text: "snake_case_name"}}},
		{"2 * 3 * 4", []Span{{Text: "2 * 3 * 4"}}},
		{`\*not\*`, []Span{{Text: "*not*"}}},
		{"a &amp; b &#x41;", []Span{{Text: "a & b A"}}},
		{"line  \nnext", []Span{{Text: "line"}, {Break: true}, {Text: "next"}}},
		{"soft\nwrap", []Span{{Text: "soft wrap"}}},
		{"**unclosed", []Span{{Text: "**unclosed"}}},
		{"<https://a.b/c>", []Span{{Text: "https://a.b/c", Link: "https://a.b/c"}}},
	}
	for _, c := range cases {
		got := ParseInline(c.in)
		if !equalSpans(got, c.want) {
			t.Errorf("ParseInline(%q) = %+v, want %+v", c.in, got, c.want)
		}
	}
}

func equalSpans(a, b []Span) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i] != b[i] {
			return false
		}
	}
	return true
}

func TestParseMarkdown(t *testing.T) {
	src := "# Title\n\nIntro *text*\nmore.\n\n## List\n\n- one\n- two\n  - nested\n- [x] done\n\n1. first\n2. second\n\n```go\nfunc x() {}\n```\n\n> quoted\n> lines\n\n| A | B |\n|:--|--:|\n| 1 | 2 |\n| 3 |\n\n---\n\nSetext\n===\n"
	bs := ParseMarkdown(src)
	kinds := []BlockKind{BlockHeading, BlockPara, BlockHeading, BlockList, BlockList, BlockCode, BlockQuote, BlockTable, BlockRule, BlockHeading}
	if len(bs) != len(kinds) {
		t.Fatalf("got %d blocks: %+v", len(bs), bs)
	}
	for i, k := range kinds {
		if bs[i].Kind != k {
			t.Errorf("block %d is %v, want %v", i, bs[i].Kind, k)
		}
	}
	if got := PlainText(bs[1].Spans); got != "Intro text more." {
		t.Errorf("para = %q", got)
	}
	l := bs[3]
	if len(l.Items) != 3 || l.Items[2].Task != 2 || len(l.Items[1].Blocks) != 2 || l.Items[1].Blocks[1].Kind != BlockList {
		t.Errorf("list = %+v", l)
	}
	if !bs[4].Ordered || bs[4].Start != 1 || len(bs[4].Items) != 2 {
		t.Errorf("ordered = %+v", bs[4])
	}
	if bs[5].Lang != "go" || bs[5].Text != "func x() {}" {
		t.Errorf("code = %+v", bs[5])
	}
	tb := bs[7]
	if len(tb.Header) != 2 || len(tb.Rows) != 2 || tb.Align[0] != AlignLeft || tb.Align[1] != AlignRight || len(tb.Rows[1]) != 2 {
		t.Errorf("table = %+v", tb)
	}
	if bs[9].Level != 1 || PlainText(bs[9].Spans) != "Setext" {
		t.Errorf("setext = %+v", bs[9])
	}
}

// Hostile input must parse in about linear time.
func TestParseMarkdownLinear(t *testing.T) {
	inputs := []string{
		strings.Repeat("[", 200000),
		strings.Repeat("*a _b ", 50000),
		strings.Repeat("`", 100000) + "x",
		strings.Repeat("- ", 5000) + "x",
		strings.Repeat("> ", 5000) + "x",
		strings.Repeat("[a](", 50000),
		strings.Repeat("**", 100000),
	}
	for _, in := range inputs {
		start := time.Now()
		ParseMarkdown(in)
		if d := time.Since(start); d > 3*time.Second {
			t.Errorf("parsing %q… took %v", in[:10], d)
		}
	}
}

func TestSafeLink(t *testing.T) {
	for u, ok := range map[string]bool{"https://a.b": true, "HTTP://a.b": true, "mailto:x@y.z": true,
		"javascript:alert(1)": false, "file:///etc/passwd": false, "data:text/html,x": false, "a b": false, "/rel": false} {
		if (SafeLink(u) != "") != ok {
			t.Errorf("SafeLink(%q) = %q", u, SafeLink(u))
		}
	}
}

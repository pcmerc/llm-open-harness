package chat

import (
	"strings"
	"testing"
)

func TestParseFenced(t *testing.T) {
	text := "Here it is.\n\n````artifact type=\"code\" language=\"python\" title=\"Hello \\\"x\\\"\"\nprint('hi')\n```\nnot the end\n```\n````\nDone.\n" +
		"```artifact id=\"abc\"\nnew body\n```\n" +
		"````artifact title=\"never closed\"\nlost"
	got := parseFenced(text)
	if len(got) != 2 {
		t.Fatalf("blocks: %+v", got)
	}
	if got[0].attrs["type"] != "code" || got[0].attrs["language"] != "python" || got[0].content != "print('hi')\n```\nnot the end\n```" {
		t.Fatalf("first: %+v", got[0])
	}
	if text[got[0].start:got[0].start+4] != "````" || !strings.HasPrefix(text[got[0].end:], "Done.") {
		t.Fatalf("range: %q", text[got[0].start:got[0].end])
	}
	if got[1].attrs["id"] != "abc" || got[1].content != "new body" {
		t.Fatalf("second: %+v", got[1])
	}
	// An indented or quoted fence isn't an artifact.
	if b := parseFenced("> ```artifact title=\"x\"\n> y\n> ```\n"); len(b) != 0 {
		t.Fatalf("quoted: %+v", b)
	}
}

func TestCleanArtifact(t *testing.T) {
	cases := []struct {
		title, kind, lang, content string
		ok                         bool
	}{
		{"  A   doc ", "markdown", "python", "# hi", true},
		{"", "markdown", "", "x", false},
		{"x", "html", "", "<p>", false},
		{"x", "code", "Py Thon", "x", false},
		{"x", "code", "c++", "int x;", true},
		{"x", "code", "", "   ", false},
		{"x", "code", "", strings.Repeat("a", 101), false},
		{"x", "code", "", "a\x00b", false},
		{"x", "svg", "", `<svg xmlns="http://www.w3.org/2000/svg"><circle r="4"/></svg>`, true},
		{"x", "svg", "", `<?xml version="1.0"?><svg/>`, true},
		{"x", "svg", "", `<html><svg/></html>`, false},
		{"x", "svg", "", `<!DOCTYPE svg [<!ENTITY a "b">]><svg/>`, false},
		{"x", "svg", "", `<svg><unclosed></svg>`, false},
		{"x", "mermaid", "", "graph TD; A-->B", true},
		{"x", "sheet", "", `{"sheets":[{"rows":[["a"],[1]]}]}`, true},
		{"x", "sheet", "", "a,b\n1,2", true},
		{"x", "sheet", "", `[["=WEBSERVICE(1)"]]`, false},
		{"x", "sheet", "", `{"sheets":`, false},
		{"x", "slides", "", "# One\n---\n# Two", true},
		{"x", "slides", "", "---\n---", false},
	}
	for _, c := range cases {
		title, lang, err := cleanArtifact(c.title, c.kind, c.lang, c.content, 100)
		if (err == nil) != c.ok {
			t.Errorf("%q %s %q: err=%v", c.title, c.kind, c.content, err)
		}
		if err != nil && !IsArtifactInputError(err) {
			t.Errorf("not an input error: %v", err)
		}
		if err == nil && c.kind != "code" && lang != "" {
			t.Errorf("language kept for %s", c.kind)
		}
		if c.title == "  A   doc " && title != "A doc" {
			t.Errorf("title: %q", title)
		}
	}
}

func TestArtifactParts(t *testing.T) {
	id := strings.Repeat("a", 32)
	refs := []ArtifactRef{{ID: id, Version: 2, Title: "Plan", Kind: "markdown", Created: true}, {ToolID: "t1", ID: strings.Repeat("b", 32), Version: 1}}
	text := "Before.\n" + artifactMarker(id, 2) + "\nAfter.\n" + artifactMarker(strings.Repeat("c", 32), 1) + "\n" + artifactMarker(strings.Repeat("b", 32), 1)
	parts := artifactParts(text, refs)
	if len(parts) != 3 || parts[0].Text != "Before.\n" || parts[1].Type != "artifact" || parts[1].ArtifactID != id || parts[1].Content != "Plan" || parts[1].Name != ToolCreateArtifact {
		t.Fatalf("parts: %+v", parts)
	}
	// Markers naming versions the answer didn't make (or made by a tool)
	// stay text.
	if !strings.Contains(parts[2].Text, strings.Repeat("c", 32)) || !strings.Contains(parts[2].Text, strings.Repeat("b", 32)) {
		t.Fatalf("unknown markers: %+v", parts[2])
	}
	if p := artifactParts("no markers", refs); len(p) != 1 || p[0].Text != "no markers" {
		t.Fatalf("plain: %+v", p)
	}
	if p := withArtifact(Part{Type: "tool", ToolID: "t1"}, refs); p.ArtifactID != strings.Repeat("b", 32) || p.Version != 1 {
		t.Fatalf("tool part: %+v", p)
	}
}

func TestArtifactPrompt(t *testing.T) {
	withTools := SystemPrompt(PromptInput{Artifacts: true, Tools: true})
	if !strings.Contains(withTools, ToolCreateArtifact) || strings.Contains(withTools, "````artifact") {
		t.Fatal("tool models get the tools")
	}
	noTools := SystemPrompt(PromptInput{Artifacts: true})
	if !strings.Contains(noTools, "````artifact type=\"markdown\"") || strings.Contains(noTools, ToolCreateArtifact) {
		t.Fatal("other models get the fenced format")
	}
	if strings.Contains(SystemPrompt(PromptInput{}), "## Artifacts") {
		t.Fatal("artifacts off")
	}
}

func TestSanitizeSVG(t *testing.T) {
	in := `<?xml version="1.0"?><!-- c --><svg xmlns="http://www.w3.org/2000/svg" xmlns:xlink="http://www.w3.org/1999/xlink" onload="alert(1)" width="10">` +
		`<script>alert(2)</script><foreignObject><div xmlns="http://www.w3.org/1999/xhtml">x</div></foreignObject>` +
		`<style>@import url(https://evil.example/a.css);</style><style>.a{fill:url(#g)}</style>` +
		`<a href="javascript:alert(3)"><text>link</text></a>` +
		`<use xlink:href="https://evil.example/x.svg#a"/><use href="#ok"/>` +
		`<image href="https://evil.example/t.png"/>` +
		`<rect style="fill:url(https://evil.example/p)" fill="red" ONCLICK="x()"/>` +
		`<circle r="2" fill="url( '#g' )"/><text x="1">a &lt; b &amp; "c"</text></svg>`
	out, err := SanitizeSVG(in)
	if err != nil {
		t.Fatal(err)
	}
	for _, bad := range []string{"onload", "script", "alert", "foreignObject", "evil.example", "@import", "ONCLICK", "<a", "<image", "<!--", "<?xml"} {
		if strings.Contains(out, bad) {
			t.Errorf("kept %q:\n%s", bad, out)
		}
	}
	for _, good := range []string{`<svg xmlns="http://www.w3.org/2000/svg"`, `width="10"`, `.a{fill:url(#g)}`, `<use href="#ok"></use>`, `fill="red"`, `fill="url( '#g' )"`, `a &lt; b &amp; &#34;c&#34;`} {
		if !strings.Contains(out, good) {
			t.Errorf("lost %q:\n%s", good, out)
		}
	}
	if _, err := SanitizeSVG(`<!DOCTYPE x><svg/>`); err == nil {
		t.Error("doctype allowed")
	}
	if _, err := SanitizeSVG(`<html/>`); err == nil {
		t.Error("non-svg root allowed")
	}
}

func TestArtifactFileName(t *testing.T) {
	for _, c := range []struct{ title, kind, lang, content, want string }{
		{"Trip plan", "markdown", "", "# x", "Trip plan.md"},
		{"Budget", "sheet", "", ` {"sheets":[]}`, "Budget.json"},
		{"Budget", "sheet", "", "a,b", "Budget.csv"},
		{"Deck", "slides", "", "# x", "Deck.md"},
		{"main", "code", "go", "", "main.go"},
		{"x", "code", "brainfuck", "", "x.txt"},
		{"../../etc/passwd", "svg", "", "", "etc-passwd.svg"},
		{"", "mermaid", "", "", "artifact.mmd"},
	} {
		if got := ArtifactFileName(c.title, c.kind, c.lang, c.content); got != c.want {
			t.Errorf("ArtifactFileName(%q, %s) = %q, want %q", c.title, c.kind, got, c.want)
		}
	}
}

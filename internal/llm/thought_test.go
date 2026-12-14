package llm

import (
	"strings"
	"testing"
)

func TestSplitThink(t *testing.T) {
	for _, c := range []struct{ in, thought, answer string }{
		{"hello", "", "hello"},
		{"<think>plan</think>\n\nanswer", "plan", "answer"},
		{"  \n<think>\nplan\n</think>answer", "plan", "answer"},
		{"<think>cut off", "cut off", ""},
		{"Use <think>tags</think> like this", "", "Use <think>tags</think> like this"},
		{"", "", ""},
	} {
		th, an := SplitThink(c.in)
		if th != c.thought || an != c.answer {
			t.Errorf("SplitThink(%q) = %q, %q", c.in, th, an)
		}
	}
}

func TestThinkSplitter(t *testing.T) {
	cases := []struct{ in, thought, answer string }{
		{"<think>plan it</think>\n\nThe answer.", "plan it", "The answer."},
		{"Plain answer with <think> later.", "", "Plain answer with <think> later."},
		{"  <think>a</think>b", "a", "b"},
		{"<thinking is fun", "", "<thinking is fun"},
		{"<think>unterminated", "unterminated", ""},
		{"<think>x</thin", "x</thin", ""},
		{"<think></think>", "", ""},
		{"<", "", "<"},
	}
	for _, c := range cases {
		// Every way of splitting the input into two chunks, and one byte at a time.
		splits := [][]string{}
		for i := 0; i <= len(c.in); i++ {
			splits = append(splits, []string{c.in[:i], c.in[i:]})
		}
		var bytes []string
		for i := range c.in {
			bytes = append(bytes, c.in[i:i+1])
		}
		splits = append(splits, bytes)
		for _, chunks := range splits {
			var s ThinkSplitter
			var th, an strings.Builder
			for _, ch := range chunks {
				a, b := s.Write(ch)
				th.WriteString(a)
				an.WriteString(b)
			}
			a, b := s.Flush()
			th.WriteString(a)
			an.WriteString(b)
			if strings.TrimSpace(th.String()) != c.thought || an.String() != c.answer {
				t.Errorf("%q in %q: thought %q answer %q", c.in, chunks, th.String(), an.String())
			}
		}
	}
}

func TestThoughtBlock(t *testing.T) {
	b := ThoughtBlock(strings.Repeat("é", MaxThoughtBytes))
	if len(b.Text) > MaxThoughtBytes+40 || !strings.HasSuffix(b.Text, "[reasoning truncated]") || !strings.HasPrefix(b.Text, "é") {
		t.Fatalf("len %d", len(b.Text))
	}
	if HasAnswer([]ContentBlock{b}) || !HasAnswer([]ContentBlock{b, {Type: BlockText, Text: "x"}}) {
		t.Fatal("HasAnswer")
	}
}

package agent

import (
	"encoding/json"
	"testing"

	"github.com/pcmerc/llm-open-harness/internal/llm"
)

func rb(key string) llm.ContentBlock {
	return llm.ContentBlock{Type: llm.BlockReasoning, ReasoningFormat: llm.ReasoningAnthropic,
		ReasoningRaw: json.RawMessage(`{"type":"thinking","signature":"` + key + `"}`), ReasoningContext: key}
}

func keysOf(msgs []llm.Message) []string {
	var out []string
	for _, m := range msgs {
		for _, b := range m.Content {
			if b.Type == llm.BlockReasoning {
				out = append(out, b.ReasoningContext)
			}
		}
	}
	return out
}

func TestReplayableReasoning(t *testing.T) {
	turn := func(blocks ...llm.ContentBlock) llm.Message {
		return llm.Message{Role: llm.RoleAssistant, Content: append(blocks, llm.ContentBlock{Type: llm.BlockText, Text: "t"})}
	}
	user := llm.TextMessage(llm.RoleUser, "u")
	cases := []struct {
		name string
		in   []llm.Message
		want string
	}{
		{"all current", []llm.Message{user, turn(rb("B")), user, turn(rb("B"), rb("B"))}, "BBB"},
		{"leading stale run dropped", []llm.Message{user, turn(rb("A")), user, turn(rb("B")), user, turn(rb("B"))}, "BB"},
		{"stale in the middle drops everything before it", []llm.Message{user, turn(rb("B")), user, turn(rb("A")), user, turn(rb("B"))}, "B"},
		{"newest stale drops all", []llm.Message{user, turn(rb("B")), user, turn(rb("A"))}, ""},
		{"untagged counts as stale", []llm.Message{user, turn(rb("")), user, turn(rb("B"))}, "B"},
	}
	for _, c := range cases {
		out := replayableReasoning(c.in, "B")
		got := ""
		for _, k := range keysOf(out) {
			got += k
		}
		if got != c.want {
			t.Errorf("%s: kept %q, want %q", c.name, got, c.want)
		}
		// Non-reasoning blocks and message count are untouched, and the
		// input isn't modified.
		if len(out) != len(c.in) {
			t.Errorf("%s: message count changed", c.name)
		}
		for i := range out {
			if out[i].Text() != c.in[i].Text() || len(out[i].ToolUses()) != len(c.in[i].ToolUses()) {
				t.Errorf("%s: message %d content changed", c.name, i)
			}
		}
	}
	in := []llm.Message{user, turn(rb("A"))}
	_ = replayableReasoning(in, "B")
	if keysOf(in)[0] != "A" {
		t.Fatal("input modified")
	}
}

func TestReasoningContext(t *testing.T) {
	tools := []llm.ToolSpec{{Name: "a", Description: "x", InputSchema: json.RawMessage(`{}`)}, {Name: "b", Description: "y", InputSchema: json.RawMessage(`{}`)}}
	base := reasoningContext("p", "sys", tools, "")
	if base != reasoningContext("p", "sys", []llm.ToolSpec{tools[1], tools[0]}, "") {
		t.Error("tool order changed the context; it is bound as a set")
	}
	for name, other := range map[string]string{
		"provider": reasoningContext("q", "sys", tools, ""),
		"system":   reasoningContext("p", "sys2", tools, ""),
		"tools":    reasoningContext("p", "sys", tools[:1], ""),
		"summary":  reasoningContext("p", "sys", tools, "summary"),
		"tool def": reasoningContext("p", "sys", []llm.ToolSpec{tools[0], {Name: "b", Description: "changed", InputSchema: json.RawMessage(`{}`)}}, ""),
	} {
		if other == base {
			t.Errorf("changing the %s kept the same context", name)
		}
	}
}

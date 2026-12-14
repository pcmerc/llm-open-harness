package llm

import (
	"strings"
	"unicode/utf8"
)

// BlockThought is reasoning text a model showed before its answer, as
// returned by local reasoning models (DeepSeek-R1, Qwen3, gpt-oss, ...)
// through reasoning_content, Ollama's thinking field or <think> tags. It is
// stored and shown to users as plain text, but never sent back to a model:
// adapters only send text, tool use, tool result and their own reasoning
// blocks.
const BlockThought BlockType = "thought"

// MaxThoughtBytes caps the stored reasoning of one response.
const MaxThoughtBytes = 64 << 10

// ThoughtBlock returns a thought block, cut to MaxThoughtBytes.
func ThoughtBlock(text string) ContentBlock {
	if len(text) > MaxThoughtBytes {
		cut := MaxThoughtBytes
		for cut > 0 && !utf8.RuneStart(text[cut]) {
			cut--
		}
		text = text[:cut] + "\n[reasoning truncated]"
	}
	return ContentBlock{Type: BlockThought, Text: text}
}

// HasAnswer reports whether blocks hold something besides reasoning: text
// or a tool call.
func HasAnswer(blocks []ContentBlock) bool {
	for _, b := range blocks {
		if (b.Type == BlockText && b.Text != "") || b.Type == BlockToolUse {
			return true
		}
	}
	return false
}

// WithoutThoughts returns the blocks other than thought blocks.
func WithoutThoughts(blocks []ContentBlock) []ContentBlock {
	out := make([]ContentBlock, 0, len(blocks))
	for _, b := range blocks {
		if b.Type != BlockThought {
			out = append(out, b)
		}
	}
	return out
}

const (
	thinkOpen  = "<think>"
	thinkClose = "</think>"
)

// SplitThink separates a leading <think>...</think> block from a complete
// response text. Only a block at the very start (after whitespace) counts,
// so a model writing about the tag later in its answer is left alone. An
// unterminated block (the output was cut off) is all reasoning.
func SplitThink(text string) (thought, answer string) {
	rest := strings.TrimLeft(text, " \t\r\n")
	if !strings.HasPrefix(rest, thinkOpen) {
		return "", text
	}
	rest = rest[len(thinkOpen):]
	i := strings.Index(rest, thinkClose)
	if i < 0 {
		return strings.TrimSpace(rest), ""
	}
	return strings.TrimSpace(rest[:i]), strings.TrimLeft(rest[i+len(thinkClose):], " \t\r\n")
}

// ThinkSplitter does SplitThink on streamed text: Write returns the part of
// each chunk that is reasoning and the part that is answer. Text is held
// back only while it could still be the start of the opening tag or part of
// the closing tag.
type ThinkSplitter struct {
	state   int // 0: deciding, 1: inside <think>, 2: answer
	pending strings.Builder
}

// Write consumes one chunk.
func (s *ThinkSplitter) Write(chunk string) (thought, answer string) {
	s.pending.WriteString(chunk)
	buf := s.pending.String()
	for {
		switch s.state {
		case 0:
			t := strings.TrimLeft(buf, " \t\r\n")
			if t == "" {
				return thought, answer // only whitespace so far
			}
			if strings.HasPrefix(t, thinkOpen) {
				s.state, buf = 1, t[len(thinkOpen):]
				continue
			}
			if strings.HasPrefix(thinkOpen, t) {
				s.keep(buf) // could still become <think>
				return thought, answer
			}
			s.state = 2
			continue
		case 1:
			if i := strings.Index(buf, thinkClose); i >= 0 {
				thought += buf[:i]
				s.state, buf = 2, strings.TrimLeft(buf[i+len(thinkClose):], " \t\r\n")
				s.pending.Reset()
				if buf == "" {
					s.state = 3 // drop whitespace right after the tag
					return thought, answer
				}
				continue
			}
			// Keep any tail that may be the start of </think>.
			n := partialSuffix(buf, thinkClose)
			thought += buf[:len(buf)-n]
			s.keep(buf[len(buf)-n:])
			return thought, answer
		case 3:
			buf = strings.TrimLeft(buf, " \t\r\n")
			if buf == "" {
				s.pending.Reset()
				return thought, answer
			}
			s.state = 2
			continue
		default:
			s.pending.Reset()
			return thought, answer + buf
		}
	}
}

// Flush returns whatever is still held back at the end of the stream.
func (s *ThinkSplitter) Flush() (thought, answer string) {
	buf := s.pending.String()
	s.pending.Reset()
	switch s.state {
	case 1:
		return buf, ""
	case 3:
		return "", ""
	}
	return "", buf
}

func (s *ThinkSplitter) keep(v string) {
	s.pending.Reset()
	s.pending.WriteString(v)
}

// partialSuffix returns the length of the longest suffix of s that is a
// proper prefix of tag.
func partialSuffix(s, tag string) int {
	for n := min(len(tag)-1, len(s)); n > 0; n-- {
		if strings.HasSuffix(s, tag[:n]) {
			return n
		}
	}
	return 0
}

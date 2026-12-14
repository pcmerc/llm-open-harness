package tools

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"

	"github.com/pcmerc/llm-open-harness/internal/llm"
)

// ReadToolOutputName is the name of the tool that reads back shortened
// tool output.
const ReadToolOutputName = "read_tool_output"

const defaultToolOutputLines = 400

// ReadToolOutput returns the full output of an earlier tool call in the same
// session. Older tool output is sent to the model as a short preview with its
// id (agent.tool_output_history); this reads it back from the session's own
// stored messages, so it can't reach another session's data.
type ReadToolOutput struct{}

func (ReadToolOutput) ReadOnly() bool { return true }
func (ReadToolOutput) Subject(in json.RawMessage) string {
	var v struct {
		ID string `json:"id"`
	}
	_ = json.Unmarshal(in, &v)
	return v.ID
}

func (ReadToolOutput) Spec() llm.ToolSpec {
	return llm.ToolSpec{
		Name: ReadToolOutputName,
		Description: "Read the full output of an earlier tool call whose output was shortened in this conversation. " +
			"Pass the id from the shortened output. Use offset/limit (lines) to read only the part you need.",
		InputSchema: schema(`{"type":"object","properties":{"id":{"type":"string","minLength":1,"maxLength":200},"offset":{"type":"integer","minimum":1,"description":"1-based start line"},"limit":{"type":"integer","minimum":1}},"required":["id"],"additionalProperties":false}`),
	}
}

func (ReadToolOutput) Run(ctx context.Context, env *Env, input json.RawMessage) (string, error) {
	var in struct {
		ID     string `json:"id"`
		Offset int    `json:"offset"`
		Limit  int    `json:"limit"`
	}
	if err := decode(input, &in); err != nil {
		return "", err
	}
	if in.ID == "" || len(in.ID) > 200 {
		return "", errors.New("id is required")
	}
	if env.ToolOutput == nil {
		return "", errors.New("earlier tool output is not available here")
	}
	out, ok, err := env.ToolOutput(ctx, in.ID)
	if err != nil {
		return "", err
	}
	if !ok {
		return "", fmt.Errorf("no tool output with id %q in this session", in.ID)
	}
	lines := strings.Split(out, "\n")
	start := max(in.Offset, 1)
	if start > len(lines) {
		return fmt.Sprintf("[the output has %d lines]", len(lines)), nil
	}
	limit := in.Limit
	if limit <= 0 {
		limit = defaultToolOutputLines
	}
	end := min(start-1+limit, len(lines))
	body := Truncate(strings.Join(lines[start-1:end], "\n"), env.MaxOutput)
	return fmt.Sprintf("[lines %d-%d of %d]\n%s", start, end, len(lines), body), nil
}

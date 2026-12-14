package tools

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"unicode/utf8"

	"github.com/pcmerc/llm-open-harness/internal/llm"
)

// PlanToolName is the built-in tool the model uses to publish its plan.
const PlanToolName = "update_plan"

// Plan limits. The plan is model output shown to people, so it is bounded.
const (
	MaxPlanSteps     = 50
	MaxPlanStepBytes = 300
)

// PlanStep is one checklist item.
type PlanStep struct {
	Title  string `json:"title"`
	Status string `json:"status"` // pending | in_progress | completed
}

// Plan lets the model publish and tick off a step checklist. It has no
// side effects beyond recording the plan, so policy treats it as read-only.
type Plan struct{}

func (Plan) ReadOnly() bool                 { return true }
func (Plan) Subject(json.RawMessage) string { return "" }
func (Plan) Spec() llm.ToolSpec {
	return llm.ToolSpec{
		Name: PlanToolName,
		Description: "Publish your plan for the current task as an ordered checklist, then call again to update it as you work. " +
			"Send the complete list every time. Mark exactly one step in_progress while working and mark steps completed as soon as they are done. " +
			"Use it for tasks with three or more steps; skip it for trivial ones.",
		InputSchema: schema(`{"type":"object","properties":{"steps":{"type":"array","maxItems":50,"items":{"type":"object","properties":{"title":{"type":"string","description":"Short imperative step, e.g. Add tests"},"status":{"type":"string","enum":["pending","in_progress","completed"]}},"required":["title","status"],"additionalProperties":false}}},"required":["steps"],"additionalProperties":false}`),
	}
}

// ParsePlan validates update_plan input.
func ParsePlan(input json.RawMessage) ([]PlanStep, error) {
	var in struct {
		Steps []PlanStep `json:"steps"`
	}
	if err := decode(input, &in); err != nil {
		return nil, err
	}
	if len(in.Steps) > MaxPlanSteps {
		return nil, fmt.Errorf("a plan can have at most %d steps", MaxPlanSteps)
	}
	for i := range in.Steps {
		st := &in.Steps[i]
		st.Title = strings.Join(strings.Fields(st.Title), " ")
		if st.Title == "" || !utf8.ValidString(st.Title) || len(st.Title) > MaxPlanStepBytes {
			return nil, fmt.Errorf("step %d: title must be 1-%d bytes of text", i+1, MaxPlanStepBytes)
		}
		switch st.Status {
		case "pending", "in_progress", "completed":
		default:
			return nil, errors.New("status must be pending, in_progress or completed")
		}
	}
	if in.Steps == nil {
		in.Steps = []PlanStep{}
	}
	return in.Steps, nil
}

func (Plan) Run(_ context.Context, _ *Env, input json.RawMessage) (string, error) {
	steps, err := ParsePlan(input)
	if err != nil {
		return "", err
	}
	done := 0
	for _, s := range steps {
		if s.Status == "completed" {
			done++
		}
	}
	return fmt.Sprintf("Plan updated: %d of %d steps completed.", done, len(steps)), nil
}

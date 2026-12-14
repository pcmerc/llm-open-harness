package tools

import (
	"context"
	"encoding/json"
	"errors"
	"strings"

	"github.com/pcmerc/llm-open-harness/internal/llm"
	"github.com/pcmerc/llm-open-harness/internal/skills"
)

// UseSkill loads a skill's instructions (skills.enabled).
type UseSkill struct{}

// ReadSkillFile reads one file of a skill.
type ReadSkillFile struct{}

// RunSkillScript runs a skill's script in the sandbox without network
// (skills.scripts.enabled). It copies the skill to .skills/<name>/ in the
// workspace and runs from the workspace, so scripts can read its files.
type RunSkillScript struct{}

// SkillTools returns the skill tools: scripts only when they may run.
func SkillTools(scripts bool) []Tool {
	ts := []Tool{UseSkill{}, ReadSkillFile{}}
	if scripts {
		ts = append(ts, RunSkillScript{})
	}
	return ts
}

func skillInput(input json.RawMessage) (skills.Input, error) {
	var in skills.Input
	if err := decode(input, &in); err != nil {
		return in, err
	}
	if !skills.ValidName(in.Name) {
		return in, errors.New("name must be the name of a listed skill")
	}
	return in, nil
}

func loadSkill(ctx context.Context, env *Env, name string) (*skills.Bundle, error) {
	if env.Skills == nil {
		return nil, errors.New("skills are not available in this session")
	}
	b, ok, err := env.Skills.Load(ctx, name)
	if err != nil {
		return nil, err
	}
	if !ok {
		return nil, errors.New("no skill named " + name + " is available")
	}
	return b, nil
}

func (UseSkill) Spec() llm.ToolSpec { return skills.UseSpec }
func (UseSkill) ReadOnly() bool     { return true }
func (UseSkill) Subject(input json.RawMessage) string {
	in, _ := skillInput(input)
	return in.Name
}
func (UseSkill) Run(ctx context.Context, env *Env, input json.RawMessage) (string, error) {
	in, err := skillInput(input)
	if err != nil {
		return "", err
	}
	b, err := loadSkill(ctx, env, in.Name)
	if err != nil {
		return "", err
	}
	out := skills.Render(b, false, 0)
	if env.SkillScripts == nil {
		out += "Scripts in this skill can't be run here (skills.scripts is off); use its instructions without them.\n"
	}
	return out, nil
}

func (ReadSkillFile) Spec() llm.ToolSpec { return skills.ReadSpec }
func (ReadSkillFile) ReadOnly() bool     { return true }
func (ReadSkillFile) Subject(input json.RawMessage) string {
	in, _ := skillInput(input)
	return in.Name + "/" + in.Path
}
func (ReadSkillFile) Run(ctx context.Context, env *Env, input json.RawMessage) (string, error) {
	in, err := skillInput(input)
	if err != nil {
		return "", err
	}
	b, err := loadSkill(ctx, env, in.Name)
	if err != nil {
		return "", err
	}
	return skills.ReadFile(b, in.Path)
}

func (RunSkillScript) Spec() llm.ToolSpec { return skills.ScriptSpec }
func (RunSkillScript) ReadOnly() bool     { return false }
func (RunSkillScript) Subject(input json.RawMessage) string {
	in, _ := skillInput(input)
	return strings.TrimSpace(in.Name + "/" + in.Script + " " + strings.Join(in.Args, " "))
}
func (RunSkillScript) Run(ctx context.Context, env *Env, input json.RawMessage) (string, error) {
	in, err := skillInput(input)
	if err != nil {
		return "", err
	}
	if env.SkillScripts == nil {
		return "", errors.New("skill scripts are turned off on this server")
	}
	b, err := loadSkill(ctx, env, in.Name)
	if err != nil {
		return "", err
	}
	out, ok, err := env.SkillScripts.Run(ctx, env.Root, env.RootPath, b, in.Script, in.Args)
	if err != nil {
		return "", err
	}
	if !ok {
		return out, &ExitError{Code: 1}
	}
	return out, nil
}

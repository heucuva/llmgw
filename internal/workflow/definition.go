package workflow

import (
	"errors"
	"fmt"
	"regexp"
	"slices"
	"strings"

	"github.com/heucuva/llmgw/internal/units"
)

const (
	first       = "first"
	parallel    = "parallel"
	fallback    = "fallback"
	defaultRole = "default"
	Review      = "repository-review"
)

var identifier = regexp.MustCompile(`^[A-Za-z0-9_][A-Za-z0-9_-]*$`)

type Definition struct {
	Name        string `json:"name"`
	Description string `json:"description,omitempty"`
	Steps       []Step `json:"steps"`
}

type Step struct {
	Name              string         `json:"name"`
	Type              string         `json:"type"`
	DependsOn         []string       `json:"depends_on,omitempty"`
	ForEach           string         `json:"for_each,omitempty"`
	Run               string         `json:"run,omitempty"`
	Prompt            string         `json:"prompt,omitempty"`
	Role              string         `json:"role,omitempty"`
	Execution         string         `json:"execution,omitempty"`
	Source            string         `json:"source,omitempty"`
	Verify            string         `json:"verify,omitempty"`
	RollbackOnFailure *bool          `json:"rollback_on_failure,omitempty"`
	Timeout           units.Duration `json:"timeout,omitempty"`
}

func validMode(mode string) bool {
	return mode == "" || mode == first || mode == parallel || mode == fallback
}

func (step Step) validate() error {
	if !identifier.MatchString(step.Name) || step.Timeout < 0 || !validMode(step.Execution) {
		return errors.New("invalid name, timeout or execution mode")
	}

	if step.Type != "query" && (step.Role != "" || step.Execution != "") ||
		step.Type != "shell" && step.Run != "" ||
		step.Type != "query" && step.Type != "store" && step.Prompt != "" ||
		step.Type != "apply" && (step.Source != "" || step.Verify != "" || step.RollbackOnFailure != nil) {
		return errors.New("fields do not match the step type")
	}

	switch step.Type {
	case "shell":
		if strings.TrimSpace(step.Run) == "" {
			return errors.New("shell requires run")
		}
	case "query", "store":
		if strings.TrimSpace(step.Prompt) == "" {
			return errors.New("prompt is required")
		}
	case "apply":
		if step.Source == "" || !slices.Contains(step.DependsOn, step.Source) || step.ForEach != "" {
			return errors.New("apply requires a source in depends_on and cannot iterate")
		}
	default:
		return fmt.Errorf("unknown step type %q", step.Type)
	}

	return nil
}

func (definition Definition) ordered() ([]Step, error) {
	if !identifier.MatchString(definition.Name) || len(definition.Steps) == 0 {
		return nil, errors.New("workflow needs a valid name and at least one step")
	}

	steps := make(map[string]Step)
	for _, step := range definition.Steps {
		if _, exists := steps[step.Name]; exists {
			return nil, fmt.Errorf("duplicate step %q", step.Name)
		}

		if err := step.validate(); err != nil {
			return nil, fmt.Errorf("step %s: %w", step.Name, err)
		}

		steps[step.Name] = step
	}

	var ordered []Step
	visited := make(map[string]bool)
	var visit func(string) error
	visit = func(name string) error {
		if done, seen := visited[name]; seen {
			if !done {
				return fmt.Errorf("dependency cycle at %q", name)
			}

			return nil
		}

		step, exists := steps[name]
		if !exists {
			return fmt.Errorf("unknown dependency %q", name)
		}

		visited[name] = false
		for index, dep := range step.DependsOn {
			if slices.Contains(step.DependsOn[:index], dep) {
				return fmt.Errorf("duplicate dependency %q", dep)
			}

			if err := visit(dep); err != nil {
				return err
			}
		}

		visited[name] = true
		ordered = append(ordered, step)
		return nil
	}

	for _, step := range definition.Steps {
		if err := visit(step.Name); err != nil {
			return nil, err
		}
	}

	return ordered, nil
}

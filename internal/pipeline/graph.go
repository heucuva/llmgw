package pipeline

import (
	"errors"
	"fmt"
	"regexp"
	"slices"
)

var identifier = regexp.MustCompile(`^[A-Za-z0-9_][A-Za-z0-9_-]*$`)

func ValidName(name string) bool {
	return identifier.MatchString(name)
}

type Step interface {
	Node() (string, []string)
	Validate() error
}

func Compile[Stage Step](name string, stages []Stage) ([]Stage, error) {
	if !ValidName(name) || len(stages) == 0 {
		return nil, errors.New("workflow needs a valid name and at least one step")
	}

	steps := make(map[string]Stage, len(stages))
	for _, step := range stages {
		id, _ := step.Node()
		if !ValidName(id) {
			return nil, fmt.Errorf("invalid step name %q", id)
		}

		if _, exists := steps[id]; exists {
			return nil, fmt.Errorf("duplicate step %q", id)
		}

		if err := step.Validate(); err != nil {
			return nil, fmt.Errorf("step %s: %w", id, err)
		}

		steps[id] = step
	}

	var ordered []Stage
	visited := make(map[string]bool)
	var visit func(string) error
	visit = func(id string) error {
		if done, seen := visited[id]; seen {
			if !done {
				return fmt.Errorf("dependency cycle at %q", id)
			}

			return nil
		}

		step, exists := steps[id]
		if !exists {
			return fmt.Errorf("unknown dependency %q", id)
		}

		visited[id] = false
		_, dependencies := step.Node()
		for index, dep := range dependencies {
			if slices.Contains(dependencies[:index], dep) {
				return fmt.Errorf("duplicate dependency %q", dep)
			}

			if err := visit(dep); err != nil {
				return err
			}
		}

		visited[id] = true
		ordered = append(ordered, step)
		return nil
	}

	for _, step := range stages {
		id, _ := step.Node()
		if err := visit(id); err != nil {
			return nil, err
		}
	}

	return ordered, nil
}

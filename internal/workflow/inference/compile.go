package inference

import (
	"errors"
	"fmt"
	"slices"

	"github.com/heucuva/llmgw/internal/pipeline"
)

func Compile[Label ~string](name string, steps []Step[Label], roles []string) (Program[Label], error) {
	var program Program[Label]
	ordered, err := pipeline.Compile(name, steps)
	if err != nil {
		return program, err
	}

	sinks := make(map[string]bool)
	var previous string
	for _, step := range ordered {
		sinks[step.Name] = true
		for _, dep := range step.DependsOn {
			delete(sinks, dep)
		}

		switch step.Type {
		case Direct:
			if len(ordered) != 1 {
				return program, errors.New("direct must be the only step")
			}
		case Query:
			if step.Role != "" && !slices.Contains(roles, step.Role) {
				return program, fmt.Errorf("unknown query role %q", step.Role)
			}

			if previous != "" {
				return program, errors.New("query steps must precede the planner")
			}

			program.Queries = append(program.Queries, step)
		case Plan, Planner:
			if previous != "" {
				return program, errors.New("multiple planners")
			}

			previous = step.Name
			if step.Type == Planner {
				program.Stages = expandPlanner(step, ordered)
			} else {
				program.Stages = append(program.Stages, step)
			}
		default:
			if previous == "" || !slices.Equal(step.DependsOn, []string{previous}) {
				return program, fmt.Errorf("%s must depend on the preceding stage", step.Name)
			}

			if last := program.Stages[len(program.Stages)-1].Name; last != previous {
				step.DependsOn = []string{last}
			}

			previous = step.Name
			program.Stages = append(program.Stages, step)
		}
	}

	if len(sinks) != 1 {
		return program, errors.New("workflow must have one final result")
	}

	if len(program.Stages) != 0 {
		operations := []string{Plan, Build, Execute, Synthesize}
		if program.Stages[len(program.Stages)-1].Type == Review {
			operations = append(operations, Review)
		}

		if !slices.EqualFunc(program.Stages, operations, func(step Step[Label], kind string) bool { return step.Type == kind }) {
			return program, errors.New("expected plan -> build -> execute -> synthesize with optional review")
		}
	}

	return program, nil
}

package gateway

import (
	"crypto/sha256"
	"errors"
	"fmt"
	"slices"
	"strings"

	"github.com/heucuva/llmgw/internal/units"
	"github.com/heucuva/llmgw/internal/workflow/inference"
)

type WorkflowDefinition struct {
	Description        string                     `json:"description,omitempty"`
	ReadLoop           WorkflowReadLimits         `json:"read_loop,omitzero"`
	Inputs             map[string]inference.Input `json:"inputs,omitempty"`
	Roles              []string                   `json:"roles,omitzero"`
	ClientDelegation   *bool                      `json:"client_delegation,omitempty"`
	TaskPrompt         string                     `json:"task_prompt,omitempty"`
	ClientPrompt       string                     `json:"client_prompt,omitempty"`
	RevisionPrompt     string                     `json:"revision_prompt,omitempty"`
	Disabled           bool                       `json:"disabled"`
	Deleted            bool                       `json:"deleted,omitempty"`
	Steps              []WorkflowStep             `json:"steps,omitempty"`
	MaxConcurrent      int                        `json:"max_concurrent,omitempty"`
	MaxQueued          *int                       `json:"max_queued,omitempty"`
	MaxTasks           int                        `json:"max_tasks"`
	TaskTimeout        *units.Duration            `json:"task_timeout"`
	Priorities         map[string]int             `json:"priorities,omitzero"`
	RoleRoutes         map[string]Workload        `json:"role_routes,omitzero"`
	ClientContract     string                     `json:"client_contract,omitempty"`
	EventLimit         *int                       `json:"event_limit,omitempty"`
	TodoTool           string                     `json:"todo_tool,omitempty"`
	WorkerPrompt       string                     `json:"worker_prompt,omitempty"`
	RequireFirstAction *bool                      `json:"require_first_action,omitempty"`
}

func (definition WorkflowDefinition) signature() string {
	definition.Steps = inference.SignatureSteps(definition.Steps)
	return fmt.Sprintf("%x", sha256.Sum256(planJSON(definition)))
}

func (definition WorkflowDefinition) resolveInputs(values map[string]string) (workflowSelection, error) {
	for name := range values {
		if _, ok := definition.Inputs[name]; !ok {
			return workflowSelection{}, fmt.Errorf("unknown workflow input %q", name)
		}
	}

	if len(definition.Inputs) == 0 {
		return workflowSelection{}, nil
	}

	selection := workflowSelection{pools: make(map[string]string, len(definition.Inputs))}
	for name, input := range definition.Inputs {
		value, supplied := values[name]
		if !supplied {
			value = input.Default
		}

		index := slices.IndexFunc(input.Options, func(option inference.Option) bool { return option.Value == value })
		if index < 0 {
			return workflowSelection{}, fmt.Errorf("invalid option for workflow input %q", name)
		}

		option := input.Options[index]
		selection.pools[name] = option.PoolName()
		if option.Route == inference.ClassifierRoute {
			selection.classify = true
		}
	}

	return selection, nil
}

func (definition WorkflowDefinition) compile(name string, policy PlannerPolicy) (*compiledWorkflow, error) {
	for key, input := range definition.Inputs {
		if !routeName.MatchString(key) || !slices.ContainsFunc(definition.Steps, func(step WorkflowStep) bool { return step.PoolFrom == key }) {
			return nil, fmt.Errorf("invalid or unused workflow input %q", key)
		}

		if err := input.Validate(); err != nil {
			return nil, fmt.Errorf("inputs.%s: %w", key, err)
		}
	}

	for _, step := range definition.Steps {
		if step.PoolFrom == "" {
			continue
		}

		input, ok := definition.Inputs[step.PoolFrom]
		if !ok {
			return nil, fmt.Errorf("step %s: unknown pool_from input %q", step.Name, step.PoolFrom)
		}

		if step.Type != directFlow && slices.ContainsFunc(input.Options, func(option inference.Option) bool { return option.Route == inference.ClassifierRoute }) {
			return nil, fmt.Errorf("step %s: classifier routing requires a direct step", step.Name)
		}
	}

	if *definition.EventLimit < 0 {
		return nil, errors.New("event_limit must be nonnegative")
	}
	if definition.MaxConcurrent < 1 || definition.MaxConcurrent > policy.MaxComponents || *definition.MaxQueued < 0 || definition.MaxTasks < 0 || definition.TaskTimeout != nil && *definition.TaskTimeout <= 0 {
		return nil, errors.New("invalid task limits or max_concurrent exceeds planner.max_components")
	}
	for _, value := range []string{definition.WorkerPrompt, definition.TodoTool, definition.TaskPrompt, definition.ClientPrompt, definition.RevisionPrompt} {
		if strings.TrimSpace(value) == "" {
			return nil, errors.New("blank workflow prompt or todo_tool")
		}
	}
	if len(definition.Roles) == 0 {
		return nil, errors.New("expected at least one role")
	}
	for index, role := range definition.Roles {
		if !routeName.MatchString(role) || slices.Contains(definition.Roles[:index], role) {
			return nil, fmt.Errorf("invalid or duplicate role %q", role)
		}
	}
	for role := range definition.Priorities {
		if !slices.Contains(definition.Roles, role) {
			return nil, fmt.Errorf("unknown priority role %q", role)
		}
	}
	switch definition.ClientContract {
	case "auto", "progress", "none":
	case "todo":
		if policy.ClientTools[definition.TodoTool] != progressTool {
			return nil, errors.New("todo_tool must be a configured progress tool")
		}
	default:
		return nil, errors.New("invalid client_contract")
	}

	program, err := inference.Compile(name, definition.Steps, definition.Roles)
	if err != nil {
		return nil, err
	}

	if len(program.Queries)-definition.MaxConcurrent > *definition.MaxQueued || definition.MaxTasks > 0 && len(program.Queries) > definition.MaxTasks {
		return nil, errors.New("query graph exceeds task limits")
	}

	return &compiledWorkflow{
		WorkflowDefinition: definition,
		schema:             taskSchema(definition.Roles),
		program:            program,
		signature:          definition.signature(),
	}, nil
}

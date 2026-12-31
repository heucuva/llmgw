package gateway

import (
	"cmp"
	"crypto/rand"
	"encoding/json"
	"errors"
	"slices"

	"github.com/heucuva/llmgw/internal/documents"
	"github.com/heucuva/llmgw/internal/workflow/inference"
)

type workflowRun struct {
	workflowProgress
	Pools      map[string]string `json:"pools,omitempty"`
	Sequence   int               `json:"sequence,omitempty"`
	LastTodo   string            `json:"last_todo,omitempty"`
	Signature  string            `json:"definition"`
	Concurrent int               `json:"max_concurrent"`
	Queued     int               `json:"max_queued"`
	Admitted   int               `json:"admitted"`
	Prepared   bool              `json:"prepared"`
}

func (gateway *router) bindRun(plan *planState, control planControl) error {
	if gateway.registry == nil {
		return nil
	}
	flow := gateway.registry.definitions[plan.Workflow]
	if plan.Run != nil && (flow == nil || flow.signature != plan.Run.Signature) {
		return documents.ErrMissing
	}
	if flow == nil {
		if control.concurrent != 0 || control.queued != nil {
			return errors.New("task limits require a named workflow")
		}
		return nil
	}
	plan.flow = flow
	if plan.Run == nil {
		if control.pools == nil && len(flow.Inputs) != 0 {
			defaults, err := flow.resolveInputs(nil)
			if err != nil {
				return err
			}

			control.pools = defaults.pools
		}

		plan.Run = &workflowRun{workflowProgress: workflowProgress{ID: rand.Text(), Workflow: plan.Workflow}, Signature: flow.signature, Concurrent: flow.MaxConcurrent, Queued: *flow.MaxQueued}
		plan.Run.Pools = control.pools
		plan.WorkerPrompt = plan.policy(gateway.planning).WorkerPrompt
		for _, step := range flow.program.Queries {
			plan.Components = append(plan.Components, component{
				ID: step.Name, Title: step.Name, Static: true, Work: step.Workload,
				Role: step.Role, Depends: step.DependsOn, TargetPool: step.TargetPool(plan.Run.Pools),
			})
		}
		plan.Run.Admitted = len(flow.program.Queries)
	}
	if control.concurrent > 0 {
		plan.Run.Concurrent = min(plan.Run.Concurrent, control.concurrent)
	}
	if control.queued != nil {
		plan.Run.Queued = min(plan.Run.Queued, *control.queued)
	}
	if err := plan.checkAdmission(0); err != nil {
		return err
	}
	return plan.negotiate(gateway.planning)
}

func (plan *planState) checkAdmission(additional int) error {
	if plan.Run == nil {
		return nil
	}
	var outstanding int
	for _, part := range plan.Components {
		if !part.Done {
			outstanding++
		}
	}

	return inference.CheckAdmission(plan.Run.Admitted, outstanding, additional, plan.flow.MaxTasks, plan.Run.Concurrent, plan.Run.Queued)
}

func (plan *planState) queryMessages(part *component) ([]planTurn, error) {
	index := slices.IndexFunc(plan.flow.program.Queries, func(step WorkflowStep) bool { return step.Name == part.ID })
	if index < 0 {
		return nil, errors.New("missing query definition")
	}
	inputs := make(map[string]json.RawMessage)
	for _, name := range part.Depends {
		prior := plan.taskByID(name)
		if prior == nil || !prior.Done || prior.Failed || len(prior.Messages) == 0 {
			return nil, errors.New("missing query prerequisite")
		}
		inputs[name] = prior.Messages[len(prior.Messages)-1].Content
	}
	messages := []planTurn{textTurn("system", plan.flow.program.Queries[index].Prompt)}
	messages = append(messages, plan.Messages...)
	if len(inputs) != 0 {
		messages = append(messages, textTurn("user", string(planJSON(map[string]any{"prerequisites": inputs}))))
	}
	return messages, nil
}

func (tools *planTools) Join(dependencies []string, final bool) error {
	plan := tools.plan
	if len(plan.Blocked) > 0 {
		return planFailure("workflow query failed")
	}

	plan.Run.Prepared = true
	if final {
		last := plan.Completed[len(plan.Completed)-1]
		plan.Messages = append(plan.Messages, last.Messages[len(last.Messages)-1])
		return nil
	}

	inputs := make(map[string]json.RawMessage)
	for _, name := range dependencies {
		prior := plan.taskByID(name)
		inputs[name] = prior.Messages[len(prior.Messages)-1].Content
	}
	plan.Messages = append(plan.Messages, textTurn("user", string(planJSON(map[string]any{"prerequisites": inputs}))))
	return nil
}

func (plan *planState) policy(base planningPolicy) planningPolicy {
	if plan.flow != nil {
		base.TaskPrompt = plan.flow.TaskPrompt
		base.ClientPrompt = plan.flow.ClientPrompt
		base.RevisionPrompt = plan.flow.RevisionPrompt
		base.WorkerPrompt = plan.flow.WorkerPrompt
		base.RequireFirstAction = plan.flow.RequireFirstAction
		for _, step := range plan.flow.program.Stages {
			switch step.Type {
			case inference.Plan:
				base.Prompt = cmp.Or(step.Prompt, base.Prompt)
			case inference.Build:
				base.TaskPrompt = cmp.Or(step.Prompt, base.TaskPrompt)
			case inference.Execute:
				base.WorkerPrompt = cmp.Or(step.Prompt, base.WorkerPrompt)
			case inference.Review:
				base.ReviewPrompt = cmp.Or(step.Prompt, base.ReviewPrompt)
			}
		}
	}
	return base
}

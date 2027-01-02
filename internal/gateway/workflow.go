package gateway

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"strconv"
	"strings"

	"github.com/heucuva/llmgw/internal/codec"
	"github.com/heucuva/llmgw/internal/workflow/inference"
)

const (
	agentTool    = "subagent"
	progressTool = "progress"
	reviewRole   = "review"
)

var taskRoles = []string{
	"research",
	"implementation",
	"testing",
	reviewRole,
	"synthesis",
}

var adaptiveTaskSchema = taskSchema(taskRoles)

func taskSchema(roles []string) json.RawMessage {
	return planJSON(map[string]any{
		"type":                 "object",
		"additionalProperties": false,
		"required":             []string{"task"},
		"properties": map[string]any{
			"task":       map[string]string{"type": "string"},
			"title":      map[string]string{"type": "string"},
			"id":         map[string]string{"type": "string"},
			"parent":     map[string]string{"type": "string"},
			"role":       map[string]any{"type": "string", "enum": roles},
			"criteria":   map[string]string{"type": "string"},
			"depends_on": map[string]any{"type": "array", "items": map[string]string{"type": "string"}},
		},
	})
}

func (plan *planState) roles() []string {
	if plan.flow != nil {
		return plan.flow.Roles
	}

	return taskRoles
}

func validRole(role string) bool {
	return slices.Contains(taskRoles, role)
}

func (plan *planState) coordinatorPrompt(policy planningPolicy) string {
	labels := strings.NewReplacer("{roles}", strings.Join(plan.roles(), ", "), "{max_concurrent}", strconv.Itoa(plan.concurrency(policy)))
	prompt := policy.Prompt + "\n" + labels.Replace(policy.TaskPrompt) + "\n" + policy.WorkflowLabel + ": " + plan.Workflow
	prompt += coordinationHint(policy.ClientPrompt, policy.ClientTools, plan.Tools, nil)

	appendIDs := func(label string, parts []component) {
		ids := make([]string, 0, len(parts))
		for _, part := range parts {
			if part.ID != "" {
				ids = append(ids, part.ID)
			}
		}

		if len(ids) != 0 {
			prompt += "\n" + label + ": " + string(planJSON(ids))
		}
	}

	appendIDs(policy.CompletedLabel, plan.Completed)
	appendIDs(policy.OutstandingLabel, plan.Blocked)
	return prompt
}

func coordinationHint(prompt string, kinds map[string]string, tools []planTool, selected []string) string {
	available := make(map[string]string)
	for _, tool := range tools {
		name := tool.Function.Name
		if kind := kinds[name]; kind != "" && (selected == nil || slices.Contains(selected, name)) {
			available[name] = kind
		}
	}

	if len(available) == 0 {
		return ""
	}

	return "\n" + prompt + "\n" + string(planJSON(available))
}

func (gateway *router) reviewDraft(ctx context.Context, owner string, plan *planState, draft planTurn, activity requestLog) (int, error) {
	var requests []string
	var evidence []map[string]any
	clientCalls := make(map[string]string)
	for _, turn := range plan.Messages {
		switch turn.Role {
		case "user":
			requests = append(requests, turnText(turn))
		case "assistant":
			for _, call := range turn.ToolCalls {
				if !strings.HasPrefix(call.Function.Name, "llmgw_") {
					clientCalls[call.ID] = call.Function.Name
				}
			}
		case "tool":
			if name := clientCalls[turn.ToolCallID]; name != "" {
				evidence = append(evidence, map[string]any{"tool": name, "result": turn.Content})
				delete(clientCalls, turn.ToolCallID)
			}
		}
	}

	for _, part := range plan.Completed {
		evidence = append(evidence, map[string]any{"id": part.ID, "criteria": part.Criteria, "result": part.Messages[len(part.Messages)-1].Content})
	}

	input := planJSON(map[string]any{
		"requests": requests,
		"draft":    draft.Content,
		"evidence": evidence,
	})
	reviewer := component{Role: reviewRole, Messages: []planTurn{
		textTurn("system", plan.policy(gateway.planning).ReviewPrompt), textTurn("user", string(input)),
	}}
	if plan.flow != nil {
		step := plan.flow.program.Stage(inference.Review)
		reviewer.Work = step.Workload
		reviewer.TargetPool = step.TargetPool(plan.Run.Pools)
	}
	isolated := planState{
		API:      plan.API,
		Options:  plan.Options,
		flow:     plan.flow,
		Workflow: plan.Workflow,
	}
	if status, err := gateway.runComponent(ctx, owner, &isolated, &reviewer, reviewer.Messages, false, activity); err != nil {
		return status, err
	}

	if reviewer.Failed {
		return http.StatusBadGateway, planFailure("independent review failed")
	}

	reviewer.Done = true
	plan.Completed = append(plan.Completed, reviewer)
	critique := reviewer.Messages[len(reviewer.Messages)-1].Content
	plan.Messages = append(plan.Messages, textTurn("user", string(planJSON(map[string]any{"critique": critique}))))
	plan.Reviewed = true
	return 0, nil
}

func (plan *planState) taskByID(id string) *component {
	for _, parts := range [][]component{plan.Components, plan.Completed} {
		for index := range parts {
			if parts[index].ID == id {
				return &parts[index]
			}
		}
	}

	return nil
}

type assignmentRef struct {
	Turn int `json:"turn"`
	Call int `json:"call"`
}

func (source assignmentRef) String() string {
	return fmt.Sprintf("planner/%d/%d", source.Turn+1, source.Call+1)
}

func (source assignmentRef) task(messages []planTurn) (string, error) {
	if source.Turn < 0 || source.Turn >= len(messages) {
		return "", errors.New("missing planner source turn")
	}

	turn := messages[source.Turn]
	if turn.Role != "assistant" || source.Call < 0 || source.Call >= len(turn.ToolCalls) {
		return "", errors.New("missing planner source call")
	}

	call := turn.ToolCalls[source.Call]
	var args struct{ Task string }
	if call.Function.Name != "llmgw_delegate" || json.Unmarshal([]byte(call.Function.Arguments), &args) != nil || strings.TrimSpace(args.Task) == "" {
		return "", errors.New("invalid planner source assignment")
	}

	return args.Task, nil
}

func (plan *planState) taskGraph() inference.Graph {
	metadata := func(parts []component) []inference.Task {
		tasks := make([]inference.Task, len(parts))
		for index := range parts {
			part := &parts[index]
			tasks[index] = inference.Task{
				ID: part.ID, Parent: part.Parent, Role: part.Role, Criteria: part.Criteria,
				Depends: part.Depends, Done: part.Done, Failed: part.Failed, Busy: part.running,
			}
		}

		return tasks
	}

	return inference.Graph{
		Round: plan.Rounds, Roles: plan.roles(), Active: metadata(plan.Components),
		Blocked: metadata(plan.Blocked), Results: metadata(plan.Completed),
	}
}

func (plan *planState) queueDelegations(calls []functionCall, policy planningPolicy) error {
	graph := plan.taskGraph()
	var batch []component
	for index, call := range calls {
		if call.Function.Name != "llmgw_delegate" {
			continue
		}

		source := assignmentRef{Turn: len(plan.Messages), Call: index}
		part, err := plan.decodeAssignment(&graph, call, source, policy)
		if err != nil {
			return fmt.Errorf("llmgw_delegate at call %d: %w",
				index+1,
				err)
		}

		batch = append(batch, part)
	}

	if err := plan.checkAdmission(len(batch)); err != nil {
		return err
	}

	if plan.Run != nil {
		plan.Run.Admitted += len(batch)
	}

	if len(batch) > 0 {
		plan.Components = append(plan.Components, batch...)
		plan.Delegated = true
		if plan.Workflow != "" && plan.WorkerPrompt == "" {
			plan.WorkerPrompt = policy.WorkerPrompt
		}
	}

	return nil
}

func (plan *planState) decodeAssignment(graph *inference.Graph, call functionCall, source assignmentRef, policy planningPolicy) (component, error) {
	var args struct {
		Task, Title, ID, Parent, Role, Criteria string
		Depends                                 []string `json:"depends_on"`
	}
	if plan.Workflow != "" && int64(len(call.Function.Arguments)) > int64(policy.ComponentBytes) {
		return component{}, fmt.Errorf("arguments exceed %d bytes", policy.ComponentBytes)
	}

	if codec.Decode([]byte(call.Function.Arguments), &args) != nil || strings.TrimSpace(args.Task) == "" {
		return component{}, errors.New("use the declared argument schema and provide a nonblank task")
	}

	if int64(len(args.Task)) > int64(policy.ComponentBytes) {
		return component{}, fmt.Errorf("task exceeds %d bytes", policy.ComponentBytes)
	}

	part := component{Source: &source, CallID: call.ID, Title: policy.preview(args.Title)}
	if plan.Workflow == "" {
		if args.ID != "" || args.Parent != "" || args.Role != "" || args.Criteria != "" || args.Depends != nil {
			return component{}, errors.New("adaptive delegation requires an adaptive workflow")
		}

		return part, nil
	}

	retry, err := graph.Add(inference.Task{
		ID: args.ID, Parent: args.Parent, Role: args.Role, Criteria: args.Criteria, Depends: args.Depends,
	})
	if err != nil {
		return component{}, err
	}

	task := graph.Active[len(graph.Active)-1]
	part.ID, part.Parent, part.Role = task.ID, task.Parent, task.Role
	part.Criteria, part.Depends = task.Criteria, task.Depends
	if plan.flow != nil {
		part.TargetPool = plan.flow.program.Stage(inference.Execute).TargetPool(plan.Run.Pools)
	}

	if retry >= 0 && plan.Blocked[retry].Source != nil {
		part.Source, part.Retry = plan.Blocked[retry].Source, &source
	}

	return part, nil
}

func (plan *planState) componentMessages(part *component) ([]planTurn, error) {
	if part.Static {
		return plan.queryMessages(part)
	}
	if part.Source == nil {
		return part.Messages, nil
	}

	task, err := part.Source.task(plan.Messages)
	if err != nil {
		return nil, err
	}

	var messages []planTurn
	for _, turn := range plan.Messages[:part.Source.Turn] {
		if turn.Role == "system" || turn.Role == "developer" {
			messages = append(messages, turn)
		}
	}

	if plan.Workflow != "" {
		inputs := make(map[string]json.RawMessage, len(part.Depends))
		for _, id := range part.Depends {
			prior := plan.taskByID(id)
			if prior == nil || !prior.Done || prior.Failed || len(prior.Messages) == 0 {
				return nil, errors.New("missing prerequisite result")
			}

			inputs[id] = prior.Messages[len(prior.Messages)-1].Content
		}

		assignment := map[string]any{
			"source": part.Source.String(), "id": part.ID, "task": task, "role": part.Role,
			"criteria": part.Criteria, "prerequisites": inputs,
		}
		if part.Retry != nil {
			guidance, err := part.Retry.task(plan.Messages)
			if err != nil {
				return nil, err
			}

			if guidance != task {
				assignment["retry_guidance"] = guidance
			}
		}

		messages = append(messages, textTurn("system", plan.WorkerPrompt))
		task = string(planJSON(assignment))
	}

	messages = append(messages, textTurn("user", task))
	return append(messages, part.Messages...), nil
}

func workerBlocked(answer planTurn) bool {
	text := strings.TrimSpace(turnText(answer))
	if !strings.HasPrefix(text, "{") {
		return false
	}

	var report struct {
		Status string `json:"llmgw_status"`
	}
	return json.Unmarshal([]byte(text), &report) == nil && report.Status == "blocked"
}

func (plan *planState) concurrency(policy planningPolicy) int {
	if plan.Run != nil {
		return plan.Run.Concurrent
	}
	if plan.Workflow == delegateFlow || string(plan.Options["parallel_tool_calls"]) == "false" {
		return 1
	}

	return cmp.Or(policy.MaxComponents, defaultComponents)
}

func (plan *planState) readyComponents(policy planningPolicy) []int {
	limit := plan.concurrency(policy)
	if plan.Run == nil && len(plan.Pending) > 0 && (plan.Workflow == delegateFlow || string(plan.Options["parallel_tool_calls"]) == "false") {
		return nil
	}

	if len(plan.Components) == 0 {
		return nil
	}

	graph := plan.taskGraph()
	for _, call := range plan.Pending {
		if call.Component >= 0 && call.Component < len(graph.Active) {
			graph.Active[call.Component].Busy = true
		}
	}

	for index := range plan.Components {
		part := &plan.Components[index]
		if part.Worker != "" || plan.Workflow == "" {
			graph.Active[index].Depends = nil
		}

		if plan.NextCalls != nil {
			source := part.Source
			if part.Retry != nil {
				source = part.Retry
			}

			if source != nil && source.Turn == plan.NextCalls.Turn && source.Call >= plan.NextCalls.Call {
				graph.Active = graph.Active[:index]
				break
			}
		}
	}

	var priorities map[string]int
	if plan.flow != nil {
		priorities = plan.flow.Priorities
	}

	waiting := graph.Ready(limit, priorities, func(index int, id string) {
		part := &plan.Components[index]
		part.Failed, part.Done = true, true
		if !part.Static {
			report := planJSON(map[string]string{"status": "blocked", "prerequisite": id})
			plan.Messages = append(plan.Messages, planTurn{Role: "tool", ToolCallID: part.CallID, Content: planJSON(string(report))})
		}
	})
	for _, index := range waiting {
		part := &plan.Components[index]
		if part.Source != nil || part.Static || part.Worker != "" || plan.Workflow == "" {
			continue
		}

		inputs := make(map[string]json.RawMessage)
		for _, id := range part.Depends {
			prior := plan.taskByID(id)
			inputs[id] = prior.Messages[len(prior.Messages)-1].Content
		}

		last := len(part.Messages) - 1
		task := planJSON(map[string]any{"task": turnText(part.Messages[last]), "role": part.Role, "criteria": part.Criteria, "prerequisites": inputs})
		part.Messages[last] = textTurn("system", policy.WorkerPrompt)
		part.Messages = append(part.Messages, textTurn("user", string(task)))
	}

	return waiting
}

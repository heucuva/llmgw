package gateway

import (
	"context"
	_ "embed"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"strings"

	"github.com/heucuva/go-llmgw/internal/codec"
)

const (
	agentTool    = "subagent"
	progressTool = "progress"
	reviewRole   = "review"
)

var (
	//go:embed prompts/client.md
	clientPromptDoc string
	//go:embed prompts/task.md
	taskPromptDoc string
	//go:embed prompts/delegation-retry.md
	delegationRetryPromptDoc string
	//go:embed prompts/worker.md
	workerPromptDoc string
	//go:embed prompts/review.md
	reviewPromptDoc string
	//go:embed prompts/revision.md
	revisionPromptDoc string

	defaultClientPrompt          = strings.Trim(clientPromptDoc, "\r\n")
	defaultTaskPrompt            = strings.Trim(taskPromptDoc, "\r\n")
	defaultDelegationRetryPrompt = strings.Trim(delegationRetryPromptDoc, "\r\n")
	defaultWorkerPrompt          = strings.Trim(workerPromptDoc, "\r\n")
	defaultReviewPrompt          = strings.Trim(reviewPromptDoc, "\r\n")
	defaultRevisionPrompt        = strings.Trim(revisionPromptDoc, "\r\n")
)

var taskRoles = []string{
	"research",
	"implementation",
	"testing",
	reviewRole,
	"synthesis",
}

var adaptiveTaskSchema = planJSON(map[string]any{
	"type":                 "object",
	"additionalProperties": false,
	"required":             []string{"task"},
	"properties": map[string]any{
		"task":       map[string]string{"type": "string"},
		"title":      map[string]string{"type": "string"},
		"id":         map[string]string{"type": "string"},
		"parent":     map[string]string{"type": "string"},
		"role":       map[string]any{"type": "string", "enum": taskRoles},
		"criteria":   map[string]string{"type": "string"},
		"depends_on": map[string]any{"type": "array", "items": map[string]string{"type": "string"}},
	},
})

func validRole(role string) bool {
	return slices.Contains(taskRoles, role)
}

func (plan *planState) coordinatorPrompt(policy planningPolicy) string {
	prompt := policy.Prompt + "\n" + policy.TaskPrompt + "\nWorkflow: " + plan.Workflow
	available := make(map[string]string)
	for _, tool := range plan.Tools {
		if kind := policy.ClientTools[tool.Function.Name]; kind != "" {
			available[tool.Function.Name] = kind
		}
	}

	if len(available) != 0 {
		prompt += "\n" + policy.ClientPrompt + "\n" + string(planJSON(available))
	}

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

	appendIDs("Completed task IDs (prerequisites only)", plan.Completed)
	appendIDs("Outstanding task IDs", plan.Blocked)
	return prompt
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
		textTurn("system", gateway.planning.ReviewPrompt), textTurn("user", string(input)),
	}}
	isolated := planState{API: plan.API, Options: plan.Options}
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

func (plan *planState) queueDelegations(calls []functionCall, policy planningPolicy) error {
	batch := *plan
	batch.Components = slices.Clip(plan.Components)
	for index, call := range calls {
		if call.Function.Name != "llmgw_delegate" {
			continue
		}

		source := assignmentRef{Turn: len(plan.Messages), Call: index}
		if err := batch.delegate(call, source, policy); err != nil {
			return fmt.Errorf("llmgw_delegate at call %d: %w", index+1, err)
		}

		batch.Delegated = true
	}

	plan.Components, plan.Delegated, plan.WorkerPrompt = batch.Components, batch.Delegated, batch.WorkerPrompt
	return nil
}

type completedTaskConflict struct {
	id string
}

func (conflict *completedTaskConflict) Error() string {
	return "duplicate adaptive task id; this task is already complete"
}

func (plan *planState) nextTaskID() string {
	for position := len(plan.Components) + 1; ; position++ {
		id := fmt.Sprintf("task-%d-%d", plan.Rounds, position)
		if plan.taskByID(id) == nil && !slices.ContainsFunc(plan.Blocked, func(part component) bool { return part.ID == id }) {
			return id
		}
	}
}

func (plan *planState) delegate(call functionCall, source assignmentRef, policy planningPolicy) error {
	var args struct {
		Task, Title, ID, Parent, Role, Criteria string
		Depends                                 []string `json:"depends_on"`
	}
	if plan.Workflow != "" && int64(len(call.Function.Arguments)) > int64(policy.ComponentBytes) {
		return fmt.Errorf("arguments exceed %d bytes", policy.ComponentBytes)
	}

	if codec.Decode([]byte(call.Function.Arguments), &args) != nil || strings.TrimSpace(args.Task) == "" {
		return errors.New("use the declared argument schema and provide a nonblank task")
	}

	if int64(len(args.Task)) > int64(policy.ComponentBytes) {
		return fmt.Errorf("task exceeds %d bytes", policy.ComponentBytes)
	}

	part := component{Source: &source, CallID: call.ID, Title: policy.preview(args.Title)}
	if plan.Workflow != "" {
		if args.ID == "" {
			args.ID = plan.nextTaskID()
		}

		switch {
		case args.Role != "" && !validRole(args.Role):
			return fmt.Errorf("invalid adaptive task role; use one of %s", strings.Join(taskRoles, ", "))
		case strings.TrimSpace(args.ID) != args.ID:
			return errors.New("adaptive task id must not have leading or trailing whitespace")
		}

		if prior := plan.taskByID(args.ID); prior != nil {
			if prior.Done && !prior.Failed {
				return &completedTaskConflict{id: prior.ID}
			}

			return errors.New("duplicate adaptive task id; each new task in this batch needs a distinct id")
		}

		for _, prior := range plan.Blocked {
			if prior.ID != args.ID {
				continue
			}

			args.Parent, args.Depends, args.Criteria = prior.Parent, prior.Depends, prior.Criteria
			if prior.Source != nil {
				part.Source, part.Retry = prior.Source, &source
			}

			if args.Role == "" {
				args.Role = prior.Role
			}
		}

		part.ID, part.Parent, part.Role, part.Criteria = args.ID, args.Parent, args.Role, args.Criteria
		if args.Parent != "" && !slices.Contains(args.Depends, args.Parent) {
			args.Depends = append(args.Depends, args.Parent)
		}

		for index, id := range args.Depends {
			if id == "" || plan.taskByID(id) == nil || slices.Contains(args.Depends[:index], id) {
				return errors.New("task dependencies must be distinct earlier task ids")
			}
		}

		part.Depends = args.Depends
		if plan.WorkerPrompt == "" {
			plan.WorkerPrompt = policy.WorkerPrompt
		}
	} else if args.ID != "" || args.Parent != "" || args.Role != "" || args.Criteria != "" || args.Depends != nil {
		return errors.New("adaptive delegation requires an adaptive workflow")
	}

	plan.Components = append(plan.Components, part)
	return nil
}

func (plan *planState) componentMessages(part *component) ([]planTurn, error) {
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

func (plan *planState) readyComponents(policy planningPolicy) []int {
	limit := policy.MaxComponents
	if plan.Workflow == delegateFlow || string(plan.Options["parallel_tool_calls"]) == "false" {
		if len(plan.Pending) > 0 {
			return nil
		}

		limit = 1
	}

	var waiting []int
tasks:
	for index := range plan.Components {
		part := &plan.Components[index]
		if part.Done || slices.ContainsFunc(plan.Pending, func(call pendingCall) bool { return call.Component == index }) {
			continue
		}

		if part.Worker == "" && plan.Workflow != "" {
			inputs := make(map[string]json.RawMessage)
			for _, id := range part.Depends {
				prior := plan.taskByID(id)
				if prior == nil || prior.Failed {
					part.Failed, part.Done = true, true
					report := planJSON(map[string]string{"status": "blocked", "prerequisite": id})
					plan.Messages = append(plan.Messages, planTurn{Role: "tool", ToolCallID: part.CallID, Content: planJSON(string(report))})
					continue tasks
				}

				if !prior.Done {
					continue tasks
				}

				if part.Source == nil {
					inputs[id] = prior.Messages[len(prior.Messages)-1].Content
				}
			}

			if part.Source == nil {
				last := len(part.Messages) - 1
				task := planJSON(map[string]any{"task": turnText(part.Messages[last]), "role": part.Role, "criteria": part.Criteria, "prerequisites": inputs})
				part.Messages[last] = textTurn("system", policy.WorkerPrompt)
				part.Messages = append(part.Messages, textTurn("user", string(task)))
			}
		}

		waiting = append(waiting, index)
		if len(waiting) == limit {
			break
		}
	}

	return waiting
}

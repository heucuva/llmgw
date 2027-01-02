package gateway

import (
	"context"
	"crypto/rand"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"net/http"
	"slices"
	"strconv"
	"strings"

	"github.com/heucuva/llmgw/internal/apikey"
	"github.com/heucuva/llmgw/internal/routing"
)

const workflowLabel = "workflow:"

type workflowChoices struct {
	prompt   string
	examples []WorkflowExample
	labels   map[string]string
	personal personalCatalog
	selected string
	chat     string
}

func (gateway *router) workflowChoices(entry apikey.Entry, facts workflowFacts) (*workflowChoices, error) {
	registry := gateway.registry
	choices := &workflowChoices{
		prompt:   registry.WorkflowPrompt,
		examples: gateway.prompts.WorkflowExamples,
		labels:   map[string]string{workflowLabel + listWorkflow: ""},
		chat:     directFlow,
	}
	if gateway.activeWorkflow(chatWorkflow, facts) != nil {
		choices.chat = chatWorkflow
	}

	if flow := gateway.activeWorkflow(agentWorkflow, facts); flow != nil {
		choices.labels[workflowLabel+agentWorkflow] = flow.Description
	} else if slices.Equal(choices.examples, defaultMessages.WorkflowExamples) {
		choices.examples = nil
	}

	for _, name := range registry.Selectable {
		if flow := gateway.activeWorkflow(name, facts); flow != nil && name != chatWorkflow {
			choices.labels[workflowLabel+name] = flow.Description
		}
	}

	if *registry.Personal && gateway.options.Keys != nil && entry.ID != "" && entry.Username != "" && !facts.Vision {
		personal, err := gateway.personalWorkflows(entry)
		if err != nil {
			return nil, err
		}

		choices.personal = personal
		if gateway.permissions.allows(entry.Username, scopeWrite) {
			choices.labels[workflowLabel+createWorkflow] = ""
		}

		for id, flow := range personal {
			choices.labels[workflowLabel+id] = flow.Description
		}
	}

	return choices, nil
}

func (choices *workflowChoices) decision(base routing.Prompt) routing.Prompt {
	labels := slices.Concat(base.Choices, slices.Sorted(maps.Keys(choices.labels)))
	base.Schema = routing.DecisionFormat("classification", "workload", labels)
	base.Messages = slices.Clone(base.Messages)
	content := base.Messages[0]["content"] + "\n" + strings.ReplaceAll(choices.prompt, "{workflows}", string(planJSON(choices.labels)))
	base.Messages[0] = map[string]string{"role": "system", "content": content}
	// Workload-only examples label code changes by difficulty, not intent.
	for _, example := range choices.examples {
		if slices.Contains(labels, example.Workload) {
			base.AddExample(example.Task, example.Workload)
		}
	}

	return base
}

func catalogWorkflow(name string) bool {
	return name == listWorkflow || name == createWorkflow || strings.Contains(name, "/")
}

func workflowBypassReason(api string, task taskInput, body map[string]json.RawMessage) string {
	if hasToolEntries(body["functions"]) {
		return "legacy_functions"
	}

	return planBypassReason(api, task, body)
}

func (gateway *router) listWorkflows(choices *workflowChoices, username string) string {
	var lines []string
	for _, name := range gateway.registry.Selectable {
		_, available := choices.labels[workflowLabel+name]
		if available || name == chatWorkflow && choices.chat == chatWorkflow {
			lines = append(lines, "- "+name+" (global)")
		}
	}

	lines = append(lines, "- "+listWorkflow+" (global)")
	if _, ok := choices.labels[workflowLabel+createWorkflow]; ok {
		lines = append(lines, "- "+createWorkflow+" (global)")
	}

	for id := range choices.personal {
		owner, _, _ := strings.Cut(id, "/")
		if owner == username {
			lines = append(lines, "- "+id+" (yours)")
		} else {
			lines = append(lines, "- "+id+" (shared by "+owner+")")
		}
	}

	slices.Sort(lines)
	return "Active workflows you can request:\n" + strings.Join(lines, "\n")
}

func (gateway *router) runCatalogWorkflow(ctx context.Context, entry apikey.Entry, choices *workflowChoices, name string, task taskInput, activity *requestLog) (planTurn, int, error) {
	if _, ok := choices.labels[workflowLabel+name]; !ok {
		return planTurn{}, http.StatusBadRequest, errNoWorkflow
	}

	if choices.selected != "" && choices.personal != nil {
		current, err := gateway.personalWorkflows(entry)
		if err != nil {
			return planTurn{}, http.StatusServiceUnavailable, errors.New("workflow catalog unavailable")
		}

		choices.personal = current
	}

	taskProgress(ctx).setWorkflow(name)
	activity.Header().Set(WorkflowHeader, name)
	activity.Header().Set(RunIDHeader, rand.Text())
	if name == listWorkflow {
		return textTurn("assistant", gateway.listWorkflows(choices, entry.Username)), http.StatusOK, nil
	}

	input := userRequest(task.user)
	steps := choices.personal[name].Steps
	var contextTurns []planTurn
	if name == createWorkflow {
		prompt := strings.ReplaceAll(gateway.registry.CreatePrompt, "{max_steps}", strconv.Itoa(gateway.planning.MaxComponents))
		steps = []WorkflowStep{{Type: queryStage, Prompt: prompt}}
		for _, turn := range task.turns[:len(task.turns)-1] {
			if turn.role == "user" {
				contextTurns = append(contextTurns, textTurn("user", userRequest(turn.text)))
			}
		}
	} else if len(steps) == 0 {
		return planTurn{}, http.StatusNotFound, errNoWorkflow
	}

	var output string
	for _, step := range steps {
		messages := append([]planTurn{textTurn("system", step.Prompt)}, contextTurns...)
		messages = append(messages, textTurn("user", input))
		if output != "" {
			messages = append(messages, textTurn("user", string(planJSON(map[string]string{"previous_result": output}))))
		}

		body := map[string]json.RawMessage{"messages": planJSON(messages), "stream": planJSON(false), "store": planJSON(false)}
		if name == createWorkflow {
			body["response_format"] = json.RawMessage(`{"type":"json_object"}`)
		}

		task, needs, err := gateway.workers.rules.inspectTask(ChatAPI, body)
		if err != nil {
			return planTurn{}, http.StatusBadRequest, err
		}

		needs.direct, needs.identity, needs.workflow = true, entry.ID, name
		selected, status, err := gateway.assign(ctx, ChatAPI, body, task, &needs, activity)
		if err != nil {
			return planTurn{}, status, err
		}

		turn, status, err := gateway.complete(ctx, &selected, body, &needs, &responseHistory{}, activity)
		activity.Header().Set(WorkloadHeader, string(selected.work))
		activity.Header().Set(EndpointHeader, selected.worker.Name)
		activity.Header().Set(PoolHeader, selected.worker.Pool)
		if err != nil {
			return planTurn{}, status, err
		}

		if len(turn.ToolCalls) != 0 || strings.TrimSpace(turnText(turn)) == "" {
			return planTurn{}, http.StatusBadGateway, errors.New("workflow requires a text-only result")
		}

		output = turnText(turn)
	}

	if name != createWorkflow {
		return textTurn("assistant", output), http.StatusOK, nil
	}

	slug, flow, err := personalDefinition([]byte(output), gateway.planning.MaxComponents)
	if err != nil {
		return planTurn{}, http.StatusBadGateway, errors.New("generated workflow failed validation; nothing saved")
	}

	id := entry.Username + "/" + slug
	err = withPersonalCatalog(gateway.options.Keys, true, func(catalog personalCatalog) error {
		if _, exists := catalog[id]; exists {
			return errWorkflowExists
		}

		catalog[id] = flow
		return ctx.Err()
	})
	if errors.Is(err, errWorkflowExists) {
		return planTurn{}, http.StatusConflict, errWorkflowExists
	}

	if err != nil {
		return planTurn{}, http.StatusServiceUnavailable, errors.New("could not save personal workflow")
	}

	return textTurn("assistant", fmt.Sprintf("Saved and activated private workflow %s. %s", id, flow.Description)), http.StatusOK, nil
}

package gateway

import (
	"cmp"
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"slices"

	"github.com/heucuva/llmgw/internal/apikey"
)

const (
	SnapshotHeader    = "X-LLMGW-Run-Snapshot"
	defaultTaskEvents = 256
)

type workflowTask struct {
	ID      string   `json:"id"`
	Title   string   `json:"title"`
	Role    string   `json:"role,omitempty"`
	Depends []string `json:"depends_on,omitempty"`
	Status  string   `json:"status"`
	Pool    string   `json:"pool,omitempty"`
}

type taskEvent struct {
	Sequence int    `json:"sequence"`
	ID       string `json:"id"`
	Status   string `json:"status"`
}

type workflowProgress struct {
	ID       string         `json:"id"`
	Workflow string         `json:"workflow"`
	Stage    string         `json:"stage,omitempty"`
	Tasks    []workflowTask `json:"tasks,omitempty"`
	Events   []taskEvent    `json:"events,omitempty"`
}

func (plan *planState) publishTasks(ctx context.Context) {
	if plan.Run == nil || plan.flow.ClientContract == "none" {
		return
	}

	run := plan.Run
	positions := make(map[string]int, len(run.Tasks))
	for index, task := range run.Tasks {
		positions[task.ID] = index
	}
	for _, part := range plan.Components {
		index, exists := positions[part.ID]
		if !exists {
			index = len(run.Tasks)
			run.Tasks = append(run.Tasks, workflowTask{ID: part.ID, Title: cmp.Or(part.Title, part.ID), Role: part.Role, Depends: part.Depends})
		}

		task := &run.Tasks[index]
		task.Pool = part.Pool
		status := "queued"
		switch {
		case part.Failed:
			status = "blocked"
		case part.Done:
			status = "completed"
		case part.running:
			status = "running"
		case len(part.Messages) > 0 && len(part.Messages[len(part.Messages)-1].ToolCalls) > 0:
			status = "waiting_for_tool"
		}
		if task.Status == status {
			continue
		}

		task.Status = status
		if limit := *plan.flow.EventLimit; limit > 0 {
			run.Sequence++
			run.Events = append(run.Events, taskEvent{Sequence: run.Sequence, ID: part.ID, Status: status})
			if len(run.Events) > limit {
				run.Events = run.Events[len(run.Events)-limit:]
			}
		}
	}
	if result, ok := ctx.Value(manualRunKey{}).(*WorkflowResult); ok {
		result.Progress = &run.workflowProgress
	}
	if progress := taskProgress(ctx); progress != nil {
		view := run.workflowProgress
		view.Tasks, view.Events = slices.Clone(view.Tasks), slices.Clone(view.Events)
		progress.mu.Lock()
		progress.run = &view
		progress.mu.Unlock()
	}
}

func (handler *Handler) serveRunSnapshot(out http.ResponseWriter, req *http.Request) {
	owner := req.Context().Value(identityKey{}).(apikey.Entry).ID
	handler.mu.Lock()
	cache := handler.documents
	handler.mu.Unlock()
	for _, item := range cache.Inventory(owner) {
		if item.Consumed || cacheLabel("run", item.ID) != req.PathValue("snapshot") {
			continue
		}

		var saved struct{ Run *workflowProgress }
		if cache.Describe(item, &saved) == nil && saved.Run != nil && saved.Run.Workflow != "" {
			out.Header().Set("Content-Type", "application/json")
			json.NewEncoder(out).Encode(saved.Run)
			return
		}
		break
	}
	writeError(out, http.StatusNotFound, "run snapshot unavailable")
}

type todoSchema struct {
	Type       string                `json:"type"`
	Enum       []string              `json:"enum"`
	Required   []string              `json:"required"`
	Properties map[string]todoSchema `json:"properties"`
	Items      *todoSchema           `json:"items"`
}

func supportsTodos(raw json.RawMessage) bool {
	var args todoSchema
	if json.Unmarshal(raw, &args) != nil || args.Type != "object" || len(args.Required) > 1 || len(args.Required) == 1 && args.Required[0] != "todoList" {
		return false
	}

	list := args.Properties["todoList"]
	if list.Type != "array" || list.Items == nil || list.Items.Type != "object" {
		return false
	}
	for _, required := range list.Items.Required {
		if required != "id" && required != "title" && required != "status" {
			return false
		}
	}
	fields := list.Items.Properties
	status := fields["status"]
	for _, state := range []string{"not-started", "in-progress", "completed"} {
		if status.Enum != nil && !slices.Contains(status.Enum, state) {
			return false
		}
	}
	return (fields["id"].Type == "integer" || fields["id"].Type == "number") && fields["title"].Type == "string" && status.Type == "string"
}

func (plan *planState) negotiate(policy planningPolicy) error {
	if plan.flow == nil || plan.flow.ClientContract == "none" || plan.flow.ClientContract == "progress" {
		return nil
	}

	name := plan.flow.TodoTool
	if choice := string(plan.Options["tool_choice"]); policy.ClientTools[name] == progressTool && (choice == "" || choice == "null" || choice == `"auto"`) {
		for _, tool := range plan.Tools {
			if tool.Function.Name == name && supportsTodos(tool.Function.Parameters) {
				plan.todo = name
				return nil
			}
		}
	}
	if plan.flow.ClientContract == "todo" {
		return errors.New("workflow requires a compatible advertised todo tool")
	}
	return nil
}

func (plan *planState) notifyTasks() bool {
	if plan.todo == "" || len(plan.Run.Tasks) == 0 || len(plan.Pending) != 0 || len(plan.Queued) != 0 {
		return false
	}

	type todo struct {
		ID     int    `json:"id"`
		Title  string `json:"title"`
		Status string `json:"status"`
	}
	items := make([]todo, len(plan.Run.Tasks))
	active := false
	for index, task := range plan.Run.Tasks {
		state := "not-started"
		if task.Status == "completed" {
			state = "completed"
		} else if task.Status != "blocked" && !active {
			state, active = "in-progress", true
		}
		items[index] = todo{ID: index + 1, Title: task.Title, Status: state}
	}

	arguments := planJSON(map[string]any{"todoList": items})
	digest := fmt.Sprintf("%x", sha256.Sum256(arguments))
	if digest == plan.Run.LastTodo {
		return false
	}
	plan.Run.LastTodo = digest
	call := functionCall{Type: "function"}
	call.Function.Name, call.Function.Arguments = plan.todo, string(arguments)
	plan.Pending = []pendingCall{{Component: plannerCaller, Call: call, Notification: true}}
	return true
}

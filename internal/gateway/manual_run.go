package gateway

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"time"

	"github.com/heucuva/llmgw/internal/adminauth"
	"github.com/heucuva/llmgw/internal/apikey"
)

type manualRunKey struct{}
type consoleChatKey struct{}
type workflowInputsKey struct{}

func WithWorkflowInputs(ctx context.Context, inputs map[string]string) context.Context {
	return context.WithValue(ctx, workflowInputsKey{}, inputs)
}

func (handler *Handler) ConsoleListenerPolicy() (selectable, remember bool, file string) {
	handler.mu.Lock()
	defer handler.mu.Unlock()
	var policy adminauth.Config
	if handler.config.Admin != nil {
		policy = *handler.config.Admin
	}

	policy = policy.WithDefaults()
	return *policy.AllowListenerSelection, *policy.RememberListener, policy.ConsoleSettingsFile
}

func WithConsoleListener(ctx context.Context, entry apikey.Entry) context.Context {
	return context.WithValue(ctx, identityKey{}, entry)
}

func (handler *Handler) ServeConsoleChat(out http.ResponseWriter, req *http.Request) {
	entry, _ := req.Context().Value(identityKey{}).(apikey.Entry)
	if handler.router.options.Keys != nil && entry.ID == "" {
		writeError(out, http.StatusUnauthorized, "valid listener API key required")
		return
	}

	ctx := context.WithValue(req.Context(), consoleChatKey{}, true)
	req.Header.Set(WorkflowHeader, chatWorkflow)
	handler.generate(out, req.WithContext(ctx))
}

type WorkflowResult struct {
	ID         string            `json:"id"`
	Name       string            `json:"name"`
	Started    time.Time         `json:"started"`
	DurationMS int64             `json:"duration_ms"`
	State      string            `json:"state"`
	Prompt     string            `json:"prompt"`
	Inputs     map[string]string `json:"inputs,omitempty"`
	Output     string            `json:"output"`
	Error      string            `json:"error,omitempty"`
	Progress   *workflowProgress `json:"progress,omitempty"`
}

type workflowReplyBuffer struct {
	body   bytes.Buffer
	header http.Header
	status int
	limit  int64
	err    error
}

func (reply *workflowReplyBuffer) Header() http.Header { return reply.header }

func (reply *workflowReplyBuffer) WriteHeader(status int) { reply.status = status }

func (reply *workflowReplyBuffer) Write(data []byte) (int, error) {
	if reply.err != nil || int64(len(data)) > reply.limit-int64(reply.body.Len()) {
		reply.err = errors.New("workflow response exceeds runtime.reply_bytes")
		return 0, reply.err
	}

	return reply.body.Write(data)
}

func (library *WorkflowLibrary) Run(ctx context.Context, handler *Handler, owner, name, prompt string) (WorkflowResult, error) {
	if library.access == nil || !library.access(name).Run {
		return WorkflowResult{}, errors.New("workflow run not permitted")
	}

	_, definitions := library.config.workflowDefaults()
	signature := definitions[name].signature()
	handler.mu.Lock()
	active := handler.router.registry.definitions[name]
	if handler.drained != nil || handler.change.State != "" || !library.Enabled || active == nil || active.signature != signature {
		handler.mu.Unlock()
		return WorkflowResult{}, errors.New("workflow unavailable; check enablement and pending profile changes")
	}

	handler.active++
	handler.mu.Unlock()
	defer handler.finishRequest()

	return handler.runWorkflow(ctx, owner, name, prompt)
}

func (handler *Handler) runWorkflow(ctx context.Context, owner, name, prompt string) (WorkflowResult, error) {
	if owner == "" || name == "" || strings.TrimSpace(prompt) == "" {
		return WorkflowResult{}, errors.New("workflow owner, name and prompt are required")
	}

	result := WorkflowResult{ID: rand.Text(), Name: name, Started: time.Now().UTC(), Prompt: prompt, State: "failed"}
	result.Inputs, _ = ctx.Value(workflowInputsKey{}).(map[string]string)
	entry, _ := ctx.Value(identityKey{}).(apikey.Entry)
	if entry.ID == "" {
		if handler.router.options.Keys != nil {
			return WorkflowResult{}, errors.New("valid listener API key required")
		}

		entry.Username, entry.Name = "console", "workflow"
	}

	entry.ID = "manual:" + owner + ":" + entry.ID
	ctx = context.WithValue(ctx, identityKey{}, entry)
	ctx = context.WithValue(ctx, manualRunKey{}, &result)
	body := planJSON(map[string]any{"model": ModelID, "messages": []planTurn{textTurn("user", prompt)}})
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, "/v1/"+ChatAPI, bytes.NewReader(body))
	if err != nil {
		return WorkflowResult{}, err
	}
	req.Header.Set(WorkflowHeader, name)
	req.Header.Set("Content-Type", "application/json")
	reply := workflowReplyBuffer{header: make(http.Header), status: http.StatusOK, limit: int64(handler.Runtime().ReplyBytes)}
	handler.router.route(&reply, req)
	result.DurationMS = time.Since(result.Started).Milliseconds()
	if id := reply.header.Get(RunIDHeader); id != "" {
		result.ID = id
	}

	var response struct {
		Choices []struct{ Message planTurn }
		Error   struct{ Message string }
	}
	err = json.Unmarshal(reply.body.Bytes(), &response)
	switch {
	case ctx.Err() != nil:
		result.State, result.Error = "cancelled", ctx.Err().Error()
	case reply.err != nil:
		result.Error = reply.err.Error()
	case response.Error.Message != "":
		result.Error = response.Error.Message
	case err != nil || reply.status != http.StatusOK || len(response.Choices) != 1:
		result.Error = fmt.Sprintf("invalid workflow response (HTTP %d)", reply.status)
	case len(response.Choices[0].Message.ToolCalls) > 0:
		result.Error = "workflow requires client tools unavailable in a manual run"
	case reply.header.Get(ResumeHeader) != "":
		result.State = "checkpoint"
		result.Output = turnText(response.Choices[0].Message)
	default:
		result.Output = turnText(response.Choices[0].Message)
		result.State = "completed"
	}

	return result, nil
}

type RoutedRun struct {
	ID        string    `json:"id"`
	Name      string    `json:"name"`
	State     string    `json:"state"`
	Updated   time.Time `json:"updated"`
	Tasks     int       `json:"tasks"`
	Completed int       `json:"completed"`
}

func (handler *Handler) AdminRoutedRuns() []RoutedRun {
	handler.mu.Lock()
	cache := handler.documents
	handler.mu.Unlock()
	seen := make(map[string]bool)
	var runs []RoutedRun
	for _, item := range cache.Inventory("") {
		if item.Consumed || strings.HasPrefix(item.Owner, "manual:") {
			continue
		}
		var saved struct {
			Run struct {
				ID, Workflow string
				Tasks        []struct{ Status string }
			}
			Pending []struct{}
		}
		if cache.Describe(item, &saved) != nil || saved.Run.ID == "" || seen[saved.Run.ID] {
			continue
		}
		seen[saved.Run.ID] = true
		run := RoutedRun{ID: saved.Run.ID, Name: saved.Run.Workflow, Updated: item.Accessed, State: "completed", Tasks: len(saved.Run.Tasks)}
		if item.Checkpoint {
			run.State = "checkpoint"
		} else if len(saved.Pending) > 0 {
			run.State = "waiting_for_tool"
		}
		for _, task := range saved.Run.Tasks {
			if task.Status == "completed" {
				run.Completed++
			}
		}
		runs = append(runs, run)
	}

	return runs
}

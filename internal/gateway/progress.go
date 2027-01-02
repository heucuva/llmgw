package gateway

import (
	"context"
	"crypto/rand"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"regexp"
	"slices"
	"sync"
	"time"

	"github.com/heucuva/llmgw/internal/apikey"
)

const (
	progressPath     = "/v1/progress"
	ProgressIDHeader = "X-LLMGW-Progress-ID"
)

var progressID = regexp.MustCompile(`(?i)^[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}$`)

type progressKey struct{}
type progressCheckKey struct{}

type requestProgress struct {
	id       string
	clientID string
	owner    string
	username string
	api      string
	start    time.Time
	main     progressTask
}

type progressTask struct {
	mu       sync.Mutex
	workflow string
	run      *workflowProgress
	current  progressStage
	workers  []*progressTask
}

type progressStage struct {
	Stage         string          `json:"stage"`
	Pool          string          `json:"pool,omitempty"`
	Pass          int             `json:"pass,omitempty"`
	Phase         string          `json:"phase,omitempty"`
	Round         int             `json:"round,omitempty"`
	Workers       []progressStage `json:"workers,omitempty"`
	Reason        string          `json:"reason,omitempty"`
	Position      int             `json:"position,omitempty"`
	QueuedMS      int64           `json:"queued_ms,omitempty"`
	CooldownMS    int64           `json:"cooldown_ms,omitempty"`
	ReceivedBytes int64           `json:"received_bytes,omitempty"`
	OutputKind    string          `json:"output_kind,omitempty"`

	queuedAt      time.Time
	cooldownUntil time.Time
}

type progressSnapshot struct {
	ID        string `json:"id"`
	API       string `json:"api"`
	ElapsedMS int64  `json:"elapsed_ms"`
	progressStage
}

type RequestProgress struct {
	progressSnapshot
	Username string `json:"username"`
	Workflow string `json:"workflow,omitempty"`
}

type progressItem struct {
	progressSnapshot
	Run      *workflowProgress `json:"run,omitempty"`
	ClientID string            `json:"client_id,omitempty"`
}

func (gateway *router) track(entry apikey.Entry, api, clientID string, start time.Time) *requestProgress {
	progress := &requestProgress{
		id: rand.Text(), owner: entry.ID, username: entry.Username,
		api: api, clientID: clientID, start: start,
	}
	progress.main.current.Stage = "routing"
	gateway.progress.Store(progress.id, progress)
	return progress
}

func taskProgress(ctx context.Context) *progressTask {
	task, _ := ctx.Value(progressKey{}).(*progressTask)
	return task
}

func (task *progressTask) setWorkflow(name string) {
	if task == nil {
		return
	}

	task.mu.Lock()
	task.workflow = name
	task.mu.Unlock()
}

type progressBody struct {
	io.ReadCloser
	task *progressTask
}

func (body *progressBody) Read(buffer []byte) (int, error) {
	count, err := body.ReadCloser.Read(buffer)
	if count > 0 {
		body.task.mu.Lock()
		body.task.current.ReceivedBytes += int64(count)
		body.task.mu.Unlock()
	}

	return count, err
}

func (task *progressTask) output(kind string) {
	if task == nil {
		return
	}

	task.mu.Lock()
	task.current.OutputKind = kind
	task.mu.Unlock()
}

func (task *progressTask) responseOutput(event, item string) {
	switch event {
	case "response.reasoning_text.delta", "response.reasoning_summary_text.delta", "response.reasoning_summary_part.added":
		task.output("reasoning")
	case "response.output_text.delta", "response.refusal.delta":
		task.output("response")
	case "response.function_call_arguments.delta", "response.custom_tool_call_input.delta":
		task.output("tool_call")
	case "response.output_item.added":
		switch item {
		case "reasoning":
			task.output("reasoning")
		case "message":
			task.output("response")
		case "function_call", "custom_tool_call":
			task.output("tool_call")
		}
	}
}

func (task *progressTask) chatOutput(delta reasoningFields, refusal string, tool bool) {
	switch {
	case tool:
		task.output("tool_call")
	case delta.Content != "" || refusal != "":
		task.output("response")
	case delta.Reasoning != "" || delta.ReasoningContent != "":
		task.output("reasoning")
	}
}

func (task *progressTask) report(stage progressStage) {
	if task == nil {
		return
	}

	task.mu.Lock()
	defer task.mu.Unlock()
	if stage.Round == 0 {
		stage.Round, stage.Phase = task.current.Round, task.current.Phase
	}

	task.current = stage
}

func (task *progressTask) worker(ctx context.Context) (context.Context, func()) {
	worker := &progressTask{current: progressStage{Stage: "routing"}}
	task.mu.Lock()
	task.workers = append(task.workers, worker)
	task.mu.Unlock()
	return context.WithValue(ctx, progressKey{}, worker), func() {
		task.mu.Lock()
		defer task.mu.Unlock()
		index := slices.Index(task.workers, worker)
		task.workers = slices.Delete(task.workers, index, index+1)
	}
}

func (task *progressTask) snapshot() progressStage {
	task.mu.Lock()
	defer task.mu.Unlock()
	return task.snapshotLocked()
}

func (task *progressTask) snapshotLocked() progressStage {
	stage := task.current
	if !stage.queuedAt.IsZero() {
		stage.QueuedMS = time.Since(stage.queuedAt).Milliseconds()
		stage.CooldownMS = max(0, time.Until(stage.cooldownUntil).Milliseconds())
	}

	for _, worker := range task.workers {
		stage.Workers = append(stage.Workers, worker.snapshot())
	}

	return stage
}

func (progress *requestProgress) snapshotLocked() progressSnapshot {
	return progressSnapshot{
		ID: progress.id, API: progress.api, ElapsedMS: time.Since(progress.start).Milliseconds(),
		progressStage: progress.main.snapshotLocked(),
	}
}

func (handler *Handler) AdminProgress() []RequestProgress {
	items := []RequestProgress{}
	handler.router.progress.Range(func(_, value any) bool {
		progress := value.(*requestProgress)
		progress.main.mu.Lock()
		defer progress.main.mu.Unlock()
		items = append(items, RequestProgress{
			progressSnapshot: progress.snapshotLocked(),
			Username:         progress.username, Workflow: progress.main.workflow,
		})
		return true
	})

	return items
}

func (gateway *router) progressItems(owner string) []progressItem {
	items := []progressItem{}
	gateway.progress.Range(func(_, value any) bool {
		progress := value.(*requestProgress)
		if progress.owner == owner {
			progress.main.mu.Lock()
			defer progress.main.mu.Unlock()
			items = append(items, progressItem{
				progressSnapshot: progress.snapshotLocked(),
				ClientID:         progress.clientID, Run: progress.main.run,
			})
		}

		return true
	})

	return items
}

func (handler *Handler) serveProgress(out http.ResponseWriter, req *http.Request) {
	entry := req.Context().Value(identityKey{}).(apikey.Entry)
	out.Header().Set("Vary", "Accept")
	recheck, stream := req.Context().Value(progressCheckKey{}).(func() bool)
	if !stream {
		out.Header().Set("Content-Type", "application/json")
		json.NewEncoder(out).Encode(handler.router.progressItems(entry.ID))
		return
	}

	settings := handler.Runtime()
	ctx, cancel := context.WithTimeout(req.Context(), time.Duration(settings.RequestTimeout))
	defer cancel()
	deadline, _ := ctx.Deadline()
	controller := http.NewResponseController(out)
	_ = controller.SetWriteDeadline(deadline)
	defer controller.SetWriteDeadline(time.Time{})
	out.Header().Set("Content-Type", "text/event-stream")
	ticker := time.NewTicker(time.Duration(settings.ProgressInterval))
	defer ticker.Stop()
	for ctx.Err() == nil {
		items := handler.router.progressItems(entry.ID)
		if _, err := fmt.Fprintf(out, "event: progress\ndata: %s\n\n", planJSON(items)); err != nil || controller.Flush() != nil {
			return
		}

		select {
		case <-ctx.Done():
			return

		case <-ticker.C:
			if !recheck() {
				return
			}
		}
	}
}

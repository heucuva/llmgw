package console

import (
	"crypto/sha256"
	"errors"
	"fmt"
	"io"
	"net/http"
	"slices"
	"time"

	"github.com/heucuva/llmgw/internal/codec"
	"github.com/heucuva/llmgw/internal/gateway"
	"github.com/heucuva/llmgw/internal/workflow"
)

func (console *Console) inferenceInput(out http.ResponseWriter, req *http.Request, input any) bool {
	data, err := io.ReadAll(http.MaxBytesReader(out, req.Body, int64(console.runtime().ConsoleBytes)))
	if err != nil || codec.Decode(data, input) != nil {
		http.Error(out, "Invalid workflow input", http.StatusBadRequest)
		return false
	}

	return true
}

func (console *Console) inferenceLibrary(out http.ResponseWriter, req *http.Request) {
	var change gateway.WorkflowChange
	if req.Method == http.MethodPut && !console.inferenceInput(out, req, &change) {
		return
	}
	console.profileMu.Lock()
	defer console.profileMu.Unlock()
	library, err := gateway.OpenWorkflowLibrary(console.profile, gateway.AdminWorkflowPermissions)
	if err != nil {
		http.Error(out, err.Error(), http.StatusUnprocessableEntity)
		return
	}
	if req.Method == http.MethodGet {
		out.Header().Set("ETag", library.Revision)
		respond(out, library)
		return
	}

	if console.Profiles != nil && console.Profiles.Check().State != "" {
		http.Error(out, "Resolve pending profile changes before editing workflows", http.StatusConflict)
		return
	}
	backup, err := library.Save(req.Header.Get("If-Match"), change)
	if err != nil {
		status := http.StatusUnprocessableEntity
		if errors.Is(err, gateway.ErrWorkflowConflict) {
			status = http.StatusPreconditionFailed
		}
		http.Error(out, err.Error(), status)
		return
	}

	state := "saved"
	if console.Profiles != nil {
		pending := console.Profiles.Check()
		if pending.State != "" {
			state = pending.State
			if pending.State == "pending" && slices.Equal(pending.Fields, []string{"workflows"}) && console.Profiles.Request(library.SavedRevision) == nil {
				state = "draining"
			}
		}
	}
	out.Header().Set("ETag", library.SavedRevision)
	respond(out, map[string]string{"state": state, "backup": backup})
}

func (console *Console) runInference(out http.ResponseWriter, req *http.Request, owner [sha256.Size]byte) {
	var input struct {
		Name, Prompt string
		Inputs       map[string]string
	}
	if !console.inferenceInput(out, req, &input) {
		return
	}
	console.controlMu.Lock()
	if console.state != "running" || console.gateway == nil {
		console.controlMu.Unlock()
		http.Error(out, "Gateway is not running", http.StatusServiceUnavailable)
		return
	}
	console.chats.Add(1)
	console.controlMu.Unlock()
	defer console.chats.Done()

	library, err := gateway.OpenWorkflowLibrary(console.profile, gateway.AdminWorkflowPermissions)
	if err != nil || library.Revision != req.Header.Get("If-Match") || console.Profiles != nil && !console.Profiles.Active(library.Revision) {
		http.Error(out, "Profile changed or reload pending; refresh before running", http.StatusConflict)
		return
	}

	entry, ok := console.listener(out, req)
	if !ok {
		return
	}

	history, err := workflow.NewHistory(console.profile+".inference", console.keys)
	if err != nil {
		http.Error(out, err.Error(), http.StatusServiceUnavailable)
		return
	}

	controller := http.NewResponseController(out)
	if controller.SetWriteDeadline(time.Now().Add(time.Duration(console.runtime().RequestTimeout))) == nil {
		defer controller.SetWriteDeadline(time.Time{})
	}
	ctx := gateway.WithConsoleListener(req.Context(), entry)
	ctx = gateway.WithWorkflowInputs(ctx, input.Inputs)
	result, err := library.Run(ctx, console.gateway, fmt.Sprintf("%x", owner), input.Name, input.Prompt)
	if err != nil {
		http.Error(out, err.Error(), http.StatusConflict)
		return
	}
	if history != nil && history.RecordInference(result) != nil {
		out.Header().Set("X-LLMGW-History", "failed")
	}
	respond(out, result)
}

func (console *Console) inferenceRuns(out http.ResponseWriter, req *http.Request) {
	history, err := workflow.NewHistory(console.profile+".inference", console.keys)
	if err != nil {
		http.Error(out, err.Error(), http.StatusServiceUnavailable)
		return
	}
	if id := req.PathValue("id"); id != "" {
		run, err := history.Read(id)
		if err != nil || run.Inference == nil {
			http.NotFound(out, req)
			return
		}
		respond(out, run.Inference)
		return
	}

	var manual []workflow.Summary
	if history != nil {
		manual, err = history.List("")
		if err != nil {
			http.Error(out, "Cannot read encrypted run history", http.StatusConflict)
			return
		}
	}
	var routed []gateway.RoutedRun
	if console.gateway != nil {
		routed = console.gateway.AdminRoutedRuns()
	}
	respond(out, map[string]any{"manual": manual, "routed": routed, "persistent": history != nil})
}

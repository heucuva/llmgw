package console

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"errors"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/heucuva/llmgw/internal/codec"
	"github.com/heucuva/llmgw/internal/gateway"
	"github.com/heucuva/llmgw/internal/workflow"
)

const DefaultApprovalTimeout = 5 * time.Minute

type workflowControl struct {
	options workflow.Options
	root    os.FileInfo
	timeout time.Duration
	pending *approval
	cancel  context.CancelFunc
}

type previewRequest struct {
	workflow.Request
	Team   string `json:"team,omitempty"`
	Resume string `json:"resume,omitempty"`
}

type approval struct {
	request       previewRequest
	owner         [sha256.Size]byte
	token, digest string
	expires       time.Time
	prior         *workflow.Run
}

func (console *Console) EnableWorkflows(options workflow.Options, timeout time.Duration) error {
	if !filepath.IsAbs(options.Directory) || timeout <= 0 {
		return errors.New("workflows require an absolute --workflow-dir and positive approval timeout")
	}

	var err error
	options.Profile, err = filepath.Abs(console.profile)
	if err != nil {
		return err
	}

	options.Directory, err = filepath.EvalSymlinks(options.Directory)
	if err != nil {
		return err
	}

	root, err := os.Stat(options.Directory)
	if err != nil || !root.IsDir() {
		return errors.New("workflow root is not a directory")
	}

	console.workflows = &workflowControl{options: options, root: root, timeout: timeout}
	return nil
}

func (console *Console) workflowHTTP(out http.ResponseWriter, req *http.Request, owner [sha256.Size]byte) {
	control := console.workflows
	if control == nil {
		http.NotFound(out, req)
		return
	}

	console.controlMu.Lock()
	running, busy := console.state == "running", control.cancel != nil
	console.controlMu.Unlock()
	if !running || console.gateway == nil {
		http.Error(out, "Gateway is not running", http.StatusServiceUnavailable)
		return
	}

	options := control.options
	root, err := os.Stat(options.Directory)
	if err != nil || !os.SameFile(root, control.root) {
		http.Error(out, "Workflow directory changed; restart serve", http.StatusConflict)
		return
	}

	route := req.Method + " " + strings.TrimPrefix(req.URL.Path, "/api/workflows")
	if route == "POST /cancel" {
		console.controlMu.Lock()
		if control.cancel != nil {
			control.cancel()
		}

		console.controlMu.Unlock()
		out.WriteHeader(http.StatusNoContent)
		return
	}

	history, err := workflow.NewHistory(options.Profile, console.keys)
	if err != nil {
		http.Error(out, err.Error(), http.StatusInternalServerError)
		return
	}

	if route == "GET /runs" {
		list, err := history.List(options.Directory)
		if err != nil {
			http.Error(out, err.Error(), http.StatusConflict)
			return
		}

		respond(out, list)
		return
	}

	if id, ok := strings.CutPrefix(route, "GET /runs/"); ok {
		run, err := history.Read(id)
		if err != nil || run.Directory != options.Directory {
			http.NotFound(out, req)
			return
		}

		respond(out, run)
		return
	}

	decode := func(value any) bool {
		body, err := io.ReadAll(http.MaxBytesReader(out, req.Body, int64(console.runtime().ConsoleBytes)))
		if err != nil || codec.Decode(body, value) != nil {
			http.Error(out, "Invalid workflow request", http.StatusBadRequest)
			return false
		}

		return true
	}
	var pending approval
	switch route {
	case "GET ":
	case "POST /preview":
		if !decode(&pending.request) {
			return
		}

		if id := pending.request.Resume; id != "" {
			prior, err := history.Read(id)
			if err != nil || prior.Directory != options.Directory || prior.State == "completed" {
				http.Error(out, "Run is not resumable in this project", http.StatusConflict)
				return
			}

			pending.prior = prior
			pending.request = previewRequest{Request: prior.Request, Team: prior.Team, Resume: id}
		}

	case "POST /run":
		var input struct {
			Approval string `json:"approval"`
		}
		if !decode(&input) {
			return
		}

		console.controlMu.Lock()
		current := control.pending
		if current == nil || current.owner != owner || current.token != input.Approval || !time.Now().Before(current.expires) || control.cancel != nil || console.state != "running" {
			console.controlMu.Unlock()
			http.Error(out, "Approval unavailable, expired or already used", http.StatusConflict)
			return
		}

		pending = *current
		control.pending = nil
		ctx, cancel := context.WithCancel(req.Context())
		control.cancel = cancel
		console.controlMu.Unlock()
		defer func() {
			cancel()
			console.controlMu.Lock()
			control.cancel = nil
			console.controlMu.Unlock()
		}()
		req = req.WithContext(ctx)
	default:
		http.NotFound(out, req)
		return
	}

	if pending.request.Team != "" {
		options.Team = pending.request.Team
	}

	err = console.gateway.WithWorkflow(func(config gateway.Config, models []gateway.WorkflowModel) error {
		runner, err := workflow.Open(options, config, models)
		if err != nil {
			return err
		}

		if runner.Directory != options.Directory {
			return errors.New("workflow directory changed")
		}

		if route == "GET " {
			respond(out, map[string]any{"names": runner.Names(), "directory": runner.Directory, "team": runner.Team,
				"teams": runner.Teams, "roles": runner.Roles, "backends": runner.BackendsStatus(), "ecosystem": runner.Ecosystem,
				"ecosystems": runner.Ecosystems, "persistent": history != nil, "busy": busy})
			return nil
		}

		var plan *workflow.Plan
		if pending.prior != nil {
			plan, err = runner.Resume(pending.prior)
		} else {
			plan, err = runner.Plan(pending.request.Request, false)
		}

		if err != nil {
			return err
		}

		if route == "POST /preview" {
			pending.owner, pending.token, pending.digest = owner, rand.Text(), plan.Digest
			pending.expires = time.Now().Add(control.timeout)
			console.controlMu.Lock()
			control.pending = &pending
			console.controlMu.Unlock()
			respond(out, map[string]any{"plan": plan, "approval": pending.token, "expires": pending.expires, "resume": pending.request.Resume})
			return nil
		}

		if plan.Digest != pending.digest {
			return errors.New("workflow changed; preview again")
		}

		run, err := plan.Execute(req.Context(), pending.prior, history)
		if run == nil {
			return err
		}

		respond(out, map[string]any{"run": run, "error": errorText(err)})
		return nil
	})
	if err != nil {
		http.Error(out, err.Error(), http.StatusConflict)
	}
}

func errorText(err error) string {
	if err == nil {
		return ""
	}

	return err.Error()
}

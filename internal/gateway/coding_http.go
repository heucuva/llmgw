package gateway

import (
	"context"
	"crypto/rand"
	"encoding/json"
	jsonv2 "encoding/json/v2"
	"errors"
	"maps"
	"net/http"
	"slices"
	"strings"
	"time"

	"github.com/heucuva/llmgw/internal/apikey"
)

type CodingRequest struct {
	CodingTarget
	ID        string `json:"id,omitempty"`
	Thread    string `json:"thread,omitempty"`
	Task      string `json:"task,omitempty"`
	MessageID string `json:"message_id,omitempty"`
	Prompt    string `json:"prompt,omitempty"`
	Review    string `json:"review,omitempty"`
	Approved  bool   `json:"approved,omitempty"`
}

func (h *Handler) registerCoding(register func(string, string, http.HandlerFunc)) {
	register("POST /v1/coding/{action}", scopeCodingRead, h.serveCoding)
	if len(h.config.Sessions.Coding.Inbound) != 0 {
		for _, route := range []string{"GET /.well-known/agent-card.json", "POST /a2a/message:send", "GET /a2a/tasks", "GET /a2a/tasks/{task}", "POST /a2a/tasks/{action}"} {
			register(route, scopeCodingA2A, h.serveA2A)
		}
	}
}

func codingError(out http.ResponseWriter, err error) {
	switch {
	case errors.Is(err, errWorkInput):
		writeError(out, 400, "invalid coding request")
	case errors.Is(err, errWorkDenied):
		writeError(out, 403, "coding permission denied")
	case errors.Is(err, errWorkFull):
		writeError(out, 429, "coding capacity reached")
	case errors.Is(err, errCodingUnsupported):
		writeError(out, 422, errCodingUnsupported.Error())
	case errors.Is(err, errCodingLost):
		writeError(out, 410, errCodingLost.Error())
	case errors.Is(err, errCodingProtocol):
		writeError(out, 502, errCodingProtocol.Error())
	default:
		sessionError(out, err)
	}
}

func (h *Handler) serveCoding(out http.ResponseWriter, req *http.Request) {
	if !h.beginRequest(out, req) {
		return
	}
	defer h.finishRequest()
	if !h.nativeSession(req) {
		writeError(out, 403, "direct coding client required")
		return
	}

	out.Header().Set("Cache-Control", "no-store")
	entry, _ := req.Context().Value(identityKey{}).(apikey.Entry)
	p := h.config.Sessions.Coding
	var in CodingRequest
	if !readNativeSession(out, req, &in, int64(h.Runtime().RequestBytes)) {
		return
	}

	action := req.PathValue("action")
	can := func(scope string) bool { return h.router.permissions.allows(entry.Username, scope) }
	var result any
	var err error
	switch {
	case action == "list":
		var runtimes []any
		for _, name := range slices.Sorted(maps.Keys(p.Runtimes)) {
			r := p.Runtimes[name]
			if r.User == entry.Username {
				runtimes = append(runtimes, map[string]any{"runtime": name, "adapter": r.Adapter, "billing": r.billing(),
					"workspaces": slices.Sorted(maps.Keys(r.Workspaces)), "peers": r.Peers, "live_steering": r.Adapter == codingCodex})
			}
		}

		var views []CodingView
		views, err = h.codingList(entry, false)
		for i := range views {
			v := &views[i]
			v.Tasks, v.Snapshot, v.Permission, v.Proposal, v.Progress = nil, nil, nil, nil, ""
		}
		result = map[string]any{"runtimes": runtimes, "sessions": views}
	case action == "get":
		result, err = h.codingGet(entry, in, false)
	case !can(scopeCodingRun):
		err = errWorkDenied
	case action == "catalog" || action == "attach" || action == "import":
		if !can(scopeCodingImport) {
			err = errWorkDenied
			break
		}

		result, err = h.codingCatalog(req.Context(), entry, action, in)
	case action == "new" || action == "forget":
		err = h.codingAccess(entry, func(index sessionIndex, owner string, _ time.Time) (bool, error) {
			if action == "forget" {
				s := index.Coding[in.ID]
				if !s.visible(owner, entry.Username, p, false) {
					return false, errSessionMissing
				}

				if s.running() {
					return false, errTurnConflict
				}

				delete(index.Coding, in.ID)
				result = struct{}{}
				return true, nil
			}

			r, ok := p.target(entry.Username, in.CodingTarget)
			if !ok {
				return false, errWorkDenied
			}

			s, err := index.addCoding(owner, r, p, in.CodingTarget, in.Thread, false)
			if err != nil {
				return false, err
			}

			result = s.CodingView
			return true, nil
		})
		if err == nil && action == "forget" {
			h.coding.drop(in.ID)
		}
	case action == "send" || action == "delegate" || action == "deliver":
		if action != "send" && !can(scopeCodingDelegate) {
			err = errWorkDenied
			break
		}
		result, _, err = h.startCoding(entry, in, action, false)
	case action == "decide" && !can(scopeCodingApprove):
		err = errWorkDenied
	case action == "steer" || action == "cancel" || action == "decide":
		err = h.codingControl(req.Context(), entry, action, in, false)
		result = struct{}{}
	default:
		err = errWorkInput
	}

	if err != nil {
		codingError(out, err)
		return
	}

	out.Header().Set("Content-Type", "application/json")
	json.NewEncoder(out).Encode(result)
}

func (h *Handler) codingGet(entry apikey.Entry, in CodingRequest, inbound bool) (CodingView, error) {
	var result CodingView
	err := h.codingAccess(entry, func(index sessionIndex, owner string, _ time.Time) (bool, error) {
		s := index.Coding[in.ID]
		if in.ID == "" && in.Thread != "" {
			for _, candidate := range index.Coding {
				if candidate.Owner == owner && candidate.Thread == in.Thread {
					s = candidate
					break
				}
			}
		}

		if !s.visible(owner, entry.Username, h.config.Sessions.Coding, inbound) {
			return false, errSessionMissing
		}

		result = h.coding.view(s)
		return false, nil
	})
	return result, err
}

func (h *Handler) codingControl(ctx context.Context, entry apikey.Entry, action string, in CodingRequest, inbound bool) error {
	v, err := h.codingGet(entry, in, inbound)
	if err != nil {
		return err
	}

	h.coding.mu.Lock()
	run := h.coding.active[v.ID]
	h.coding.mu.Unlock()
	if run == nil || run.session.last().ID != in.Task {
		return errTurnConflict
	}

	switch action {
	case "cancel":
		run.mu.Lock()
		run.canceled = true
		run.cancel()
		run.mu.Unlock()
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-run.done:
			return nil
		}
	case "decide":
		run.mu.Lock()
		defer run.mu.Unlock()
		if run.permission == nil || in.Review != run.permission.Review || run.ctx.Err() != nil {
			return errSessionChanged
		}

		run.decision <- in.Approved
		run.permission = nil
	case "steer":
		if run.runtime.Adapter != codingCodex {
			return errCodingUnsupported
		}
		if !run.policy.validPrompt(in.Prompt) {
			return errWorkInput
		}

		request := codingSteer{in.Prompt, make(chan error, 1)}
		select {
		case run.steer <- request:
		default:
			return errTurnConflict
		}

		select {
		case err := <-request.ack:
			return err
		case <-run.done:
			return errTurnConflict
		case <-ctx.Done():
			return ctx.Err()
		}
	}

	return nil
}

func (p *CodingPolicy) validPrompt(text string) bool {
	return strings.TrimSpace(text) != "" && len(text) <= int(p.MaxBytes) && !strings.ContainsRune(text, 0)
}

func (h *Handler) startCoding(entry apikey.Entry, in CodingRequest, action string, inbound bool) (CodingView, *codingRun, error) {
	p := h.config.Sessions.Coding
	delegate := action == "delegate"
	if in.MessageID == "" || len(in.MessageID) > 256 || !p.validPrompt(in.Prompt) {
		return CodingView{}, nil, errWorkInput
	}

	var result CodingView
	var run *codingRun
	err := h.codingAccess(entry, func(index sessionIndex, owner string, now time.Time) (bool, error) {
		s := index.Coding[in.ID]
		if in.ID != "" && !s.visible(owner, entry.Username, p, inbound) {
			return false, errSessionMissing
		}

		// Delivery is an explicit copy of one completed child reply, never a history relay.
		var from, sourceTask string
		if action == "deliver" {
			if s == nil || s.Parent == "" || !in.Approved {
				return false, errWorkDenied
			}
			parent := index.Coding[s.Parent]
			if !parent.visible(owner, entry.Username, p, false) || !slices.Contains(p.Runtimes[parent.Runtime].Peers, s.Runtime) {
				return false, errWorkDenied
			}
			for _, task := range s.Tasks {
				if task.ID == in.Task && task.State == codingCompleted && task.Answer == in.Prompt {
					from, sourceTask = s.ID, task.ID
					break
				}
			}
			if sourceTask == "" {
				return false, errSessionChanged
			}
			s, in.ID = parent, parent.ID
		}

		for _, prior := range index.Coding {
			if !prior.visible(owner, entry.Username, p, inbound) {
				continue
			}

			for _, task := range prior.Tasks {
				if task.MessageID != in.MessageID && (sourceTask == "" || task.SourceTask != sourceTask) {
					continue
				}

				if task.Prompt != in.Prompt || task.SourceTask != sourceTask || delegate && (prior.Parent != in.ID || prior.CodingTarget != in.CodingTarget || prior.Thread != in.Thread) ||
					!delegate && in.ID != "" && prior.ID != in.ID {
					return false, errTurnConflict
				}
				result = h.coding.view(prior)
				return false, nil
			}
		}

		if delegate {
			if s == nil || s.ReadOnly || !slices.Contains(p.Runtimes[s.Runtime].Peers, in.Runtime) {
				return false, errWorkDenied
			}

			if in.Review != "" {
				if !in.Approved || s.Proposal == nil || s.Proposal.Review != in.Review ||
					s.Proposal.Prompt != in.Prompt || s.Proposal.CodingTarget != in.CodingTarget {
					return false, errSessionChanged
				}
				s.Proposal = nil
			}
		}

		if delegate || inbound && in.ID == "" {
			r, ok := p.target(entry.Username, in.CodingTarget)
			if !ok {
				return false, errWorkDenied
			}
			var err error
			s, err = index.addCoding(owner, r, p, in.CodingTarget, in.Thread, inbound)
			if err != nil {
				return false, err
			}
			s.Parent = in.ID
		}

		if s == nil {
			return false, errSessionMissing
		}
		if s.running() || s.ReadOnly || s.Unavailable {
			return false, errTurnConflict
		}

		if delay := h.router.permissions[entry.Username].admit(now); delay > 0 {
			return false, errWorkFull
		}
		// Reserve enough encrypted space for a terminal interruption even at quota.
		s.Reservation = strings.Repeat(" ", 64)
		s.Tasks = append(s.Tasks, CodingTask{ID: rand.Text(), MessageID: in.MessageID, Prompt: in.Prompt, State: codingRunning, Updated: now, From: from, SourceTask: sourceTask})
		s.Proposal = nil
		result = s.CodingView
		candidate := &codingRun{entry: entry, session: *s, runtime: p.Runtimes[s.Runtime], policy: p, handler: h,
			steer: make(chan codingSteer)}
		if err := h.reserveCoding(candidate); err != nil {
			return false, err
		}

		run = candidate
		return true, nil
	})
	if run != nil {
		if err != nil {
			run.release(false)
		} else {
			go run.execute()
		}
	}

	return result, run, err
}

func (h *Handler) reserveCoding(run *codingRun) error {
	h.mu.Lock()
	defer h.mu.Unlock()
	hub := &h.coding
	hub.mu.Lock()
	defer hub.mu.Unlock()
	id := run.session.ID
	if h.drained != nil || hub.closed || hub.active[id] != nil {
		return errTurnConflict
	}

	if hub.active == nil {
		hub.active = make(map[string]*codingRun)
		hub.idle = make(map[string]*codingProcess)
	}

	if run.session.Warm {
		run.proc = hub.idle[id]
		if run.proc == nil {
			return errCodingLost
		}
		run.proc.timer.Stop()
		run.proc.timer = nil
		delete(hub.idle, id)
	} else if len(hub.active)+len(hub.idle) >= run.policy.MaxConcurrent {
		return errWorkFull
	}

	until := time.Now().Add(time.Duration(run.policy.Timeout))
	if !run.entry.Expires.IsZero() && run.entry.Expires.Before(until) {
		until = run.entry.Expires
	}
	run.ctx, run.cancel = context.WithDeadline(context.Background(), until)
	run.done = make(chan struct{})
	hub.active[id] = run
	hub.jobs.Add(1)
	h.active++
	return nil
}

func (run *codingRun) release(keep bool) {
	h := run.handler
	hub := &h.coding
	hub.mu.Lock()
	delete(hub.active, run.session.ID)
	if keep && !hub.closed && run.ctx.Err() == nil {
		hub.park(run.session.ID, run.proc, time.Duration(run.policy.IdleTTL))
	} else if run.proc != nil {
		run.proc.stop()
	}
	hub.mu.Unlock()
	run.cancel()
	h.finishRequest()
	close(run.done)
	hub.jobs.Done()
}

func (run *codingRun) execute() {
	keep := false
	defer func() { run.release(keep) }()
	var answer string
	var usage CodingUsage
	var err error
	switch run.runtime.Adapter {
	case codingA2A:
		answer, err = run.hosted()
	case codingClaude:
		answer, usage, err = run.claude()
	case codingCodex:
		answer, usage, err = run.codex()
	case codingACP:
		answer, usage, err = run.acp()
	}

	run.mu.Lock()
	canceled := run.canceled
	run.mu.Unlock()
	state := codingCompleted
	switch {
	case canceled && (run.runtime.Adapter != codingA2A || errors.Is(err, context.Canceled)):
		state = codingCanceled
	case run.ctx.Err() != nil || errors.Is(err, errCodingLost):
		state = codingInterrupted
	case err != nil || len(answer) > int(run.policy.MaxBytes):
		state = codingFailed
	}

	if state != codingCompleted {
		answer = ""
	}

	if err := run.finish(state, answer, usage); err != nil {
		// A result may not fit the encrypted quota. Never retry the external turn.
		if err := run.finish(codingInterrupted, "", CodingUsage{}); err != nil {
			if logger := run.handler.router.options.Logger; logger != nil {
				logger.Print("coding task receipt unavailable; completion uncertain")
			}
		}

		return
	}
	keep = state == codingCompleted && run.session.Warm
}

func (run *codingRun) finish(state, answer string, usage CodingUsage) error {
	h := run.handler
	return h.config.Sessions.access(h.router.options.Assistant, func(index sessionIndex, now time.Time) (bool, error) {
		s := index.Coding[run.session.ID]
		if s == nil || !s.running() || s.last().ID != run.session.last().ID || s.Owner != run.session.Owner {
			return false, errSessionChanged
		}

		t := s.last()
		s.Reservation = ""
		t.State, t.Answer, t.Updated, t.Usage = state, answer, now, usage
		if s.Warm && state != codingCompleted {
			s.Unavailable = true
		}

		var proposed struct {
			Delegate *codingProposal `json:"llmgw_delegate"`
		}
		if !s.Inbound && len(run.runtime.Peers) != 0 && jsonv2.Unmarshal([]byte(answer), &proposed, jsonv2.RejectUnknownMembers(true)) == nil && proposed.Delegate != nil {
			d := proposed.Delegate
			if _, ok := run.policy.target(s.User, d.CodingTarget); ok && slices.Contains(run.runtime.Peers, d.Runtime) && run.policy.validPrompt(d.Prompt) {
				d.Review = rand.Text()
				s.Proposal = d
			}
		}

		return true, nil
	})
}

func (run *codingRun) bind(id string, warm bool) error {
	if id == "" || len(id) > 512 || strings.ContainsAny(id, "\x00\r\n") || run.session.Native != "" && id != run.session.Native {
		return errCodingProtocol
	}

	if run.session.Native != "" {
		return nil
	}

	err := run.handler.codingAccess(run.entry, func(index sessionIndex, owner string, _ time.Time) (bool, error) {
		s := index.Coding[run.session.ID]
		if !s.visible(owner, run.entry.Username, run.policy, run.session.Inbound) || !s.running() || s.last().ID != run.session.last().ID {
			return false, errSessionChanged
		}

		for _, prior := range index.Coding {
			if prior.Runtime == s.Runtime && prior.Native == id && !prior.ReadOnly && !warm {
				return false, errTurnConflict
			}
		}
		s.Native, s.Warm = id, warm
		return true, nil
	})
	if err == nil {
		run.session.Native, run.session.Warm = id, warm
	}
	return err
}

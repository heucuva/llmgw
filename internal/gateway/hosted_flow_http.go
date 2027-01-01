package gateway

import (
	"context"
	"crypto/rand"
	"encoding/json"
	jsonv2 "encoding/json/v2"
	"io"
	"maps"
	"net/http"
	"slices"
	"strings"
	"time"

	"github.com/heucuva/llmgw/internal/apikey"
	"github.com/heucuva/llmgw/internal/pipeline"
)

func (handler *Handler) registerFlows(register func(string, string, http.HandlerFunc)) {
	for _, route := range []string{"GET /v1/flows", "POST /v1/flows/runs", "GET /v1/flows/runs", "GET /v1/flows/runs/{id}",
		"POST /v1/flows/runs/{id}/resume", "POST /v1/flows/runs/{id}/cancel", "DELETE /v1/flows/runs/{id}"} {
		register(route, scopeFlowRun, handler.serveFlow)
	}

	for _, method := range []string{"GET", "POST"} {
		register(method+" /v1/flows/questions/{id}", scopeFlowAnswer, handler.serveFlow)
		register(method+" /v1/flows/reviews/{id}", scopeDecideAction, handler.serveFlow)
	}

	register("POST /v1/flows/runs/{id}/answer", scopeFlowRun, handler.serveFlow)
}

func flowMatch(req *http.Request, run *hostedRun) bool {
	values := req.Header.Values("If-Match")
	return len(values) == 1 && values[0] == `"`+run.Revision+`"` && len(req.Header.Values("If-None-Match")) == 0
}

func (handler *Handler) serveFlow(out http.ResponseWriter, req *http.Request) {
	if !handler.beginRequest(out, req) {
		return
	}

	defer handler.finishRequest()
	config := handler.policySnapshot()
	if !directNativeRequest(req, config.Listen) || req.URL.ForceQuery || req.Context().Value(webChatKey{}) != nil {
		workError(out, errWorkDenied)
		return
	}

	entry, _ := req.Context().Value(identityKey{}).(apikey.Entry)
	data, err := io.ReadAll(http.MaxBytesReader(out, req.Body, int64(handler.Runtime().RequestBytes)))
	defer clear(data)
	if err != nil || req.Method != http.MethodPost && len(data) != 0 {
		workError(out, errWorkInput)
		return
	}

	policy := config.Sessions.Flows
	var result any
	var tag string
	status := http.StatusOK
	id := req.PathValue("id")
	switch {
	case req.Pattern == "GET /v1/flows":
		names := make(map[string]any)
		for name, def := range policy.Definitions {
			if slices.Contains(def.Users, entry.Username) {
				names[name] = map[string]any{"version": def.Version, "inputs": def.Inputs}
			}
		}

		result = map[string]any{"data": names}
	case strings.Contains(req.Pattern, "/questions/") || strings.Contains(req.Pattern, "/reviews/") || strings.HasSuffix(req.Pattern, "/answer"):
		result, tag, err = handler.handleFlowGate(req, entry, data)
	case req.Pattern == "POST /v1/flows/runs":
		var input struct {
			Name         string     `json:"name"`
			Inputs       flowValues `json:"inputs"`
			AllowRouting bool       `json:"allow_routing"`
			DryRun       bool       `json:"dry_run"`
		}
		if jsonv2.Unmarshal(data, &input, jsonv2.RejectUnknownMembers(true)) != nil {
			workError(out, errWorkInput)
			return
		}

		def := policy.Definitions[input.Name]
		if !slices.Contains(def.Users, entry.Username) {
			workError(out, errWorkDenied)
			return
		}

		if !input.Inputs.matches(def.Inputs) {
			workError(out, errWorkInput)
			return
		}

		steps, compileErr := pipeline.Compile(input.Name, def.Steps)
		if compileErr != nil {
			workError(out, errWorkInput)
			return
		}

		for i, step := range steps {
			if step.Type == "tool" {
				if err := handler.managedAccess(entry.Username, step.Tool, "", ""); err != nil {
					managedError(out, err)
					return
				}

				if reviewer := handler.identity.reviewer(actionTool, step.Tool); reviewer != "" {
					steps[i].Reviewer = reviewer
				}
			}

			if step.Type == "model" && (!input.AllowRouting && !input.DryRun || !handler.router.permissions.allows(entry.Username, scopeChat)) {
				workError(out, errWorkDenied)
				return
			}
		}

		if input.DryRun {
			result = map[string]any{"steps": steps, "inputs": input.Inputs, "dry_run": true}
			break
		}

		err = handler.withSessions(entry, func(index sessionIndex, owner string, now time.Time, _ SessionPolicy) (bool, error) {
			count := 0
			for _, run := range index.Flows {
				if run.Owner == owner {
					count++
				}
			}

			if count >= policy.MaxRuns {
				return false, errWorkFull
			}

			run := &hostedRun{Owner: owner, User: entry.Username, Binding: handler.flowBinding(input.Name), Consent: input.AllowRouting, Counts: make(map[string]int)}
			run.flowDetail = flowDetail{ID: rand.Text(), Name: input.Name, Created: now, Inputs: input.Inputs, Outputs: make(map[string]flowValues)}
			run.touch(flowReady)
			if err := handler.flowSize(run); err != nil {
				return false, err
			}

			index.Flows[run.ID] = run
			result, tag, status = run.flowDetail, run.Revision, http.StatusCreated
			out.Header().Set("Location", "/v1/flows/runs/"+run.ID)
			return true, nil
		})
	default:
		if len(data) != 0 {
			workError(out, errWorkInput)
			return
		}

		var resume *hostedRun
		err = handler.withSessions(entry, func(index sessionIndex, owner string, now time.Time, _ SessionPolicy) (bool, error) {
			if id == "" {
				items := make([]map[string]string, 0)
				for _, key := range slices.Sorted(maps.Keys(index.Flows)) {
					run := index.Flows[key]
					if run.User == entry.Username && run.Owner == owner {
						items = append(items, map[string]string{"id": key, "name": run.Name, "state": run.State, "revision": run.Revision})
					}
				}

				result = map[string]any{"data": items}
				return false, nil
			}

			run := index.Flows[id]
			if run == nil || run.Owner != owner || run.User != entry.Username {
				return false, errWorkMissing
			}

			if req.Method == http.MethodGet || req.Method == http.MethodHead {
				result, tag = run.flowDetail, run.Revision
				return false, nil
			}

			if !flowMatch(req, run) {
				return false, errWorkChanged
			}

			if strings.HasSuffix(req.Pattern, "/resume") {
				resume = run
				return false, nil
			}

			active := run.State == flowReady || run.Gate != nil
			if req.Method == http.MethodDelete {
				if active || run.State == flowBusy {
					return false, errWorkState
				}

				delete(index.Flows, id)
				status = http.StatusNoContent
				return true, nil
			}

			if !active {
				return false, errWorkState
			}

			run.clearGate()
			run.touch(flowStopped)
			result, tag = run.flowDetail, run.Revision
			return true, nil
		})
		if err == nil && resume != nil {
			deadline := time.Now().Add(time.Duration(handler.Runtime().RequestTimeout))
			if !entry.Expires.IsZero() && entry.Expires.Before(deadline) {
				deadline = entry.Expires
			}

			ctx, cancel := context.WithDeadline(req.Context(), deadline)
			defer cancel()
			err = handler.resumeFlow(ctx, entry, resume)
			result, tag = resume.flowDetail, resume.Revision
		}
	}

	if err != nil {
		managedError(out, err)
		return
	}

	if tag != "" {
		out.Header().Set("ETag", `"`+tag+`"`)
	}

	out.Header().Set("Content-Type", "application/json")
	out.WriteHeader(status)
	if result != nil {
		json.NewEncoder(out).Encode(result)
	}
}

func (handler *Handler) handleFlowGate(req *http.Request, entry apikey.Entry, data []byte) (any, string, error) {
	id := req.PathValue("id")
	ownAnswer := strings.HasSuffix(req.Pattern, "/answer")
	question := strings.Contains(req.Pattern, "/questions/") || ownAnswer
	var actor string
	err := handler.withSessions(entry, func(index sessionIndex, owner string, _ time.Time, _ SessionPolicy) (bool, error) {
		run := index.Flows[id]
		if run == nil || run.Gate == nil || run.Gate.User != entry.Username || run.Recipient != owner || run.Gate.Question != question || ownAnswer && run.User != entry.Username {
			return false, errWorkMissing
		}

		actor = run.User
		return false, nil
	})
	if err != nil {
		return nil, "", err
	}

	var result any
	var tag string
	err = handler.flowAccess(entry, actor, func(index sessionIndex, recipient, owner string, entries []apikey.Entry, now time.Time) (bool, error) {
		run := index.Flows[id]
		if run == nil || run.Gate == nil || run.Owner != owner || run.User != actor || run.Recipient != recipient ||
			run.Gate.User != entry.Username || run.Gate.Question != question || run.DecisionKey != "" || !now.Before(run.Gate.Expires) {
			return false, errWorkDenied
		}

		if actor != entry.Username && !activeIdentity(entries, actor, run.ActorKey, now) || actor == entry.Username && (!question || entry.ID != run.ActorKey) {
			return false, errWorkDenied
		}

		steps, err := handler.flowSteps(run)
		if err != nil || run.Step >= len(steps) || steps[run.Step].Name != run.Gate.Step {
			return false, errWorkDenied
		}

		step := steps[run.Step]
		if req.Method != http.MethodPost {
			result, tag = map[string]any{"actor": actor, "gate": run.Gate, "outputs": step.Outputs}, run.Revision
			return false, nil
		}

		if !flowMatch(req, run) {
			return false, errWorkChanged
		}

		outcome := "answered"
		if question {
			var values flowValues
			items, err := run.items(step)
			if err != nil || jsonv2.Unmarshal(data, &values, jsonv2.RejectUnknownMembers(true)) != nil || !values.matches(step.Outputs) {
				return false, errWorkInput
			}

			if err := run.advance(step, values, len(items), run.Step == len(steps)-1); err != nil {
				return false, err
			}
		} else {
			var decision struct {
				Approve *bool `json:"approve"`
			}
			if jsonv2.Unmarshal(data, &decision, jsonv2.RejectUnknownMembers(true)) != nil || decision.Approve == nil {
				return false, errWorkInput
			}

			outcome = flowDenied
			if *decision.Approve {
				run.DecisionKey = entry.ID
				outcome = flowApproved
			} else {
				run.clearGate()
			}

			run.touch(outcome)
		}

		if err := handler.flowSize(run); err != nil {
			return false, err
		}

		handler.identity.record(index, owner, entry.Username, "flow", step.Name, outcome, now)
		result = map[string]string{"outcome": outcome}
		return true, nil
	})
	return result, tag, err
}

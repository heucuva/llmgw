package gateway

import (
	"context"
	jsonv2 "encoding/json/v2"
	"errors"
	"net/http"
	"slices"
	"strings"
	"time"

	"github.com/heucuva/llmgw/internal/apikey"
	"github.com/heucuva/llmgw/internal/pipeline"
)

var errFlowPaused = errors.New("workflow paused")

type flowVisit func(sessionIndex, string, string, []apikey.Entry, time.Time) (bool, error)

func (handler *Handler) flowAccess(entry apikey.Entry, peer string, visit flowVisit) error {
	if peer == "" || peer == entry.Username {
		return handler.withSessions(entry, func(index sessionIndex, owner string, now time.Time, _ SessionPolicy) (bool, error) {
			return visit(index, owner, owner, nil, now)
		})
	}

	settings := handler.memorySettings()
	keys, store := handler.router.options.Keys, handler.router.options.Assistant
	return keys.WithSharingOwners(entry, peer, func(owner, other string, entries []apikey.Entry) error {
		if other == "" {
			return errWorkDenied
		}

		return settings.access(store, func(index sessionIndex, now time.Time) (bool, error) {
			return visit(index, owner, other, entries, now)
		})
	})
}

func (handler *Handler) flowBinding(name string) string {
	config := handler.policySnapshot()
	fields := []any{name, config.Sessions.Flows, handler.identity.revision, config.ReadLoop}
	if prompt := config.Prompts.HostedFlow; prompt != "" && prompt != defaultMessages.HostedFlow {
		fields = append(fields, prompt)
	}

	return workDigest(fields)
}

func (handler *Handler) flowSteps(run *hostedRun) ([]HostedStep, error) {
	p := handler.memorySettings().Flows
	def := p.Definitions[run.Name]
	if !slices.Contains(def.Users, run.User) || !handler.router.permissions.allows(run.User, scopeFlowRun) ||
		run.Binding != handler.flowBinding(run.Name) || !run.Inputs.matches(def.Inputs) {
		return nil, errWorkDenied
	}

	return pipeline.Compile(run.Name, def.Steps)
}

func (handler *Handler) flowSize(run *hostedRun) error {
	if int64(len(planJSON(run))) > int64(handler.memorySettings().Flows.MaxBytes) {
		return errManagedSize
	}

	return nil
}

func (handler *Handler) claimFlow(entry apikey.Entry, run *hostedRun, step HostedStep, action reviewedAction, args map[string]string) error {
	peer := step.Reviewer
	question := step.Type == "question"
	if question {
		peer = step.Responder
		if peer == "" {
			peer = entry.Username
		}
	} else if required := handler.identity.reviewer(actionTool, step.Tool); required != "" {
		peer = required
	}

	var paused bool
	err := handler.flowAccess(entry, peer, func(index sessionIndex, owner, other string, entries []apikey.Entry, now time.Time) (bool, error) {
		current := index.Flows[run.ID]
		if current == nil || current.Owner != owner || current.User != entry.Username || current.Revision != run.Revision ||
			current.State != flowReady && current.State != flowApproved {
			return false, errWorkChanged
		}

		if peer != "" && current.State == flowReady {
			ttl := step.TTL
			if ttl == 0 {
				ttl = handler.identity.policy.TTL
			}

			current.Gate = &flowGate{Step: step.Name, Question: question, User: peer, Preview: action, Expires: now.Add(time.Duration(ttl))}
			current.ActorKey, current.Recipient = entry.ID, other
			state := flowPending
			if question {
				state = flowAsking
			}

			current.touch(state)
			if err := handler.flowSize(current); err != nil {
				return false, err
			}

			handler.identity.record(index, owner, entry.Username, "flow", step.Name, state, now)
			*run = *current
			paused = true
			return true, nil
		}

		if peer != "" {
			gate := current.Gate
			if gate == nil || !now.Before(gate.Expires) || gate.Preview != action || gate.Step != step.Name ||
				gate.User != peer || current.ActorKey != entry.ID || other != current.Recipient ||
				!activeIdentity(entries, peer, current.DecisionKey, now) || !handler.router.permissions.allows(peer, scopeDecideAction) {
				return false, errWorkDenied
			}
		}

		if step.Type == "tool" {
			tool := handler.tools.policy.Tools[step.Tool]
			if err := handler.router.readLoop.guardManaged(current.Counts, tool, args); err != nil {
				return false, err
			}
		}

		current.clearGate()
		current.touch(flowBusy)
		handler.identity.record(index, owner, entry.Username, "flow", step.Name, "executing", now)
		*run = *current
		return true, nil
	})
	if err == nil && paused {
		return errFlowPaused
	}

	return err
}

func (handler *Handler) finishFlow(entry apikey.Entry, run *hostedRun, step HostedStep, values flowValues, total int, final, skip bool, failure error) error {
	return handler.withSessions(entry, func(index sessionIndex, owner string, now time.Time, _ SessionPolicy) (bool, error) {
		current := index.Flows[run.ID]
		if current == nil || current.Owner != owner || current.User != entry.Username || current.Revision != run.Revision {
			return false, errWorkChanged
		}

		if failure == nil {
			if skip {
				current.Skipped = append(current.Skipped, step.Name)
			}

			if err := current.advance(step, values, total, final); err != nil {
				return false, err
			}

			failure = handler.flowSize(current)
		}

		if failure != nil {
			current.clearGate()
			current.touch(flowFailed)
			current.Error = "step failed; inspect before retrying"
			switch failure {
			case errManagedSize, errManagedRollback, errManagedVerify, errToolFailed, errManagedConflict, errWorkInput:
				current.Error = failure.Error()
			}

			delete(current.Outputs, step.Name)
		}

		handler.identity.record(index, owner, entry.Username, "flow", step.Name, current.State, now)
		*run = *current
		return true, nil
	})
}

func (handler *Handler) executeFlowStep(ctx context.Context, entry apikey.Entry, run *hostedRun, step HostedStep, final bool) error {
	items, err := run.items(step)
	if err != nil {
		return err
	}

	if len(items) == 0 {
		return handler.finishFlow(entry, run, step, nil, 0, final, true, nil)
	}

	if run.Iteration >= len(items) {
		return errWorkState
	}

	item := items[run.Iteration]
	if step.When != nil {
		value, err := run.value(step.When.Ref, item)
		if err != nil {
			return err
		}

		if value != step.When.Equals {
			return handler.finishFlow(entry, run, step, nil, len(items), final, true, nil)
		}
	}

	args := make(map[string]string)
	remaining := int64(handler.memorySettings().Flows.MaxBytes)
	for key, expr := range step.Args {
		value, err := run.value(expr, item)
		if err != nil {
			return err
		}

		remaining -= int64(len(value))
		if remaining < 0 {
			return errManagedSize
		}

		args[key] = value
	}

	claim := func(action reviewedAction) error {
		return handler.claimFlow(entry, run, step, action, args)
	}
	var values flowValues
	switch step.Type {
	case "tool":
		toolCtx, cancel := context.WithTimeout(ctx, time.Duration(handler.tools.policy.Timeout))
		defer cancel()
		var result managedResult
		result, err = handler.invokeManaged(toolCtx, entry, managedCall{Tool: step.Tool, Args: args}, claim)
		if result.Truncated {
			err = errManagedSize
		}

		values = flowValues{"result": planJSON(result.Result)}
	case "model", "question":
		prompt := strings.NewReplacer(
			"{prompt}", step.Prompt,
			"{data}", string(planJSON(args)),
			"{outputs}", string(planJSON(step.Outputs)),
		).Replace(handler.router.prompts.HostedFlow)
		if int64(len(prompt)) > int64(handler.memorySettings().Flows.MaxBytes) {
			return errManagedSize
		}

		if step.Type == "model" {
			if !run.Consent || !handler.router.permissions.allows(entry.Username, scopeChat) {
				return errWorkDenied
			}

			if step.Reviewer == "" || run.State == flowApproved {
				if delay := handler.router.permissions[entry.Username].admit(time.Now()); delay > 0 {
					return &agentLimitError{delay}
				}
			}
		}

		if err = claim(reviewedAction{Action: step.Type, Target: step.Name, Input: prompt}); err != nil {
			return err
		}

		answer, status := handler.router.sessionAnswer(ctx, conversation{}, prompt, 0)
		if status != http.StatusOK || jsonv2.Unmarshal([]byte(answer), &values, jsonv2.RejectUnknownMembers(true)) != nil || !values.matches(step.Outputs) {
			err = errToolFailed
		}
	}

	if run.State != flowBusy {
		return err
	}

	if commit := handler.finishFlow(entry, run, step, values, len(items), final, false, err); commit != nil {
		return commit
	}

	return err
}

func (handler *Handler) resumeFlow(ctx context.Context, entry apikey.Entry, run *hostedRun) error {
	steps, err := handler.flowSteps(run)
	if err != nil {
		return err
	}

	if run.State != flowReady && run.State != flowApproved {
		return errWorkState
	}

	for count := 0; run.State == flowReady || run.State == flowApproved; count++ {
		if ctx.Err() != nil {
			return ctx.Err()
		}

		if count >= handler.memorySettings().Flows.MaxSteps || run.Step >= len(steps) {
			return errWorkState
		}

		if count != 0 {
			if delay := handler.router.permissions[entry.Username].admitPrincipal(time.Now()); delay > 0 {
				return &agentLimitError{delay}
			}
		}

		err := handler.executeFlowStep(ctx, entry, run, steps[run.Step], run.Step == len(steps)-1)
		if err == errFlowPaused {
			return nil
		}

		if err != nil {
			return err
		}
	}

	return nil
}

package gateway

import (
	"crypto/rand"
	"encoding/json"
	jsonv2 "encoding/json/v2"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/heucuva/llmgw/internal/apikey"
	"github.com/heucuva/llmgw/internal/pipeline"
	"github.com/heucuva/llmgw/internal/units"
)

type HostedFlowPolicy struct {
	MaxRuns     int                   `json:"max_runs"`
	MaxSteps    int                   `json:"max_steps"`
	MaxBytes    units.ByteSize        `json:"max_bytes"`
	Definitions map[string]HostedFlow `json:"definitions"`
}

type HostedFlow struct {
	Version int               `json:"version"`
	Users   []string          `json:"users"`
	Inputs  map[string]string `json:"inputs,omitempty"`
	Steps   []HostedStep      `json:"steps"`
}

type HostedStep struct {
	Name      string            `json:"name"`
	Type      string            `json:"type"`
	DependsOn []string          `json:"depends_on,omitempty"`
	When      *stepCondition    `json:"when,omitempty"`
	ForEach   string            `json:"for_each,omitempty"`
	MaxItems  int               `json:"max_items,omitempty"`
	Tool      string            `json:"tool,omitempty"`
	Args      map[string]string `json:"args,omitempty"`
	Prompt    string            `json:"prompt,omitempty"`
	Outputs   map[string]string `json:"outputs,omitempty"`
	Reviewer  string            `json:"reviewer,omitempty"`
	Responder string            `json:"responder,omitempty"`
	TTL       units.Duration    `json:"ttl,omitempty"`
}

type flowValues map[string]json.RawMessage

func validFlowSchema(fields map[string]string) bool {
	for key, kind := range fields {
		if !pipeline.ValidName(key) || kind != "string" && kind != "boolean" && kind != "integer" && kind != "strings" {
			return false
		}
	}

	return true
}

func (values flowValues) matches(fields map[string]string) bool {
	if len(values) != len(fields) {
		return false
	}

	for key, kind := range fields {
		raw := values[key]
		if len(raw) == 0 || string(raw) == "null" {
			return false
		}

		var dest any
		switch kind {
		case "string":
			dest = new(string)
		case "integer":
			dest = new(int64)
		case "boolean":
			dest = new(bool)
		case "strings":
			var list []*string
			if jsonv2.Unmarshal(raw, &list) != nil || slices.Contains(list, nil) {
				return false
			}

			continue
		default:
			return false
		}

		if jsonv2.Unmarshal(raw, dest) != nil {
			return false
		}
	}

	return true
}

func (step HostedStep) Node() (string, []string) {
	return step.Name, step.DependsOn
}

func (step HostedStep) Validate() error {
	if step.Name == "input" || step.Name == "item" || (step.ForEach == "") != (step.MaxItems == 0) || step.MaxItems < 0 ||
		step.TTL < 0 || !validFlowSchema(step.Outputs) || step.Type != "question" && step.Responder != "" ||
		step.Type != "tool" && step.Tool != "" || step.Type == "tool" && (step.Prompt != "" || len(step.Outputs) > 0) {
		return errWorkInput
	}

	switch step.Type {
	case "question", "model":
		if strings.TrimSpace(step.Prompt) == "" || len(step.Outputs) == 0 || step.Type == "question" && step.Reviewer != "" {
			return errWorkInput
		}
	case "tool":
		if step.Tool == "" {
			return errWorkInput
		}
	default:
		return errWorkInput
	}

	return nil
}

func (config Config) validateFlows() error {
	p := config.Sessions.Flows
	if p == nil {
		return nil
	}

	access := config.ListenerAccess
	if access.Identity == nil || p.MaxRuns < 1 || p.MaxSteps < 1 || p.MaxSteps > maxProgramSteps || len(p.Definitions) == 0 ||
		p.MaxBytes < 1 || p.MaxBytes > config.Sessions.QuotaBytes {
		return errors.New("sessions.flows needs identity, definitions, positive max_runs, max_steps <= 128 and max_bytes within the vault quota")
	}

	for name, def := range p.Definitions {
		if err := config.validateHostedFlow(name, def); err != nil {
			return fmt.Errorf("sessions.flows.definitions.%s: %w", name, err)
		}
	}

	return nil
}

func (config Config) validateHostedFlow(name string, def HostedFlow) error {
	p := config.Sessions.Flows
	access := config.ListenerAccess
	if def.Version != 1 || !routeName.MatchString(name) || !validFlowSchema(def.Inputs) || len(def.Users) == 0 || len(def.Steps) > p.MaxSteps {
		return errors.New("expected version 1, a valid name, inputs, users and bounded steps")
	}

	for i, user := range def.Users {
		if slices.Contains(def.Users[:i], user) || !slices.Contains(access.Users[user], scopeFlowRun) {
			return errors.New("expected distinct flows:run users")
		}
	}

	steps, err := pipeline.Compile(name, def.Steps)
	if err != nil {
		return err
	}

	schemas := map[string]map[string]string{"input": def.Inputs}
	budget := p.MaxSteps
	for _, step := range steps {
		budget -= max(1, step.MaxItems)
		if budget < 0 || step.TTL > access.Identity.TTL {
			return errors.New("step count or review TTL exceeds policy")
		}

		reviewer := step.Reviewer
		if step.Type == "tool" {
			if config.ManagedTools == nil {
				return errors.New("missing managed tools")
			}

			tool, ok := config.ManagedTools.Tools[step.Tool]
			if !ok || tool.Kind == toolProgram || !tool.validArgs(step.Args) && !(tool.Kind == treeOpen && len(step.Args) == 0) {
				return errors.New("expected registered non-program tool with matching arguments")
			}

			if required := access.Identity.Tools[step.Tool]; required != "" {
				if reviewer != "" && reviewer != required {
					return errors.New("cannot replace the tool reviewer")
				}

				reviewer = required
			}
		}

		if reviewer != "" && (!slices.Contains(access.effectiveScopes(reviewer), scopeDecideAction) || slices.Contains(def.Users, reviewer)) ||
			step.Responder != "" && !slices.Contains(access.effectiveScopes(step.Responder), scopeFlowAnswer) ||
			step.TTL != 0 && reviewer == "" && step.Type != "question" {
			return errors.New("invalid independent reviewer, responder or gate TTL")
		}

		refType := func(ref string) string {
			if ref == "$item" && step.ForEach != "" {
				return "string"
			}

			source, field, ok := strings.Cut(strings.TrimPrefix(ref, "$"), ".")
			if !strings.HasPrefix(ref, "$") || !ok || source != "input" && !slices.Contains(step.DependsOn, source) {
				return ""
			}

			return schemas[source][field]
		}

		if step.ForEach != "" && refType(step.ForEach) != "strings" || step.When != nil && refType(step.When.Ref) == "" {
			return errors.New("invalid condition or iteration reference")
		}

		for key, expr := range step.Args {
			if !pipeline.ValidName(key) || strings.HasPrefix(expr, "$") && !strings.HasPrefix(expr, "$$") && refType(expr) == "" {
				return errors.New("argument requires a declared dependency and output field")
			}
		}

		schema := step.Outputs
		if step.Type == "tool" {
			schema = map[string]string{"result": "string"}
		}

		if step.ForEach != "" {
			fields := make(map[string]string)
			for key := range schema {
				fields[key] = "strings"
			}

			schema = fields
		}

		schemas[step.Name] = schema
	}

	return nil
}

type flowGate struct {
	Step     string         `json:"step"`
	User     string         `json:"user"`
	Question bool           `json:"question,omitempty"`
	Preview  reviewedAction `json:"preview"`
	Expires  time.Time      `json:"expires_at"`
}

type flowDetail struct {
	ID        string                `json:"id"`
	Revision  string                `json:"revision"`
	Name      string                `json:"name"`
	State     string                `json:"state"`
	Created   time.Time             `json:"created_at"`
	Inputs    flowValues            `json:"inputs"`
	Outputs   map[string]flowValues `json:"outputs"`
	Skipped   []string              `json:"skipped,omitempty"`
	Step      int                   `json:"step"`
	Iteration int                   `json:"iteration"`
	Gate      *flowGate             `json:"gate,omitempty"`
	Error     string                `json:"error,omitempty"`
}

type hostedRun struct {
	flowDetail
	User        string         `json:"user"`
	Owner       string         `json:"owner"`
	Binding     string         `json:"binding"`
	ActorKey    string         `json:"actor_key,omitempty"`
	Recipient   string         `json:"recipient,omitempty"`
	DecisionKey string         `json:"decision_key,omitempty"`
	Consent     bool           `json:"consent,omitempty"`
	Counts      map[string]int `json:"counts"`
}

const (
	flowReady       = "ready"
	flowBusy        = "executing"
	flowPending     = "review"
	flowAsking      = "question"
	flowApproved    = "approved"
	flowDone        = "completed"
	flowDenied      = "denied"
	flowExpired     = "expired"
	flowStopped     = "canceled"
	flowFailed      = "failed"
	flowInterrupted = "interrupted"
)

func (run *hostedRun) touch(state string) {
	run.State, run.Revision = state, rand.Text()
}

func (run *hostedRun) clearGate() {
	run.Gate = nil
	run.ActorKey, run.Recipient, run.DecisionKey = "", "", ""
}

func (index *sessionIndex) validFlows() bool {
	if index.Flows == nil {
		index.Flows = make(map[string]*hostedRun)
	}

	for id, run := range index.Flows {
		if run == nil || run.ID != id || !apikey.ValidName(id) || !apikey.ValidName(run.Revision) || !routeName.MatchString(run.Name) ||
			!apikey.ValidName(run.User) || !apikey.ValidName(run.Owner) || run.Binding == "" || run.Created.IsZero() ||
			run.Step < 0 || run.Iteration < 0 || run.Outputs == nil || run.Counts == nil {
			return false
		}

		switch run.State {
		case flowAsking, flowPending, flowApproved:
			if run.Gate == nil || run.Gate.Expires.IsZero() || run.ActorKey == "" || run.Recipient == "" ||
				run.Gate.Question != (run.State == flowAsking) || (run.DecisionKey != "") != (run.State == flowApproved) {
				return false
			}
		case flowReady, flowBusy, flowDone, flowFailed, flowStopped, flowExpired, flowDenied, flowInterrupted:
			if run.Gate != nil {
				return false
			}
		default:
			return false
		}
	}

	return true
}

func (index sessionIndex) recoverFlows(now time.Time) bool {
	changed := false
	for _, run := range index.Flows {
		switch {
		case run.State == flowBusy:
			run.touch(flowInterrupted)
		case run.Gate != nil && !now.Before(run.Gate.Expires):
			run.clearGate()
			run.touch(flowExpired)
		case run.State == flowApproved:
			run.DecisionKey = ""
			run.touch(flowPending)
		default:
			continue
		}

		changed = true
	}

	return changed
}

func (run *hostedRun) value(expr, item string) (string, error) {
	if !strings.HasPrefix(expr, "$") || strings.HasPrefix(expr, "$$") {
		return strings.TrimPrefix(expr, "$"), nil
	}

	if expr == "$item" {
		return item, nil
	}

	source, field, _ := strings.Cut(expr[1:], ".")
	values := run.Outputs[source]
	if source == "input" {
		values = run.Inputs
	}

	raw := values[field]
	if len(raw) == 0 {
		return "", errWorkInput
	}

	var text string
	if json.Unmarshal(raw, &text) == nil {
		return text, nil
	}

	return string(raw), nil
}

func (run *hostedRun) items(step HostedStep) ([]string, error) {
	if step.ForEach == "" {
		return []string{""}, nil
	}

	text, err := run.value(step.ForEach, "")
	var values []string
	if err != nil || json.Unmarshal([]byte(text), &values) != nil || len(values) > step.MaxItems {
		return nil, errWorkInput
	}

	return values, nil
}

func (run *hostedRun) advance(step HostedStep, values flowValues, total int, final bool) error {
	if step.ForEach == "" {
		run.Outputs[step.Name] = values
	} else {
		fields := run.Outputs[step.Name]
		if fields == nil {
			fields = make(flowValues)
			run.Outputs[step.Name] = fields
		}

		for key, raw := range values {
			var list []string
			if prior := fields[key]; prior != nil && json.Unmarshal(prior, &list) != nil {
				return errWorkInput
			}

			var text string
			if json.Unmarshal(raw, &text) != nil {
				text = string(raw)
			}

			fields[key] = planJSON(append(list, text))
		}
	}

	run.clearGate()
	run.touch(flowReady)
	run.Iteration++
	if run.Iteration >= total {
		run.Step++
		run.Iteration = 0
		if final {
			run.touch(flowDone)
		}
	}

	return nil
}

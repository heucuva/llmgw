package gateway

import (
	"context"
	"errors"
	"maps"
	"slices"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/heucuva/llmgw/internal/apikey"
)

var (
	errManagedSize = errors.New("managed input or result exceeds limit")
	errManagedLoop = errors.New("managed call loop limit reached")
)

type managedCall struct {
	Tool          string            `json:"tool"`
	Agent         string            `json:"agent,omitempty"`
	AgentRevision string            `json:"agent_revision,omitempty"`
	Review        bool              `json:"review,omitempty"`
	Approval      string            `json:"approval,omitempty"`
	Background    bool              `json:"background,omitempty"`
	Args          map[string]string `json:"args"`
	Steps         []programStep     `json:"steps,omitempty"`
}

type managedResult struct {
	Result    string        `json:"result"`
	Truncated bool          `json:"truncated"`
	Process   string        `json:"process,omitempty"`
	Ticket    *reviewTicket `json:"-"`
}

type programStep struct {
	Name     string            `json:"name"`
	Tool     string            `json:"tool"`
	Args     map[string]string `json:"args"`
	Approval string            `json:"approval,omitempty"`
	When     *stepCondition    `json:"when,omitempty"`
}

type stepCondition struct {
	Ref    string `json:"ref"`
	Equals string `json:"equals"`
}

func (tool ManagedTool) kind() string {
	if tool.Kind == "" {
		return "wasi"
	}

	return tool.Kind
}

func (tool ManagedTool) fields() []string {
	switch tool.Kind {
	case treeOpen, toolProgram:
		return []string{}
	case treeDrop:
		return []string{"tree"}
	case treeRead, treeDiff, treePublish:
		return []string{"tree", "file"}
	case treeSearch:
		return []string{"tree", "query"}
	case treeWrite:
		return []string{"tree", "file", "text"}
	case treePatch:
		return []string{"tree", "file", "old", "text"}
	default:
		if tool.Project != "" {
			return []string{"tree", "text"}
		}

		return []string{"text"}
	}
}

func (tool ManagedTool) schema(policy ManagedToolPolicy) map[string]any {
	properties := make(map[string]any)
	for _, field := range tool.fields() {
		property := map[string]any{"type": "string"}
		if field == "file" {
			property["enum"] = slices.Sorted(maps.Keys(policy.Worktrees.Projects[tool.Project].Files))
		}

		properties[field] = property
	}

	return map[string]any{"type": "object", "properties": properties, "required": tool.fields(), "additionalProperties": false}
}

func (tool ManagedTool) validArgs(args map[string]string) bool {
	fields := tool.fields()
	if args == nil || len(args) != len(fields) {
		return false
	}

	for _, name := range fields {
		if _, ok := args[name]; !ok {
			return false
		}
	}

	return true
}

func (handler *Handler) managedAccess(user, name, agent, revision string) error {
	permissions := handler.router.permissions
	if !permissions.allows(user, scopeToolsRead) || !permissions.allows(user, scopeToolsInvoke) ||
		!slices.Contains(handler.tools.policy.Tools[name].Users, user) || !handler.tools.access.permitsTarget(user, actionTool, name) {
		return errToolMissing
	}

	if agent != "" || revision != "" {
		profile := handler.router.agents[agent]
		if !profile.allows(user) || profile.revision() != revision || profile.Tools == nil ||
			!slices.Contains(profile.Tools.Allow, name) || !permissions.allows(user, scopeChat) {
			return errWorkDenied
		}
	}

	return nil
}

// A hosted step supplies a checkpoint gate in place of the interactive
// ticket exchange. Both see exactly the same resolved call and snapshot.
type managedGate func(reviewedAction) error

func (handler *Handler) invokeManaged(ctx context.Context, entry apikey.Entry, call managedCall, gate managedGate) (managedResult, error) {
	var result managedResult
	tools := handler.tools
	policy := tools.policy
	tool := policy.Tools[call.Tool]
	if err := handler.managedAccess(entry.Username, call.Tool, call.Agent, call.AgentRevision); err != nil {
		if slices.Contains(tool.Users, entry.Username) {
			if audit := handler.recordDenial(entry, actionTool, call.Tool); audit != nil {
				return result, audit
			}
		}

		return result, err
	}

	if !tool.validArgs(call.Args) || call.Background && (tool.Command == nil || !tool.Command.Background) ||
		(tool.Kind == toolProgram) != (len(call.Steps) > 0) || len(call.Steps) > policy.MaxProgramSteps {
		return result, errWorkInput
	}

	input := call.Args["text"]
	if tool.Kind == toolProgram {
		input = string(planJSON(call.Steps))
	} else if tool.Kind != "" || tool.Project != "" {
		input = string(planJSON(call.Args))
	}

	if int64(len(input)) > int64(policy.InputBytes) {
		return result, errManagedSize
	}

	var op *treeOperation
	var files map[string]string
	if tool.Project != "" {
		tools.treeMu.Lock()
		defer tools.treeMu.Unlock()
		var err error
		op, err = handler.prepareTree(ctx, entry, tool, call.Args)
		if err != nil {
			return result, err
		}

		input = op.preview(tool, call.Args)
		files = op.mounts
		if tool.Verify != "" {
			if err := handler.managedAccess(entry.Username, tool.Verify, call.Agent, call.AgentRevision); err != nil {
				return result, err
			}

			if int64(len(op.tree.Files[op.alias].text())) > int64(policy.InputBytes) {
				return result, errManagedSize
			}
		}
	}

	if ctx.Err() != nil {
		return result, ctx.Err()
	}

	action := reviewedAction{Action: actionTool, Target: call.Tool, Agent: call.Agent, AgentRevision: call.AgentRevision, Input: input, Background: call.Background}
	if gate != nil {
		if err := gate(action); err != nil {
			return result, err
		}
	} else {
		ticket, err := handler.checkAction(entry, action, call.Review, call.Approval, nil, false)
		if err != nil {
			return result, err
		}

		if call.Review {
			return managedResult{Ticket: &ticket}, nil
		}
	}

	if call.Agent != "" {
		if err := handler.router.admitAgent("tools:"+call.Agent, entry.Username); err != nil {
			return result, err
		}

		if tool.Verify != "" {
			if err := handler.router.admitAgent("tools:"+call.Agent, entry.Username); err != nil {
				return result, err
			}
		}
	}

	if ctx.Err() != nil {
		return result, ctx.Err()
	}

	switch {
	case call.Background:
		return handler.startManagedProcess(entry, call, files)
	case tool.Kind == toolProgram:
		return handler.runProgram(ctx, entry, call)
	case tool.Kind == "":
		text, truncated, err := tools.command(ctx, call.Tool, entry.Username, call.Args["text"], files)
		return managedResult{Result: text, Truncated: truncated}, err
	}

	if tool.Kind == treeOpen && len(op.id) > int(policy.OutputBytes) {
		return result, errManagedSize
	}

	text, err := handler.executeTree(ctx, entry, call, tool, op)
	if err != nil {
		return result, err
	}

	limit := int(policy.OutputBytes)
	if len(text) > limit {
		result.Truncated = true
		for limit > 0 && !utf8.RuneStart(text[limit]) {
			limit--
		}

		text = text[:limit]
	}

	result.Result = text
	return result, nil
}

func (policy ReadLoopPolicy) guardManaged(counts map[string]int, tool ManagedTool, args map[string]string) error {
	if !*policy.Enabled {
		return nil
	}

	limit := policy.MaxIdentical
	switch tool.Kind {
	case "":
		limit = *policy.MaxIdenticalCommands
	case treeWrite, treePatch, treePublish, treeDrop:
		limit = *policy.MaxIdenticalEdits
	default:
		counts["reads"]++
		if counts["reads"] > policy.MaxReads {
			return errManagedLoop
		}
	}

	key := workDigest([]any{tool.Kind, tool.Project, tool.SHA256, args})
	counts[key]++
	if limit > 0 && counts[key] > limit {
		return errManagedLoop
	}

	return nil
}

func (handler *Handler) runProgram(ctx context.Context, entry apikey.Entry, call managedCall) (managedResult, error) {
	values := make(map[string]string)
	counts := make(map[string]int)
	remaining := int64(handler.tools.policy.OutputBytes)
	var last managedResult
	for _, step := range call.Steps {
		tool := handler.tools.policy.Tools[step.Tool]
		if _, found := values[step.Name]; found || !routeName.MatchString(step.Name) || tool.Kind == toolProgram || step.Args == nil {
			return managedResult{}, errWorkInput
		}

		if step.When != nil {
			value, ok := values[step.When.Ref]
			if !ok {
				return managedResult{}, errWorkInput
			}

			if value != step.When.Equals {
				values[step.Name] = ""
				continue
			}
		}

		args := maps.Clone(step.Args)
		for name, expr := range args {
			if ref, ok := strings.CutPrefix(expr, "$"); ok {
				value, found := values[ref]
				if !found {
					return managedResult{}, errWorkInput
				}

				args[name] = value
			}
		}

		if err := handler.router.readLoop.guardManaged(counts, tool, args); err != nil {
			return managedResult{}, err
		}

		if delay := handler.router.permissions[entry.Username].admitPrincipal(time.Now()); delay > 0 {
			return managedResult{}, &agentLimitError{delay}
		}

		nested := managedCall{Agent: call.Agent, AgentRevision: call.AgentRevision, Tool: step.Tool, Args: args, Approval: step.Approval}
		result, err := handler.invokeManaged(ctx, entry, nested, nil)
		if err != nil {
			return managedResult{}, err
		}

		remaining -= int64(len(result.Result))
		if remaining < 0 || result.Truncated {
			return managedResult{}, errManagedSize
		}

		values[step.Name], last = result.Result, result
	}

	return last, nil
}

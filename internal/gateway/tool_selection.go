package gateway

import (
	"context"
	"encoding/json"
	"errors"
	"maps"
	"slices"
	"strings"
	"time"

	"github.com/heucuva/llmgw/internal/codec"
	"github.com/heucuva/llmgw/internal/routing"
	"github.com/heucuva/llmgw/internal/toolmenu"
)

const discoverTools = "llmgw_find_tools"

// Each model call owns its menu. Do not replace plan.Tools: retries, sibling
// assignments and resumed clients may each have a different eligible set.
type toolWindow struct {
	stage, workflow, role string
	task                  string
	previous              string
	recent                []string
	query                 string
	feedback              string
	round                 int
	model                 string
	selection             toolmenu.Selection
	hint                  func([]string) string
	replay                *coordinatorReplay
}

func newToolWindow(stage, workflow, role string, messages []planTurn) *toolWindow {
	window := &toolWindow{stage: stage, workflow: workflow, role: role}
	results := make(map[string]bool)
	seen := make(map[string]bool)
	prior, repeat := false, false
	for i := len(messages) - 1; i >= 0; i-- {
		turn := messages[i]
		switch turn.Role {
		case "user":
			if prior {
				window.previous = userRequest(turnText(turn))
				return window
			}

			window.task = userRequest(turnText(turn))
			prior = true
			clear(results)
			switch strings.Trim(strings.ToLower(window.task), " \t\r\n.!?") {
			case "again", "do it again", "do that again", "run that again", "run it again", "repeat that", "repeat it", "rerun it", "rerun that", "same again":
				repeat = len(window.recent) == 0
			}
		case "tool":
			if turn.ToolCallID != "" && (!prior || repeat) {
				results[turn.ToolCallID] = !turn.ToolError
			}
		case "assistant":
			for _, call := range slices.Backward(turn.ToolCalls) {
				name := call.Function.Name
				if results[call.ID] && !seen[name] && !strings.HasPrefix(name, "llmgw_") {
					window.recent = append(window.recent, name)
					seen[name] = true
				}
				delete(results, call.ID)
			}
		}
	}

	return window
}

func (workers *pool) chooseFamily(ctx context.Context, policy toolmenu.Policy, facts requestFacts, text string, families []string, activity *requestLog) (string, error) {
	ctx, cancel := context.WithTimeout(ctx, time.Duration(policy.ClassifierTimeout))
	defer cancel()
	classifier, release, err := workers.acquireClassifier(ctx, facts)
	if err != nil {
		return "", err
	}
	defer release()
	if classifier.Remote || !classifier.IsClassifier() {
		return "", errors.New("tool selection requires a local classifier")
	}

	limits, err := workers.policy.classify.Decide(classifierFacts{facts, classifier.Name, "history", "judge"})
	if err != nil {
		return "", err
	}

	prompt := strings.ReplaceAll(policy.ClassifierPrompt, "{families}", strings.Join(families, ", "))
	messages := []map[string]string{
		{"role": "system", "content": prompt},
		{"role": "user", "content": limits.Sample(text)},
	}
	schema := routing.DecisionFormat("tool_family", "family", append(slices.Clip(families), "none"))
	var result struct{ Family string }
	if err := classifier.classifierResult(ctx, messages, schema, &result, limits, workers.stats, activity); err != nil {
		return "", err
	}

	if !slices.Contains(schema.Choices, result.Family) {
		return "", errors.New("invalid tool family")
	}

	return result.Family, nil
}

func (window *toolWindow) project(ctx context.Context, gateway *router, selected *reservation, body map[string]json.RawMessage, activity *requestLog) {
	window.replay = nil
	window.feedback = gateway.prompts.DiscoveryFeedback
	if body["tools"] == nil {
		return
	}

	// Do not rewrite forced choices or non-function APIs.
	switch string(body["tool_choice"]) {
	case "", "null", `"auto"`:
	case `"required"`:
		if window.stage == "chat" {
			return
		}
	default:
		return
	}

	model := selected.worker.Name
	policy := gateway.planning.ToolSelection.For(window.workflow, window.stage, window.role, model)
	if !*policy.Enabled {
		window.model = ""
		return
	}

	chat := window.stage == "chat"
	var raw []json.RawMessage
	if json.Unmarshal(body["tools"], &raw) != nil || len(raw) == 0 {
		return
	}

	// Keep definitions byte-for-byte, including vendor fields not represented
	// in the planner's functionSpec. Internal coordination tools are separate.
	var names []string
	for _, item := range raw {
		var def struct {
			Type, Name string
			Function   struct{ Name string }
		}
		if json.Unmarshal(item, &def) != nil || def.Type != "function" {
			return
		}

		name := def.Function.Name
		if chat && selected.facts.API == ResponsesAPI {
			name = def.Name
		}
		if name == "" || chat && strings.HasPrefix(name, "llmgw_") {
			return
		}
		if !chat && strings.HasPrefix(name, "llmgw_") {
			break
		}

		names = append(names, name)
	}

	if len(names) == 0 {
		return
	}

	if window.model != model {
		text, role := window.task, window.role
		if window.round > 0 {
			text, role = window.query, ""
		}

		classify := func(families []string) string {
			if window.round > 0 || text == "" {
				return ""
			}

			family, err := gateway.workers.chooseFamily(ctx, policy, selected.facts, text, families, activity)
			if err != nil && activity.logger != nil {
				activity.printf("#%d tool_selection classifier=unavailable fallback=local", activity.id)
			}

			return family
		}
		window.model = model
		window.selection = policy.Select(names, text, role, window.recent, chat, window.round, classify)
		if chat && policy.RetainBytes > 0 && window.previous != "" {
			sizes := make([]int, len(names))
			for i := range names {
				sizes[i] = len(raw[i])
			}

			window.selection = policy.Retain(window.selection, names, window.previous, sizes)
		}
		if activity.logger != nil {
			activity.printf("#%d tool_selection stage=%s method=%s offered=%d eligible=%d discovery=%t round=%d",
				activity.id,
				window.stage,
				window.selection.Reason,
				len(window.selection.Names),
				len(names),
				window.selection.Discovery,
				window.round)
		}
	}

	var tools []json.RawMessage
	for index, name := range names {
		if slices.Contains(window.selection.Names, name) {
			tools = append(tools, raw[index])
		}
	}
	tools = append(tools, raw[len(names):]...)
	if window.selection.Discovery {
		tools = append(tools, planJSON(planTool{Type: "function", Function: functionSpec{
			Name: discoverTools, Description: policy.DiscoveryPrompt,
			Parameters: json.RawMessage(`{"type":"object","properties":{"query":{"type":"string"}},"required":["query"],"additionalProperties":false}`),
		}}))
	}

	if len(tools) == 0 {
		delete(body, "tools")
		delete(body, "parallel_tool_calls")
		delete(body, "tool_choice")
	} else {
		body["tools"] = planJSON(tools)
	}

	// The gateway-generated coordinator prompt must not advertise a hidden
	// progress or delegation function. Never rewrite user or tool messages.
	if window.hint != nil {
		full, visible := window.hint(nil), window.hint(window.selection.Names)
		if full != visible {
			var turns []json.RawMessage
			var system planTurn
			if json.Unmarshal(body["messages"], &turns) == nil && len(turns) > 0 &&
				json.Unmarshal(turns[0], &system) == nil && system.Role == "system" {
				original := turnText(system)
				prompt := strings.Replace(original, full, visible, 1)
				turns[0] = planJSON(textTurn("system", prompt))
				body["messages"] = planJSON(turns)

				// Match the projected prompt but keep the canonical instructions
				// as the stable replay key across successive coordinator turns.
				if replay, ok := ctx.Value(coordinatorReplayKey{}).(coordinatorReplay); ok && replay.prompt == original {
					replay.prompt = prompt
					window.replay = &replay
				}
			}
		}
	}
}

// Discovery is a private exchange with this model only. Its messages, tool
// IDs and any provider replay items must not change durable turn indices.
func (window *toolWindow) discover(turn planTurn, body map[string]json.RawMessage, history *responseHistory, worker string) (map[string]json.RawMessage, *responseHistory, error) {
	if window == nil || window.model == "" {
		return nil, nil, nil
	}

	for _, call := range turn.ToolCalls {
		if call.Function.Name != discoverTools {
			if !internalCall(call) && !slices.Contains(window.selection.Names, call.Function.Name) {
				return nil, nil, planFailure("model requested a tool outside its selected menu")
			}

			continue
		}

		var args struct {
			Query string `json:"query"`
		}
		if !window.selection.Discovery || len(turn.ToolCalls) != 1 ||
			codec.Decode([]byte(call.Function.Arguments), &args) != nil || strings.TrimSpace(args.Query) == "" {
			return nil, nil, planFailure("invalid or unavailable tool discovery request")
		}

		var messages []planTurn
		if json.Unmarshal(body["messages"], &messages) != nil {
			return nil, nil, planFailure("invalid discovery history")
		}

		window.query, window.model = args.Query, ""
		window.round++
		scratch := responseHistory{Worker: history.Worker, Turns: maps.Clone(history.Turns)}
		scratch.remember(worker, len(messages), turn)
		feedback := planJSON(map[string]string{"status": "search complete", "instruction": window.feedback})
		reply := textTurn("tool", string(feedback))
		reply.ToolCallID = call.ID
		next := maps.Clone(body)
		next["messages"] = planJSON(append(messages, turn, reply))
		return next, &scratch, nil
	}

	return nil, nil, nil
}

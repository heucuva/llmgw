package gateway

import (
	"bytes"
	"cmp"
	"context"
	"crypto/rand"
	"encoding/json"
	"errors"
	"maps"
	"net/http"
	"slices"
	"strings"
	"unicode/utf8"

	"github.com/heucuva/llmgw/internal/codec"
	"github.com/heucuva/llmgw/internal/documents"
	"github.com/heucuva/llmgw/internal/workflow/inference"
)

const (
	toolsMode     = "tools"
	adaptiveMode  = "adaptive"
	directFlow    = "direct"
	delegateFlow  = "delegate"
	parallelFlow  = "parallel"
	reviewFlow    = "review"
	callPrefix    = "call_llmgw_"
	plannerCaller = -1
)

var internalTools = []planTool{
	{Type: "function", Function: functionSpec{
		Name: "llmgw_delegate", Description: defaultMessages.Planner.ToolDescriptions["llmgw_delegate"],
		Parameters: json.RawMessage(`{"type":"object","properties":{"task":{"type":"string"},"title":{"type":"string"}},"required":["task"],"additionalProperties":false}`),
	}},
	{Type: "function", Function: functionSpec{
		Name: "llmgw_search", Description: defaultMessages.Planner.ToolDescriptions["llmgw_search"],
		Parameters: json.RawMessage(`{"type":"object","properties":{"query":{"type":"string"}},"required":["query"],"additionalProperties":false}`),
	}},
	{Type: "function", Function: functionSpec{
		Name: "llmgw_read", Description: defaultMessages.Planner.ToolDescriptions["llmgw_read"],
		Parameters: json.RawMessage(`{"type":"object","properties":{"id":{"type":"string"},"offset":{"type":"integer","minimum":0}},"required":["id"],"additionalProperties":false}`),
	}},
}

func (policy planningPolicy) workflow(work Workload, api string, task taskInput, body map[string]json.RawMessage, preferred string) string {
	if planBypassReason(api, task, body) != "" {
		return directFlow
	}

	return cmp.Or(preferred, policy.Workflows[work], directFlow)
}

// Only return fixed log labels here, never values supplied by the client.
func planBypassReason(api string, task taskInput, body map[string]json.RawMessage) string {
	if len(task.turns) == 0 || task.turns[len(task.turns)-1].role != "user" {
		return "not_user_turn"
	}

	if body["n"] != nil && string(body["n"]) != "1" {
		return "completion_count"
	}

	if raw := body["text"]; raw != nil {
		var text struct {
			Format    struct{ Type string } `json:"format"`
			Verbosity *string               `json:"verbosity"`
		}
		if codec.Decode(raw, &text) != nil {
			return "text_options"
		}

		if text.Format.Type != "" && text.Format.Type != "text" {
			return "text_format"
		}

		// Responses verbosity is a style hint, not a structured output contract.
		if text.Verbosity != nil && (api != ResponsesAPI || !slices.Contains([]string{"low", "medium", "high"}, *text.Verbosity)) {
			return "text_options"
		}
	}

	if raw := body["response_format"]; raw != nil && string(raw) != "null" {
		var format struct{ Type string }
		if codec.Decode(raw, &format) != nil || format.Type != "text" {
			return "response_format"
		}
	}

	switch string(body["tool_choice"]) {
	case "", `"auto"`, "null":
	case `"none"`:
		return "tools_disabled"
	default:
		return "tool_choice"
	}

	if raw := body["tools"]; raw != nil {
		var tools []struct{ Type string }
		if json.Unmarshal(raw, &tools) != nil {
			return "invalid_tools"
		}

		for _, tool := range tools {
			if tool.Type == "tool_search" {
				return "tool_search"
			}

			if tool.Type != "function" {
				return "non_function_tool"
			}
		}
	}

	return ""
}

func planningRequest(api string, body map[string]json.RawMessage) bool {
	var tools []json.RawMessage
	if raw := body["tools"]; len(raw) != 0 && (json.Unmarshal(raw, &tools) != nil || len(tools) > 0) && string(body["tool_choice"]) != `"none"` {
		return true
	}

	return pendingHandoff(api, body)
}

func pendingHandoff(api string, body map[string]json.RawMessage) bool {
	input := body["messages"]
	if api == ResponsesAPI {
		input = body["input"]
	}

	if !bytes.Contains(input, []byte(callPrefix)) {
		return false
	}

	turns, err := plannerTurns(api, body)
	if err != nil || len(turns) == 0 {
		return false
	}

	last := turns[len(turns)-1]
	return last.Role == "tool" && strings.HasPrefix(last.ToolCallID, callPrefix)
}

func (gateway *router) startPlan(api string, body map[string]json.RawMessage, owner string, control planControl) (*planState, error) {
	turns, err := plannerTurns(api, body)
	if err != nil || len(turns) == 0 {
		return nil, errors.New("invalid tool-enabled conversation")
	}

	tools, err := plannerTools(api, body["tools"])
	if err != nil {
		return nil, err
	}

	options, err := plannerOptions(api, body)
	if err != nil {
		return nil, err
	}

	outputs := make(map[string]json.RawMessage)
	var id string
	for index := len(turns) - 1; index >= 0 && turns[index].Role == "tool"; index-- {
		turn := turns[index]
		if strings.HasPrefix(turn.ToolCallID, callPrefix) {
			current, _, ok := strings.Cut(strings.TrimPrefix(turn.ToolCallID, callPrefix), "_")
			if !ok || current == "" || (id != "" && current != id) {
				return nil, documents.ErrMissing
			}

			id = current
		}

		if _, duplicate := outputs[turn.ToolCallID]; duplicate || len(turn.Content) == 0 {
			return nil, errors.New("duplicate or missing tool output")
		}

		outputs[turn.ToolCallID] = turn.Content
	}

	last := turns[len(turns)-1]
	if control.resumeID != "" {
		if len(outputs) != 0 || last.Role != "user" {
			return nil, errors.New("resume a checkpoint with a user message, not tool results")
		}

		id = control.resumeID
	}

	fresh := func() *planState {
		var replay readReplay
		if control.workflow != "" {
			replay = replayReads(turns, nil)
			replay.first = len(replay.turns)
		} else {
			replay = replayReads(turns, gateway.readTimeline(api, owner))
		}

		return &planState{
			API:        api,
			Work:       control.work,
			Category:   control.category,
			Workflow:   control.workflow,
			Messages:   turns,
			Tools:      tools,
			Options:    options,
			Goal:       gateway.planning.preview(control.goal),
			Reads:      gateway.readPolicy(control.workflow).history(replay),
			transcript: turns,
		}
	}

	if id == "" {
		return fresh(), nil
	}

	data, err := gateway.documents.Get(owner, id)
	if errors.Is(err, documents.ErrMissing) && control.resumeID == "" && gateway.planning.MissingToolState != "error" {
		return gateway.recoverHandoff(fresh(), owner, id, outputs)
	}

	if err != nil {
		return nil, err
	}
	defer clear(data)

	var plan planState
	if json.Unmarshal(data, &plan) != nil || plan.API != api || plan.Checkpoint != (control.resumeID != "") || (!plan.Checkpoint && len(plan.Pending) == 0) {
		return nil, documents.ErrMissing
	}

	if len(outputs) != len(plan.Pending) {
		return nil, errors.New("return all requested tool outputs together")
	}

	handoff := newHandoff(owner, api, id, gateway.session, len(plan.Pending))
	for index, pending := range plan.Pending {
		output, ok := outputs[handoff.callID(index)]
		if !ok {
			return nil, errors.New("unexpected planner tool call ID")
		}

		if pending.Notification {
			continue
		}
		plan.toolResult(pending, output)
		plan.returnedFile(pending, gateway.readLoop)
		name := gateway.planning.preview(pending.Call.Function.Name)
		if !slices.Contains(plan.ReturnedTools, name) {
			plan.ReturnedTools = append(plan.ReturnedTools, name)
		}

		if matchesTool(gateway.readLoop.EditTools, pending.Call.Function.Name) {
			plan.Files = fileCache{}
			if plan.Reads.editResult(gateway.readLoop, output) {
				plan.resetWorkerReads()
			}
		}
	}

	plan.Pending = nil
	plan.resumeID = id
	plan.transcript = turns
	if (plan.Run != nil || len(plan.Queued) > 0 || plan.NextCalls != nil) && string(plan.Options["parallel_tool_calls"]) == "false" {
		options["parallel_tool_calls"] = plan.Options["parallel_tool_calls"]
	}

	if plan.Checkpoint {
		plan.Checkpoint = false
		plan.CheckpointReply = ""
		plan.Files = fileCache{}
		plan.Reads = readWindow{}
		plan.resetWorkerReads()

		plan.Messages = append(plan.Messages, last)
		if options["max_tokens"] != nil || options["max_completion_tokens"] != nil {
			delete(plan.Options, "max_tokens")
			delete(plan.Options, "max_completion_tokens")
		}

		maps.Copy(plan.Options, options)
		options = plan.Options
	}

	plan.Options = options
	if _, supplied := body["tools"]; supplied || string(body["tool_choice"]) == `"none"` {
		plan.Tools = tools
	}

	for _, pending := range plan.Queued {
		if !plan.acceptsQueued(pending.Call) {
			return nil, errors.New("queued tool is no longer available")
		}
	}

	if next := plan.NextCalls; next != nil {
		if next.Turn < 0 || next.Turn >= len(plan.Messages) || next.Call < 0 || next.Call >= len(plan.Messages[next.Turn].ToolCalls) {
			return nil, documents.ErrMissing
		}

		for _, call := range plan.Messages[next.Turn].ToolCalls[next.Call:] {
			if !internalCall(call) && !plan.acceptsQueued(call) {
				return nil, errors.New("queued tool is no longer available")
			}
		}
	}

	return &plan, nil
}

func (plan *planState) acceptsQueued(call functionCall) bool {
	if !plan.accepts(call) {
		return false
	}

	choice := plan.Options["tool_choice"]
	switch string(choice) {
	case "", "null", `"auto"`, `"required"`:
		return true
	}

	var forced planTool
	return json.Unmarshal(choice, &forced) == nil && forced.Type == "function" && forced.Function.Name == call.Function.Name
}

func internalCall(call functionCall) bool {
	return slices.ContainsFunc(internalTools, func(tool planTool) bool { return tool.Function.Name == call.Function.Name })
}

func (policy planningPolicy) lookupDocument(cache *documents.Cache, owner string, call functionCall) (any, error) {
	var args struct {
		Query  string `json:"query"`
		ID     string `json:"id"`
		Offset int    `json:"offset"`
	}
	if codec.Decode([]byte(call.Function.Arguments), &args) != nil {
		return nil, errors.New("invalid document lookup")
	}

	if call.Function.Name == "llmgw_search" {
		if strings.TrimSpace(args.Query) == "" || len(args.Query) > cache.PreviewLimit() {
			return nil, errors.New("expected a short non-empty document search")
		}

		return cache.Search(owner, args.Query), nil
	}

	data, err := cache.Get(owner, args.ID)
	if err != nil {
		return map[string]string{"error": documents.ErrMissing.Error()}, nil
	}
	defer clear(data)

	if args.Offset < 0 || args.Offset >= len(data) || !utf8.RuneStart(data[args.Offset]) {
		return nil, errors.New("invalid document offset")
	}

	end := args.Offset + int(min(int64(len(data)-args.Offset), int64(policy.ReadPageBytes)))
	for end < len(data) && !utf8.RuneStart(data[end]) {
		end--
	}

	page := map[string]any{"content": string(data[args.Offset:end])}
	if end < len(data) {
		page["next_offset"] = end
	}

	return page, nil
}

func (plan *planState) dispatchTools(cache *documents.Cache, owner string, start assignmentRef, policy planningPolicy, activity *requestLog) error {
	calls := plan.Messages[start.Turn].ToolCalls[start.Call:]
	limit := policy.batchLimit(plan.Options, calls, plan.Run != nil)
	if (policy.MaxQueuedCalls > 0 || plan.NextCalls != nil) && len(calls) > limit {
		if start.Call == 0 {
			for _, call := range calls[limit:] {
				if !internalCall(call) && !plan.accepts(call) {
					return errors.New("planner requested an undeclared client tool")
				}
			}
		}

		activity.queuedCalls(limit, len(calls)-limit)
		plan.NextCalls = &assignmentRef{Turn: start.Turn, Call: start.Call + limit}
		calls = calls[:limit]
	} else {
		plan.NextCalls = nil
	}

	for _, call := range calls {
		switch call.Function.Name {
		case "llmgw_delegate":
			continue
		case "llmgw_search", "llmgw_read":
			result, err := policy.lookupDocument(cache, owner, call)
			if err != nil {
				return err
			}

			plan.Lookups++
			turn := textTurn("tool", string(planJSON(result)))
			turn.ToolCallID = call.ID
			plan.Messages = append(plan.Messages, turn)

		default:
			if !plan.accepts(call) {
				return errors.New("planner requested an undeclared client tool")
			}

			if plan.Workflow != "" && policy.ClientTools[call.Function.Name] == agentTool {
				plan.Delegated = true
			}

			plan.Pending = append(plan.Pending, pendingCall{Component: plannerCaller, Call: call})
		}
	}

	return nil
}

func (activity *requestLog) queuedCalls(batch, queued int) {
	if activity.logger != nil {
		activity.printf("#%d tool_call_queue round=%d batch=%d queued=%d",
			activity.id,
			activity.planRound,
			batch,
			queued)
	}
}

func (gateway *router) recordPlan(owner string, plan *planState) (planTurn, int, error) {
	if len(plan.Pending) == 0 {
		plan.Files.Reader = ""
		plan.Replay = responseHistory{}
	}

	id, err := gateway.documents.SaveTurn(owner, plan, "", plan.resumeID, plan.recoveryID)
	if errors.Is(err, documents.ErrQuota) {
		return planTurn{}, http.StatusInsufficientStorage, err
	}

	if err != nil {
		return planTurn{}, http.StatusInternalServerError, errors.New("could not save encrypted planner document")
	}

	plan.savedID = id
	return plan.publicReply(owner, gateway.session), 0, nil
}

func (plan *planState) publicReply(owner, session string) planTurn {
	if plan.Checkpoint {
		return textTurn("assistant", plan.CheckpointReply)
	}

	if len(plan.Pending) == 0 {
		return plan.Messages[len(plan.Messages)-1]
	}

	reply := planTurn{Role: "assistant"}
	handoff := newHandoff(owner, plan.API, plan.savedID, session, len(plan.Pending))
	for index, pending := range plan.Pending {
		call := pending.Call
		call.ID = handoff.callID(index)
		reply.ToolCalls = append(reply.ToolCalls, call)
	}

	return reply
}

var (
	errContinuationClaim = errors.New("continuation already in use, consumed or evicted")
	errWorkflowChanged   = errors.New("saved workflow definition changed or no longer available")
)

func (plan *planState) responseHeaders(header http.Header) {
	if plan.Run != nil {
		header.Set(RunIDHeader, plan.Run.ID)
	}

	if plan.Workflow != "" {
		header.Set(WorkflowHeader, plan.Workflow)
		if plan.Category != "" {
			header.Set(CategoryHeader, plan.Category)
		}

		if plan.Work != "" {
			header.Set(WorkloadHeader, string(plan.Work))
		}
	}
}

func (plan *planState) snapshotHeader(header http.Header) {
	if plan.savedID != "" && plan.Run != nil && plan.flow.ClientContract != "none" {
		header.Set(SnapshotHeader, cacheLabel("run", plan.savedID))
	}
}

func (gateway *router) plan(ctx context.Context, api string, body map[string]json.RawMessage, needs requirements, activity *requestLog, control planControl) (reply planTurn, status int, err error) {
	activity.Header().Set(WorkloadHeader, plannerPool)
	activity.Header().Set(PoolHeader, plannerPool)
	plan, err := gateway.startPlan(api, body, needs.identity, control)
	if errors.Is(err, errRecoveryReply) {
		activity.recovery = "reply"
		return textTurn("assistant", gateway.planning.RecoveryReply), 0, nil
	}

	if errors.Is(err, documents.ErrMissing) {
		return planTurn{}, http.StatusGone, err
	}

	if err != nil {
		return planTurn{}, http.StatusBadRequest, err
	}

	if err := gateway.bindRun(plan, control); err != nil {
		if errors.Is(err, documents.ErrMissing) {
			return planTurn{}, http.StatusGone, errWorkflowChanged
		}

		return planTurn{}, http.StatusBadRequest, err
	}

	taskProgress(ctx).setWorkflow(cmp.Or(plan.Workflow, legacyRouting))
	plan.responseHeaders(activity.Header())
	defer plan.snapshotHeader(activity.Header())

	if plan.recoveryID != "" {
		activity.recovery = "replan"
		defer func() { gateway.documents.EndRecovery(plan.recoveryID, plan.savedID) }()
	}

	if plan.resumeID != "" {
		if !gateway.documents.SetClaimed(needs.identity, plan.resumeID, true) {
			return planTurn{}, http.StatusGone, errContinuationClaim
		}

		for _, part := range plan.Components {
			if part.Done {
				continue
			}

			if activity.resumedBy != "" && activity.resumedBy != part.Worker {
				activity.resumedBy = "multiple"
				break
			}

			activity.resumedBy = part.Worker
		}

		defer func() {
			if err != nil {
				gateway.documents.SetClaimed(needs.identity, plan.resumeID, false)
			}
		}()
	}

	if gateway.readLoop.CacheView != cacheViewDisabled {
		plan.previewID = plan.resumeID
		if plan.previewID == "" {
			plan.previewID = rand.Text()
		}

		defer gateway.working.Delete(plan.previewID)
	}

	plan.reader = gateway.readLoop.reader(plan.Tools, plan.Options["tool_choice"])
	plan.prepareFiles(gateway.readLoop, needs.identity)
	policy := plan.policy(gateway.planning)
	switch control.mode {
	case "normal":
		plan.UntilDone = false
	case "until-complete":
		plan.UntilDone = true
	default:
		if plan.transcript[len(plan.transcript)-1].Role == "user" && policy.finish.MatchString(control.goal) {
			plan.UntilDone = true
		}
	}

	var program inference.Program[Workload]
	if plan.flow != nil {
		program = plan.flow.program
	} else {
		program = inference.Legacy[Workload](plan.Workflow)
	}

	tools := planTools{
		ctx:      ctx,
		gateway:  gateway,
		plan:     plan,
		program:  program,
		policy:   policy,
		needs:    needs,
		activity: activity,
		stream:   plan.Workflow != "" && *policy.StreamProgress && string(body["stream"]) == "true",
	}
	err = program.Run(ctx, &tools)
	if err == nil && plan.resumeID != "" && control.resumeID == "" && *gateway.planning.RedeliverInterrupted {
		activity.deliveryID = plan.savedID
	}

	if err != nil && tools.status == 0 {
		tools.status = http.StatusBadGateway
		if ctx.Err() != nil {
			tools.status = http.StatusRequestTimeout
		}
	}

	return tools.reply, tools.status, err
}

func (runner *planTools) plannerTurn(requireAction bool) (planTurn, int, error) {
	ctx, gateway, plan := runner.ctx, runner.gateway, runner.plan
	needs, activity, proposal := runner.needs, runner.activity, &runner.proposal
	policy := runner.policy
	policy.Prompt = cmp.Or(proposal.prompt, policy.Prompt)
	messages := append([]planTurn{textTurn("system", policy.Prompt)}, plan.Messages...)
	view := *plan
	manageProgress := plan.todo != "" || plan.flow != nil && plan.flow.ClientContract != "auto"
	restricted := func(name string) bool {
		kind := policy.ClientTools[name]
		return manageProgress && kind == progressTool || plan.flow != nil && !*plan.flow.ClientDelegation && kind == agentTool
	}
	if plan.flow != nil {
		view.Tools = slices.DeleteFunc(slices.Clone(plan.Tools), func(tool planTool) bool {
			return restricted(tool.Function.Name)
		})
	}
	tools := slices.Concat(view.Tools, internalTools)
	for index := len(view.Tools); index < len(tools); index++ {
		function := &tools[index].Function
		function.Description = policy.ToolDescriptions[function.Name]
	}

	if plan.Reviewed {
		messages[0] = textTurn("system", policy.RevisionPrompt)
		tools = nil
	} else if plan.Workflow != "" {
		prompt := view.coordinatorPrompt(policy)
		messages[0] = textTurn("system", prompt)
		instructions := prompt
		if len(view.Completed) != 0 || len(view.Blocked) != 0 {
			base := view
			base.Completed, base.Blocked = nil, nil
			instructions = base.coordinatorPrompt(policy)
		}

		ctx = context.WithValue(ctx, coordinatorReplayKey{}, coordinatorReplay{prompt: prompt, instructions: instructions})
		schema := adaptiveTaskSchema
		if plan.flow != nil {
			schema = plan.flow.schema
		}
		tools[len(view.Tools)].Function.Parameters = schema
	}

	needs.planning = true
	needs.privateDelegation = plan.Run != nil
	if !plan.Reviewed && len(view.Tools) > 0 {
		needs.menu = newToolWindow("coordinator", plan.Workflow, "", plan.Messages)
		if plan.Workflow != "" {
			needs.menu.hint = func(names []string) string {
				return coordinationHint(policy.ClientPrompt, policy.ClientTools, view.Tools, names)
			}
		}
	}

	needs.chatTools = len(tools) > 0 || slices.ContainsFunc(messages, func(turn planTurn) bool {
		return turn.Role == "tool" || len(turn.ToolCalls) > 0
	})
	if proposal.messages != nil {
		messages = proposal.messages
	}

	var pools map[string]string
	if plan.Run != nil {
		pools = plan.Run.Pools
	}

	for {
		needs.planRetry = proposal.attempts > 0
		proposal.attempts++
		needs.toolCallRetry = proposal.toolRetries > 0
		request := plan.request(messages, tools, policy, needs.toolCallRetry)
		if needs.privateDelegation && len(view.Tools) == 0 && !needs.toolCallRetry && policy.MaxCalls > 1 {
			delete(request, "parallel_tool_calls")
		}
		if requireAction && (request["tool_choice"] == nil || string(request["tool_choice"]) == `"auto"`) {
			request["tool_choice"] = json.RawMessage(`"required"`)
		}

		work, target := runner.program.CoordinatorRoute(plan.Rounds, proposal.attempts, plan.recoveryID != "", policy.FollowupWorkload, pools)
		needs.targetPool = target
		if work != "" {
			activity.Header().Set(WorkloadHeader, string(cmp.Or(plan.Work, work)))
			activity.Header().Del(PoolHeader)
			activity.Header().Del(EndpointHeader)
		}

		facts := requestFacts{API: plan.API, Vision: needs.vision, Effort: needs.effort}
		selected, err := gateway.workers.acquireCoordinator(ctx, work, facts, needs)
		if err != nil && ctx.Err() != nil {
			return planTurn{}, http.StatusRequestTimeout, ctx.Err()
		}

		if err != nil {
			return planTurn{}, http.StatusServiceUnavailable, err
		}

		mapped := needs
		mapped.effort = selected.worker.mappedEffort(needs.effort)
		if activity.logger != nil {
			activity.selected(selected.worker.planningAPI, selected.work, selected.worker, mapped, 0, request)
		}

		turn, status, err := gateway.complete(ctx, &selected, request, &mapped, &plan.Replay, activity)
		activity.Header().Set(EndpointHeader, selected.worker.Name)
		activity.Header().Set(PoolHeader, selected.worker.Pool)
		if err != nil {
			if policy.retryToolCalls(ctx, err, proposal.toolRetries, selected.worker, activity) {
				proposal.toolRetries++
				continue
			}

			var limit *completionLimitError
			if !errors.As(err, &limit) || ctx.Err() != nil || proposal.compacted {
				return planTurn{}, status, err
			}

			if plan.recoverOutput(policy, limit, activity) {
				messages[0] = textTurn("system", turnText(messages[0])+"\n"+policy.OutputRecoveryPrompt)
				continue
			}

			messages = plan.compactRetry(ctx, policy.Compaction, messages, limit, activity)
			if messages == nil {
				return planTurn{}, status, err
			}

			proposal.compacted = true
			continue
		}

		if plan.Reviewed && len(turn.ToolCalls) != 0 {
			return planTurn{}, http.StatusBadGateway, planFailure("revision must not call tools")
		}

		for _, call := range turn.ToolCalls {
			if restricted(call.Function.Name) {
				return planTurn{}, http.StatusBadGateway, planFailure("planner requested a restricted coordination tool")
			}
		}

		if requireAction && len(turn.ToolCalls) == 0 {
			return planTurn{}, http.StatusBadGateway, planFailure("planner did not delegate, request a tool or consult the cache")
		}

		proposal.messages, proposal.worker = messages, selected.worker
		return turn, 0, nil
	}
}

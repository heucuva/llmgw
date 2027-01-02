package gateway

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"net/http"
	"slices"
	"time"

	"github.com/heucuva/llmgw/internal/pipeline"
	"github.com/heucuva/llmgw/internal/workflow/inference"
)

type component struct {
	Static      bool            `json:"static,omitempty"`
	Source      *assignmentRef  `json:"source,omitempty"`
	Retry       *assignmentRef  `json:"retry,omitempty"`
	ID          string          `json:"id,omitempty"`
	Parent      string          `json:"parent,omitempty"`
	Role        string          `json:"role,omitempty"`
	Depends     []string        `json:"depends_on,omitempty"`
	Criteria    string          `json:"criteria,omitempty"`
	Title       string          `json:"title,omitempty"`
	CallID      string          `json:"call_id"`
	Messages    []planTurn      `json:"messages"`
	Replay      responseHistory `json:"replay,omitzero"`
	TargetPool  string          `json:"target_pool,omitempty"`
	Pool        string          `json:"pool"`
	Worker      string          `json:"worker"`
	Work        Workload        `json:"workload"`
	Done        bool            `json:"done"`
	Failed      bool            `json:"failed,omitempty"`
	Stalls      int             `json:"reasoning_stalls,omitempty"`
	callerReads                 // exported internals

	running bool
}

type pendingCall struct {
	Notification bool         `json:"notification,omitempty"`
	Component    int          `json:"component"`
	Call         functionCall `json:"call"`
	Joined       []string     `json:"joined,omitempty"`
	ReadAt       time.Time    `json:"read_at,omitzero"`
	coveredBy    int
}

type planState struct {
	todo               string
	Run                *workflowRun `json:"run,omitempty"`
	flow               *compiledWorkflow
	Work               Workload                   `json:"workload,omitempty"`
	Category           string                     `json:"category,omitempty"`
	Delegated          bool                       `json:"delegated,omitempty"`
	Reviewed           bool                       `json:"reviewed,omitempty"`
	Workflow           string                     `json:"workflow,omitempty"`
	WorkerPrompt       string                     `json:"worker_prompt,omitempty"`
	API                string                     `json:"api"`
	Messages           []planTurn                 `json:"messages"`
	Replay             responseHistory            `json:"replay,omitzero"`
	Components         []component                `json:"components,omitempty"`
	Pending            []pendingCall              `json:"pending,omitempty"`
	Queued             []pendingCall              `json:"queued,omitempty"`
	NextCalls          *assignmentRef             `json:"next_calls,omitempty"`
	Tools              []planTool                 `json:"tools"`
	Options            map[string]json.RawMessage `json:"options"`
	Rounds             int                        `json:"rounds"`
	CapacityRecoveries int                        `json:"capacity_recoveries,omitempty"`
	OutputRecoveries   int                        `json:"output_recoveries,omitempty"`
	Compactions        int                        `json:"compactions,omitempty"`
	Checkpoint         bool                       `json:"checkpoint,omitempty"`
	CheckpointReply    string                     `json:"checkpoint_reply,omitempty"`
	UntilDone          bool                       `json:"until_done,omitempty"`
	Goal               string                     `json:"goal,omitempty"`
	Lookups            int                        `json:"lookups,omitempty"`
	Completed          []component                `json:"completed,omitempty"`
	Blocked            []component                `json:"blocked,omitempty"`
	ReturnedTools      []string                   `json:"returned_tools,omitempty"`
	Reads              readWindow                 `json:"reads,omitzero"`
	Files              fileCache                  `json:"files,omitzero"`

	reader     fileReader
	previewID  string
	resumeID   string
	recoveryID string
	savedID    string
	transcript []planTurn
}

var errToolCallLimit = errors.New("model exceeded parallel tool call limit")
var errMissingAction = errors.New("planner did not delegate, request a tool or consult the cache")

func (policy planningPolicy) callLimit(options map[string]json.RawMessage) int {
	if string(options["parallel_tool_calls"]) == "false" {
		return 1
	}

	return policy.MaxCalls
}

func (policy planningPolicy) batchLimit(options map[string]json.RawMessage, calls []functionCall, private bool) int {
	if private && !slices.ContainsFunc(calls, func(call functionCall) bool { return call.Function.Name != "llmgw_delegate" }) {
		return policy.MaxCalls
	}

	return policy.callLimit(options)
}

func (policy planningPolicy) retryToolCalls(ctx context.Context, err error, retries int, worker Endpoint, activity *requestLog) bool {
	if !errors.Is(err, errToolCallLimit) || ctx.Err() != nil || retries >= *policy.ToolCallRetries {
		return false
	}

	if activity.logger != nil {
		activity.printf("#%d tool_call_retry endpoint=%q round=%d retry=%d reason=%q",
			activity.id,
			worker.Name,
			activity.planRound,
			retries+1,
			err.Error())
	}

	return true
}

func (plan *planState) request(messages []planTurn, tools []planTool, policy planningPolicy, retryTools bool) map[string]json.RawMessage {
	body := maps.Clone(plan.Options)
	if plan.reader.name != "" {
		tools = slices.Clone(tools)
		for index, tool := range tools {
			if tool.Function.Name == plan.reader.name || slices.Contains(plan.reader.shells, tool.Function.Name) {
				tools[index].Function.Description += "\n" + plan.reader.hint
			}
		}
	}

	if retryTools {
		messages = append(slices.Clip(messages), textTurn("system", policy.ToolCallRetryPrompt))
	}

	body["messages"] = planJSON(messages)
	if len(tools) > 0 {
		body["tools"] = planJSON(tools)
		if retryTools || policy.MaxCalls == 1 {
			body["parallel_tool_calls"] = json.RawMessage("false")
		}
	} else {
		delete(body, "tool_choice")
		delete(body, "parallel_tool_calls")
	}

	body["stream"], body["store"] = json.RawMessage("false"), json.RawMessage("false")
	return body
}

func (plan *planState) accepts(call functionCall) bool {
	if string(plan.Options["tool_choice"]) == `"none"` {
		return false
	}

	return slices.ContainsFunc(plan.Tools, func(tool planTool) bool {
		return tool.Function.Name == call.Function.Name && tool.Function.acceptsArguments(call.Function.Arguments)
	})
}

func (gateway *router) complete(ctx context.Context, selected *reservation, body map[string]json.RawMessage, needs *requirements, history *responseHistory, activity *requestLog) (planTurn, int, error) {
	corrections := 0
	for {
		request, status, err := gateway.preflight(ctx, selected, needs, body, history, activity)
		if err != nil {
			return planTurn{}, status, err
		}

		turn, status, err := gateway.completeAttempt(ctx, selected, request, *needs, history, activity)
		worker := &selected.worker
		if errors.Is(err, errResponsesInput) && request.api == ResponsesAPI && *gateway.planning.ChatInputFallback &&
			!worker.DisableChatTools && slices.Contains(worker.APIs, ChatAPI) {
			if activity.logger != nil {
				activity.printf("#%d planning_api_retry endpoint=%q pool=%q api=%s reason=invalid_union param=input",
					activity.id,
					worker.Name,
					worker.Pool,
					ChatAPI)
			}

			worker.planningAPI = ChatAPI
			continue
		}

		if err == nil && len(turn.ToolCalls) > 0 {
			var next map[string]json.RawMessage
			var scratch *responseHistory
			offered := map[string]json.RawMessage{"tools": request.offered, "tool_choice": body["tool_choice"]}
			if !validPlannedCalls(offered, turn.ToolCalls) {
				err = errInvalidBatch
			} else if needs.menu != nil {
				next, scratch, err = needs.menu.discover(turn, body, history, worker.Name)
				if err != nil {
					err = errInvalidBatch
				}
			}

			if next != nil {
				body, history = next, scratch
				continue
			}
		}

		if errors.Is(err, errInvalidBatch) || errors.Is(err, errMissingAction) {
			if limit := gateway.planning.ToolCallRetries; limit != nil && corrections < *limit && ctx.Err() == nil && request.offered != nil {
				var messages []planTurn
				if json.Unmarshal(body["messages"], &messages) == nil {
					prompt := gateway.prompts.ToolCallCorrection
					reason := "invalid_batch"
					if errors.Is(err, errMissingAction) {
						prompt = gateway.prompts.RequiredAction
						reason = "missing_action"
					}

					corrections++
					body = maps.Clone(body)
					body["messages"] = planJSON(append(messages, textTurn("system", prompt)))
					if activity.logger != nil {
						activity.printf("#%d tool_call_correction retry=%d reason=%s", activity.id, corrections, reason)
					}

					continue
				}
			}

			status, err = http.StatusBadGateway, worker.failure(err, err.Error())
			turn = planTurn{}
		}

		selected.release()
		if !errors.Is(err, errInsufficientQuota) {
			return turn, status, err
		}

		if err := gateway.retryQuota(ctx, selected, needs, activity, err); err != nil {
			return planTurn{}, http.StatusServiceUnavailable, err
		}
	}
}

func (gateway *router) completeAttempt(ctx context.Context, selected *reservation, request generationRequest, needs requirements, history *responseHistory, activity *requestLog) (planTurn, int, error) {
	worker := selected.worker
	if needs.menu != nil && needs.menu.replay != nil {
		ctx = context.WithValue(ctx, coordinatorReplayKey{}, *needs.menu.replay)
	}

	if history.Worker != "" && history.Worker != worker.Name {
		*history = responseHistory{}
	}

	if worker.Pool != plannerPool && !worker.Exceptional {
		limits, err := gateway.workers.responseLimits(*selected, worker)
		if err != nil {
			return planTurn{}, http.StatusInternalServerError, errors.New("response loop rule failed")
		}

		selected.limits = limits
	}

	turn, status, err := gateway.generateTurn(ctx, *selected, request, needs, activity)
	if err == nil {
		gateway.workers.notePrefill(worker.Name, needs.identity, selected.prefix)
	} else if errors.Is(err, errInsufficientQuota) {
		gateway.workers.coolQuota(worker.Name)
	}

	return turn, status, err
}

func (gateway *router) generateTurn(ctx context.Context, selected reservation, request generationRequest, needs requirements, activity *requestLog) (planTurn, int, error) {
	worker := selected.worker
	api, body := request.api, request.body
	var metrics struct {
		Error   *providerFailure
		Usage   *tokenUsage
		Timings *modelTimings
	}
	completed := false
	attempt, err := gateway.workers.stats.reserveAttempt(ctx, worker, activity.username)
	if err != nil {
		return planTurn{}, http.StatusTooManyRequests, err
	}
	start := time.Now()
	response, err := gateway.postGeneration(ctx, selected, api, body, request.budget.limit, activity)
	if errors.Is(err, ErrBusy) {
		if attempt != "" {
			gateway.workers.stats.operations.settle(attempt, start, CostTotals{MissingUsage: 1})
		}
		return planTurn{}, http.StatusServiceUnavailable, err
	}

	var upstreamStatus int
	if response != nil {
		upstreamStatus = response.StatusCode
	}

	defer func() {
		elapsed := time.Since(start)
		if ctx.Err() != context.Canceled {
			gateway.workers.recordResponse(worker, elapsed, completed && ctx.Err() == nil)
		}

		gateway.workers.stats.finishAttempt(attempt, worker, start, metrics.Usage)
		activity.generation(selected, upstreamStatus, elapsed, metrics.Usage, metrics.Timings)
	}()

	if err == errReasoningStalled || err == errResponseLoop {
		return planTurn{}, http.StatusUnprocessableEntity, err
	}

	if err != nil {
		return planTurn{}, http.StatusBadGateway, worker.upstreamFailure(api, nil, err)
	}
	defer response.Body.Close()

	if response.StatusCode != http.StatusOK {
		err := fmt.Errorf("model %q returned HTTP %d", worker.Name, response.StatusCode)
		return planTurn{}, http.StatusBadGateway, worker.upstreamFailure(api, response, err)
	}

	limit := int64(gateway.workers.runtime.ReplyBytes)
	data, err := io.ReadAll(io.LimitReader(response.Body, limit+1))
	if err != nil || int64(len(data)) > limit {
		return planTurn{}, http.StatusBadGateway, planFailure("invalid or oversized planner model response")
	}

	if json.Unmarshal(data, &metrics) == nil && metrics.Error != nil && metrics.Error.insufficientQuota() {
		return planTurn{}, http.StatusPaymentRequired, worker.failure(errInsufficientQuota, quotaCode)
	}

	var turn planTurn
	if api == ResponsesAPI {
		turn, err = responsesPlanTurn(data)
	} else {
		var result struct {
			Choices []struct {
				Message struct {
					planTurn
					FunctionCall json.RawMessage `json:"function_call"`
					Refusal      json.RawMessage `json:"refusal"`
				} `json:"message"`
				Finish string `json:"finish_reason"`
			}
		}
		if json.Unmarshal(data, &result) != nil || len(result.Choices) != 1 {
			return planTurn{}, http.StatusBadGateway, planFailure("expected one complete model response")
		}

		if result.Choices[0].Finish == "length" {
			err = errCompletionLimit
		}

		message := result.Choices[0].Message
		turn = message.planTurn
		if err == nil && len(turn.ToolCalls) > 0 && result.Choices[0].Finish != "" && result.Choices[0].Finish != "stop" && result.Choices[0].Finish != "tool_calls" {
			return planTurn{}, http.StatusBadGateway, planFailure("unsuccessful model tool response")
		}

		if selected.compacting && (len(turn.ToolCalls) != 0 || result.Choices[0].Finish != "stop" ||
			message.FunctionCall != nil && string(message.FunctionCall) != "null" || message.Refusal != nil && string(message.Refusal) != "null" ||
			metrics.Usage != nil && metrics.Usage.CompletionTokens > request.budget.limit) {
			return planTurn{}, http.StatusBadGateway, planFailure("expected a complete text summary")
		}
	}

	if errors.Is(err, errCompletionLimit) {
		return planTurn{}, http.StatusBadRequest, request.budget.exhausted(worker, needs, data)
	}

	if err != nil {
		return planTurn{}, http.StatusBadGateway, err
	}

	var text string
	if len(turn.ToolCalls) == 0 && (json.Unmarshal(turn.Content, &text) != nil || text == "") {
		if api == ResponsesAPI && metrics.Usage != nil && request.budget.limit > 0 && metrics.Usage.OutputTokens >= request.budget.limit {
			return planTurn{}, http.StatusBadRequest, request.budget.exhausted(worker, needs, data)
		}

		return planTurn{}, http.StatusBadGateway, planFailure("model returned neither text nor a tool call")
	}

	if api == ResponsesAPI && selected.limits.MinRepeats > 0 {
		data = planJSON(map[string]any{"choices": []any{map[string]any{"message": turn}}})
		guard := loopGuard{limits: selected.limits, readTools: gateway.readLoop.activeTools()}
		if guard.inspect(data) {
			return planTurn{}, http.StatusUnprocessableEntity, errResponseLoop
		}
	}

	turn.Role = "assistant"
	maxCalls := gateway.planning.batchLimit(body, turn.ToolCalls, needs.privateDelegation && !needs.toolCallRetry)
	if len(turn.ToolCalls) > maxCalls {
		if body["tools"] == nil || string(body["tool_choice"]) == `"none"` {
			return planTurn{}, http.StatusBadGateway, planFailure("model requested tools when disabled")
		}

		allowance := gateway.planning.MaxQueuedCalls
		if needs.toolCallRetry {
			allowance = 0
		}

		if len(turn.ToolCalls)-maxCalls > allowance {
			err := fmt.Errorf("%w: got %d, allowed %d",
				errToolCallLimit,
				len(turn.ToolCalls),
				maxCalls+allowance)
			return planTurn{}, http.StatusBadGateway, worker.failure(err, err.Error())
		}
	}

	if !validCallBatch(turn.ToolCalls, "stop") {
		return planTurn{}, http.StatusBadGateway, errInvalidBatch
	}

	if needs.requireAction && !selected.compacting && len(turn.ToolCalls) == 0 {
		return planTurn{}, http.StatusBadGateway, errMissingAction
	}

	completed = true
	return turn, 0, nil
}

func (gateway *router) runComponent(ctx context.Context, owner string, plan *planState, part *component, messages []planTurn, compacted bool, activity requestLog) (int, error) {
	if plan.flow != nil && plan.flow.TaskTimeout != nil {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, time.Duration(*plan.flow.TaskTimeout))
		defer cancel()
	}
	if parent := taskProgress(ctx); parent != nil {
		var done func()
		ctx, done = parent.worker(ctx)
		defer done()
	}

	tools := plan.Tools
	if part.Static {
		tools = nil
	} else if plan.Workflow != "" {
		tools = slices.DeleteFunc(slices.Clone(tools), func(tool planTool) bool {
			return gateway.planning.ClientTools[tool.Function.Name] != ""
		})
	}

	request := func(retryTools bool) map[string]json.RawMessage {
		body := plan.request(messages, tools, gateway.planning, retryTools)
		if string(body["tool_choice"]) != `"none"` {
			delete(body, "tool_choice")
		}

		return body
	}

	body := request(false)
	task, needs, err := gateway.workers.rules.inspectTask(ChatAPI, body)
	if err != nil {
		return http.StatusBadRequest, err
	}

	needs.identity = owner
	needs.role = part.Role
	if len(tools) > 0 {
		needs.menu = newToolWindow("worker", plan.Workflow, part.Role, messages)
		if part.Source != nil {
			needs.menu.task, err = part.Source.task(plan.Messages)
			if err != nil {
				return http.StatusBadRequest, err
			}
		}
	}

	needs.targetPool = part.TargetPool
	needs.workflow, needs.workload = plan.Workflow, part.Work
	if plan.flow != nil && part.Source != nil {
		step := plan.flow.program.Stage(inference.Execute)
		if step != nil && len(step.CategoryPools) != 0 {
			needs.categoryStep = step
			if part.Worker == "" {
				task.user, err = part.Source.task(plan.Messages)
				if err != nil {
					return http.StatusBadRequest, err
				}
			}
		}
	}

	needs.planning = true
	needs.planRetry = compacted || (part.Worker == "" && part.Retry != nil)
	activity.component = true
	var selected reservation
	facts := requestFacts{API: plan.API, Vision: needs.vision, Effort: needs.effort}
	resume := func() (int, error) {
		needs.effort = facts.Effort
		waiting := time.Now()
		worker, release, err := gateway.workers.resumeComponent(ctx, part.Pool, part.Worker, facts, needs)
		activity.resumeWait = time.Since(waiting)
		if err != nil && ctx.Err() != nil {
			return http.StatusRequestTimeout, ctx.Err()
		}

		selected = reservation{worker: worker, release: release, work: part.Work, queueAPI: plan.API}
		selected.facts = requestFacts{API: ChatAPI, Vision: needs.vision, Effort: needs.effort}
		if errors.Is(err, errInsufficientQuota) {
			selected.worker = Endpoint{Name: part.Worker, Pool: part.Pool}
			if err := gateway.retryQuota(ctx, &selected, &needs, &activity, err); err != nil {
				return http.StatusServiceUnavailable, err
			}

			return 0, nil
		}

		if err != nil {
			return http.StatusServiceUnavailable, err
		}

		needs.effort = worker.mappedEffort(needs.effort)
		if activity.logger != nil {
			activity.classifyInput = "resume"
			activity.selected(ChatAPI, part.Work, worker, needs, 0, body)
		}

		return 0, nil
	}

	if part.Worker == "" {
		var status int
		selected, status, err = gateway.assign(ctx, plan.API, body, task, &needs, &activity)
		if err != nil {
			if activity.classifyError != "" {
				reason := fmt.Sprintf("component classifier %q: %s",
					activity.classifier,
					activity.classifyError)
				return status, &routeFailure{error: err, reason: reason}
			}

			return status, err
		}

		part.Work, part.TargetPool = selected.work, needs.targetPool
	} else if status, err := resume(); err != nil {
		return status, err
	}

	var answer planTurn
	var status int
	toolRetries := 0
	for {
		answer, status, err = gateway.complete(ctx, &selected, body, &needs, &part.Replay, &activity)
		part.Pool, part.Worker = selected.worker.Pool, selected.worker.Name
		if err == nil {
			break
		}

		if gateway.planning.retryToolCalls(ctx, err, toolRetries, selected.worker, &activity) {
			toolRetries++
			needs.planRetry = true
			needs.toolCallRetry = true
			body = request(true)
			if status, err := resume(); err != nil {
				return status, err
			}

			continue
		}

		if err != errReasoningStalled && err != errResponseLoop {
			return status, err
		}

		part.Stalls++
		selected, status, err = gateway.afterStall(ctx, selected, part.Stalls, err, &needs, &activity)
		if err == errReasoningStalled || err == errResponseLoop {
			code, event := stallKind(err)
			report := planJSON(map[string]any{
				"status": "failed", "code": code, "attempts": part.Stalls,
				"message": gateway.workers.watchdog.RescueMessage,
			})
			part.Failed = true
			part.Messages = append(part.Messages, textTurn("assistant", string(report)))
			if activity.logger != nil {
				activity.printf("#%d %s_rescue pool=%q endpoint=%q attempts=%d", activity.id, event, part.Pool, part.Worker, part.Stalls)
			}

			return 0, nil
		}

		if err != nil {
			return status, err
		}
	}

	for _, call := range answer.ToolCalls {
		if part.Static || !plan.accepts(call) || plan.Workflow != "" && gateway.planning.ClientTools[call.Function.Name] != "" {
			return http.StatusBadGateway, planFailure("component requested an undeclared client tool")
		}
	}

	part.Replay.remember(part.Worker, len(messages), answer)
	part.Messages = append(part.Messages, answer)
	return 0, nil
}

func (plan *planState) recoverOutput(policy planningPolicy, limit *completionLimitError, activity *requestLog) bool {
	if plan.OutputRecoveries >= *policy.OutputRecoveries {
		return false
	}

	plan.OutputRecoveries++
	if activity.logger != nil {
		activity.printf("#%d output_recovery endpoint=%q round=%d recovery=%d reason=%q",
			activity.id,
			limit.worker.Name,
			activity.planRound,
			plan.OutputRecoveries,
			limit.reason)
	}

	return true
}

func (gateway *router) runComponents(ctx context.Context, owner string, plan *planState, activity requestLog) (int, error) {
	type result struct {
		index    int
		part     component
		messages []planTurn
		status   int
		err      error
	}

	pendingStart := len(plan.Pending)
	messageStart := len(plan.Messages)
	recovering, capacityRecovery := false, false
	status := http.StatusBadGateway
	var batch pipeline.Batch[result]
	batch.Ready = func() []int {
		waiting := plan.readyComponents(gateway.planning)
		if len(waiting) != 0 {
			gateway.previewPlan(owner, plan)
		}

		return waiting
	}
	batch.Prepare = func(index int) (func(context.Context) result, error) {
		messages, err := plan.componentMessages(&plan.Components[index])
		if err != nil {
			return nil, planFailure(err.Error())
		}

		part := plan.Components[index]
		plan.Components[index].running = true
		return func(ctx context.Context) result {
			status, err := gateway.runComponent(ctx, owner, plan, &part, messages, false, activity)
			return result{index: index, part: part, messages: messages, status: status, err: err}
		}, nil
	}
	batch.Progress = func() { plan.publishTasks(ctx) }
	batch.Complete = func(result result) error {
		index := result.index
		plan.Components[index] = result.part
		part := &plan.Components[index]
		var limit *completionLimitError
		if errors.As(result.err, &limit) && ctx.Err() == nil {
			if recovering || plan.recoverOutput(gateway.planning, limit, &activity) {
				recovering = true
				part.Failed = true
				report := planJSON(map[string]any{
					"status": "failed", "code": completionLimitCode, "message": gateway.planning.OutputRecoveryPrompt,
				})
				part.Messages = append(part.Messages, textTurn("assistant", string(report)))
				result.err = nil
			} else {
				short := plan.compactRetry(ctx, gateway.planning.Compaction, result.messages, limit, &activity)
				if short == nil {
					status = result.status
					return result.err
				}

				result.status, result.err = gateway.runComponent(ctx, owner, plan, part, short, true, activity)
			}
		}

		if result.err != nil {
			var busy *capacityError
			if ctx.Err() != nil || !errors.As(result.err, &busy) {
				status = result.status
				return result.err
			}

			if !capacityRecovery {
				if plan.CapacityRecoveries >= *gateway.planning.CapacityRecoveries {
					status = result.status
					return result.err
				}

				capacityRecovery = true
				plan.CapacityRecoveries++
				gateway.workers.stats.capacityRecovery()
			}

			if activity.logger != nil {
				activity.printf("#%d capacity_recovery pool=%q reason=%s round=%d recovery=%d",
					activity.id,
					busy.pool,
					busy.reason,
					activity.planRound,
					plan.CapacityRecoveries)
			}

			part.Failed = true
			report := planJSON(map[string]string{
				"status": "failed", "code": capacityCode, "reason": busy.reason, "message": gateway.planning.CapacityPrompt,
			})
			part.Messages = append(part.Messages, textTurn("assistant", string(report)))
		}

		last := part.Messages[len(part.Messages)-1]
		for _, call := range last.ToolCalls {
			plan.Pending = append(plan.Pending, pendingCall{Component: index, Call: call})
		}

		if len(last.ToolCalls) == 0 {
			if plan.Workflow != "" && workerBlocked(last) {
				part.Failed = true
			}

			part.Done = true
			part.Replay = responseHistory{}
			if !part.Static {
				plan.Messages = append(plan.Messages, planTurn{Role: "tool", ToolCallID: part.CallID, Content: last.Content})
			}
		}

		return nil
	}

	if err := batch.Run(ctx, plan.concurrency(gateway.planning)); err != nil {
		if err == ctx.Err() {
			return http.StatusRequestTimeout, err
		}

		return status, err
	}

	slices.SortStableFunc(plan.Pending[pendingStart:], func(left, right pendingCall) int {
		return left.Component - right.Component
	})
	if len(plan.Messages)-messageStart > 1 {
		order := make(map[string]int, len(plan.Components))
		for index, part := range plan.Components {
			order[part.CallID] = index
		}

		slices.SortStableFunc(plan.Messages[messageStart:], func(left, right planTurn) int {
			return order[left.ToolCallID] - order[right.ToolCallID]
		})
	}

	if len(plan.Pending) == 0 && plan.NextCalls == nil {
		for _, part := range plan.Components {
			if !part.Done {
				return http.StatusBadGateway, planFailure("unresolved worker dependencies")
			}

			if plan.Workflow != "" {
				plan.Blocked = slices.DeleteFunc(plan.Blocked, func(previous component) bool { return previous.ID == part.ID })
				if part.Failed {
					part.Messages = nil
					plan.Blocked = append(plan.Blocked, part)
				}
			}

			if part.Failed {
				plan.Files = fileCache{}
				continue
			}

			plan.Completed = append(plan.Completed, part)
		}

		plan.Components = nil
	}

	return 0, nil
}

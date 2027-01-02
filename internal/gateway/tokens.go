package gateway

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"net/http"
	"slices"
	"strings"

	"github.com/heucuva/llmgw/internal/compaction"
	"github.com/heucuva/llmgw/internal/openai"
	"github.com/heucuva/llmgw/internal/units"
)

const maxCountBytes = 4096

func (worker Endpoint) settings() Runtime {
	if worker.runtime == nil {
		return Runtime{}.WithDefaults()
	}

	return *worker.runtime
}

type completionBudget struct {
	input     int
	requested int
	remaining int
	limit     int
}

type generationRequest struct {
	offered    json.RawMessage
	api        string
	body       map[string]json.RawMessage
	budget     completionBudget
	reads      *directReads
	toolEffort string
}

func (worker Endpoint) chatToolEffort(api string, body map[string]json.RawMessage) string {
	if api != ChatAPI || worker.ChatToolReasoningEffort == "" {
		return ""
	}

	var tools []struct {
		Type string `json:"type"`
	}

	if raw := body["tools"]; raw != nil && json.Unmarshal(raw, &tools) == nil {
		for _, tool := range tools {
			if tool.Type == "function" {
				return worker.ChatToolReasoningEffort
			}
		}
	}

	if hasToolEntries(body["functions"]) {
		return worker.ChatToolReasoningEffort
	}

	return ""
}

func (request *generationRequest) prepare(ctx context.Context, worker Endpoint, effort string, history *responseHistory) (int, error) {
	if err := request.prepareBody(worker, effort, history); err != nil {
		return http.StatusBadRequest, err
	}

	return request.budget.apply(ctx, worker, request.api, request.body)
}

func (request *generationRequest) prepareBody(worker Endpoint, effort string, history *responseHistory) error {
	if history != nil {
		request.api = ChatAPI
	}

	if err := worker.prepare(request.api, request.body, effort); err != nil {
		return err
	}

	if history != nil && worker.planningAPI == ResponsesAPI {
		turns := history.Turns
		if history.Worker != worker.Name {
			turns = nil
		}

		body, err := responsesPlanRequest(request.body, turns)
		if err != nil {
			return err
		}

		request.api, request.body = ResponsesAPI, body
	}

	request.toolEffort = worker.chatToolEffort(request.api, request.body)
	if request.toolEffort != "" {
		request.body["reasoning_effort"], _ = json.Marshal(request.toolEffort)
	}

	return nil
}

func (gateway *router) preflight(ctx context.Context, selected *reservation, needs *requirements, body map[string]json.RawMessage, history *responseHistory, activity *requestLog) (generationRequest, int, error) {
	summaryTried := false
	for {
		taskProgress(ctx).report(progressStage{Stage: "checking_input", Pool: selected.worker.Pool})
		request := generationRequest{api: selected.facts.API, body: maps.Clone(body)}
		projected := body
		if needs.menu != nil {
			needs.menu.project(ctx, gateway, selected, request.body, activity)
			if history != nil {
				projected = maps.Clone(request.body)
			}
		}

		if history == nil && !needs.pinnedInput {
			workflow := selected.workflow
			if needs.followReadFlow {
				workflow = classifyRouting
			}

			request.reads = gateway.directReads(request.api, needs.identity, workflow, request.body)
		}

		selected.worker.messagesControls = needs.controls
		request.offered = request.body["tools"]
		status, err := request.prepare(ctx, selected.worker, needs.effort, history)
		if !needs.pinnedInput && status == http.StatusRequestEntityTooLarge && ctx.Err() == nil {
			policy := gateway.planning.Compaction.withDefaults()
			canSummarize := !summaryTried && policy.allowsSource(selected.worker)
			status, err = gateway.compactOverage(ctx, *selected, *needs, &request, projected, history, policy, canSummarize, activity, err)
			summaryTried = summaryTried || canSummarize
		} else if !needs.pinnedInput && err == nil && compaction.Policy(gateway.planning.Compaction).SupportsEarlyCompaction() {
			request.compactEarly(ctx, selected.worker, compaction.Policy(gateway.planning.Compaction.withDefaults()), activity)
			if ctx.Err() != nil {
				status, err = http.StatusRequestTimeout, ctx.Err()
			}
		}

		if err == nil {
			needs.effort = cmp.Or(request.toolEffort, needs.effort)
			return request, 0, nil
		}

		if errors.Is(err, errInsufficientQuota) {
			gateway.workers.coolQuota(selected.worker.Name)
			selected.release()
			if err := gateway.retryQuota(ctx, selected, needs, activity, err); err != nil {
				return generationRequest{}, http.StatusServiceUnavailable, err
			}

			continue
		}

		selected.release()
		if status != http.StatusRequestEntityTooLarge || !*gateway.workers.runtime.RetryContext {
			return generationRequest{}, status, err
		}

		if needs.contextRetry == nil {
			needs.contextRetry = &contextRetry{rejected: make(map[string]bool)}
		}

		needs.contextRetry.rejected[selected.worker.Name] = true
		next, retryErr := gateway.workers.reselect(ctx, *selected, *needs)
		if retryErr != nil {
			if ctx.Err() != nil {
				return generationRequest{}, http.StatusRequestTimeout, ctx.Err()
			}

			var busy *capacityError
			if errors.Is(retryErr, ErrUnsupported) || (errors.As(retryErr, &busy) && busy.reason == poolInactive) {
				return generationRequest{}, status, err
			}

			return generationRequest{}, http.StatusServiceUnavailable, retryErr
		}

		if activity.logger != nil {
			activity.printf("#%d context_retry previous=%q pool=%q endpoint=%q reason=%q",
				activity.id,
				selected.worker.Name,
				next.worker.Pool,
				next.worker.Name,
				err.Error())
		}

		*selected = next
		needs.effort = next.worker.mappedEffort(next.facts.Effort)
	}
}

func (request *generationRequest) compactEarly(ctx context.Context, worker Endpoint, policy compaction.Policy, activity *requestLog) {
	if request.budget.remaining == 0 || ctx.Err() != nil {
		return
	}

	limit := worker.ContextTokens - 1
	if worker.MaxInputTokens > 0 {
		limit = min(limit, worker.MaxInputTokens)
	}

	used := int(worker.ContextTokens) - request.budget.remaining
	target := policy.EarlyTarget(used, int(limit))
	if target == 0 {
		return
	}

	trial := *request
	trial.body = maps.Clone(request.body)
	key := "max_output_tokens"
	if request.api == ChatAPI {
		key = "max_completion_tokens"
	}

	if request.budget.requested > 0 {
		trial.body[key] = planJSON(request.budget.requested)
	} else {
		delete(trial.body, key)
	}

	worker.MaxInputTokens = units.Count(target)
	policy.LocalOmissionFallback = new(false)
	reason := fmt.Errorf("%s trigger_percent=%d used=%d target=%d",
		policy.Strategy,
		policy.Adaptive.TriggerPercent,
		used,
		worker.MaxInputTokens)
	if status, err := trial.recount(ctx, worker, "", trial.api, trial.body, nil, policy, activity, reason); status == 0 && err == nil {
		*request = trial
	}
}

func (gateway *router) compactOverage(ctx context.Context, selected reservation, needs requirements, request *generationRequest, body map[string]json.RawMessage, history *responseHistory, policy CompactionPolicy, canSummarize bool, activity *requestLog, overage error) (int, error) {
	if !*policy.OnInputOverflow {
		return http.StatusRequestEntityTooLarge, fmt.Errorf("%w; automatic input compaction is disabled", overage)
	}

	api, source := request.api, request.body
	if history != nil {
		api, source = ChatAPI, body
	}

	worker := selected.worker
	if worker.messagesCache == nil && (history == nil || len(history.Turns) == 0) && (history != nil || selected.workflow == chatWorkflow) &&
		slices.Contains(policy.Methods, compaction.ToolArguments) {
		candidate := maps.Clone(source)
		if compaction.Policy(policy).CompactArguments(api, candidate) {
			status, err := request.recheck(ctx, worker, needs.effort, api, maps.Clone(candidate), history)
			if status != http.StatusRequestEntityTooLarge || ctx.Err() != nil {
				return status, err
			}

			source = candidate
		}
	}

	status, err := request.recount(ctx, worker, needs.effort, api, source, history, compaction.Policy(policy), activity, overage)
	if status == http.StatusRequestEntityTooLarge && policy.Strategy == compaction.Adaptive && ctx.Err() == nil {
		if sizes := compaction.RetainedBytes(request.api, request.body); sizes != "" {
			err = fmt.Errorf("%w; %s", err, sizes)
		}
	}

	if status != http.StatusRequestEntityTooLarge || !canSummarize || ctx.Err() != nil {
		return status, err
	}

	candidate := gateway.summarize(ctx, selected, needs, api, source, policy, activity)
	if ctx.Err() != nil {
		return http.StatusRequestTimeout, ctx.Err()
	}

	if candidate == nil {
		return status, err
	}

	taskProgress(ctx).report(progressStage{Stage: "checking_input", Pool: worker.Pool})
	status, checkErr := request.recheck(ctx, worker, needs.effort, api, candidate, history)
	activity.summaryResult(worker, request.budget.input, status)
	if ctx.Err() != nil {
		return http.StatusRequestTimeout, ctx.Err()
	}

	if status == http.StatusRequestEntityTooLarge {
		return status, fmt.Errorf("%w; specialist summary still over limit (summary_input=%d)", err, request.budget.input)
	}

	return status, checkErr
}

func (request *generationRequest) recheck(ctx context.Context, worker Endpoint, effort, api string, body map[string]json.RawMessage, history *responseHistory) (int, error) {
	request.body, request.budget = body, completionBudget{}
	if history != nil {
		return request.prepare(ctx, worker, effort, history)
	}

	return request.budget.apply(ctx, worker, api, body)
}

func (request *generationRequest) recount(ctx context.Context, worker Endpoint, effort, api string, body map[string]json.RawMessage, history *responseHistory, policy compaction.Policy, activity *requestLog, overage error) (int, error) {
	original := request.budget.input
	prepared := policy.UsesPreparedHistory()
	if prepared {
		api, body, history = request.api, request.body, nil
	}

	local := worker.TokenCounter != "" && worker.TokenCounter != openai.ProviderCount
	strategy, err := policy.NewStrategy(api, body, local)
	if err != nil {
		return http.StatusRequestEntityTooLarge, fmt.Errorf("%w; %v", overage, err)
	}

	passes := strategy.Passes()
	recounts, previous := 0, 0
	var lastStage string
	for pass := 1; pass <= passes && ctx.Err() == nil; pass++ {
		candidate := maps.Clone(body)
		step, ok := strategy.Next(candidate)
		if !ok {
			break
		}

		taskProgress(ctx).report(progressStage{Stage: "compacting", Pool: worker.Pool, Pass: pass})
		var detail string
		if activity.logger != nil {
			switch {
			case step.Stage != "":
				detail = fmt.Sprintf("strategy=%s stage=%s removed_turns=%d",
					policy.Strategy,
					step.Stage,
					step.RemovedTurns)
				if step.Stage == compaction.AssistantExcerpts {
					detail += fmt.Sprintf(" excerpt_runes=%d", step.ExcerptRunes)
				}

			case prepared:
				detail = fmt.Sprintf("strategy=%s removed_turns=%d",
					policy.Strategy,
					step.RemovedTurns)
			default:
				detail = fmt.Sprintf("excerpt_runes=%d", step.ExcerptRunes)
			}

			activity.printf("#%d context_compaction endpoint=%q pool=%q trigger=input state=compacting pass=%d/%d %s reason=%q",
				activity.id,
				worker.Name,
				worker.Pool,
				pass,
				passes,
				detail,
				overage.Error())
		}

		saved := step.SavedBytes
		if saved > previous && int64(saved) >= int64(policy.MinSavingsBytes) {
			recounts++
			lastStage = step.Stage
			previous = saved
			before := request.budget.input
			status, err := request.recheck(ctx, worker, effort, api, candidate, history)

			if activity.logger != nil {
				state := "fit"
				if status == http.StatusRequestEntityTooLarge {
					state = "over_limit"
				} else if err != nil {
					state = "failed"
				}

				if prepared {
					detail += fmt.Sprintf(" recount=%d", recounts)
				} else {
					detail = fmt.Sprintf("methods=%s recount=%d excerpt_runes=%d",
						strings.Join(policy.Methods, ","),
						recounts,
						step.ExcerptRunes)
				}

				activity.printf("#%d context_compaction endpoint=%q pool=%q trigger=input saved_bytes=%d %s original_input=%d input=%d state=%s",
					activity.id,
					worker.Name,
					worker.Pool,
					saved,
					detail,
					original,
					request.budget.input,
					state)
			}

			if status != http.StatusRequestEntityTooLarge {
				return status, err
			}

			overage = err
			if step.StopOnStall && request.budget.input >= before {
				break
			}
		} else if activity.logger != nil {
			activity.printf("#%d context_compaction endpoint=%q pool=%q trigger=input state=skipped pass=%d/%d reason=insufficient_savings",
				activity.id,
				worker.Name,
				worker.Pool,
				pass,
				passes)
		}
	}

	if policy.Strategy == compaction.Adaptive {
		overage = fmt.Errorf("%w; adaptive last_stage=%s",
			overage,
			cmp.Or(lastStage, "none"))
	}

	if recounts == 0 {
		return http.StatusRequestEntityTooLarge, fmt.Errorf("%w; no eligible history saved at least %d bytes",
			overage,
			policy.MinSavingsBytes)
	}

	return http.StatusRequestEntityTooLarge, fmt.Errorf("%w; input compaction exhausted (original_input=%d recounts=%d)",
		overage,
		original,
		recounts)
}

func (worker Endpoint) limitTokens(ctx context.Context, api string, body map[string]json.RawMessage) (int, error) {
	if worker.MaxOutputTokens == 0 {
		return 0, nil
	}

	var budget completionBudget
	return budget.apply(ctx, worker, api, body)
}

func (budget *completionBudget) apply(ctx context.Context, worker Endpoint, api string, body map[string]json.RawMessage) (int, error) {
	outputKey := "max_output_tokens"
	if api == ChatAPI {
		outputKey = "max_completion_tokens"
		if legacy := body["max_tokens"]; legacy != nil && worker.MaxOutputTokens > 0 {
			if body[outputKey] != nil {
				return http.StatusBadRequest, errors.New("specify only one completion token limit")
			}

			body[outputKey] = legacy
			delete(body, "max_tokens")
		}
	}

	if worker.MaxOutputTokens == 0 {
		raw := body[outputKey]
		if api == ChatAPI && raw == nil {
			raw = body["max_tokens"]
		}

		if raw != nil && json.Unmarshal(raw, &budget.requested) == nil && budget.requested > 0 {
			budget.limit = budget.requested
		}

		return 0, nil
	}

	limit := int(worker.MaxOutputTokens)
	if raw := body[outputKey]; raw != nil && string(raw) != "null" {
		if json.Unmarshal(raw, &budget.requested) != nil || budget.requested < 1 {
			return http.StatusBadRequest, fmt.Errorf("%s must be a positive integer", outputKey)
		}

		limit = min(limit, budget.requested)
	}

	if worker.ContextTokens > 0 {
		settings := worker.settings()
		provider := worker.TokenCounter == "" || worker.TokenCounter == openai.ProviderCount
		payload, reserve := body, 0
		var err error
		if !provider || !nativeGeneration(worker.Protocol) {
			payload, reserve, err = openai.CountWithReserve(api, body, settings.ChatReserve, settings.ItemReserve)
			if err != nil {
				return http.StatusBadRequest, err
			}
		}

		var input int
		if provider {
			input, err = worker.countInput(ctx, payload)
			if err != nil {
				return http.StatusBadGateway, err
			}
		} else {
			input, err = openai.EstimateInput(ctx, worker.TokenCounter, payload, int(settings.EstimateImageTokens), *settings.EstimateMarginPercent)
			if err != nil {
				return http.StatusBadRequest, err
			}
		}

		budget.input = input
		if worker.MaxInputTokens > 0 && input > int(worker.MaxInputTokens)-reserve {
			message := fmt.Sprintf("input exceeds max_input_tokens=%d (token_counter=%s input=%d reserve=%d)",
				worker.MaxInputTokens,
				cmp.Or(worker.TokenCounter, openai.ProviderCount),
				input,
				reserve)
			return http.StatusRequestEntityTooLarge, worker.failure(errors.New(message), message)
		}

		available := int(worker.ContextTokens) - reserve
		if input >= available {
			source := cmp.Or(worker.TokenCounter, openai.ProviderCount)
			message := fmt.Sprintf("input leaves no output space in %d-token context budget (token_counter=%s input=%d reserve=%d)",
				worker.ContextTokens,
				source,
				input,
				reserve)
			return http.StatusRequestEntityTooLarge, worker.failure(errors.New(message), message)
		}

		budget.remaining = available - input
		limit = min(limit, budget.remaining)
	}

	budget.limit = limit
	body[outputKey], _ = json.Marshal(limit)
	return 0, nil
}

const completionLimitCode = "completion_token_limit"

var errCompletionLimit = errors.New("model reached the completion token limit")

type completionLimitError struct {
	worker Endpoint
	limit  int
	reason string
}

func (failure *completionLimitError) Error() string {
	role := "A delegated component"
	if failure.worker.Pool == plannerPool {
		role = "The planner"
	}

	limit := "the provider's output limit"
	if failure.limit > 0 {
		limit = fmt.Sprintf("the %d-token output limit", failure.limit)
	}

	return role + " reached " + limit + ", including reasoning. Reduce reasoning effort or split the task before retrying."
}

func (budget completionBudget) exhausted(worker Endpoint, needs requirements, data []byte) error {
	role := "component"
	if worker.Pool == plannerPool {
		role = plannerPool
	}

	effort := cmp.Or(needs.effort, worker.FixedReasoningEffort, worker.ReasoningEffort, "default")
	reason := fmt.Sprintf("%s: role=%s model=%q api=%s effort=%s",
		errCompletionLimit,
		role,
		worker.Model,
		worker.planningAPI,
		effort)
	if budget.limit > 0 {
		var sources []string
		if budget.limit == budget.requested {
			sources = append(sources, "client")
		}

		if budget.limit == int(worker.MaxOutputTokens) {
			sources = append(sources, "model")
		}

		if budget.limit == budget.remaining {
			sources = append(sources, "context")
		}

		reason += fmt.Sprintf(" limit=%d limited_by=%s",
			budget.limit,
			strings.Join(sources, "+"))
	} else {
		reason += " limit=unknown limited_by=provider"
	}

	reason += completionUsage(data)

	return &completionLimitError{worker: worker, limit: budget.limit, reason: reason}
}

func completionUsage(data []byte) string {
	type details struct {
		Reasoning *int `json:"reasoning_tokens"`
	}
	var result struct {
		Usage struct {
			PromptTokens      *int    `json:"prompt_tokens"`
			CompletionTokens  *int    `json:"completion_tokens"`
			InputTokens       *int    `json:"input_tokens"`
			OutputTokens      *int    `json:"output_tokens"`
			CompletionDetails details `json:"completion_tokens_details"`
			OutputDetails     details `json:"output_tokens_details"`
		} `json:"usage"`
	}
	if json.Unmarshal(data, &result) != nil {
		return ""
	}

	usage := result.Usage
	var summary string
	if input := cmp.Or(usage.PromptTokens, usage.InputTokens); input != nil {
		summary += fmt.Sprintf(" in=%d", *input)
	}

	if output := cmp.Or(usage.CompletionTokens, usage.OutputTokens); output != nil {
		summary += fmt.Sprintf(" out=%d", *output)
	}

	if reasoning := cmp.Or(usage.CompletionDetails.Reasoning, usage.OutputDetails.Reasoning); reasoning != nil {
		summary += fmt.Sprintf(" reasoning=%d", *reasoning)
	}

	return summary
}

func (worker Endpoint) countInput(ctx context.Context, payload map[string]json.RawMessage) (int, error) {
	response, err := worker.post(ctx, openai.CountAPI, payload)
	if err != nil {
		return 0, worker.upstreamFailure(openai.CountAPI, nil, fmt.Errorf("count input tokens: %w", err))
	}

	defer response.Body.Close()
	if response.StatusCode != http.StatusOK {
		err := fmt.Errorf("input token counter returned HTTP %d; generation skipped", response.StatusCode)
		return 0, worker.upstreamFailure(openai.CountAPI, response, err)
	}

	invalid := func(detail string) (int, error) {
		reason := fmt.Sprintf("model %q %s returned HTTP %d: %s; generation skipped",
			worker.Model,
			openai.CountAPI,
			response.StatusCode,
			detail)
		return 0, worker.failure(errors.New(detail+"; generation skipped"), reason)
	}

	var count struct {
		InputTokens *int `json:"input_tokens"`
		TotalTokens *int `json:"totalTokens"`
		Error       json.RawMessage
	}

	limit := int64(worker.settings().CountBytes)
	data, err := io.ReadAll(io.LimitReader(response.Body, limit+1))
	switch {
	case err != nil:
		return invalid("could not read input token count")
	case int64(len(data)) > limit:
		return invalid(fmt.Sprintf("counter response exceeds runtime.count_bytes (%d)", limit))
	case !json.Valid(data):
		return invalid("counter response is not valid JSON")
	case json.Unmarshal(data, &count) != nil:
		return invalid("expected an object with integer input_tokens")
	case count.Error != nil && string(count.Error) != "null":
		var message string
		if json.Unmarshal(count.Error, &message) != nil {
			failure := parseProviderFailure(count.Error)
			if failure.insufficientQuota() {
				return 0, worker.failure(errInsufficientQuota, openai.CountAPI+" "+quotaCode)
			}

			message = failure.Message
		}

		if strings.HasPrefix(strings.ToLower(message), "unexpected endpoint or method") {
			return invalid("provider does not support the input token count endpoint")
		}

		return invalid("provider returned an error instead of an input token count")
	}

	field := "input_tokens"
	if worker.Protocol == GeminiGenerateContent {
		field, count.InputTokens = "totalTokens", count.TotalTokens
	}

	if count.InputTokens == nil {
		return invalid("missing " + field)
	}

	if *count.InputTokens < 1 {
		return invalid(field + " must be positive")
	}

	return *count.InputTokens, nil
}

package gateway

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"slices"
	"strings"
	"time"

	"github.com/heucuva/llmgw/internal/codec"
	"github.com/heucuva/llmgw/internal/routing"
)

type Label = routing.Label
type ClassificationPolicy routing.Policy
type decisionRules struct{ routing.Rules }

func (policy ClassificationPolicy) withDefaults() ClassificationPolicy {
	return ClassificationPolicy(routing.Policy(policy).WithDefaults(defaultMessages.Classification))
}

func (policy ClassificationPolicy) rules() (decisionRules, error) {
	rules, err := routing.Policy(policy).Compile(defaultMessages.Classification)
	return decisionRules{rules}, err
}

var (
	routeName               = routing.Name
	defaultMediaPlaceholder = defaultMessages.Classification.MediaPlaceholder
	defaultToolPlaceholder  = defaultMessages.Classification.ToolPlaceholder
	defaultExamples         = defaultMessages.Classification.Examples
)

func explicitClassification() ClassificationPolicy {
	return ClassificationPolicy{
		RetryPool: string(Standard),
	}.withDefaults()
}

type classifierError string

const (
	errClassifierContext classifierError = "classifier input exceeded its context limit"
	errClassifierLength  classifierError = "classifier reached its output token limit"
)

func (err classifierError) Error() string {
	return string(err)
}

var defaultRules, _ = (ClassificationPolicy{}).rules()

func (workers *pool) classify(ctx context.Context, worker Endpoint, input classificationInput, facts requestFacts, activity *requestLog) (Workload, error) {
	taskProgress(ctx).report(progressStage{Stage: "classifying", Pool: worker.Pool})
	pass := "primary"
	if !worker.IsClassifier() {
		pass = "retry"
	}

	limits, err := workers.policy.classify.Decide(classifierFacts{facts, worker.Name, input.mode, pass})
	if err != nil {
		return "", classifierError("classification limit rule failed")
	}

	rules := workers.rules
	decision := rules.Prompt
	if input.choices != nil {
		decision = input.choices.decision(decision)
	}

	var result struct{ Workload Workload }
	if err := worker.classifierResult(ctx, decision.Input(input.text, limits), decision.Schema, &result, limits, workers.stats, activity); err != nil {
		return "", err
	}

	if input.choices != nil {
		if _, ok := input.choices.labels[string(result.Workload)]; ok {
			input.choices.selected = strings.TrimPrefix(string(result.Workload), workflowLabel)
			return "", nil
		}

		if strings.HasPrefix(string(result.Workload), workflowLabel) {
			input.choices = nil
			return workers.classify(ctx, worker, input, facts, activity)
		}
	}

	if !slices.Contains(rules.Labels, result.Workload) {
		return "", classifierError("classifier returned an invalid workload")
	}

	return result.Workload, nil
}

func (workers *pool) taskCategory(ctx context.Context, classifier Endpoint, mode string, facts *categoryFacts, activity *requestLog) (string, error) {
	limits, err := workers.policy.classify.Decide(classifierFacts{facts.requestFacts, classifier.Name, mode, "category"})
	if err != nil {
		return "", classifierError("category limit rule failed")
	}

	facts.Text = limits.Sample(facts.Text)
	category, err := workers.policy.category.Decide(*facts)
	if err != nil {
		return "", classifierError("category override rule failed")
	}

	if rules := workers.rules.Category; category == "" && rules != nil {
		taskProgress(ctx).report(progressStage{Stage: "classifying", Pool: classifier.Pool})
		var result struct{ Category string }
		if err := classifier.classifierResult(ctx, rules.Input(facts.Text, limits), rules.Schema, &result, limits, workers.stats, activity); err != nil {
			return "", err
		}

		if !slices.Contains(rules.Choices, result.Category) {
			return "", classifierError("classifier returned an unknown category")
		}

		category = result.Category
	}

	return category, nil
}

func (judge JudgePolicy) approve(ctx context.Context, worker Endpoint, text string, limits ClassifierLimits, stats *statistics) (bool, error) {
	messages := []map[string]string{{"role": "system", "content": judge.Prompt}}
	for _, example := range judge.Examples {
		decision, _ := json.Marshal(map[string]string{"solver": example.Solver})
		messages = append(messages,
			map[string]string{"role": "user", "content": example.Task},
			map[string]string{"role": "assistant", "content": string(decision)})
	}

	messages = append(messages, map[string]string{"role": "user", "content": text})
	format := routing.DecisionFormat("solver", "solver", []string{judge.Ordinary, judge.Specialist})
	var result struct{ Solver string }
	err := worker.classifierResult(ctx, messages, format, &result, limits, stats, nil)
	return err == nil && result.Solver == judge.Specialist, err
}

func (worker Endpoint) classifierResult(ctx context.Context, messages []map[string]string, schema routing.Schema, result any, limits ClassifierLimits, stats *statistics, activity *requestLog) error {
	ctx, cancel := context.WithTimeout(ctx, time.Duration(limits.Timeout))
	defer cancel()

	if !worker.IsClassifier() {
		for _, effort := range limits.EffortOrder {
			if slices.Contains(worker.ReasoningEfforts, effort) {
				worker.ReasoningEffort = effort
				break
			}
		}
	}

	request := make(map[string]json.RawMessage)
	request["messages"], _ = json.Marshal(messages)
	request["temperature"] = planJSON(limits.Temperature)
	request["max_tokens"], _ = json.Marshal(limits.MaxTokens)
	if err := worker.prepare(ChatAPI, request, ""); err != nil {
		return err
	}

	if _, err := worker.limitTokens(ctx, ChatAPI, request); err != nil {
		return err
	}

	request["response_format"] = json.RawMessage(schema.Format)
	if worker.NPU == nil || !worker.IsClassifier() || !*limits.WatchNPU {
		return worker.classifierAttempt(ctx, request, nil, result, limits, stats)
	}

	request["stream"] = json.RawMessage("true")
	requestStreamUsage(request)
	for attempt := 0; ; attempt++ {
		if err := ctx.Err(); err != nil {
			return err
		}

		watch := decisionStream{decisionPrefix: decisionPrefix{field: schema.Field, labels: schema.Choices}}
		err := worker.classifierAttempt(ctx, request, &watch, result, limits, stats)
		if ctx.Err() != nil {
			return ctx.Err()
		}

		if !retryNPUDecision(err) || attempt == *limits.NPURetries {
			return err
		}

		if err == errClassifierGrammar && worker.managed != nil {
			worker.managed.RecoverStreamGrammar(ctx)
		}

		if activity != nil && activity.logger != nil {
			activity.printf("#%d classify classifier=%q classify_input=%s reason=%q retry=npu attempt=%d",
				activity.id,
				worker.Name,
				activity.classifyInput,
				err.Error(),
				attempt+1)
		}
	}
}

func (worker Endpoint) classifierAttempt(ctx context.Context, request map[string]json.RawMessage, watch *decisionStream, result any, limits ClassifierLimits, stats *statistics) error {
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	start := time.Now()
	var usage *tokenUsage
	attempt, err := stats.reserveAttempt(ctx, worker, "")
	if err != nil {
		return err
	}
	defer func() { stats.finishAttempt(attempt, worker, start, usage) }()
	response, err := worker.post(ctx, ChatAPI, request)
	if err != nil {
		return err
	}

	defer response.Body.Close()
	decoder := json.NewDecoder(io.LimitReader(response.Body, int64(limits.MaxResponseBytes)))
	if response.StatusCode != http.StatusOK {
		var envelope struct{ Error providerFailure }
		if response.StatusCode == http.StatusPaymentRequired {
			return errInsufficientQuota
		}
		if decoder.Decode(&envelope) != nil {
			envelope.Error = providerFailure{}
		}
		if envelope.Error.insufficientQuota() {
			return errInsufficientQuota
		}

		switch response.StatusCode {
		case http.StatusBadRequest, http.StatusRequestEntityTooLarge, http.StatusUnprocessableEntity:
			if envelope.Error.contextExceeded() {
				return errClassifierContext
			}

		case http.StatusInternalServerError:
			if strings.Contains(envelope.Error.Message, "Unexpected empty grammar stack") {
				return classifierError("classifier returned HTTP 500: empty grammar stack during structured generation; check the classifier runtime")
			}
		}

		return classifierError(fmt.Sprintf("classifier returned HTTP %d; check the model and structured output support", response.StatusCode))
	}

	if watch != nil {
		err := watch.read(response, int64(limits.MaxResponseBytes), int(worker.settings().EventBytes), result)
		usage = watch.usage
		return err
	}

	var completion struct {
		Error   *providerFailure
		Usage   json.RawMessage
		Choices []struct {
			FinishReason string `json:"finish_reason"`
			Message      struct{ Content string }
		}
	}
	if decoder.Decode(&completion) != nil {
		return classifierError("classifier returned an invalid completion")
	}

	if completion.Error != nil && completion.Error.insufficientQuota() {
		return errInsufficientQuota
	}

	if completion.Usage != nil {
		_ = json.Unmarshal(completion.Usage, &usage)
	}

	if len(completion.Choices) == 0 {
		return classifierError("classifier returned no choices")
	}

	choice := completion.Choices[0]
	if choice.FinishReason == "length" {
		return errClassifierLength
	}

	if choice.Message.Content == "" {
		return classifierError("classifier returned an empty decision")
	}

	if codec.Decode([]byte(choice.Message.Content), result) != nil {
		return classifierError("classifier returned an invalid decision")
	}

	return nil
}

func (failure providerFailure) contextExceeded() bool {
	for _, identifier := range []string{failure.code(), failure.Type} {
		switch identifier {
		case "context_length_exceeded", "context_window_exceeded", "exceed_context_size_error":
			return true
		}
	}

	return false
}

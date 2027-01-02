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
	"regexp"
	"slices"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/heucuva/llmgw/internal/codec"
)

const (
	sampleSeparator     = "\n...\n"
	labelPlaceholder    = "{labels}"
	categoryPlaceholder = "{categories}"
)

var (
	defaultMediaPlaceholder = defaultMessages.Classification.MediaPlaceholder
	defaultToolPlaceholder  = defaultMessages.Classification.ToolPlaceholder
	defaultExamples         = defaultMessages.Classification.Examples
)

type Label struct {
	Description string   `json:"description,omitempty"`
	Examples    []string `json:"examples,omitzero"`
	Disabled    bool     `json:"disabled,omitempty"`
}

type ClassificationPolicy struct {
	MediaPlaceholder string             `json:"media_placeholder,omitempty"`
	ToolPlaceholder  string             `json:"tool_placeholder,omitempty"`
	Prompt           string             `json:"prompt,omitempty"`
	Labels           map[Workload]Label `json:"labels,omitempty"`
	CategoryPrompt   string             `json:"category_prompt,omitempty"`
	Categories       map[string]Label   `json:"categories,omitzero"`
	RetryPool        string             `json:"retry_pool,omitempty"`
}

func explicitClassification() ClassificationPolicy {
	return ClassificationPolicy{
		RetryPool: string(Standard),
	}.withDefaults()
}

func (policy ClassificationPolicy) withDefaults() ClassificationPolicy {
	if policy.Prompt == "" && len(policy.Labels) == 0 {
		policy.Prompt = defaultClassifierPrompt
		policy.Labels = maps.Clone(defaultMessages.Classification.Labels)
		for _, example := range defaultExamples {
			label := policy.Labels[example.Work]
			label.Examples = append(label.Examples, example.Task)
			policy.Labels[example.Work] = label
		}
	}

	policy.MediaPlaceholder = cmp.Or(policy.MediaPlaceholder, defaultMediaPlaceholder)
	policy.ToolPlaceholder = cmp.Or(policy.ToolPlaceholder, defaultToolPlaceholder)
	policy.CategoryPrompt = cmp.Or(policy.CategoryPrompt, defaultCategoryPrompt)
	if policy.Categories == nil {
		policy.Categories = maps.Clone(defaultMessages.Classification.Categories)
	}

	return policy
}

type decisionPrompt struct {
	decisionSchema
	messages []map[string]string
}

type decisionRules struct {
	decisionPrompt
	mediaPlaceholder string
	toolPlaceholder  string
	labels           []Workload
	category         *decisionPrompt
}

var routeName = regexp.MustCompile(`^[a-z][a-z0-9_-]{0,63}$`)

func (policy ClassificationPolicy) rules() (decisionRules, error) {
	policy = policy.withDefaults()
	if strings.TrimSpace(policy.MediaPlaceholder) == "" || strings.TrimSpace(policy.ToolPlaceholder) == "" {
		return decisionRules{}, errors.New("classification.media_placeholder and tool_placeholder must be nonblank")
	}

	useDescriptions := strings.Contains(policy.Prompt, labelPlaceholder)
	labels := []Workload{Simple, Standard, Complex}
	for _, name := range slices.Sorted(maps.Keys(policy.Labels)) {
		label := policy.Labels[name]
		if !routeName.MatchString(string(name)) || name == Classification || name == "exceptional" {
			return decisionRules{}, fmt.Errorf("invalid or reserved classification %q", name)
		}

		if label.Disabled {
			labels = slices.DeleteFunc(labels, func(work Workload) bool { return work == name })
			continue
		}

		if !slices.Contains(labels, name) {
			if strings.TrimSpace(label.Description) == "" && (policy.Prompt == "" || useDescriptions) {
				return decisionRules{}, fmt.Errorf("classification %q requires a description or custom prompt", name)
			}

			labels = append(labels, name)
		}
	}

	if len(labels) == 0 {
		return decisionRules{}, errors.New("at least one classification must be enabled")
	}

	prompt := policy.Prompt
	if useDescriptions {
		defaults := &defaultMessages.Classification
		var descriptions []string
		for _, name := range labels {
			description := strings.TrimSpace(policy.Labels[name].Description)
			if description == "" {
				description = defaults.Labels[name].Description
			}

			descriptions = append(descriptions, string(name)+": "+strings.TrimSuffix(description, ".")+".")
		}

		prompt = strings.ReplaceAll(prompt, labelPlaceholder, strings.Join(descriptions, " "))
	} else if prompt == "" {
		prompt = strings.ReplaceAll(defaultClassifierPrompt, labelPlaceholder+" ", "")
		defaults := &defaultMessages.Classification
		for _, name := range labels {
			description := cmp.Or(policy.Labels[name].Description, defaults.FallbackDescriptions[name], defaults.Labels[name].Description)
			prompt += "\n" + string(name) + ": " + description
		}
	} else if strings.TrimSpace(prompt) == "" {
		return decisionRules{}, errors.New("classification prompt must not be blank")
	}

	rules := decisionRules{
		decisionPrompt: decisionPrompt{
			decisionSchema: decisionFormat("classification", "workload", labels),
			messages:       []map[string]string{{"role": "system", "content": prompt}},
		},
		mediaPlaceholder: policy.MediaPlaceholder,
		toolPlaceholder:  policy.ToolPlaceholder,
		labels:           labels,
	}
	used := make(map[Workload]int)
	for _, example := range defaultExamples {
		label := policy.Labels[example.Work]
		if label.Disabled {
			continue
		}

		if label.Examples == nil && policy.Prompt == "" {
			rules.addExample(example.Task, string(example.Work))
		} else if index := used[example.Work]; useDescriptions && index < len(label.Examples) {
			rules.addExample(label.Examples[index], string(example.Work))
			used[example.Work]++
		}
	}

	for _, name := range labels {
		for index, example := range policy.Labels[name].Examples {
			if strings.TrimSpace(example) == "" {
				return decisionRules{}, fmt.Errorf("empty example for classification %q", name)
			}

			if index >= used[name] {
				rules.addExample(example, string(name))
			}
		}
	}

	category, err := policy.categoryRules()
	if err != nil {
		return decisionRules{}, err
	}

	rules.category = category
	return rules, nil
}

func (policy ClassificationPolicy) categoryRules() (*decisionPrompt, error) {
	if policy.CategoryPrompt != "" && strings.TrimSpace(policy.CategoryPrompt) == "" {
		return nil, errors.New("classification.category_prompt must not be blank")
	}

	if len(policy.Categories) == 0 {
		return nil, nil
	}

	var names, descriptions []string
	for _, name := range slices.Sorted(maps.Keys(policy.Categories)) {
		label := policy.Categories[name]
		if !routeName.MatchString(name) {
			return nil, fmt.Errorf("invalid classification category %q", name)
		}

		if label.Disabled {
			continue
		}

		description := strings.TrimSpace(label.Description)
		if description == "" && strings.Contains(policy.CategoryPrompt, categoryPlaceholder) {
			return nil, fmt.Errorf("category %q requires a description or custom prompt", name)
		}

		names = append(names, name)
		descriptions = append(descriptions, name+": "+strings.TrimSuffix(description, ".")+".")
	}

	if len(names) == 0 {
		return nil, errors.New("classification.categories requires at least one enabled category")
	}

	prompt := strings.ReplaceAll(policy.CategoryPrompt, categoryPlaceholder, strings.Join(descriptions, " "))
	rules := &decisionPrompt{
		decisionSchema: decisionFormat("category", "category", names),
		messages:       []map[string]string{{"role": "system", "content": prompt}},
	}
	for _, name := range names {
		for _, example := range policy.Categories[name].Examples {
			if strings.TrimSpace(example) == "" {
				return nil, fmt.Errorf("empty example for category %q", name)
			}

			rules.addExample(example, name)
		}
	}

	return rules, nil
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

func (rules *decisionPrompt) addExample(task, name string) {
	label, _ := json.Marshal(map[string]string{rules.field: name})
	rules.messages = append(rules.messages,
		map[string]string{"role": "user", "content": task},
		map[string]string{"role": "assistant", "content": string(label)})
}

func (rules decisionPrompt) input(text string, limits ClassifierLimits) []map[string]string {
	return append(slices.Clip(rules.messages), map[string]string{"role": "user", "content": limits.sample(text)})
}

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
	decision := rules.decisionPrompt
	if input.choices != nil {
		decision = input.choices.decision(decision)
	}

	var result struct{ Workload Workload }
	if err := worker.classifierResult(ctx, decision.input(input.text, limits), decision.decisionSchema, &result, limits, workers.stats, activity); err != nil {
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

	if !slices.Contains(rules.labels, result.Workload) {
		return "", classifierError("classifier returned an invalid workload")
	}

	return result.Workload, nil
}

func (workers *pool) taskCategory(ctx context.Context, classifier Endpoint, mode string, facts *categoryFacts, activity *requestLog) (string, error) {
	limits, err := workers.policy.classify.Decide(classifierFacts{facts.requestFacts, classifier.Name, mode, "category"})
	if err != nil {
		return "", classifierError("category limit rule failed")
	}

	facts.Text = limits.sample(facts.Text)
	category, err := workers.policy.category.Decide(*facts)
	if err != nil {
		return "", classifierError("category override rule failed")
	}

	if rules := workers.rules.category; category == "" && rules != nil {
		taskProgress(ctx).report(progressStage{Stage: "classifying", Pool: classifier.Pool})
		var result struct{ Category string }
		if err := classifier.classifierResult(ctx, rules.input(facts.Text, limits), rules.decisionSchema, &result, limits, workers.stats, activity); err != nil {
			return "", err
		}

		if !slices.Contains(rules.choices, result.Category) {
			return "", classifierError("classifier returned an unknown category")
		}

		category = result.Category
	}

	return category, nil
}

func decisionFormat[Name ~string](name, field string, labels []Name) decisionSchema {
	format, _ := json.Marshal(map[string]any{
		"type": "json_schema",
		"json_schema": map[string]any{"name": name, "strict": true, "schema": map[string]any{
			"type": "object", "additionalProperties": false, "required": []string{field},
			"properties": map[string]any{field: map[string]any{"type": "string", "enum": labels}},
		}},
	})
	schema := decisionSchema{format: string(format), field: field, choices: make([]string, len(labels))}
	for index, label := range labels {
		schema.choices[index] = string(label)
	}

	return schema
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
	format := decisionFormat("solver", "solver", []string{judge.Ordinary, judge.Specialist})
	var result struct{ Solver string }
	err := worker.classifierResult(ctx, messages, format, &result, limits, stats, nil)
	return err == nil && result.Solver == judge.Specialist, err
}

func (worker Endpoint) classifierResult(ctx context.Context, messages []map[string]string, schema decisionSchema, result any, limits ClassifierLimits, stats *statistics, activity *requestLog) error {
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

	request["response_format"] = json.RawMessage(schema.format)
	if worker.NPU == nil || !worker.IsClassifier() || !*limits.WatchNPU {
		return worker.classifierAttempt(ctx, request, nil, result, limits, stats)
	}

	request["stream"] = json.RawMessage("true")
	requestStreamUsage(request)
	for attempt := 0; ; attempt++ {
		if err := ctx.Err(); err != nil {
			return err
		}

		watch := decisionStream{decisionPrefix: decisionPrefix{field: schema.field, labels: schema.choices}}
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
	defer func() { stats.generation(worker.Name, worker.Pool, start, usage) }()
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

func (limits ClassifierLimits) sample(text string) string {
	limit := int(limits.SampleRunes)
	if len(text) <= limit || (len(text) <= limit*utf8.UTFMax && utf8.RuneCountInString(text) <= limit) {
		return text
	}

	separator := limits.SampleSeparator
	if separator == "" {
		separator = sampleSeparator
	}

	available := limit - utf8.RuneCountInString(separator)
	head := available / 2
	tail := available - head
	begin, end := 0, len(text)
	for range head {
		_, size := utf8.DecodeRuneInString(text[begin:])
		begin += size
	}

	for range tail {
		_, size := utf8.DecodeLastRuneInString(text[:end])
		end -= size
	}

	return text[:begin] + separator + text[end:]
}

func requestedEffort(api string, body map[string]json.RawMessage) (string, error) {
	raw := body["reasoning_effort"]
	if api == ResponsesAPI {
		var reasoning struct{ Effort json.RawMessage }
		if value := body["reasoning"]; value != nil && json.Unmarshal(value, &reasoning) != nil {
			return "", errors.New("reasoning must be an object")
		}

		raw = reasoning.Effort
	}

	if raw == nil || string(raw) == "null" {
		return "", nil
	}

	var effort string
	if json.Unmarshal(raw, &effort) != nil || !validEffort(effort) {
		return "", errors.New("invalid reasoning effort")
	}

	return effort, nil
}

type taskTurn struct {
	role string
	text string
}

type taskInput struct {
	user  string
	turns []taskTurn
}

var errMissingUser = errors.New("expected a user message")

func hasToolEntries(raw json.RawMessage) bool {
	var entries []struct{}
	return len(raw) > 0 && json.Unmarshal(raw, &entries) == nil && len(entries) > 0
}

func (rules decisionRules) inspectTask(api string, body map[string]json.RawMessage) (taskInput, requirements, error) {
	effort, err := requestedEffort(api, body)
	needs := requirements{effort: effort, messages: messagesNeeds(body)}
	if err != nil {
		return taskInput{}, needs, err
	}

	input := body["messages"]
	if api == ChatAPI {
		needs.streaming = string(body["stream"]) == "true"
		needs.chatTools = hasToolEntries(body["tools"]) || hasToolEntries(body["functions"])
	}

	if api == ResponsesAPI {
		for _, key := range []string{"previous_response_id", "conversation"} {
			if value := body[key]; value != nil && string(value) != "null" {
				return taskInput{}, needs, errors.New("send full input history; stateful Responses are not supported")
			}
		}

		input = body["input"]
		var text string
		if json.Unmarshal(input, &text) == nil && strings.TrimSpace(text) != "" {
			return taskInput{user: text, turns: []taskTurn{{role: "user", text: userRequest(text)}}}, needs, nil
		}
	}

	var messages []struct {
		Role         string
		Type         string
		Content      json.RawMessage
		Output       json.RawMessage
		ToolCalls    json.RawMessage `json:"tool_calls"`
		FunctionCall json.RawMessage `json:"function_call"`
	}
	if json.Unmarshal(input, &messages) != nil || len(messages) == 0 {
		return taskInput{}, needs, errors.New("expected non-empty messages or Responses input")
	}

	var task taskInput
	for _, message := range messages {
		role, content := message.Role, message.Content
		if api == ChatAPI && !needs.chatTools {
			needs.chatTools = role == "tool" || role == "function" || hasToolEntries(message.ToolCalls) ||
				(len(message.FunctionCall) > 0 && string(message.FunctionCall) != "null")
		}

		if api == ResponsesAPI && message.Type == "function_call_output" {
			role, content = "tool", message.Output
		}

		var text string
		var image bool
		if len(content) > 0 && content[0] == '[' {
			var parts []struct{ Type, Text string }
			if json.Unmarshal(content, &parts) != nil {
				return taskInput{}, needs, errors.New("invalid message parts")
			}

			var texts []string
			for _, part := range parts {
				switch part.Type {
				case "file", "input_file":
					needs.messages.document = true
				case "image_url", "input_image":
					image = true
					needs.vision = true
				case "text", "input_text", "output_text":
					texts = append(texts, part.Text)
				}
			}

			text = strings.Join(texts, "\n")
		} else if len(content) > 0 && content[0] == '"' {
			if err := json.Unmarshal(content, &text); err != nil {
				return taskInput{}, needs, errors.New("invalid message content")
			}
		}

		if role != "user" && role != "tool" && role != "assistant" {
			continue
		}

		text = strings.TrimSpace(text)
		if role == "user" {
			task.user = text
			if text == "" && image {
				task.user = defaultMediaPlaceholder
			}
		}

		switch {
		case text == "" && image:
			text = rules.mediaPlaceholder
		case role == "user":
			text = userRequest(text)
		case role == "tool" && text == "":
			text = rules.toolPlaceholder
		}

		if text == "" {
			continue
		}

		task.turns = append(task.turns, taskTurn{role: role, text: text})
	}

	if task.user != "" {
		return task, needs, nil
	}

	if api == ResponsesAPI && messages[len(messages)-1].Type == "function_call_output" {
		task.user = defaultToolPlaceholder
		return task, needs, nil
	}

	return taskInput{}, needs, errMissingUser
}

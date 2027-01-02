package gateway

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"slices"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"testing/iotest"
	"unicode/utf8"

	"github.com/heucuva/llmgw/internal/decision"
	"github.com/heucuva/llmgw/internal/npu"
)

const maxSampleRunes = 2000

func workloadOnlyConfig() Config {
	config := DefaultConfig()
	config.Classification.Categories = map[string]Label{}
	return config
}

func (worker Endpoint) classify(ctx context.Context, text string) (Workload, error) {
	return newPool(DefaultConfig()).classify(ctx, worker, classificationInput{text: text}, requestFacts{}, nil)
}

func inspectTask(api string, body map[string]json.RawMessage) (taskInput, requirements, error) {
	return defaultRules.inspectTask(api, body)
}

func TestClassifierPlaceholders(t *testing.T) {
	rules, err := (ClassificationPolicy{MediaPlaceholder: "continue", ToolPlaceholder: "output"}).rules()
	if err != nil || len(rules.Messages) != len(defaultRules.Messages) {
		t.Fatal("lost default classification examples", err)
	}

	body := map[string]json.RawMessage{"input": planJSON([]any{
		map[string]any{"role": "user", "content": []any{map[string]string{"type": "input_image"}}},
		map[string]string{"type": "function_call_output", "output": ""},
	})}
	task, needs, err := rules.inspectTask(ResponsesAPI, body)
	if err != nil || !needs.vision || task.user != "continue" || !slices.Equal(task.turns, []taskTurn{{"user", "continue"}, {"tool", "output"}}) {
		t.Fatalf("unexpected classifier placeholders: %+v, %v", task, err)
	}

	body["input"] = json.RawMessage(`[{"type":"function_call_output","output":""}]`)
	if task, _, err := rules.inspectTask(ResponsesAPI, body); err != nil || task.user != "output" {
		t.Fatal("lost configured placeholder for tool-only continuation", err)
	}

	if _, err := (ClassificationPolicy{ToolPlaceholder: " "}).rules(); err == nil {
		t.Fatal("accepted blank tool placeholder")
	}
}

func TestCategoryClassifier(t *testing.T) {
	if defaultRules.Category == nil || len(defaultRules.Category.Choices) != 36 || !slices.Contains(defaultRules.Category.Choices, "implementation") || !slices.Contains(defaultRules.Category.Choices, "reranking") {
		t.Fatal("missing built-in task categories")
	}

	disabled, err := (ClassificationPolicy{Categories: map[string]Label{}}).rules()
	if err != nil || disabled.Category != nil || !slices.Equal(disabled.Labels, defaultRules.Labels) {
		t.Fatal("an explicit empty category map should disable only the category decision", err)
	}

	policy := ClassificationPolicy{Categories: map[string]Label{
		"programming": {Description: "Writing software", Examples: []string{"Write a Go parser"}},
		"general":     {Description: "Other tasks"},
		"hidden":      {Disabled: true},
	}}
	rules, err := policy.rules()
	if err != nil || rules.Category == nil || !slices.Equal(rules.Labels, defaultRules.Labels) {
		t.Fatal("categories must be independent of workload labels", err)
	}

	category := rules.Category
	if !slices.Equal(category.Choices, []string{"general", "programming"}) || category.Field != "category" || len(category.Messages) != 3 ||
		!strings.Contains(category.Messages[0]["content"], "programming: Writing software.") || category.Messages[2]["content"] != `{"category":"programming"}` {
		t.Fatal("invalid category schema or examples", category)
	}

	policy.CategoryPrompt = "Choose: {categories}"
	if custom, err := policy.rules(); err != nil || !strings.HasPrefix(custom.Category.Messages[0]["content"], "Choose: general:") {
		t.Fatal("category prompt override not expanded", err)
	}

	for _, invalid := range []map[string]Label{
		{"bad name": {Description: "Invalid"}},
		{"missing": {}},
		{"blank": {Description: "Blank", Examples: []string{" "}}},
		{"hidden": {Disabled: true}},
	} {
		policy.Categories = invalid
		if _, err := policy.rules(); err == nil {
			t.Errorf("accepted invalid categories: %+v", invalid)
		}
	}
}

func TestTaskTurns(t *testing.T) {
	for api, raw := range map[string]string{
		ChatAPI:      `{"messages":[{"role":"system","content":"hidden"},{"role":"user","content":"context<userRequest>check</userRequest>"},{"role":"assistant","content":"working"},{"role":"tool","content":[{"type":"text","text":"result"},{"type":"image_url","image_url":{"url":"hidden"}}]}]}`,
		ResponsesAPI: `{"input":[{"role":"developer","content":"hidden"},{"role":"user","content":[{"type":"input_text","text":"context<userRequest>check</userRequest>"}]},{"role":"assistant","content":[{"type":"output_text","text":"working"}]},{"type":"function_call_output","output":[{"type":"input_text","text":"result"},{"type":"input_image","image_url":"hidden"}]}]}`,
	} {
		var body map[string]json.RawMessage
		if err := json.Unmarshal([]byte(raw), &body); err != nil {
			t.Fatal(err)
		}

		task, needs, err := inspectTask(api, body)
		want := []taskTurn{{"user", "check"}, {"assistant", "working"}, {"tool", "result"}}
		if err != nil || !needs.vision || userRequest(task.user) != "check" || !slices.Equal(task.turns, want) {
			t.Fatalf("%s: got %+v, %v",
				api,
				task,
				err)
		}
	}
}

func classifierString(t *testing.T, text string) string {
	t.Helper()
	raw, err := json.Marshal(text)
	if err != nil {
		t.Fatal(err)
	}

	task, _, err := inspectTask(ResponsesAPI, map[string]json.RawMessage{"input": raw})
	if err != nil {
		t.Fatal(err)
	}

	return task.classifierText(0)
}

func TestClassificationHistory(t *testing.T) {
	var history classificationHistory
	first := []taskTurn{{"user", "original"}, {"assistant", "prior answer"}, {"user", "follow up"}}
	tools := append(slices.Clone(first), taskTurn{"assistant", "running tools"}, taskTurn{"tool", "result"})
	check := func(api string, turns []taskTurn, mode, text string) {
		t.Helper()
		input := history.prepare(api, taskInput{turns: turns})
		if input.mode != mode || input.text != text {
			t.Fatalf("want %s %q; got %s %q",
				mode,
				text,
				input.mode,
				input.text)
		}

		history.remember(input)
	}

	check(ChatAPI, first, "history", "user: original\nassistant: prior answer\nuser: follow up")
	check(ChatAPI, []taskTurn{{"user", "separate chat"}}, "history", "separate chat")
	check(ChatAPI, tools, "delta", "tool: result")
	check(ChatAPI, tools, "replay", "tool: result")
	check(ChatAPI, append(slices.Clone(tools), taskTurn{"tool", "another"}, taskTurn{"tool", "last"}), "delta", "tool: another\ntool: last")
	check(ChatAPI, append(slices.Clone(first), taskTurn{"assistant", "branch"}, taskTurn{"user", "new"}), "delta", "new")
	check(ResponsesAPI, first, "history", "user: original\nassistant: prior answer\nuser: follow up")
}

func TestClassificationBounds(t *testing.T) {
	var history classificationHistory
	first := taskInput{turns: []taskTurn{{"user", "first"}}}
	history.remember(history.prepare(ChatAPI, first))
	for index := range maxClassificationPrefixes {
		task := taskInput{turns: []taskTurn{{"user", strconv.Itoa(index)}}}
		history.remember(history.prepare(ChatAPI, task))
	}

	if len(history.starts) != maxClassificationPrefixes || history.prepare(ChatAPI, first).mode != "history" {
		t.Fatal("oldest classification prefix was not evicted")
	}

	history.remember(history.prepare(ChatAPI, first))
	large := "begin" + strings.Repeat("\u754c", 100*maxSampleRunes) + "end"
	first.turns = append(first.turns, taskTurn{"tool", large})
	input := history.prepare(ChatAPI, first)
	messages := defaultRules.Input(input.text, ClassifierLimits{SampleRunes: maxSampleRunes})
	text := messages[len(messages)-1]["content"]
	if input.mode != "delta" || !utf8.ValidString(text) || utf8.RuneCountInString(text) != maxSampleRunes || !strings.HasPrefix(text, "tool: begin") || !strings.HasSuffix(text, "end") {
		t.Fatal("large tool delta must retain both ends within the Unicode sample limit")
	}
}

func TestClassifierTask(t *testing.T) {
	const request = "Can you explain this function?"
	context := "<context>" + strings.Repeat("architecture and advanced debugging ", maxSampleRunes) + "</context>"
	long := strings.Repeat("code ", maxSampleRunes) + "end"
	for input, want := range map[string]string{
		request: request,
		context + "<userRequest>\n" + request + "\n</userRequest>\n":                                     request,
		"<userRequest>prior task</userRequest>" + context + "<userRequest>" + request + "</userRequest>": request,
		context + "<userRequest>" + long + "</userRequest>":                                              (ClassifierLimits{SampleRunes: maxSampleRunes}).Sample(long),
	} {
		messages := defaultRules.Input(classifierString(t, input), ClassifierLimits{SampleRunes: maxSampleRunes})
		if got := messages[len(messages)-1]["content"]; got != want {
			t.Errorf("unexpected classifier input: %.80q", got)
		}
	}
}

func TestCopilotRequest(t *testing.T) {
	const timestamp = "<current_datetime>2027-01-02T10:32:29.123-08:00</current_datetime>\n\n"
	const files = "\n\n\n\n<tagged_files>\n* sample.go (14 lines)\n</tagged_files>"
	const request = "Finish the migration.\n\nRun the tests."
	for input, want := range map[string]string{
		timestamp + request:                                       request,
		timestamp + request + files:                               request,
		strings.ReplaceAll(timestamp+request+files, "\n", "\r\n"): strings.ReplaceAll(request, "\n", "\r\n"),
		timestamp + request + files + "\nMore instructions":       request + files + "\nMore instructions",
		timestamp + request + "\n<code>example</code>":            request + "\n<code>example</code>",
		request + files:                                           request + files,
		timestamp + files:                                         timestamp + files,
		"<current_datetime>sample</current_datetime>\n" + request: "<current_datetime>sample</current_datetime>\n" + request,
	} {
		if got := classifierString(t, input); got != want {
			t.Errorf("classifier got %q, want %q", got, want)
		}
	}
}

func TestClassificationPolicy(t *testing.T) {
	policy := ClassificationPolicy{Prompt: "Route code reviews.", Labels: map[Workload]Label{
		Simple: {Disabled: true}, "review": {Examples: []string{"Review the diff"}},
	}}
	rules, err := policy.rules()
	if err != nil {
		t.Fatal(err)
	}

	messages := rules.Input("new task", ClassifierLimits{SampleRunes: maxSampleRunes})
	if len(messages) != 4 || messages[0]["content"] != policy.Prompt || messages[2]["content"] != `{"workload":"review"}` ||
		!strings.Contains(rules.Format, `"enum":["standard","complex","review"]`) || !json.Valid([]byte(rules.Format)) {
		t.Fatalf("unexpected rules: %+v", rules)
	}

	policy.Labels[Classification] = Label{}
	if _, err := policy.rules(); err == nil {
		t.Fatal("accepted reserved label")
	}
}

func TestClassifierRuleSelection(t *testing.T) {
	limits := ClassifierLimits{Timeout: testCooldown, SampleRunes: 5, SampleSeparator: "\u2026", Temperature: 0.25, MaxTokens: 23, MaxResponseBytes: 4096}
	config := DefaultConfig()
	config.Rules.Classify = []decision.Rule[ClassifierLimits]{
		{When: `api == "responses" && pass == "primary" && classifier == "tiny" && mode == "delta"`, Then: limits},
		{Then: defaultRuleSet.Classify[0].Then},
	}
	if err := config.Validate(); err != nil {
		t.Fatal(err)
	}

	facts := classifierFacts{requestFacts{API: ResponsesAPI}, "tiny", "delta", "primary"}
	got, err := newPool(config).policy.classify.Decide(facts)
	if got.Temperature != limits.Temperature || got.Sample("abcdefgh") != "ab\u2026gh" {
		t.Fatal("classifier sampling settings not applied")
	}

	for _, invalid := range []float64{-0.1, 2.1} {
		bad := got
		bad.Temperature = invalid
		if bad.Validate() == nil {
			t.Fatal("invalid classifier temperature accepted")
		}
	}

	if err != nil || got.MaxTokens != limits.MaxTokens || got.WatchNPU == nil || !*got.WatchNPU || got.NPURetries == nil || *got.NPURetries != 2 {
		t.Fatalf("unexpected limits: %+v: %v", got, err)
	}

	config.Rules.Classify[0].Then.WatchNPU = new(false)
	config.Rules.Classify[0].Then.NPURetries = new(0)
	got, err = newPool(config).policy.classify.Decide(facts)
	if err != nil || *got.WatchNPU || *got.NPURetries != 0 {
		t.Fatal("explicit NPU overrides were ignored")
	}

	config.Rules.Classify[0].Then.NPURetries = new(-1)
	if err := config.Validate(); err == nil || !strings.Contains(err.Error(), "npu_retries") {
		t.Fatal("negative NPU retries must be rejected")
	}
}

func TestClassifierPrefix(t *testing.T) {
	for _, valid := range []string{
		`{"workload":"standard"}`, " \n{ \"workload\" : \"review\" \t}\r\n", `{"work\u006coad":"\u0072eview"}`,
	} {
		prefix := decisionPrefix{field: "workload", labels: []string{"standard", "review"}}
		for _, char := range valid {
			if err := prefix.add(string(char)); err != nil {
				t.Fatalf("rejected fragmented decision %q: %v", valid, err)
			}
		}
	}

	for _, invalid := range []string{
		"I", "<think>", "```", `[`, `{"reason`, `{"workload":1`, `{"workload":"staX`,
		`{"workload":"\u0072x`, `{"workload":"\u00FF`, `{"workload":"\n`,
		`{"workload":"stand"`, `{"workload":"standard",`, `{"workload":"standard"} more`,
	} {
		prefix := decisionPrefix{field: "workload", labels: []string{"standard", "review"}}
		if err := prefix.add(invalid); err != errClassifierDrift {
			t.Errorf("did not reject impossible prefix %q: %v", invalid, err)
		}
	}
}

func TestClassifierStream(t *testing.T) {
	const start = `data: {"choices":[{"delta":{"role":"assistant","content":""}}]}` + "\n\n" +
		`data: {"choices":[{"delta":{"content":"{\"workload\": \"re"}}]}` + "\n\n"
	const finish = `data: {"choices":[{"delta":{"content":"view\"}"},"finish_reason":"stop"}]}` + "\n\n" +
		`data: {"choices":[],"usage":{"prompt_tokens":20,"completion_tokens":5}}` + "\n\ndata: [DONE]\n\n"
	for _, test := range []struct {
		name, input string
		want        error
	}{
		{"valid", start + finish, nil},
		{"truncated", start, errClassifierDrift},
		{"unfinished", start + "data: [DONE]\n\n", errClassifierDrift},
		{"bad label", start + `data: {"choices":[{"delta":{"content":"ad"}}]}` + "\n\n", errClassifierDrift},
		{"reasoning", `data: {"choices":[{"delta":{"reasoning_content":"private"}}]}` + "\n\n", errClassifierDrift},
		{"tools", `data: {"choices":[{"delta":{"tool_calls":[{}]}}]}` + "\n\n", errClassifierDrift},
		{"length", start + `data: {"choices":[{"finish_reason":"length","delta":{}}]}` + "\n\n", errClassifierLength},
		{"provider error", `data: {"error":{"message":"private"}}` + "\n\n", errClassifierGeneration},
		{"quota", `data: {"error":{"code":"insufficient_quota","message":"private"}}` + "\n\n", errInsufficientQuota},
		{"error event", "event: error\ndata: private\n\n", errClassifierGeneration},
		{"stream context code", `data: {"error":{"code":"context_length_exceeded","message":"private"}}` + "\n\n", errClassifierContext},
		{"event context type", "event: error\n" + `data: {"code":413,"type":"exceed_context_size_error"}` + "\n\n", errClassifierContext},
		{"stream grammar", `data: {"error":{"code":500,"message":"Unexpected empty grammar stack after accepting piece: private"}}` + "\n\n", errClassifierGrammar},
		{"event grammar", "event: error\n" + `data: {"message":"Unexpected empty grammar stack after accepting piece: private"}` + "\n\n", errClassifierGrammar},
		{"unconfirmed grammar", `data: {"error":{"message":"Unexpected empty grammar stack"}}` + "\n\n", errClassifierGeneration},
		{"wrong role", `data: {"choices":[{"delta":{"role":"user"}}]}` + "\n\n", errClassifierDrift},
	} {
		t.Run(test.name, func(t *testing.T) {
			response := &http.Response{Header: http.Header{"Content-Type": {"text/event-stream; charset=utf-8"}}, Body: io.NopCloser(iotest.OneByteReader(strings.NewReader(test.input)))}
			watch := decisionStream{decisionPrefix: decisionPrefix{field: "workload", labels: []string{"review"}}}
			var result struct{ Workload string }
			if err := watch.read(response, 4096, 4096, &result); err != test.want {
				t.Fatalf("got %v, want %v", err, test.want)
			}

			if test.want == nil && (result.Workload != "review" || watch.usage == nil || watch.usage.CompletionTokens != 5) {
				t.Fatal("lost decision or reported usage")
			}
		})
	}
}

func TestClassifierStreamBounds(t *testing.T) {
	const valid = `data: {"choices":[{"delta":{"content":"{\"solver\":\"expert\"}"},"finish_reason":"stop"}]}` + "\n\ndata: [DONE]\n\n"
	oversized := `data: {"choices":[{"delta":{"content":"` + strings.Repeat(" ", 8192) + `"}}]}` + "\n\n"
	for _, test := range []struct {
		name   string
		reader io.Reader
		limit  int64
		event  int
		want   error
	}{
		{"exact", strings.NewReader(valid), int64(len(valid)), 4096, nil},
		{"over total", strings.NewReader(valid), int64(len(valid) - 1), 4096, errClassifierDrift},
		{"over event", strings.NewReader(oversized + valid), 16384, 4096, errClassifierDrift},
		{"connection error", iotest.ErrReader(io.ErrUnexpectedEOF), 4096, 4096, classifierError("classifier stream read failed")},
	} {
		t.Run(test.name, func(t *testing.T) {
			response := &http.Response{Header: http.Header{"Content-Type": {"text/event-stream"}}, Body: io.NopCloser(test.reader)}
			watch := decisionStream{decisionPrefix: decisionPrefix{field: "solver", labels: []string{"expert"}}}
			var result struct{ Solver string }
			if err := watch.read(response, test.limit, test.event, &result); err != test.want {
				t.Fatalf("got %v, want %v", err, test.want)
			}
		})
	}
}

func TestNPUClassifierControls(t *testing.T) {
	const valid = `{"choices":[{"message":{"content":"{\"workload\":\"simple\"}"}}]}`
	const invalid = `{"choices":[{"message":{"content":"private"}}]}`
	for _, test := range []struct {
		name     string
		status   int
		response string
		watch    bool
		cancel   bool
		calls    int32
		want     error
	}{
		{"regular JSON", 200, valid, true, false, 1, nil},
		{"invalid JSON decision", 200, invalid, true, false, 3, errClassifierDrift},
		{"disabled", 200, invalid, false, false, 1, classifierError("classifier returned an invalid decision")},
		{"output limit", 200, `{"choices":[{"finish_reason":"length"}]}`, true, false, 1, errClassifierLength},
		{"context limit", 400, `{"error":{"code":"context_length_exceeded"}}`, true, false, 1, errClassifierContext},
		{"generation error", 200, `{"error":{"message":"private"}}`, true, false, 3, errClassifierGeneration},
		{"in-band context limit", 200, `{"error":{"type":"exceed_context_size_error"}}`, true, false, 1, errClassifierContext},
		{"in-band grammar error", 200, `{"error":{"message":"Unexpected empty grammar stack after accepting piece: private"}}`, true, false, 3, errClassifierGrammar},
		{"canceled", 200, `data: {"choices":[{"delta":{"content":"{"}}]}` + "\n\n", true, true, 1, context.Canceled},
	} {
		t.Run(test.name, func(t *testing.T) {
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			var calls atomic.Int32
			upstream := httptest.NewServer(http.HandlerFunc(func(out http.ResponseWriter, req *http.Request) {
				calls.Add(1)
				var body struct{ Stream bool }
				if json.NewDecoder(req.Body).Decode(&body) != nil || body.Stream != test.watch {
					t.Error("unexpected stream preference")
				}

				if test.cancel {
					out.Header().Set("Content-Type", "text/event-stream")
				}

				out.WriteHeader(test.status)
				io.WriteString(out, test.response)
				if test.cancel {
					out.(http.Flusher).Flush()
					cancel()
				}
			}))
			defer upstream.Close()

			config := DefaultConfig()
			config.Rules = config.Rules.withDefaults()
			config.Rules.Classify[len(config.Rules.Classify)-1].Then.WatchNPU = new(test.watch)
			worker := classifierEndpoint(Target{BaseURL: upstream.URL, Model: "tiny", NPU: &npu.Config{}})
			work, err := newPool(config).classify(ctx, worker, classificationInput{text: "hello"}, requestFacts{}, nil)
			if err != test.want || calls.Load() != test.calls || (err == nil && work != Simple) || (err != nil && work != "") {
				t.Fatalf("workload=%q calls=%d error=%v",
					work,
					calls.Load(),
					err)
			}
		})
	}
}

func TestNPUClassifierJudge(t *testing.T) {
	for _, test := range []struct {
		decision string
		calls    int32
		approve  bool
	}{
		{`{"solver":"expert"}`, 1, true},
		{`{"solver":"regular"}`, 1, false},
		{`{"workload":"expert"}`, 3, false},
		{`{"solver":"expert"} private`, 3, false},
	} {
		var calls atomic.Int32
		upstream := httptest.NewServer(http.HandlerFunc(func(out http.ResponseWriter, req *http.Request) {
			calls.Add(1)
			out.Header().Set("Content-Type", "text/event-stream")
			content, _ := json.Marshal(test.decision)
			io.WriteString(out, `data: {"choices":[{"delta":{"content":`+string(content)+`},"finish_reason":"stop"}]}`+"\n\ndata: [DONE]\n\n")
		}))
		worker := classifierEndpoint(Target{BaseURL: upstream.URL, Model: "tiny", NPU: &npu.Config{}})
		workers := newPool(DefaultConfig())
		limits, err := workers.policy.classify.Decide(classifierFacts{Pass: "judge"})
		if err != nil {
			upstream.Close()
			t.Fatal(err)
		}

		judge := JudgePolicy{Prompt: "Select a solver.", Ordinary: "regular", Specialist: "expert"}
		approved, _ := judge.approve(t.Context(), worker, "task", limits, workers.stats)
		upstream.Close()
		if approved != test.approve || calls.Load() != test.calls {
			t.Fatalf("decision %q: approved=%t calls=%d",
				test.decision,
				approved,
				calls.Load())
		}
	}
}

func TestClassifierDecisionBudget(t *testing.T) {
	const tokensNeeded = 29
	server := httptest.NewServer(http.HandlerFunc(func(out http.ResponseWriter, req *http.Request) {
		var body struct {
			Limit int `json:"max_tokens"`
		}
		if err := json.NewDecoder(req.Body).Decode(&body); err != nil {
			t.Error(err)
			return
		}

		decision := `{"workload":"standard"` + "\n\n" + strings.Repeat(" ", 20)
		finish := "length"
		if body.Limit >= tokensNeeded {
			decision += "}"
			finish = "stop"
		}

		json.NewEncoder(out).Encode(map[string]any{"choices": []any{map[string]any{
			"finish_reason": finish,
			"message":       map[string]string{"content": decision},
		}}})
	}))
	defer server.Close()

	classifier := classifierEndpoint(Target{BaseURL: server.URL, Model: "tiny"})
	work, err := classifier.classify(t.Context(), "check the parser")
	if err != nil || work != Standard {
		t.Fatalf("classifier cut off a valid padded decision: %q %v",
			work,
			err)
	}
}

func TestClassifierRetryControls(t *testing.T) {
	for _, test := range []struct {
		name   string
		worker Endpoint
		effort string
	}{
		{"disabled when supported", Endpoint{ReasoningEfforts: []string{"low", "none"}}, "none"},
		{"fixed", Endpoint{FixedReasoningEffort: "high"}, ""},
		{"no lower option", Endpoint{ReasoningEffort: "high", ReasoningEfforts: []string{"high", "xhigh"}}, "high"},
	} {
		t.Run(test.name, func(t *testing.T) {
			const workerCap = 128
			server := httptest.NewServer(http.HandlerFunc(func(out http.ResponseWriter, req *http.Request) {
				var request struct {
					Effort      string `json:"reasoning_effort"`
					Limit       int    `json:"max_completion_tokens"`
					LegacyLimit int    `json:"max_tokens"`
				}
				if err := json.NewDecoder(req.Body).Decode(&request); err != nil {
					t.Error(err)
					return
				}

				if request.Effort != test.effort || request.Limit != workerCap || request.LegacyLimit != 0 {
					t.Errorf("unexpected worker controls: %+v", request)
				}

				out.Write([]byte(`{"choices":[{"message":{"content":"{\"workload\":\"standard\"}"}}]}`))
			}))
			defer server.Close()

			worker := test.worker
			worker.Target = Target{BaseURL: server.URL, Model: "local"}
			worker.Workloads = []Workload{Standard}
			worker.MaxOutputTokens = workerCap
			if _, err := worker.classify(t.Context(), "tool: test failed"); err != nil {
				t.Fatal(err)
			}
		})
	}
}

func TestLocalClassifierCalibration(t *testing.T) {
	if os.Getenv("LLMGW_TEST_CLASSIFIER") != "1" {
		t.Skip("set LLMGW_TEST_CLASSIFIER=1 to test the local Ollama classifier")
	}

	classifier := classifierEndpoint(Target{BaseURL: OllamaURL, Model: "qwen2.5:0.5b"})
	const context = "<context>Current workspace: gateway. Terminal: go test ./... Exit code 0.</context>\n<editorContext>Current file: internal/gateway/pool.go</editorContext>\n"
	reminders := "<reminderInstructions>" + strings.Repeat("Resolve the issue completely. Check existing code and verify changes. ", 32) + "</reminderInstructions>\n"
	for _, test := range []struct {
		text string
		want Workload
	}{
		{"Hi!", Simple},
		{"What is 2 + 2?", Simple},
		{"What does HTTP stand for?", Simple},
		{"Translate good morning into Spanish.", Simple},
		{"Rename the variable count to total in this function.", Standard},
		{"Add a unit test for the duration parser.", Standard},
		{"Explain what this Go function does.", Standard},
		{"Summarize the changes in this file.", Standard},
		{"Diagnose an intermittent deadlock across three services and prove the fix prevents every cyclic wait.", Complex},
		{"Design a fault-tolerant distributed database with multi-region replication and zero downtime failover.", Complex},
		{exceptionalTask, Complex},
	} {
		plain, err := classifier.classify(t.Context(), classifierString(t, test.text))
		if err != nil {
			t.Fatal(err)
		}

		wrapped, err := classifier.classify(t.Context(), classifierString(t, context+reminders+"<userRequest>\n"+test.text+"\n</userRequest>"))
		if err != nil {
			t.Fatal(err)
		}

		t.Logf("want=%s plain=%s wrapped=%s: %s",
			test.want,
			plain,
			wrapped,
			test.text)
		if plain != test.want || wrapped != plain {
			t.Fail()
		}
	}
}

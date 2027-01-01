package gateway

import (
	"encoding/json"
	"fmt"
	"io"
	"log"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"testing/iotest"
	"time"

	"github.com/heucuva/llmgw/internal/decision"
	"github.com/heucuva/llmgw/internal/units"
)

var testLoopLimits = LoopLimits{MinRepeats: 3, MinRunes: 144, Similarity: 0.85, RetryWindow: units.Duration(10 * time.Minute)}

func TestLoopRetryExpiry(t *testing.T) {
	config := DefaultConfig()
	config.Rules.ResponseLoop = []decision.Rule[LoopLimits]{{Then: testLoopLimits}}
	workers := newPool(config)
	workers.exceptional = &workerGroup{}
	now := time.Now()
	workers.now = func() time.Time { return now }
	inspect := func(user string) requirements {
		t.Helper()
		needs := requirements{identity: user}
		messages := []byte(`[{"role":"user","content":"retry"}]`)
		if err := workers.evaluateEscalation(t.Context(), Endpoint{}, classifierFacts{Pass: "judge"}, messages, "retry", Simple, &needs); err != nil {
			t.Fatal(err)
		}

		return needs
	}

	first := inspect("alice")
	workers.rememberLoop(first, testLoopLimits.RetryWindow)
	if other := inspect("bob"); other.taskID == first.taskID || other.escalation != "" {
		t.Fatal("shared task or retry marker across identities")
	}

	if inspect("alice").escalation != "response_loop" {
		t.Fatal("missing retry marker")
	}

	now = now.Add(time.Duration(testLoopLimits.RetryWindow))
	if inspect("alice").escalation != "" {
		t.Fatal("expired retry marker triggered escalation")
	}
}

func TestResponseLoopRetry(t *testing.T) {
	config, err := Load("../../examples/qwen4/pool.json")
	if err != nil {
		t.Fatal(err)
	}

	var ordinary, counts, specialist atomic.Int32
	stopped := make(chan struct{}, 2)
	server := httptest.NewServer(http.HandlerFunc(func(out http.ResponseWriter, req *http.Request) {
		io.Copy(io.Discard, req.Body)
		switch req.URL.Path {
		case "/classifier/chat/completions":
			io.WriteString(out, `{"choices":[{"message":{"content":"{\"workload\":\"simple\"}"}}]}`)

		case "/local/chat/completions":
			if ordinary.Add(1) > 2 {
				io.WriteString(out, `{"choices":[{"message":{"content":"ordinary"}}]}`)
				return
			}

			out.Header().Set("Content-Type", "text/event-stream")
			io.WriteString(out, `data: {"choices":[{"delta":{"content":"before"}}]}`+"\n\n")
			for range 4 {
				io.WriteString(out, `data: {"choices":[{"delta":{"reasoning_content":"`+strings.Repeat("private ", 6)+`"}}]}`+"\n\n")
			}

			out.(http.Flusher).Flush()
			select {
			case <-req.Context().Done():
				stopped <- struct{}{}

			case <-time.After(3 * time.Second):
				t.Error("upstream was not canceled")
			}

		case "/astra/responses/input_tokens":
			counts.Add(1)
			io.WriteString(out, `{"input_tokens":100}`)

		case "/astra/chat/completions":
			specialist.Add(1)
			io.WriteString(out, `{"choices":[{"message":{"content":"recovered"}}]}`)

		default:
			t.Errorf("unexpected request: %s", req.URL.Path)
		}
	}))
	defer server.Close()
	config.AllowRemote = true
	config.Classification.Categories = map[string]Label{}
	config.Model("astra").Disabled = false
	config.Pool(exceptionalPool).Members = []Member{{Model: "astra"}}
	config.Pool("paid-overflow").Members = nil
	config.Pool("simple").Members = []Member{{Model: "local"}}
	for index, model := range config.Models {
		config.Models[index].BaseURL = server.URL + "/" + model.Name
		config.Models[index].KeyEnv = ""
	}

	config.Rules.ResponseLoop = []decision.Rule[LoopLimits]{{When: `endpoint == "local" && label == "simple"`, Then: testLoopLimits}}
	if err := config.Validate(); err != nil {
		t.Fatal(err)
	}

	var logs strings.Builder
	gateway := router{workers: newPool(config), options: Options{Logger: log.New(&logs, "", 0)}}
	now := time.Now()
	gateway.workers.now = func() time.Time { return now }
	request := func(body string) *httptest.ResponseRecorder {
		out := httptest.NewRecorder()
		gateway.route(out, httptest.NewRequest(http.MethodPost, "/v1/"+ChatAPI, strings.NewReader(body)))
		return out
	}

	const messages = `[{"role":"user","content":"private task"}]`
	const retry = `{"messages":[ {"role":"user","content":"private task"} ]}`
	first := request(`{"stream":true,"messages":` + messages + `}`)
	if first.Code != http.StatusUnprocessableEntity || !strings.Contains(first.Body.String(), `"code":"response_loop"`) || strings.Contains(first.Body.String(), "before") ||
		strings.Contains(first.Body.String(), "private") || strings.Contains(first.Body.String(), "[DONE]") || ordinary.Load() != 2 ||
		!strings.Contains(logs.String(), " failed ") || !strings.Contains(logs.String(), " stage=response_loop") ||
		counts.Load() != 0 || specialist.Load() != 0 {
		t.Fatalf("incorrect stream interruption: %s", logs.String())
	}

	for range 2 {
		select {
		case <-stopped:
		case <-time.After(3 * time.Second):
			t.Fatal("no cancellation at the upstream")
		}
	}

	other := request(`{"messages":[{"role":"system","content":"other"},{"role":"user","content":"private task"}]}`)
	if other.Header().Get(EndpointHeader) != "local" || !strings.Contains(other.Body.String(), "ordinary") {
		t.Fatal("unrelated history consumed the escalation or local slot was not released")
	}

	timer := gateway.workers.exceptional.slots[0].cooldown
	timer.record(now.Add(time.Minute - timer.interval))
	if blocked := request(retry); blocked.Code != http.StatusServiceUnavailable || blocked.Header().Get("Retry-After") == "" || ordinary.Load() != 3 || counts.Load() != 0 {
		t.Fatalf("cooldown bypassed or retry fell back to the looping worker: %d", blocked.Code)
	}

	now = now.Add(2 * time.Minute)
	recovered := request(retry)
	if recovered.Header().Get(EndpointHeader) != "astra" || recovered.Header().Get(WorkloadHeader) != "complex" ||
		!strings.Contains(recovered.Body.String(), "recovered") || !strings.Contains(logs.String(), "reason=response_loop") || strings.Contains(logs.String(), "private") {
		t.Fatalf("retry did not use the protected promotion path: %s", logs.String())
	}

	if after := request(retry); after.Header().Get(EndpointHeader) != "local" || counts.Load() != 1 || specialist.Load() != 1 {
		t.Fatal("retry was not one-shot or bypassed preflight")
	}
}

func TestResponseLoopJSON(t *testing.T) {
	var calls atomic.Int32
	answer := `{"choices":[{"message":{"content":"` + strings.Repeat("repeat", 40) + `"}}]}`
	server := httptest.NewServer(http.HandlerFunc(func(out http.ResponseWriter, req *http.Request) {
		if strings.HasPrefix(req.URL.Path, "/classifier/") {
			io.WriteString(out, `{"choices":[{"message":{"content":"{\"workload\":\"standard\"}"}}]}`)
			return
		}

		calls.Add(1)
		io.WriteString(out, answer)
	}))
	defer server.Close()
	config := workloadOnlyConfig()
	config.Model("classifier").BaseURL = server.URL + "/classifier"
	config.Model(DefaultName).BaseURL = server.URL
	for _, test := range []struct {
		rules       []decision.Rule[LoopLimits]
		maxAttempts int
		want        int
		calls       int32
	}{
		{nil, 0, http.StatusOK, 1},
		{[]decision.Rule[LoopLimits]{{When: `endpoint == "other"`, Then: testLoopLimits}}, 0, http.StatusOK, 1},
		{[]decision.Rule[LoopLimits]{{Then: testLoopLimits}}, 0, http.StatusUnprocessableEntity, 2},
		{[]decision.Rule[LoopLimits]{{Then: testLoopLimits}}, 1, http.StatusUnprocessableEntity, 1},
	} {
		calls.Store(0)
		config.Watchdog.MaxAttempts = test.maxAttempts
		config.Rules.ResponseLoop = test.rules
		handler, err := New(config)
		if err != nil {
			t.Fatal(err)
		}

		out := httptest.NewRecorder()
		body := `{"messages":[{"role":"user","content":"test"}]}`
		handler.ServeHTTP(out, httptest.NewRequest(http.MethodPost, "/v1/"+ChatAPI, strings.NewReader(body)))
		if out.Code != test.want || (out.Body.String() == answer) != (test.want == http.StatusOK) || calls.Load() != test.calls {
			t.Fatalf("unexpected JSON result: %d after %d calls", out.Code, calls.Load())
		}

		if test.want == http.StatusUnprocessableEntity && !strings.Contains(out.Body.String(), `"code":"response_loop"`) {
			t.Fatal("missing loop error code")
		}
	}
}

func TestLoopStream(t *testing.T) {
	const start = ": heartbeat\r\n\r\n" + `data: {"choices":[{"delta":{"content":"start"}}]}` + "\r\n\r\n"
	const end = `data: {"choices":[{"delta":{},"finish_reason":"stop"}],"usage":{"prompt_tokens":42,"completion_tokens":8}}` + "\n\ndata: [DONE]\n\n"
	loop := `data: {"choices":[{"delta":{"content":"` + strings.Repeat("private ", 24) + `"}}]}` + "\n\n"
	settings := Runtime{}.WithDefaults()
	read := func(input string) ([]byte, error) {
		response := &http.Response{Header: http.Header{"Content-Type": {"text/event-stream"}}, Body: io.NopCloser(iotest.OneByteReader(strings.NewReader(input)))}
		reply := watchedReply{guard: &loopGuard{limits: testLoopLimits}}
		return reply.read(response, ChatAPI, true, settings)
	}

	data, err := read(start + end)
	if err != nil || string(data) != start+end {
		t.Fatalf("successful stream changed: %v", err)
	}

	var output strings.Builder
	activity := requestLog{logger: log.New(io.Discard, "", 0), start: time.Now().Add(-time.Second)}
	reads := directReads{api: ChatAPI, limit: int(settings.ReplyBytes)}
	err = reads.relayStream(&output, strings.NewReader(string(data)), &activity)
	if err != nil || output.String() != start+end || activity.usage == nil || activity.usage.PromptTokens != 42 || activity.firstOutput == 0 {
		t.Fatalf("intact=%t usage=%+v first_output=%s err=%v",
			output.String() == start+end,
			activity.usage,
			activity.firstOutput,
			err)
	}

	if data, err := read(start + loop + end); err != errResponseLoop || len(data) != 0 {
		t.Fatalf("loop or earlier events escaped: %v", err)
	}

	settings.EventBytes = 64
	if data, err := read(start + loop + end); err != errWatchStream || len(data) != 0 {
		t.Fatalf("oversized event escaped or triggered a retry: %v", err)
	}
}

func TestLoopGuard(t *testing.T) {
	for _, reason := range []string{"length", "content_filter"} {
		guard := loopGuard{limits: testLoopLimits}
		message := fmt.Sprintf(`{"choices":[{"finish_reason":%q,"message":{"content":%q}}]}`, reason, strings.Repeat("repeat", 40))
		if guard.inspect([]byte(message)) {
			t.Fatalf("%s is not a retryable loop", reason)
		}
	}

	for _, field := range []string{"content", "reasoning", "reasoning_content"} {
		guard := loopGuard{limits: testLoopLimits}
		for index := range 3 {
			chunk := fmt.Sprintf(`{"choices":[{"delta":{"%s":"%s"}}]}`, field, strings.Repeat("again ", 8))
			if guard.inspect([]byte(chunk)) != (index == 2) {
				t.Fatalf("unexpected threshold for %s chunk %d", field, index)
			}
		}
	}

	guard := loopGuard{limits: testLoopLimits}
	for index := range 3 {
		start := fmt.Sprintf(`{"choices":[{"delta":{"tool_calls":[{"index":%d,"id":"call%d","function":{"name":"read","arguments":"{"}}]}}]}`, index, index)
		end := fmt.Sprintf(`{"choices":[{"delta":{"tool_calls":[{"index":%d,"function":{"arguments":"\"file\":\"same\"}"}}]}}]}`, index)
		if guard.inspect([]byte(start)) || guard.inspect([]byte(end)) != (index == 2) {
			t.Fatalf("unexpected duplicate call threshold at %d", index)
		}
	}

	guard = loopGuard{limits: testLoopLimits}
	if !guard.inspect([]byte(`{"choices":[{"delta":{"tool_calls":[{"function":{"arguments":"` + strings.Repeat("broken", 30) + `"}}]}}]}`)) {
		t.Fatal("missed runaway partial arguments")
	}

	guard = loopGuard{limits: testLoopLimits}
	part := strings.Repeat("abc", 30)
	if guard.inspect([]byte(`{"choices":[{"message":{"content":"` + part + `","reasoning":"` + part + `"}}]}`)) {
		t.Fatal("combined distinct output channels")
	}
}

func TestWatchdogLimits(t *testing.T) {
	settings := Runtime{}.WithDefaults()
	policy := ReasoningWatchdog{WindowWords: 4}
	read := func(input string, limits LoopLimits) (*watchedReply, error) {
		response := &http.Response{Body: io.NopCloser(strings.NewReader(input))}
		reply := &watchedReply{reasoningWatch: newReasoningWatch(policy, 0), limits: limits}
		_, err := reply.read(response, ChatAPI, false, settings)
		return reply, err
	}

	loop := `{"choices":[{"message":{"reasoning":"one two three four one two three four one two three four"}}]}`
	if _, err := read(loop, LoopLimits{}); err != errReasoningStalled {
		t.Fatal("missed final word at end of reasoning")
	}

	policy.ObserveOnly = true
	if reply, err := read(loop, LoopLimits{}); err != nil || !reply.warned || reply.stopped {
		t.Fatal("observe_only should leave the generation intact")
	}

	policy = ReasoningWatchdog{WindowWords: 1000}
	text := strings.Repeat("repeat this ", 20)
	if _, err := read(`{"choices":[{"message":{"reasoning_content":"`+text+`"}}]}`, testLoopLimits); err != errReasoningStalled {
		t.Fatal("existing precise reasoning loop did not trigger recovery")
	}

	if _, err := read(`{"choices":[{"message":{"content":"`+text+`"}}]}`, testLoopLimits); err != nil {
		t.Fatal("ordinary answer text was treated as reasoning")
	}

	settings.ReplyBytes = 16
	if _, err := read(loop, LoopLimits{}); err != errWatchStream {
		t.Fatal("oversized response must not trigger another generation")
	}
}

func TestWatchdogRecovery(t *testing.T) {
	for _, test := range []struct {
		name, api string
		stream    bool
		single    bool
		stalls    int32
		status    int
		loopFirst bool
	}{
		{"switch before replay", ChatAPI, true, false, 1, 200, false},
		{"small replacement", ChatAPI, true, false, 1, 200, false},
		{"same worker", ChatAPI, false, true, 1, 200, false},
		{"exhausted", ChatAPI, true, false, 2, 422, false},
		{"responses", ResponsesAPI, false, false, 1, 200, false},
		{"looping tool arguments", ChatAPI, true, false, 1, 200, true},
		{"response then reasoning", ChatAPI, true, false, 2, 422, true},
	} {
		t.Run(test.name, func(t *testing.T) {
			var classifications, generations, canceled atomic.Int32
			mock := httptest.NewServer(http.HandlerFunc(func(out http.ResponseWriter, req *http.Request) {
				var body map[string]json.RawMessage
				if err := json.NewDecoder(req.Body).Decode(&body); err != nil {
					t.Error(err)
					return
				}

				if strings.HasPrefix(req.URL.Path, "/classifier/") {
					classifications.Add(1)
					io.WriteString(out, `{"choices":[{"message":{"content":"{\"workload\":\"simple\"}"}}]}`)
					return
				}

				attempt := generations.Add(1)
				expected := "/first/"
				if attempt > 1 && !test.single {
					expected = "/second/"
				}

				if req.URL.Path != expected+test.api || string(body["stream"]) != "true" || strings.Contains(string(planJSON(body)), "discarded") {
					t.Errorf("invalid internal stream or retry on %s", req.URL.Path)
				}

				out.Header().Set("Content-Type", "text/event-stream")
				if attempt <= test.stalls {
					text := strings.Repeat("discarded reasoning check again. ", 3)
					if test.api == ChatAPI {
						fmt.Fprint(out, `data: {"choices":[{"delta":{"content":"discarded","tool_calls":[{"index":0,"id":"unsafe"}]}}]}`+"\n\n")
						if test.loopFirst && attempt == 1 {
							fmt.Fprintf(out, `data: {"choices":[{"delta":{"tool_calls":[{"index":0,"function":{"name":"edit","arguments":%q}}]}}]}`+"\n\n", strings.Repeat("discarded ", 24))
						} else {
							fmt.Fprintf(out, `data: {"choices":[{"delta":{"reasoning_content":%q}}]}`+"\n\n", text)
						}
					} else {
						fmt.Fprintf(out, `data: {"type":"response.reasoning_text.delta","delta":%q}`+"\n\n", text)
					}

					out.(http.Flusher).Flush()
					select {
					case <-req.Context().Done():
						canceled.Add(1)
					case <-time.After(3 * time.Second):
						t.Error("stalled generation was not canceled")
					}
					return
				}

				if test.api == ChatAPI {
					io.WriteString(out, `data: {"choices":[{"delta":{"content":"recovered"},"finish_reason":"stop"}]}`+"\n\ndata: [DONE]\n\n")
				} else {
					io.WriteString(out, `data: {"type":"response.completed","response":{"status":"completed","output":[{"type":"message","content":[{"type":"output_text","text":"recovered"}]}]}}`+"\n\n")
				}
			}))
			defer mock.Close()

			config := workloadOnlyConfig()
			config.Model("classifier").BaseURL = mock.URL + "/classifier"
			first := config.Model(DefaultName)
			first.BaseURL, first.APIs = mock.URL+"/first", []string{ChatAPI, ResponsesAPI}
			config.Watchdog = ReasoningWatchdog{Models: []string{first.Name}, WindowWords: 4}
			if !test.single {
				second := *first
				second.Name, second.BaseURL = "other", mock.URL+"/second"
				if test.name == "small replacement" {
					small := *first
					small.Name, small.BaseURL = "small", mock.URL+"/small"
					small.ContextTokens, small.MaxOutputTokens, small.TokenCounter = 128, 64, "cl100k_base"
					config.Models = append(config.Models, small)
					group := config.Pool("simple")
					group.Members = append(group.Members, Member{Model: small.Name, Settings: Settings{Priority: new(90)}})
					config.Watchdog.Models = append(config.Watchdog.Models, small.Name)
				}

				config.Models = append(config.Models, second)
				group := config.Pool("simple")
				group.Members = append(group.Members, Member{Model: second.Name, Settings: Settings{Priority: new(100)}})
				config.Watchdog.Models = append(config.Watchdog.Models, second.Name)
			}

			retryEvent := "reasoning_retry"
			reasoningStops := test.stalls
			if test.loopFirst {
				config.Rules.ResponseLoop = []decision.Rule[LoopLimits]{{Then: testLoopLimits}}
				retryEvent = "response_loop_retry"
				reasoningStops--
				if reasoningStops == 0 {
					config.Watchdog.Models = nil
				}
			}

			if err := config.Validate(); err != nil {
				t.Fatal(err)
			}

			var logs strings.Builder
			gateway := router{workers: newPool(config), options: Options{Logger: log.New(&logs, "", 0)}}
			body := map[string]any{"stream": test.stream}
			if test.api == ChatAPI {
				body["messages"] = []planTurn{textTurn("user", "test")}
			} else {
				body["input"] = "test"
			}

			out := httptest.NewRecorder()
			gateway.route(out, httptest.NewRequest(http.MethodPost, "/v1/"+test.api, strings.NewReader(string(planJSON(body)))))
			mock.Close()
			result := out.Body.String()
			if test.name == "small replacement" && !strings.Contains(logs.String(), `context_retry previous="small"`) {
				t.Fatalf("missing watchdog context retry: %s", logs.String())
			}

			if out.Code != test.status || classifications.Load() != 1 || generations.Load() != 2 || canceled.Load() != test.stalls ||
				strings.Contains(result+logs.String(), "discarded") || strings.Contains(result, "unsafe") || !strings.Contains(logs.String(), retryEvent) {
				t.Fatalf("unexpected recovery: %d %s %s", out.Code, result, logs.String())
			}

			if test.status == 200 {
				if !strings.Contains(result, "recovered") || test.stream != strings.Contains(result, "[DONE]") || (!test.stream && !json.Valid(out.Body.Bytes())) {
					t.Fatalf("incorrect reply shape: %s", result)
				}
			} else if !strings.Contains(result, `"code":"reasoning_stalled"`) || strings.Contains(result, "[DONE]") {
				t.Fatalf("incorrect terminal failure: %s", result)
			}

			var warnings, stops int64
			for _, model := range gateway.workers.stats.snapshot().Models {
				warnings += model.ReasoningWarnings
				stops += model.ReasoningStops
			}

			if warnings != int64(reasoningStops) || stops != warnings || len(gateway.workers.loopRetries) != 0 {
				t.Fatal("wrong watch metrics or specialist promotion marker")
			}
		})
	}
}

func TestWatchedReply(t *testing.T) {
	read := func(api, input string, stream bool) ([]byte, error) {
		response := &http.Response{Header: http.Header{"Content-Type": {"text/event-stream"}}, Body: io.NopCloser(iotest.OneByteReader(strings.NewReader(input)))}
		reply := watchedReply{reasoningWatch: newReasoningWatch(ReasoningWatchdog{WindowWords: 4}, 0)}
		return reply.read(response, api, stream, Runtime{}.WithDefaults())
	}

	const start = `data: {"id":"ok","choices":[{"delta":{"tool_calls":[{"index":0,"id":"call","function":{"name":"read","arguments":"{"}}]}}]}` + "\n\n"
	const end = `data: {"choices":[{"delta":{"tool_calls":[{"index":0,"function":{"arguments":"}"}}]},"finish_reason":"tool_calls"}]}` + "\n\n" +
		`data: {"choices":[],"usage":{"completion_tokens":7}}` + "\n\ndata: [DONE]\n\n"
	data, err := read(ChatAPI, start+end, false)
	if err != nil || !json.Valid(data) || !strings.Contains(string(data), `"arguments":"{}"`) || !strings.Contains(string(data), `"completion_tokens":7`) {
		t.Fatalf("tool assembly: %s %v", data, err)
	}

	if data, err := read(ChatAPI, start+end, true); err != nil || string(data) != start+end {
		t.Fatalf("failed exact SSE replay: %s %v", data, err)
	}

	if data, err := read(ChatAPI, start, true); err != errWatchStream || len(data) != 0 {
		t.Fatal("truncated tool stream escaped")
	}

	const groq = `data: {"choices":[{"delta":{"content":"answer"},"finish_reason":"stop"}],"x_groq":{"id":"private","usage":{"prompt_tokens":3,"completion_tokens":2}}}` + "\n\ndata: [DONE]\n\n"
	if data, err := read(ChatAPI, groq, false); err != nil || !strings.Contains(string(data), `"usage":{"prompt_tokens":3,"completion_tokens":2}`) || strings.Contains(string(data), "private") {
		t.Fatalf("unexpected Groq usage assembly: %s %v", data, err)
	}

	const interrupted = `data: {"choices":[{"delta":{"content":"partial"},"finish_reason":"stop"}],"x_groq":{"error":"private"}}` + "\n\ndata: [DONE]\n\n"
	if data, err := read(ChatAPI, interrupted, false); err != errWatchStream || len(data) != 0 {
		t.Fatal("assembled a partial answer from a failed Groq stream")
	}

	for _, test := range []struct{ api, event string }{
		{ChatAPI, `{"error":{"code":"insufficient_quota","message":"private"}}`},
		{ResponsesAPI, `{"type":"error","code":"insufficient_quota","message":"private"}`},
		{ResponsesAPI, `{"error":{"type":"budget_exceeded","code":"user_budget_exceeded","message":"private"}}`},
		{ResponsesAPI, `{"type":"response.failed","response":{"error":{"code":"insufficient_quota"}}}`},
	} {
		if data, err := read(test.api, "data: "+test.event+"\n\n", false); err != errInsufficientQuota || len(data) != 0 {
			t.Fatalf("%s lost streamed quota failure: %v", test.api, err)
		}
	}

	for _, test := range []struct {
		event string
		want  error
	}{
		{`{"code":"user_budget_exceeded","message":"private"}`, errInsufficientQuota},
		{`{"error":{"code":"rate_limit_exceeded","message":"private"}}`, errWatchStream},
	} {
		if data, err := read(ResponsesAPI, "event: error\ndata: "+test.event+"\n\n", false); err != test.want || len(data) != 0 {
			t.Errorf("unexpected Responses error event result: %s %v", data, err)
		}
	}

	cycle := strings.Repeat("check this before proceeding. ", 3)
	for api, input := range map[string]string{
		ChatAPI:      start + `data: {"choices":[{"delta":{"content":"<thi"}}]}` + "\n\n" + `data: {"choices":[{"delta":{"content":"nk>` + cycle + `</think>"}}]}` + "\n\n",
		ResponsesAPI: `data: {"type":"response.reasoning_summary_text.delta","delta":"` + cycle + `"}` + "\n\n",
	} {
		if data, err := read(api, input, true); err != errReasoningStalled || len(data) != 0 {
			t.Fatalf("%s failed to discard stalled reasoning: %v", api, err)
		}
	}

	const result = `{"status":"completed","output":[]}`
	if data, err := read(ResponsesAPI, `data: {"type":"response.completed","response":`+result+`}`+"\n\n", false); err != nil || string(data) != result {
		t.Fatalf("missing Responses terminal object: %s %v", data, err)
	}
}

func TestReasoningWatch(t *testing.T) {
	policy := ReasoningWatchdog{WindowWords: 6}
	first := "check the table before writing changes. "
	second := "inspect another file for alternate behavior. "
	cycle := first + second + first + second
	for _, test := range []struct {
		text string
		warn bool
		stop bool
	}{
		{cycle, true, true},
		{first + first + second + second, true, false},
		{first + second + "actually wait instead review current results. proceed with corrected plan after validation. ", false, false},
	} {
		watch := newReasoningWatch(policy, 12)
		for _, char := range test.text {
			if watch.add(string(char)) {
				break
			}
		}

		if watch.stopped != test.stop || watch.warned != test.warn {
			t.Errorf("unexpected warning=%v stop=%v score=%v for %q", watch.warned, watch.stopped, watch.peak, test.text)
		}
	}

	policy.ObserveOnly = true
	watch := newReasoningWatch(policy, 0)
	if watch.add("...  \n"+cycle) || !watch.warned || watch.stopped || watch.words != 24 {
		t.Fatal("observation must report cycling without stopping")
	}
}

func TestLoopText(t *testing.T) {
	for _, test := range []struct {
		name string
		text string
		want bool
	}{
		{"single token", strings.Repeat("G", 160), true},
		{"unicode phrase", strings.Repeat("\u518d\u8bd5 ", 60), true},
		{"long block", strings.Repeat("Line one here.\n"+strings.Repeat("Some more words in this paragraph. ", 12)+"End of paragraph.\n", 4), true},
		{"variation", "I should check the existing configuration before changing the default. I should inspect the existing configuration before changing the default. I should review the existing configuration before changing the default.", true},
		{"ordinary", "Look at the first step. Then look at the next step. Finally review your changes.", false},
		{"short", strings.Repeat("yes ", 20), false},
		{"numbered", "Run the tool using option 1 to get the first result. Run the tool using option 2 to get the first result. Run the tool using option 3 to get the first result.", false},
		{"separator", strings.Repeat("-", 256), false},
		{"spaces", strings.Repeat(" \n", 512), false},
	} {
		t.Run(test.name, func(t *testing.T) {
			var text loopText
			for _, char := range test.text {
				if text.add(string(char), testLoopLimits, true) {
					if !test.want {
						t.Fatal("unexpected loop")
					}

					return
				}
			}

			if test.want {
				t.Fatal("loop missed")
			}
		})
	}
}

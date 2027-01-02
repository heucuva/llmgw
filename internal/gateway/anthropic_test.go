package gateway

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/heucuva/llmgw/internal/apikey"
)

func TestAnthropicJSON(t *testing.T) {
	t.Setenv("TEST_CLAUDE", "fixture-key")
	server := httptest.NewServer(http.HandlerFunc(func(out http.ResponseWriter, req *http.Request) {
		var body struct {
			Model    string
			Max      int `json:"max_tokens"`
			System   []messageBlock
			Messages []nativeMessage
		}
		if req.URL.Path != "/v1/messages" || req.Header.Get("X-Api-Key") != "fixture-key" || req.Header.Get("Authorization") != "" || req.Header.Get("Anthropic-Version") != anthropicVersion {
			t.Error("incorrect Messages endpoint or credentials")
		}

		if json.NewDecoder(req.Body).Decode(&body) != nil || body.Model != "fixture" || body.Max != 27 || len(body.System) != 1 || body.System[0].Text != "system" ||
			len(body.Messages) != 1 || len(body.Messages[0].Content) != 1 || body.Messages[0].Content[0].Text != "question" {
			t.Errorf("bad native request: %+v", body)
		}

		io.WriteString(out, `{"id":"msg_test","model":"fixture","content":[{"type":"text","text":"answer"}],"stop_reason":"end_turn","usage":{"input_tokens":7,"output_tokens":2}}`)
	}))
	defer server.Close()

	worker := Endpoint{Target: Target{Model: "fixture", BaseURL: server.URL, KeyEnv: "TEST_CLAUDE", Protocol: AnthropicMessages}}
	for api, body := range map[string]string{
		ChatAPI:      `{"messages":[{"role":"system","content":"system"},{"role":"user","content":"question"}],"max_completion_tokens":27}`,
		ResponsesAPI: `{"instructions":"system","input":"question","max_output_tokens":27}`,
	} {
		response, err := worker.post(t.Context(), api, json.RawMessage(body))
		if err != nil {
			t.Fatal(err)
		}

		data, err := io.ReadAll(response.Body)
		response.Body.Close()
		if err != nil || !strings.Contains(string(data), `"answer"`) || !strings.Contains(string(data), `"total_tokens":9`) {
			t.Fatalf("%s: %s, %v", api, data, err)
		}

		worker.BaseURL = server.URL + "/v1/"
	}
}

func TestAnthropicRouting(t *testing.T) {
	var counts, generations atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(out http.ResponseWriter, req *http.Request) {
		if req.URL.Path == "/classifier/chat/completions" {
			io.WriteString(out, `{"choices":[{"message":{"content":"{\"workload\":\"simple\"}"}}]}`)
			return
		}

		var body struct {
			Max      int `json:"max_tokens"`
			Messages []nativeMessage
		}
		if err := json.NewDecoder(req.Body).Decode(&body); err != nil {
			t.Error(err)
			return
		}

		switch req.URL.Path {
		case "/v1/messages/count_tokens":
			counts.Add(1)
			if body.Max != 0 || len(body.Messages) != 1 {
				t.Errorf("bad count request: %+v", body)
			}

			io.WriteString(out, `{"input_tokens":10}`)
		case "/v1/messages":
			generations.Add(1)
			if body.Max != 24 || len(body.Messages) != 1 {
				t.Errorf("bad generation: %+v", body)
			}

			io.WriteString(out, `{"id":"msg_test","model":"fixture","content":[{"type":"text","text":"answer"}],"stop_reason":"end_turn","usage":{"input_tokens":10,"output_tokens":2}}`)
		default:
			t.Errorf("unexpected path %s", req.URL.Path)
		}
	}))
	defer server.Close()

	for _, api := range []string{ChatAPI, ResponsesAPI} {
		config := workloadOnlyConfig()
		config.Model("classifier").BaseURL = server.URL + "/classifier"
		model := config.Model(DefaultName)
		model.Target = Target{BaseURL: server.URL, Model: "fixture", Protocol: AnthropicMessages}
		model.ContextTokens, model.MaxOutputTokens, model.PlanningAPI = 8192, 24, api
		handler, err := NewWithOptions(config, Options{})
		if err != nil {
			t.Fatal(err)
		}

		body := `{"input":"question","max_output_tokens":90}`
		if api == ChatAPI {
			body = `{"messages":[{"role":"user","content":"question"}],"max_tokens":90}`
		}

		out := httptest.NewRecorder()
		handler.ServeHTTP(out, httptest.NewRequest("POST", "/v1/"+api, strings.NewReader(body)))
		handler.Close()
		if out.Code != http.StatusOK || !strings.Contains(out.Body.String(), `"answer"`) {
			t.Fatalf("%s: %d %s", api, out.Code, out.Body)
		}

		reply, err := config.WorkflowModels()[0].Query(t.Context(), "question")
		if err != nil || reply.Text != "answer" || reply.Input != 10 || reply.Output != 2 {
			t.Fatalf("workflow %s: %+v %v", api, reply, err)
		}
	}

	if counts.Load() != 4 || generations.Load() != 4 {
		t.Fatalf("counts=%d generations=%d", counts.Load(), generations.Load())
	}
}

func TestAnthropicPlanner(t *testing.T) {
	for _, api := range []string{ChatAPI, ResponsesAPI} {
		var plans, workers atomic.Int32
		handler, auth := adaptivePlannerHandler(t, api, func(out http.ResponseWriter, req *http.Request) {
			if req.Header.Get("Authorization") != "" || req.Header.Get("X-Api-Key") != "" {
				t.Error("listener credential forwarded to worker")
			}

			switch req.URL.Path {
			case "/coordinator/v1/messages":
				data, _ := io.ReadAll(req.Body)
				if api == ResponsesAPI && strings.Contains(string(data), "runSubagent") {
					t.Error("coordinator advertised a filtered client tool")
				}

				if plans.Add(1) == 1 {
					if !strings.Contains(string(data), `"name":"llmgw_delegate"`) {
						t.Error("missing native delegate schema")
					}

					io.WriteString(out, `{"id":"msg_first","stop_reason":"tool_use","content":[{"type":"thinking","thinking":"private","signature":"opaque"},{"type":"tool_use","name":"llmgw_delegate","id":"one","input":{"id":"inspect","task":"inspect","title":"Inspect","role":"research"}}]}`)
					return
				}

				if !strings.Contains(string(data), `"tool_use_id":"one"`) || !strings.Contains(string(data), `"signature":"opaque"`) {
					t.Error("missing delegate result or signed Claude continuation")
				}

				io.WriteString(out, `{"id":"msg_last","stop_reason":"end_turn","content":[{"type":"text","text":"finished"}]}`)
			case "/small/v1/messages":
				workers.Add(1)
				io.WriteString(out, `{"id":"msg_worker","stop_reason":"end_turn","content":[{"type":"text","text":"worker result"}]}`)
			default:
				t.Errorf("unexpected planner request: %s", req.URL.Path)
			}
		}, func(config *Config) {
			config.Model("coordinator").Protocol = AnthropicMessages
			config.Model(DefaultName).Protocol = AnthropicMessages
			config.Model(DefaultName).PlanningAPI = api
			if api == ResponsesAPI {
				config.Workflows = map[string]WorkflowDefinition{agentWorkflow: {
					ClientDelegation: new(true), Steps: []WorkflowStep{{Name: "plan", Type: plannerPool}},
				}}
				config.Planner.ToolSelection.Exclude = []string{"runSubagent"}
			}
		})

		out := workflowPost(handler, auth, ResponsesAPI, map[string]any{
			"input": "inspect", "tools": []map[string]string{{"type": "function", "name": "runSubagent"}},
		}, nil)
		if out.Code != http.StatusOK || !strings.Contains(out.Body.String(), "finished") || workers.Load() != 1 || plans.Load() != 2 {
			t.Fatalf("%s plans=%d workers=%d: %d %s", api, plans.Load(), workers.Load(), out.Code, out.Body)
		}
	}
}

func TestAnthropicFailures(t *testing.T) {
	for _, test := range []struct {
		name    string
		status  int
		failure string
		want    int
		marker  string
		backup  int32
	}{
		{"credit", 400, "invalid_request_error", 200, "backup", 1},
		{"rate", 429, "rate_limit_error", 429, "rate_limit_error", 0},
		{"overload", 529, "overloaded_error", 503, "overloaded_error", 0},
		{"refusal", 200, "", 200, "content_filter", 0},
		{"opening", 200, "billing_error", 200, "backup", 1},
		{"midstream", 200, "billing_error", 200, "visible", 0},
	} {
		t.Run(test.name, func(t *testing.T) {
			var backups atomic.Int32
			server := httptest.NewServer(http.HandlerFunc(func(out http.ResponseWriter, req *http.Request) {
				switch req.URL.Path {
				case "/classifier/chat/completions":
					io.WriteString(out, `{"choices":[{"message":{"content":"{\"workload\":\"standard\"}"}}]}`)
				case "/backup/responses":
					backups.Add(1)
					io.WriteString(out, `{"output_text":"backup"}`)
				case "/v1/messages":
					out.Header().Set("Request-Id", "req_test")
					out.Header().Set("Retry-After", "21")
					if test.name == "refusal" {
						io.WriteString(out, `{"id":"msg_test","stop_reason":"refusal","content":[]}`)
						return
					}

					if test.status != 200 {
						out.WriteHeader(test.status)
						io.WriteString(out, `{"type":"error","error":{"type":"`+test.failure+`","message":"private credit balance is too low"}}`)
						return
					}

					out.Header().Set("Content-Type", "text/event-stream")
					io.WriteString(out, `data: {"type":"message_start","message":{"id":"msg_test"}}`+"\n\n")
					if test.name == "midstream" {
						io.WriteString(out, `data: {"type":"content_block_start","index":0,"content_block":{"type":"text","text":"visible"}}`+"\n\n")
					}

					io.WriteString(out, `data: {"type":"error","error":{"type":"billing_error","message":"private"}}`+"\n\n")
				default:
					t.Errorf("unexpected route %s", req.URL.Path)
				}
			}))
			defer server.Close()
			config := workloadOnlyConfig()
			config.Model("classifier").BaseURL = server.URL + "/classifier"
			primary := config.Model(DefaultName)
			primary.Target = Target{Model: "fixture", BaseURL: server.URL, Protocol: AnthropicMessages}
			primary.Priority = new(1)
			backup := *primary
			backup.Name, backup.Model, backup.BaseURL, backup.Protocol, backup.Priority = "backup", "backup", server.URL+"/backup", "", new(2)
			config.Models = append(config.Models, backup)
			group := config.Pool("standard")
			group.Strategy = "priority"
			group.Members = append(group.Members, Member{Model: backup.Name})
			handler, err := NewWithOptions(config, Options{})
			if err != nil {
				t.Fatal(err)
			}

			defer handler.Close()
			out := httptest.NewRecorder()
			handler.ServeHTTP(out, httptest.NewRequest("POST", "/v1/responses", strings.NewReader(`{"input":"test","stream":true}`)))
			body := out.Body.String()
			if out.Code != test.want || strings.Contains(body, "private") || !strings.Contains(body, test.marker) || backups.Load() != test.backup {
				t.Fatalf("HTTP %d backups=%d: %s", out.Code, backups.Load(), body)
			}

			if test.want != 200 && (out.Header().Get("Retry-After") != "21" || out.Header().Get("X-Request-Id") != "req_test") {
				t.Error("missing retry hint or request identifier")
			}

			if test.name == "midstream" && (!strings.Contains(body, "event: error") || strings.Contains(body, "response.completed")) {
				t.Fatal("missing terminal stream error")
			}
		})
	}
}

func TestAnthropicParallelTools(t *testing.T) {
	worker := Endpoint{Vision: true}
	for api, body := range map[string]string{
		ChatAPI: `{"messages":[{"role":"user","content":[{"type":"file","file":{"file_data":"data:application/pdf;base64,JVBERg=="}}]},
			{"role":"assistant","tool_calls":[{"id":"one","type":"function","function":{"name":"read","arguments":"{}"}},{"id":"two","type":"function","function":{"name":"read","arguments":"{}"}}]},
			{"role":"tool","tool_call_id":"two","content":"failed","is_error":true},{"role":"tool","tool_call_id":"one","content":"ok"}],
			"tools":[{"type":"function","function":{"name":"read"}}],"tool_choice":{"type":"function","function":{"name":"read"}},"parallel_tool_calls":false}`,
		ResponsesAPI: `{"input":[{"role":"user","content":[{"type":"input_file","file_data":"data:application/pdf;base64,JVBERg=="}]},
			{"type":"function_call","name":"read","call_id":"one","arguments":"{}"},{"type":"function_call","name":"read","call_id":"two","arguments":"{}"},
			{"type":"function_call_output","call_id":"two","output":"failed","is_error":true},{"type":"function_call_output","call_id":"one","output":"ok"}],
			"tools":[{"type":"function","name":"read"}],"tool_choice":{"type":"function","name":"read"},"parallel_tool_calls":false}`,
	} {
		data, err := worker.messagesPayload(api, []byte(body))
		var request struct {
			Messages []nativeMessage
			Choice   struct {
				Type, Name string
				Disable    bool `json:"disable_parallel_tool_use"`
			} `json:"tool_choice"`
		}
		if err != nil || json.Unmarshal(data, &request) != nil || len(request.Messages) != 3 || request.Choice.Type != "tool" || !request.Choice.Disable || request.Choice.Name != "read" {
			t.Fatalf("%s: %s, %v", api, data, err)
		}

		results := request.Messages[2].Content
		if request.Messages[0].Content[0].Type != "document" || len(results) != 2 || results[0].ToolID != "two" || !results[0].IsError || results[1].ToolID != "one" {
			t.Fatalf("incorrect block ordering: %s", data)
		}

		if _, err := worker.messagesPayload(api, []byte(strings.ReplaceAll(body, `"two"`, `"one"`))); err != errMessagesInput {
			t.Error("accepted duplicate tool IDs")
		}
	}
}

func TestAnthropicReplay(t *testing.T) {
	worker := Endpoint{Target: Target{Protocol: AnthropicMessages, Model: "fixture", Anthropic: &AnthropicOptions{AdaptiveThinking: true}}, messagesCache: &messagesReplay{}}
	ctx := context.WithValue(t.Context(), identityKey{}, apikey.Entry{ID: "owner"})
	worker.messagesTurn = worker.newMessagesTurn(ctx, "first")
	data, err := worker.messagesPayload(ResponsesAPI, []byte(`{"input":"question","reasoning":{"effort":"high"}}`))
	if err != nil || !strings.Contains(string(data), `"type":"adaptive"`) || !strings.Contains(string(data), `"effort":"high"`) {
		t.Fatal("missing adaptive thinking or effort")
	}

	const reply = `{"id":"msg_test","stop_reason":"tool_use","content":[{"type":"thinking","thinking":"private","signature":"opaque"},{"type":"redacted_thinking","data":"protected"},{"type":"tool_use","name":"read","id":"one","input":{}}]}`
	response, err := worker.messagesResponse(ResponsesAPI, &http.Response{Body: io.NopCloser(strings.NewReader(reply)), Header: make(http.Header)})
	if err != nil {
		t.Fatal(err)
	}

	client, _ := io.ReadAll(response.Body)
	response.Body.Close()
	if strings.Contains(string(client), "opaque") || strings.Contains(string(client), "private") || strings.Contains(string(client), "protected") {
		t.Fatal("private blocks escaped into client response")
	}

	for _, test := range []struct{ owner, account, prompt string }{
		{"owner", "first", "question"}, {"other", "first", "question"}, {"owner", "second", "question"}, {"owner", "first", "changed"},
	} {
		ctx := context.WithValue(t.Context(), identityKey{}, apikey.Entry{ID: test.owner})
		worker.messagesTurn = worker.newMessagesTurn(ctx, test.account)
		input := `{"input":[{"role":"user","content":"` + test.prompt + `"},{"type":"function_call","call_id":"one","name":"read","arguments":"{}"},{"type":"function_call_output","call_id":"one","output":"done"}]}`
		request, err := worker.messagesPayload(ResponsesAPI, []byte(input))
		want := test.owner == "owner" && test.account == "first" && test.prompt == "question"
		if err != nil || strings.Contains(string(request), "opaque") != want || strings.Contains(string(request), "protected") != want {
			t.Errorf("incorrect private block replay for %+v: %v", test, err)
		}
	}
}

func TestAnthropicOptions(t *testing.T) {
	worker := Endpoint{Target: Target{Protocol: AnthropicMessages, Anthropic: &AnthropicOptions{DefaultOutput: 17, CacheTTL: "1h", ServiceTier: "standard_only"}}}
	for api, input := range map[string]string{
		ChatAPI:      `{"messages":[{"role":"user","content":"question"}],"stop":"END","response_format":{"type":"json_schema","json_schema":{"schema":{"type":"object"}}}}`,
		ResponsesAPI: `{"input":"question","stop":["END"],"text":{"format":{"type":"json_schema","schema":{"type":"object"}}}}`,
	} {
		data, err := worker.messagesPayload(api, []byte(input))
		var request struct {
			Max    int                  `json:"max_tokens"`
			Stops  []string             `json:"stop_sequences"`
			Tier   string               `json:"service_tier"`
			Cache  struct{ TTL string } `json:"cache_control"`
			Output struct {
				Format struct{ Schema struct{ Type string } }
			} `json:"output_config"`
		}
		if err != nil || json.Unmarshal(data, &request) != nil || request.Max != 17 || request.Tier != "standard_only" || request.Cache.TTL != "1h" ||
			len(request.Stops) != 1 || request.Stops[0] != "END" || request.Output.Format.Schema.Type != "object" {
			t.Fatalf("%s: %s, %v", api, data, err)
		}
	}

	worker.Anthropic.DisableSampling = true
	for _, field := range []string{`"temperature":0.5`, `"n":2`, `"store":true`, `"text":{"format":{"type":"json_object"}}`, `"logit_bias":{}`} {
		if _, err := worker.messagesPayload(ResponsesAPI, []byte(`{"input":"test",`+field+`}`)); err != errMessagesInput {
			t.Errorf("did not reject %s", field)
		}
	}

	needs := requirements{messages: messagesNeeds(map[string]json.RawMessage{"temperature": planJSON(0.5)})}
	if worker.supports(needs) || !(Endpoint{}).supports(needs) {
		t.Fatal("incorrect eligibility for disabled sampling")
	}
}

func TestAnthropicPricing(t *testing.T) {
	var native messagesUsage
	if err := json.Unmarshal([]byte(`{"input_tokens":100,"cache_read_input_tokens":40,"cache_creation_input_tokens":15,"cache_creation":{"ephemeral_5m_input_tokens":10,"ephemeral_1h_input_tokens":5}}`), &native); err != nil {
		t.Fatal(err)
	}

	for _, api := range []string{ChatAPI, ResponsesAPI} {
		var usage tokenUsage
		if err := json.Unmarshal(planJSON(native.translated(api)), &usage); err != nil {
			t.Fatal(err)
		}

		rates := TokenRates{Input: new(1.0), CachedInput: new(2.0), CacheWrite5m: new(3.0), CacheWrite1h: new(4.0)}
		ledger := costLedger{rates: map[string]modelRateCard{"fixture": {standard: rates}}, models: make(map[string]*ModelCost)}
		ledger.record("fixture", &usage, &Minute{})
		cost := ledger.models["fixture"]
		if cost.Tokens != 155 || len(cost.Lines) != 4 || cost.UnpricedTokens != 0 || cost.Estimated < 0.000229999 || cost.Estimated > 0.000230001 {
			t.Fatalf("%s: %+v", api, cost)
		}

		if api == ChatAPI {
			usage.PromptDetails.CacheWriteTokens++
		} else {
			usage.InputDetails.CacheWriteTokens++
		}

		if _, ok := usage.billableTokens(); ok {
			t.Fatal("accepted inconsistent write totals")
		}
	}
}

func TestAnthropicCancel(t *testing.T) {
	for _, api := range []string{ChatAPI, ResponsesAPI} {
		t.Run(api, func(t *testing.T) {
			closed := make(chan struct{})
			server := httptest.NewServer(http.HandlerFunc(func(out http.ResponseWriter, req *http.Request) {
				out.Header().Set("Content-Type", "text/event-stream")
				io.WriteString(out, `data: {"type":"message_start","message":{"id":"msg_test"}}`+"\n\n")
				io.WriteString(out, `data: {"type":"content_block_start","index":0,"content_block":{"type":"text","text":"first"}}`+"\n\n")
				http.NewResponseController(out).Flush()
				<-req.Context().Done()
				close(closed)
			}))
			defer server.Close()
			ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
			defer cancel()
			worker := Endpoint{Target: Target{Protocol: AnthropicMessages, BaseURL: server.URL, Model: "test"}}
			body := `{"stream":true,"input":"question"}`
			if api == ChatAPI {
				body = `{"stream":true,"messages":[{"role":"user","content":"question"}]}`
			}

			response, err := worker.post(ctx, api, json.RawMessage(body))
			if err != nil {
				t.Fatal(err)
			}

			var text strings.Builder
			buffer := make([]byte, 1024)
			for !strings.Contains(text.String(), `"first"`) {
				count, err := response.Body.Read(buffer)
				if err != nil {
					response.Body.Close()
					t.Fatalf("stream ended before first fragment: %v", err)
				}

				text.Write(buffer[:count])
			}

			response.Body.Close()
			select {
			case <-closed:
			case <-ctx.Done():
				t.Fatal("closing the translated stream did not cancel upstream")
			}
		})
	}
}

func TestAnthropicStream(t *testing.T) {
	const events = `data: {"type":"message_start","message":{"id":"msg_test","usage":{"input_tokens":100,"cache_read_input_tokens":40,"cache_creation_input_tokens":15,"cache_creation":{"ephemeral_5m_input_tokens":10,"ephemeral_1h_input_tokens":5},"output_tokens":1}}}

data: {"type":"ping"}

data: {"type":"content_block_start","index":0,"content_block":{"type":"thinking"}}

data: {"type":"content_block_delta","index":0,"delta":{"type":"thinking_delta","thinking":"private"}}

data: {"type":"content_block_stop","index":0}

data: {"type":"content_block_start","index":1,"content_block":{"type":"text","text":""}}

data: {"type":"content_block_delta","index":1,"delta":{"type":"text_delta","text":"visible"}}

data: {"type":"content_block_stop","index":1}

data: {"type":"content_block_start","index":2,"content_block":{"type":"tool_use","id":"tool_1","name":"read","input":{}}}

data: {"type":"content_block_delta","index":2,"delta":{"type":"input_json_delta","partial_json":"{\"path\":"}}

data: {"type":"content_block_delta","index":2,"delta":{"type":"input_json_delta","partial_json":"\"file\"}"}}

data: {"type":"content_block_stop","index":2}

data: {"type":"message_delta","delta":{},"usage":{"output_tokens":6}}

data: {"type":"message_delta","delta":{"stop_reason":"tool_use"},"usage":{"output_tokens":9}}

data: {"type":"message_stop"}

`
	worker := Endpoint{}
	for _, api := range []string{ChatAPI, ResponsesAPI} {
		for _, complete := range []bool{true, false} {
			data := events
			if !complete {
				data, _, _ = strings.Cut(events, `data: {"type":"message_stop"}`)
			}

			response := &http.Response{Body: io.NopCloser(strings.NewReader(data)), Header: make(http.Header)}
			worker.messagesStream(api, response)
			out, err := io.ReadAll(response.Body)
			response.Body.Close()
			result := string(out)
			if err != nil || strings.Contains(result, "private") || !strings.Contains(result, "visible") || !strings.Contains(result, "tool_1") || !strings.Contains(result, `\"path\"`) {
				t.Fatalf("%s: %s, %v", api, result, err)
			}

			terminal := "[DONE]"
			if api == ResponsesAPI {
				terminal = "response.completed"
			}

			if strings.Contains(result, terminal) != complete || strings.Contains(result, `"total_tokens":164`) != complete || strings.Contains(result, "upstream_error") == complete {
				t.Fatalf("bad terminal: %s", result)
			}

			if complete {
				activity := requestLog{status: http.StatusOK}
				if err := activity.relay(io.Discard, strings.NewReader(result), true); err != nil {
					t.Fatal(err)
				}

				want := costTokens{input: 100, cached: 40, writes5m: 10, writes1h: 5, output: 9}
				if got, ok := activity.usage.billableTokens(); !ok || got != want {
					t.Fatalf("%s: incorrect streamed costs %+v", api, got)
				}
			}
		}
	}
}

func TestAnthropicDiscovery(t *testing.T) {
	t.Setenv("TEST_CATALOG", "fixture-key")
	var calls atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(out http.ResponseWriter, req *http.Request) {
		calls.Add(1)
		if req.URL.Path != "/v1/models" || req.Method != http.MethodGet || req.Header.Get("X-Api-Key") != "fixture-key" || req.Header.Get("Anthropic-Version") != anthropicVersion {
			t.Error("unexpected discovery request")
		}

		switch req.URL.Query().Get("after_id") {
		case "":
			io.WriteString(out, `{"data":[{"id":"first","display_name":"First"}],"has_more":true,"last_id":"first"}`)
		case "first":
			io.WriteString(out, `{"data":[{"id":"second","max_input_tokens":1234,"max_tokens":42}]}`)
		default:
			t.Error("unexpected cursor")
		}
	}))
	defer server.Close()
	config := workloadOnlyConfig()
	model := config.Model(DefaultName)
	model.Remote = true
	model.Target = Target{Model: "fixture", Protocol: AnthropicMessages, BaseURL: server.URL + "/v1/", KeyEnv: "TEST_CATALOG"}
	config.AllowRemote = false
	if _, err := config.DiscoverModels(t.Context(), DefaultName); err == nil || calls.Load() != 0 || len(config.WorkflowModels()) != 0 {
		t.Fatal("remote model available without remote permission")
	}

	config.AllowRemote = true
	models, err := config.DiscoverModels(t.Context(), DefaultName)
	if err != nil || len(models) != 2 || models[0].Name != "First" || models[1].MaxInput != 1234 || models[1].MaxOutput != 42 || calls.Load() != 2 {
		t.Fatalf("catalog %+v, %v", models, err)
	}
}

func TestProviderAccountDiscovery(t *testing.T) {
	var calls atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(out http.ResponseWriter, req *http.Request) {
		if req.URL.Path != "/openai/v1/models" || req.Header.Get("Authorization") != "Bearer fixture-key" || req.Header.Get("X-Api-Key") != "" || req.Header.Get("Anthropic-Version") != "" {
			t.Error("unexpected OpenAI discovery request")
		}

		switch calls.Add(1) {
		case 1:
			io.WriteString(out, `{"object":"list","data":[{"id":"fixture","account":"untrusted","protocol":"untrusted"}]}`)
		case 2:
			io.WriteString(out, `{"data":[{"id":"duplicate"},{"id":"duplicate"}]}`)
		default:
			io.WriteString(out, `{"data":[],"has_more":true}`)
		}
	}))
	defer server.Close()
	config := workloadOnlyConfig()
	account := ProviderAccount{BaseURL: server.URL + "/openai/v1", KeyEnv: "TEST_DISCOVERY"}
	config.ProviderAccounts = map[string]ProviderAccount{"approved": account}
	config.DefaultProviderAccount = "approved"
	config.Model(DefaultName).Target = Target{BaseURL: account.BaseURL, Model: "test", Account: "approved"}
	t.Setenv(account.KeyEnv, "fixture-key")
	models, err := config.DiscoverModels(t.Context(), DefaultName)
	if err != nil || len(models) != 1 || models[0].ID != "fixture" || models[0].Account != "approved" || models[0].Protocol != "" {
		t.Fatalf("unexpected catalog: %v", err)
	}

	for range 2 {
		if _, err := config.DiscoverModels(t.Context(), DefaultName); err == nil {
			t.Fatal("accepted an incomplete or duplicate provider catalog")
		}
	}

	account.ExpiresAt = new(time.Unix(1, 0))
	config.ProviderAccounts["approved"] = account
	if _, err := config.DiscoverModels(t.Context(), DefaultName); err == nil || calls.Load() != 3 {
		t.Fatal("attempted discovery with expired credentials")
	}
}

func TestProviderAccountHTTP(t *testing.T) {
	for _, protocol := range []string{"", AnthropicMessages, GeminiGenerateContent} {
		t.Run("wire-"+protocol, func(t *testing.T) {
			var primaryCalls, backupCalls, privateCalls atomic.Int32
			server := httptest.NewServer(http.HandlerFunc(func(out http.ResponseWriter, req *http.Request) {
				var body struct{ Model string }
				if err := json.NewDecoder(req.Body).Decode(&body); err != nil {
					t.Error(err)
					return
				}

				if body.Model == "classifier" {
					if req.Header.Get("X-Api-Key") != "" || req.Header.Get("Authorization") != "" || req.Header.Get("X-Goog-Api-Key") != "" {
						t.Error("classifier received a credential")
					}

					io.WriteString(out, `{"choices":[{"message":{"content":"{\"workload\":\"standard\"}"}}]}`)
					return
				}

				if protocol == GeminiGenerateContent {
					body.Model = strings.TrimSuffix(strings.TrimPrefix(req.URL.Path, "/v1beta/models/"), ":generateContent")
				}

				key := "fixture-" + body.Model
				if protocol == GeminiGenerateContent {
					if req.Header.Get("X-Goog-Api-Key") != key || req.Header.Get("Authorization") != "" || req.Header.Get("X-Api-Key") != "" {
						t.Error("incorrect Gemini credentials")
					}
				} else if protocol == AnthropicMessages {
					if req.Header.Get("X-Api-Key") != key || req.Header.Get("Authorization") != "" {
						t.Error("incorrect native provider credentials")
					}
				} else if req.Header.Get("Authorization") != "Bearer "+key || req.Header.Get("X-Api-Key") != "" {
					t.Error("incorrect Chat provider credentials")
				}

				switch body.Model {
				case "shared":
					primaryCalls.Add(1)
					if protocol == GeminiGenerateContent {
						out.WriteHeader(http.StatusTooManyRequests)
						io.WriteString(out, `{"error":{"status":"RESOURCE_EXHAUSTED","details":[{"reason":"CREDITS_EXHAUSTED"}]}}`)
						return
					}

					out.WriteHeader(http.StatusPaymentRequired)
					return
				case "backup":
					backupCalls.Add(1)
				case "private":
					privateCalls.Add(1)
				default:
					t.Error("unassigned provider was contacted")
				}

				if protocol == GeminiGenerateContent {
					io.WriteString(out, `{"candidates":[{"content":{"parts":[{"text":"done"}]},"finishReason":"STOP"}],"usageMetadata":{"promptTokenCount":5,"candidatesTokenCount":2}}`)
					return
				}

				if protocol == AnthropicMessages {
					io.WriteString(out, `{"id":"msg_fixture","content":[{"type":"text","text":"done"}],"stop_reason":"end_turn","usage":{"input_tokens":5,"output_tokens":2}}`)
					return
				}

				io.WriteString(out, `{"choices":[{"message":{"role":"assistant","content":"done"},"finish_reason":"stop"}],"usage":{"prompt_tokens":5,"completion_tokens":2}}`)
			}))
			defer server.Close()
			config := workloadOnlyConfig()
			config.ProviderAccounts = make(map[string]ProviderAccount)
			config.Costs = CostPolicy{Enabled: true, UseCatalog: new(false), PerMillion: map[string]TokenRates{
				"backup": {Input: new(1.0), Output: new(2.0)},
			}}
			config.DefaultProviderAccount = "shared"
			config.UserProviderAccounts = map[string]string{"alice": "private"}
			config.Model("classifier").Target = Target{BaseURL: server.URL + "/v1", Model: "classifier"}
			group := config.Pool(string(Standard))
			for _, name := range []string{"shared", "backup", "private", "unassigned"} {
				account := ProviderAccount{BaseURL: server.URL + "/v1", Protocol: protocol, KeyEnv: "TEST_" + name}
				if protocol == GeminiGenerateContent {
					account.BaseURL = server.URL + "/v1beta"
				}

				if name == "private" {
					account.Owner = "alice"
				} else if name != "unassigned" {
					account.Organization, account.Region, account.FallbackGroup = "team", "west", "approved"
				}

				t.Setenv(account.KeyEnv, "fixture-"+name)
				config.ProviderAccounts[name] = account
				model := *config.Model(DefaultName)
				model.Target = Target{BaseURL: account.BaseURL, Protocol: protocol, Model: name, Account: name}
				if name == "shared" {
					*config.Model(DefaultName) = model
					continue
				}

				model.Name = name
				config.Models = append(config.Models, model)
				group.Members = append(group.Members, Member{Model: name})
			}

			keys := testVault(t, &config)
			handler, err := NewWithOptions(config, Options{Keys: keys})
			if err != nil {
				t.Fatal(err)
			}

			defer handler.Close()
			for _, username := range []string{"bob", "alice"} {
				token, err := keys.IssueFor(username, "test", 0, false)
				if err != nil {
					t.Fatal(err)
				}

				body := `{"model":"llmgw","user":"alice","messages":[{"role":"user","content":"test"}]}`
				req := httptest.NewRequest(http.MethodPost, "/v1/"+ChatAPI, strings.NewReader(body))
				req.Header.Set("Authorization", "Bearer "+string(token))
				req.Header.Set("X-LLMGW-Provider-Account", "unassigned")
				out := httptest.NewRecorder()
				handler.ServeHTTP(out, req)
				if out.Code != http.StatusOK || !strings.Contains(out.Body.String(), "done") || strings.Contains(out.Body.String(), "fixture-") {
					t.Fatalf("unexpected response for %s: HTTP %d",
						username,
						out.Code)
				}
			}

			if primaryCalls.Load() != 1 || backupCalls.Load() != 1 || privateCalls.Load() != 1 {
				t.Fatal("incorrect paid account selection or retry")
			}

			status := handler.Status()
			if status.ProviderAccounts["shared"].QuotaUntil.IsZero() || status.ProviderAccounts["private"].State != "ready" || status.Costs == nil ||
				status.Costs.Accounts["backup"].Tokens != 7 || status.Costs.Accounts["backup"].Estimated <= 0 || status.Costs.Accounts["private"].UnpricedTokens != 7 {
				t.Fatal("incorrect administrative quota or billing totals")
			}

			out := httptest.NewRecorder()
			handler.serveStatus(out, httptest.NewRequest(http.MethodGet, "/v1/status", nil))
			if strings.Contains(out.Body.String(), `"accounts":`) || strings.Contains(out.Body.String(), `"provider_accounts":`) {
				t.Fatal("private account details leaked into listener status")
			}
		})
	}
}

func TestProviderAccountSelection(t *testing.T) {
	config := workloadOnlyConfig()
	testVault(t, &config)
	model := config.Model(DefaultName)
	model.Account = "shared"
	shared := ProviderAccount{BaseURL: model.BaseURL, KeyEnv: "TEST_SHARED", Region: "west", Organization: "team", FallbackGroup: "work"}
	backup, own := shared, shared
	backup.KeyEnv = "TEST_BACKUP"
	own.Owner, own.KeyEnv, own.FallbackGroup = "alice", "TEST_ALICE", ""
	config.ProviderAccounts = map[string]ProviderAccount{"shared": shared, "backup": backup, "personal": own}
	config.DefaultProviderAccount = "shared"
	config.UserProviderAccounts = map[string]string{"alice": "personal"}
	for _, name := range []string{"backup", "personal", "shared"} {
		other := *config.Model(DefaultName)
		other.Name, other.Account = name, name
		config.Models = append(config.Models, other)
		group := config.Pool(string(Standard))
		group.Members = append(group.Members, Member{Model: name})
	}

	if err := config.Validate(); err != nil {
		t.Fatal(err)
	}

	t.Setenv(shared.KeyEnv, "first")
	t.Setenv(backup.KeyEnv, "second")
	t.Setenv(own.KeyEnv, "private")
	workers := newPool(config)
	for _, model := range workers.workflowModels() {
		if model.Name == "personal" {
			t.Fatal("private account exposed in administrative workflow choices")
		}
	}

	check := func(username, account, secret string) {
		t.Helper()
		worker, release, err := workers.acquire(Standard, ChatAPI, requirements{username: username})
		if err != nil {
			t.Fatal(err)
		}

		defer release()
		ctx := context.WithValue(t.Context(), identityKey{}, apikey.Entry{ID: "test", Username: username})
		key, err := worker.providerKey(ctx)
		if err != nil || worker.Account != account || key != secret {
			t.Fatalf("wrong account selection for %q", username)
		}

		if username == "alice" {
			if _, err := worker.providerKey(t.Context()); err == nil {
				t.Fatal("private account accessible without verified username")
			}
		}
	}
	check("bob", "shared", "first")
	check("alice", "personal", "private")
	workers.coolQuota(DefaultName)
	check("bob", "backup", "second")
	check("alice", "personal", "private")
	workers.coolQuota("personal")
	if _, _, err := workers.acquire(Standard, ChatAPI, requirements{username: "alice"}); err == nil {
		t.Fatal("private account silently crossed over to the shared account")
	}

	shared.ExpiresAt = new(time.Unix(1, 0))
	config.ProviderAccounts["shared"] = shared
	workers = newPool(config)
	check("bob", "backup", "second")
	own.Disabled = true
	config.ProviderAccounts["personal"] = own
	workers = newPool(config)
	if _, _, err := workers.acquire(Standard, ChatAPI, requirements{username: "alice"}); err == nil {
		t.Fatal("disabled private account crossed over to the shared account")
	}
}

func TestProviderAccountProfile(t *testing.T) {
	config := workloadOnlyConfig()
	config.AllowRemote = true
	account := ProviderAccount{BaseURL: "https://example.invalid/v1", KeyEnv: "TEST_PROVIDER_KEY", Protocol: AnthropicMessages, Organization: "team", Region: "test", FallbackGroup: "billing"}
	config.ProviderAccounts = map[string]ProviderAccount{"primary": account}
	config.DefaultProviderAccount = "primary"
	model := config.Model(DefaultName)
	model.Target = Target{BaseURL: account.BaseURL, Model: "fixture", Protocol: account.Protocol, Account: "primary"}
	model.Remote = true
	t.Setenv(account.KeyEnv, "")
	for _, extension := range []string{".json", ".yaml"} {
		for _, explicit := range []bool{false, true} {
			config.ExplicitDefaults = explicit
			path := filepath.Join(t.TempDir(), "accounts"+extension)
			if err := config.Save(path); err != nil {
				t.Fatal(err)
			}

			loaded, err := Load(path)
			if err != nil || loaded.DefaultProviderAccount != "primary" || loaded.ProviderAccounts["primary"] != account || loaded.Model(DefaultName).Account != "primary" {
				t.Fatalf("account profile failed to round trip: %v", err)
			}
		}
	}

	for _, change := range []func(*ProviderAccount){
		func(other *ProviderAccount) { other.Region = "elsewhere" },
		func(other *ProviderAccount) { other.Organization = "different" },
		func(other *ProviderAccount) { other.Protocol = "" },
		func(other *ProviderAccount) { other.Owner = "alice" },
		func(other *ProviderAccount) { other.KeyEnv = "not-a-reference" },
	} {
		other := account
		change(&other)
		config.ProviderAccounts["backup"] = other
		if config.Validate() == nil {
			t.Fatal("accepted invalid account or fallback group")
		}
	}

	delete(config.ProviderAccounts, "backup")
	model.BaseURL = "https://other.invalid/v1"
	if config.Validate() == nil {
		t.Fatal("accepted an account for the wrong destination")
	}
}

func TestAnthropicProfile(t *testing.T) {
	config := workloadOnlyConfig()
	config.ExplicitDefaults = true
	model := config.Model(DefaultName)
	model.Protocol = AnthropicMessages
	for _, extension := range []string{".json", ".yaml"} {
		path := filepath.Join(t.TempDir(), "profile"+extension)
		for _, options := range []*AnthropicOptions{nil, {DefaultOutput: 123, CacheTTL: "5m", AdaptiveThinking: true}} {
			model.Anthropic = options
			if err := config.Save(path); err != nil {
				t.Fatal(err)
			}

			loaded, err := Load(path)
			if err != nil {
				t.Fatal(err)
			}

			worker := loaded.Model(DefaultName)
			data, err := os.ReadFile(path)
			if err != nil || !strings.Contains(string(data), "default_output_tokens") {
				t.Fatalf("missing explicit %s output setting: %v", extension, err)
			}

			if worker.Protocol != AnthropicMessages || worker.Anthropic.withDefaults() != options.withDefaults() {
				t.Fatalf("%s: protocol %q, got %+v, want %+v", extension, worker.Protocol, worker.Anthropic, options)
			}
		}
	}

	model.Anthropic = &AnthropicOptions{CacheTTL: "12h"}
	if _, err := NewWithOptions(config, Options{}); err == nil {
		t.Fatal("accepted nonnative cache duration")
	}
}

func TestAnthropicProtocol(t *testing.T) {
	config := workloadOnlyConfig()
	worker := config.Model(DefaultName)
	worker.Protocol = AnthropicMessages
	if _, err := NewWithOptions(config, Options{}); err != nil {
		t.Fatal(err)
	}

	worker.Protocol = "unknown"
	if _, err := NewWithOptions(config, Options{}); err == nil {
		t.Fatal("unknown protocol accepted")
	}

	worker.Protocol = ""
	config.Model("classifier").Protocol = AnthropicMessages
	if _, err := NewWithOptions(config, Options{}); err == nil {
		t.Fatal("classifier accepted generation protocol")
	}
}

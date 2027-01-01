package gateway

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/heucuva/llmgw/internal/apikey"
)

func TestGeminiStream(t *testing.T) {
	const first = `data: {"responseId":"result","candidates":[{"content":{"parts":[{"thought":true,"text":"private"},{"text":"first"}]}}],"usageMetadata":{"promptTokenCount":8,"candidatesTokenCount":1}}` + "\n\n"
	const last = `data: {"responseId":"result","candidates":[{"content":{"parts":[{"text":"second"},{"functionCall":{"name":"read","args":{"value":2}},"thoughtSignature":"secret"}]},"finishReason":"STOP"}],"usageMetadata":{"promptTokenCount":8,"candidatesTokenCount":5,"totalTokenCount":13}}` + "\n\n"
	for api, body := range map[string]string{
		ChatAPI:      `{"stream":true,"messages":[{"role":"user","content":"question"}],"tools":[{"type":"function","function":{"name":"read"}}]}`,
		ResponsesAPI: `{"stream":true,"input":"question","tools":[{"type":"function","name":"read"}]}`,
	} {
		for _, mode := range []string{"complete", "cancel", "truncated", "malformed", "error", "oversized"} {
			t.Run(api+"/"+mode, func(t *testing.T) {
				closed := make(chan struct{})
				server := httptest.NewServer(http.HandlerFunc(func(out http.ResponseWriter, req *http.Request) {
					if req.URL.Path != "/v1beta/models/fixture:streamGenerateContent" || req.URL.RawQuery != "alt=sse" {
						t.Error("incorrect Gemini SSE endpoint")
					}

					io.Copy(io.Discard, req.Body)
					out.Header().Set("Content-Type", "text/event-stream; charset=utf-8")
					io.WriteString(out, first)
					http.NewResponseController(out).Flush()
					switch mode {
					case "complete":
						io.WriteString(out, last)
					case "cancel":
						<-req.Context().Done()
						close(closed)
					case "malformed":
						io.WriteString(out, "data: {\n\n")
					case "oversized":
						io.WriteString(out, strings.Replace(last, "second", strings.Repeat("x", 8192), 1))
					case "error":
						io.WriteString(out, `data: {"error":{"code":429,"message":"secret"}}`+"\n\n")
					}
				}))
				defer server.Close()
				ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
				defer cancel()
				worker := Endpoint{Target: Target{Protocol: GeminiGenerateContent, BaseURL: server.URL, Model: "fixture"}, messagesCache: new(messagesReplay)}
				if mode == "oversized" {
					worker.runtime = new(Runtime{}.WithDefaults())
					worker.runtime.EventBytes = 1024
				}

				response, err := worker.post(ctx, api, json.RawMessage(body))
				if err != nil {
					t.Fatal(err)
				}

				defer response.Body.Close()
				if mode == "cancel" {
					var text strings.Builder
					buffer := make([]byte, 1024)
					for !strings.Contains(text.String(), `"first"`) {
						count, err := response.Body.Read(buffer)
						if err != nil {
							t.Fatal("did not stream first text before EOF")
						}

						text.Write(buffer[:count])
					}

					response.Body.Close()
					select {
					case <-closed:
					case <-ctx.Done():
						t.Fatal("upstream not canceled")
					}

					return
				}

				data, err := io.ReadAll(response.Body)
				text := string(data)
				terminal := "data: [DONE]"
				if api == ResponsesAPI {
					terminal = "event: response.completed"
				}

				if err != nil || strings.Contains(text, "private") || strings.Contains(text, "secret") || !strings.Contains(text, `"first"`) || strings.Contains(text, terminal) != (mode == "complete") {
					t.Fatal("incorrect stream privacy or termination")
				}

				if mode == "complete" {
					if !strings.Contains(text, `"second"`) || !strings.Contains(text, `"name":"read"`) || strings.Count(text, `"total_tokens":13`) != 1 || len(worker.messagesCache.entries) != 1 {
						t.Fatalf("wrong stream output: %s", text)
					}
				} else if !strings.Contains(text, `"error"`) || mode == "error" && !strings.Contains(text, "rate_limit_error") {
					t.Fatalf("missing stream failure: %s", text)
				}
			})
		}
	}
}

func TestGeminiTools(t *testing.T) {
	const initial = `{"input":"question","tools":[{"type":"function","name":"read","parameters":{"type":"object"}}],"tool_choice":{"type":"function","name":"read"}}`
	const continuation = `{"messages":[{"role":"user","content":"question"},{"role":"assistant","tool_calls":[{"id":"one","type":"function","function":{"name":"read","arguments":"{}"}},{"id":"two","type":"function","function":{"name":"read","arguments":"{}"}}]},{"role":"tool","tool_call_id":"two","content":"later","is_error":true},{"role":"tool","tool_call_id":"one","content":"first"}]}`
	server := httptest.NewServer(http.HandlerFunc(func(out http.ResponseWriter, req *http.Request) {
		data, _ := io.ReadAll(req.Body)
		if !strings.Contains(string(data), `"allowedFunctionNames":["read"]`) || !strings.Contains(string(data), `"parametersJsonSchema":{"type":"object"}`) || !strings.Contains(string(data), `"mode":"ANY"`) {
			t.Errorf("bad Gemini declarations: %s", data)
		}

		io.WriteString(out, `{"candidates":[{"content":{"parts":[{"thoughtSignature":"opaque","functionCall":{"id":"one","name":"read","args":{}}},{"functionCall":{"id":"two","name":"read"}}]},"finishReason":"STOP"}]}`)
	}))
	defer server.Close()
	worker := Endpoint{Target: Target{Model: "fixture", BaseURL: server.URL, Protocol: GeminiGenerateContent, KeyEnv: "TEST_GEMINI"}, messagesCache: new(messagesReplay)}
	t.Setenv(worker.KeyEnv, "key")
	ctx := context.WithValue(t.Context(), identityKey{}, apikey.Entry{ID: "owner"})
	response, err := worker.post(ctx, ResponsesAPI, json.RawMessage(initial))
	if err != nil {
		t.Fatal(err)
	}

	data, _ := io.ReadAll(response.Body)
	response.Body.Close()
	if strings.Contains(string(data), "opaque") || strings.Count(string(data), `"type":"function_call"`) != 2 {
		t.Fatal("incorrect tool output or visible thought signature")
	}

	for _, test := range []struct{ owner, key, prompt string }{
		{"owner", "key", "question"}, {"another", "key", "question"}, {"owner", "changed", "question"}, {"owner", "key", "different"},
	} {
		ctx := context.WithValue(t.Context(), identityKey{}, apikey.Entry{ID: test.owner})
		worker.messagesTurn = worker.newMessagesTurn(ctx, test.key)
		generation := geminiGeneration{worker: &worker}
		_, payload, err := generation.payload(ChatAPI, []byte(strings.Replace(continuation, "question", test.prompt, 1)))
		var request struct{ Contents []geminiContent }
		if err != nil || json.Unmarshal(payload, &request) != nil || len(request.Contents) != 3 || len(request.Contents[2].Parts) != 2 {
			t.Fatalf("bad continuation: %v", err)
		}

		first, second := request.Contents[2].Parts[0].Result, request.Contents[2].Parts[1].Result
		want := test.owner == "owner" && test.key == "key" && test.prompt == "question"
		if first == nil || first.ID != "one" || first.Response["output"] != "first" || second == nil || second.ID != "two" || second.Response["error"] != "later" || (request.Contents[1].Parts[0].Signature == "opaque") != want {
			t.Error("incorrect result ordering, error mapping or signature isolation")
		}
	}

	for _, invalid := range []string{strings.Replace(initial, "read", "other", 1), strings.Replace(initial, `"input"`, `"parallel_tool_calls":false,"input"`, 1)} {
		if _, err := worker.post(ctx, ResponsesAPI, json.RawMessage(invalid)); err != errGeminiInput {
			t.Error("accepted unsupported tool choice")
		}
	}
}

func TestGeminiRouting(t *testing.T) {
	var counts, generations atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(out http.ResponseWriter, req *http.Request) {
		if req.URL.Path == "/classifier/chat/completions" {
			io.WriteString(out, `{"choices":[{"message":{"content":"{\"workload\":\"simple\"}"}}]}`)
			return
		}

		if req.Header.Get("X-Goog-Api-Key") != "assigned" || req.Header.Get("Authorization") != "" || req.URL.RawQuery != "" {
			t.Error("incorrect Gemini key binding")
		}

		type request struct {
			Model             string
			SystemInstruction geminiContent
			Contents          []geminiContent
			GenerationConfig  struct{ MaxOutputTokens int }
		}
		var body struct {
			request
			GenerateContentRequest *request
		}
		if err := json.NewDecoder(req.Body).Decode(&body); err != nil {
			t.Error(err)
			return
		}

		switch req.URL.Path {
		case "/v1beta/models/fixture:countTokens":
			counts.Add(1)
			if body.GenerateContentRequest == nil || body.GenerateContentRequest.Model != "models/fixture" || body.Contents != nil {
				t.Error("expected full native count request")
				return
			}

			body.request = *body.GenerateContentRequest
			io.WriteString(out, `{"totalTokens":10}`)
		case "/v1beta/models/fixture:generateContent":
			generations.Add(1)
			if body.Model != "" || body.GenerationConfig.MaxOutputTokens != 24 {
				t.Error("incorrect native output limit or model")
			}

			io.WriteString(out, `{"responseId":"result","candidates":[{"content":{"role":"model","parts":[{"thought":true,"text":"private"},{"text":"answer","thoughtSignature":"secret"}]},"finishReason":"STOP"}],"usageMetadata":{"promptTokenCount":10,"cachedContentTokenCount":4,"toolUsePromptTokenCount":1,"candidatesTokenCount":2,"thoughtsTokenCount":5,"totalTokenCount":18}}`)
		default:
			t.Errorf("unexpected path %s", req.URL.Path)
		}

		if len(body.SystemInstruction.Parts) != 1 || body.SystemInstruction.Parts[0].Text != "rules" || len(body.Contents) != 1 || body.Contents[0].Role != "user" || len(body.Contents[0].Parts) != 1 || body.Contents[0].Parts[0].Text != "question" {
			t.Errorf("unexpected native payload: %+v", body.request)
		}
	}))
	defer server.Close()
	t.Setenv("TEST_GEMINI", "assigned")
	for api, body := range map[string]string{
		ChatAPI:      `{"messages":[{"role":"system","content":"rules"},{"role":"user","content":"question"}],"max_tokens":90}`,
		ResponsesAPI: `{"instructions":"rules","input":"question","max_output_tokens":90}`,
	} {
		config := workloadOnlyConfig()
		config.Model("classifier").BaseURL = server.URL + "/classifier"
		config.ProviderAccounts = map[string]ProviderAccount{"google": {BaseURL: server.URL, Protocol: GeminiGenerateContent, KeyEnv: "TEST_GEMINI"}}
		config.DefaultProviderAccount = "google"
		model := config.Model(DefaultName)
		model.Target = Target{BaseURL: server.URL, Model: "fixture", Protocol: GeminiGenerateContent, Account: "google"}
		model.ContextTokens, model.MaxOutputTokens, model.PlanningAPI = 8192, 24, api
		handler, err := NewWithOptions(config, Options{})
		if err != nil {
			t.Fatal(err)
		}

		out := httptest.NewRecorder()
		req := httptest.NewRequest("POST", "/v1/"+api, strings.NewReader(body))
		req.Header.Set("X-Goog-Api-Key", "untrusted")
		handler.ServeHTTP(out, req)
		handler.Close()
		result := out.Body.String()
		if out.Code != http.StatusOK || !strings.Contains(result, `"answer"`) || !strings.Contains(result, `"total_tokens":18`) || !strings.Contains(result, `"cached_tokens":4`) || !strings.Contains(result, `"reasoning_tokens":5`) || strings.Contains(result, "private") || strings.Contains(result, "secret") {
			t.Fatalf("%s: %d %s", api, out.Code, result)
		}
	}

	if counts.Load() != 2 || generations.Load() != 2 {
		t.Fatal("expected one count and generation per request")
	}
}

func TestGeminiHTTPFailures(t *testing.T) {
	for _, mode := range []string{"rate", "count", "redirect", "late-quota"} {
		t.Run(mode, func(t *testing.T) {
			var calls atomic.Int32
			server := httptest.NewServer(http.HandlerFunc(func(out http.ResponseWriter, req *http.Request) {
				if req.URL.Path == "/classifier/chat/completions" {
					io.WriteString(out, `{"choices":[{"message":{"content":"{\"workload\":\"simple\"}"}}]}`)
					return
				}

				calls.Add(1)
				switch mode {
				case "rate":
					out.WriteHeader(http.StatusTooManyRequests)
					io.WriteString(out, `{"error":{"status":"RESOURCE_EXHAUSTED","message":"private"}}`)
				case "count":
					if !strings.HasSuffix(req.URL.Path, ":countTokens") {
						t.Error("generation after invalid count")
					}

					io.WriteString(out, `{"totalTokens":0}`)
				case "redirect":
					http.Redirect(out, req, "/other", http.StatusTemporaryRedirect)
				case "late-quota":
					out.Header().Set("Content-Type", "text/event-stream")
					io.WriteString(out, `data: {"candidates":[{"content":{"parts":[{"text":"partial"}]}}]}`+"\n\n")
					io.WriteString(out, `data: {"error":{"code":429,"message":"private","details":[{"reason":"CREDITS_EXHAUSTED"}]}}`+"\n\n")
				}
			}))
			defer server.Close()
			config := workloadOnlyConfig()
			config.Model("classifier").BaseURL = server.URL + "/classifier"
			model := config.Model(DefaultName)
			model.Target = Target{BaseURL: server.URL, Model: "fixture", Protocol: GeminiGenerateContent}
			if mode == "count" {
				model.ContextTokens, model.MaxOutputTokens = 1024, 32
			}

			backup := *model
			backup.Name, backup.Model = "backup", "backup"
			config.Models = append(config.Models, backup)
			group := config.Pool(string(Standard))
			group.Members = append(group.Members, Member{Model: "backup"})
			handler, err := New(config)
			if err != nil {
				t.Fatal(err)
			}

			defer handler.Close()
			out := httptest.NewRecorder()
			body := planJSON(map[string]any{"input": "question", "stream": mode == "late-quota"})
			handler.ServeHTTP(out, httptest.NewRequest(http.MethodPost, "/v1/responses", strings.NewReader(string(body))))
			text := out.Body.String()
			if calls.Load() != 1 || strings.Contains(text, "private") || strings.Contains(text, "response.completed") {
				t.Fatalf("unexpected retry, provider disclosure or completion: calls=%d", calls.Load())
			}

			if mode == "late-quota" {
				if !strings.Contains(text, "partial") || !strings.Contains(text, quotaCode) {
					t.Error("lost partial output or error")
				}
			} else if out.Code < 400 || !handler.router.workers.models[DefaultName].quotaUntil.IsZero() {
				t.Errorf("non-quota error mishandled: %d", out.Code)
			}
		})
	}
}

func TestGeminiFailures(t *testing.T) {
	worker := Endpoint{Target: Target{Model: "fixture", Protocol: GeminiGenerateContent}, runtime: new(Runtime{}.WithDefaults())}
	for _, test := range []struct {
		status int
		body   string
		want   string
	}{
		{429, `{"error":{"status":"RESOURCE_EXHAUSTED","message":"private"}}`, "rate_limit_error"},
		{429, `{"error":{"details":[{"reason":"CREDITS_EXHAUSTED"}],"message":"private"}}`, quotaCode},
		{400, `{"error":{"details":[{"reason":"API_KEY_INVALID"}],"message":"private"}}`, "authentication_error"},
		{403, `{"error":{"message":"private"}}`, "permission_error"},
		{503, `private`, "overloaded_error"},
		{200, `{"promptFeedback":{"blockReason":"SAFETY"}}`, "content_filter"},
		{200, `{"candidates":[{"content":{"parts":[{"text":"private"}]},"finishReason":"RECITATION"}]}`, "content_filter"},
		{200, `{"candidates":[{"finishReason":"MAX_TOKENS"}]}`, "max_output_tokens"},
		{200, `{"candidates":[{"finishReason":"MALFORMED_FUNCTION_CALL"}]}`, ""},
		{200, `{"candidates":[{"content":{"parts":[{"text":"private","thought":true,"thoughtSignature":"secret"}]},"finishReason":"STOP"}]}`, ""},
		{200, `{"candidates":[{"content":{"parts":[{"functionCall":{"name":"undeclared"}}]},"finishReason":"STOP"}]}`, ""},
		{200, `{"candidates":[{"content":{"parts":[{"text":"ok"}]},"finishReason":"STOP"}],"usageMetadata":{"promptTokenCount":1,"cachedContentTokenCount":2}}`, ""},
		{200, `{"candidates":[{"content":{"parts":[{"text":"ok"}]},"finishReason":"STOP"}],"usageMetadata":{"promptTokenCount":2,"totalTokenCount":9}}`, ""},
	} {
		generation := geminiGeneration{worker: &worker}
		response, err := generation.response(ResponsesAPI, &http.Response{StatusCode: test.status, Header: make(http.Header), Body: io.NopCloser(strings.NewReader(test.body))})
		if test.want == "" {
			if err != errGeminiReply {
				t.Error("accepted invalid provider data")
			}

			continue
		}

		if err != nil {
			t.Fatal(err)
		}

		data, _ := io.ReadAll(response.Body)
		response.Body.Close()
		if !strings.Contains(string(data), test.want) || strings.Contains(string(data), "private") {
			t.Errorf("unexpected error translation for %s", test.want)
		}
	}

	worker.runtime.ReplyBytes = 8
	generation := geminiGeneration{worker: &worker}
	response := &http.Response{StatusCode: 200, Header: make(http.Header), Body: io.NopCloser(strings.NewReader(`{"promptFeedback":{"blockReason":"SAFETY"}}`))}
	if _, err := generation.response(ChatAPI, response); err != errGeminiReply {
		t.Error("oversized reply accepted")
	}

	for _, data := range []string{`{"totalTokens":0}`, `{"input_tokens":4}`, `{"totalTokens":1.5}`, `{"totalTokens":1,"error":{}}`, `{"totalTokens":1,"other":"oversized"}`} {
		server := httptest.NewServer(http.HandlerFunc(func(out http.ResponseWriter, req *http.Request) {
			io.WriteString(out, data)
		}))
		worker.BaseURL, worker.runtime.CountBytes = server.URL, 30
		_, err := worker.countInput(t.Context(), map[string]json.RawMessage{"input": planJSON("question")})
		server.Close()
		if err == nil {
			t.Error("invalid Gemini count accepted")
		}
	}
}

func TestGeminiOptions(t *testing.T) {
	worker := Endpoint{Target: Target{Model: "fixture", Protocol: GeminiGenerateContent}, Vision: true}
	const body = `{"input":[{"role":"user","content":[{"type":"input_text","text":"question"},{"type":"input_image","image_url":"data:image/png;base64,YQ=="},{"type":"input_file","file_data":"data:application/pdf;base64,Yg=="}]}],"temperature":1.5,"top_p":0.8,"stop":"END","text":{"format":{"type":"json_schema","schema":{"type":"object"}}},"reasoning":{"effort":"high"}}`
	generation := geminiGeneration{worker: &worker}
	_, data, err := generation.payload(ResponsesAPI, []byte(body))
	if err != nil {
		t.Fatal(err)
	}

	for _, want := range []string{`"mimeType":"image/png"`, `"mimeType":"application/pdf"`, `"stopSequences":["END"]`, `"temperature":1.5`, `"topP":0.8`, `"responseJsonSchema":{"type":"object"}`, `"thinkingLevel":"HIGH"`} {
		if !strings.Contains(string(data), want) {
			t.Errorf("missing %s", want)
		}
	}

	worker.Vision = false
	const nested = `{"messages":[{"role":"user","content":"question"},{"role":"assistant","tool_calls":[{"id":"one","type":"function","function":{"name":"read","arguments":"{}"}}]},{"role":"tool","tool_call_id":"one","content":[{"type":"image_url","image_url":{"url":"data:image/png;base64,YQ=="}}]}]}`
	if _, err := worker.messagesPayload(ChatAPI, []byte(nested)); err != errMessagesInput {
		t.Error("non-vision Claude accepted nested media")
	}

	if _, _, err := generation.payload(ChatAPI, []byte(nested)); err != errGeminiInput {
		t.Error("non-vision Gemini accepted nested media")
	}
}

func TestGeminiPlanner(t *testing.T) {
	for _, api := range []string{ChatAPI, ResponsesAPI} {
		var plans, delegates atomic.Int32
		handler, auth := adaptivePlannerHandler(t, api, func(out http.ResponseWriter, req *http.Request) {
			if req.Header.Get("Authorization") != "" || req.Header.Get("X-Goog-Api-Key") != "" {
				t.Error("listener credential reached Gemini worker")
			}

			reply := func(payload string) {
				if req.URL.Query().Get("alt") == "sse" {
					out.Header().Set("Content-Type", "text/event-stream")
					io.WriteString(out, "data: "+payload+"\n\n")
					return
				}

				io.WriteString(out, payload)
			}
			switch strings.Replace(req.URL.Path, ":streamGenerateContent", ":generateContent", 1) {
			case "/coordinator/v1beta/models/coordinator:generateContent":
				data, _ := io.ReadAll(req.Body)
				if plans.Add(1) == 1 {
					if !strings.Contains(string(data), `"name":"llmgw_delegate"`) {
						t.Error("missing native delegate tool")
					}

					reply(`{"candidates":[{"content":{"parts":[{"thoughtSignature":"opaque","functionCall":{"name":"llmgw_delegate","id":"one","args":{"id":"inspect","task":"inspect","title":"Inspect","role":"research"}}}]},"finishReason":"STOP"}]}`)
					return
				}

				if !strings.Contains(string(data), `"functionResponse"`) || !strings.Contains(string(data), `"thoughtSignature":"opaque"`) {
					t.Error("missing delegate result or signature")
				}

				reply(`{"candidates":[{"content":{"parts":[{"text":"finished"}]},"finishReason":"STOP"}]}`)
			case "/small/v1beta/models/small:generateContent":
				delegates.Add(1)
				reply(`{"candidates":[{"content":{"parts":[{"text":"worker result"}]},"finishReason":"STOP"}]}`)
			default:
				t.Errorf("unexpected planner path %s", req.URL.Path)
			}
		}, func(config *Config) {
			config.Model("coordinator").Protocol = GeminiGenerateContent
			model := config.Model(DefaultName)
			model.Model, model.Protocol, model.PlanningAPI = "small", GeminiGenerateContent, api
		})

		out := workflowPost(handler, auth, ResponsesAPI, map[string]any{
			"input": "inspect", "tools": []map[string]string{{"type": "function", "name": "runSubagent"}},
		}, nil)
		if out.Code != http.StatusOK || !strings.Contains(out.Body.String(), "finished") || delegates.Load() != 1 || plans.Load() != 2 {
			t.Fatalf("%s: %d %s", api, out.Code, out.Body)
		}
	}
}

func TestGeminiWorkflow(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(out http.ResponseWriter, req *http.Request) {
		switch req.URL.Path {
		case "/v1beta/models/fixture:countTokens":
			io.WriteString(out, `{"totalTokens":9}`)
		case "/v1beta/models/fixture:generateContent":
			io.WriteString(out, `{"candidates":[{"content":{"parts":[{"text":"answer"}]},"finishReason":"STOP"}],"usageMetadata":{"promptTokenCount":9,"candidatesTokenCount":2}}`)
		default:
			t.Error("unexpected workflow path")
		}
	}))
	defer server.Close()
	for _, api := range []string{ChatAPI, ResponsesAPI} {
		config := workloadOnlyConfig()
		model := config.Model(DefaultName)
		model.Target = Target{BaseURL: server.URL, Model: "fixture", Protocol: GeminiGenerateContent}
		model.ContextTokens, model.MaxOutputTokens, model.PlanningAPI = 8192, 24, api
		reply, err := config.WorkflowModels()[0].Query(t.Context(), "hello")
		if err != nil || reply.Text != "answer" || reply.Input != 9 || reply.Output != 2 {
			t.Fatalf("%s: %+v %v", api, reply, err)
		}
	}
}

func TestGeminiDiscovery(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(out http.ResponseWriter, req *http.Request) {
		if req.URL.Path != "/proxy/v1beta/models" || req.Header.Get("X-Goog-Api-Key") != "fixture" || req.Header.Get("Authorization") != "" || req.URL.Query().Has("key") {
			t.Error("unexpected Gemini catalog request")
		}

		switch req.URL.Query().Get("pageToken") {
		case "":
			io.WriteString(out, `{"models":[{"name":"models/embedding","supportedGenerationMethods":["embedContent"]}],"nextPageToken":"a+b&c"}`)
		case "a+b&c":
			io.WriteString(out, `{"models":[{"name":"models/gemini-2.5-flash","displayName":"Flash","inputTokenLimit":4000,"outputTokenLimit":500,"supportedGenerationMethods":["generateContent"]}]}`)
		default:
			t.Error("unexpected page token")
		}
	}))
	defer server.Close()

	config := workloadOnlyConfig()
	account := ProviderAccount{BaseURL: server.URL + "/proxy/v1beta/", KeyEnv: "TEST_GEMINI", Protocol: GeminiGenerateContent}
	t.Setenv(account.KeyEnv, "fixture")
	config.ProviderAccounts = map[string]ProviderAccount{"google": account}
	config.DefaultProviderAccount = "google"
	model := config.Model(DefaultName)
	model.Target = Target{BaseURL: account.BaseURL, Protocol: account.Protocol, Model: "models/gemini-2.5-flash", Account: "google"}
	models, err := config.DiscoverModels(t.Context(), DefaultName)
	want := ProviderModel{ID: "gemini-2.5-flash", Name: "Flash", Account: "google", Protocol: account.Protocol, MaxInput: 4000, MaxOutput: 500}
	if err != nil || len(models) != 1 || models[0] != want {
		t.Fatalf("catalog %+v, %v", models, err)
	}

	for _, invalid := range []string{"../other", "models/a/b", "test:generateContent", "test?key=other"} {
		model.Model = invalid
		if config.Validate() == nil {
			t.Errorf("accepted invalid Gemini model %q", invalid)
		}
	}
}

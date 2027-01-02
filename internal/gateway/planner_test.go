package gateway

import (
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/heucuva/llmgw/internal/compaction"
	"github.com/heucuva/llmgw/internal/decision"
	"github.com/heucuva/llmgw/internal/documents"
	"github.com/heucuva/llmgw/internal/npu"
	"github.com/heucuva/llmgw/internal/openai"
	"github.com/heucuva/llmgw/internal/units"
)

func TestAdaptivePolicy(t *testing.T) {
	policy, err := (PlannerPolicy{Mode: adaptiveMode, Workflows: map[Workload]string{Standard: parallelFlow}}).compile()
	if err != nil || policy.Workflows[Simple] != directFlow || policy.Workflows[Standard] != parallelFlow || policy.Workflows[Complex] != reviewFlow {
		t.Fatalf("adaptive defaults: %v %v", policy.Workflows, err)
	}

	for _, invalid := range []PlannerPolicy{
		{Mode: "unknown"},
		{ClientTools: map[string]string{"task": "unknown"}},
		{ClientTools: map[string]string{"llmgw_delegate": agentTool}},
		{RoleRoutes: map[string]Workload{"unknown": Simple}},
		{DelegationRetries: new(-1)},
		{DelegationRetryPrompt: "  "},
		{ReviewPrompt: "  "},
		{Workflows: map[Workload]string{"invalid label": directFlow}},
		{Workflows: map[Workload]string{Simple: "unknown"}},
	} {
		if _, err := invalid.compile(); err == nil {
			t.Fatalf("accepted invalid policy: %+v", invalid)
		}
	}
}

func TestResponsesWorkflowRouting(t *testing.T) {
	const job = "Complete the conversion of the sample project from C++ to Go."
	var logs strings.Builder
	handler, auth := adaptivePlannerHandler(t, ChatAPI, func(out http.ResponseWriter, req *http.Request) {
		switch strings.Split(req.URL.Path, "/")[1] {
		case "classify":
			var input struct {
				Format   json.RawMessage `json:"response_format"`
				Messages []planTurn
			}
			if err := json.NewDecoder(req.Body).Decode(&input); err != nil {
				t.Error(err)
				return
			}

			last := turnText(input.Messages[len(input.Messages)-1])
			if strings.Contains(string(input.Format), "workflow:agent") && last == job {
				workflowReply(out, `{"workload":"workflow:agent"}`)
			} else {
				workflowReply(out, `{"workload":"simple"}`)
			}

		case "coordinator":
			workflowReply(out, "planned")

		case "small":
			sendPlan(out, ResponsesAPI, false, textTurn("assistant", "ordinary"))

		default:
			t.Errorf("unexpected worker: %s", req.URL.Path)
		}
	}, func(config *Config) {
		config.Router = WorkflowRouting{}
		config.Planner.Mode = toolsMode
		config.Planner.RequireFirstAction = new(false)
		config.Model(DefaultName).ReasoningEfforts = []string{"low"}
		config.Model("coordinator").ReasoningEfforts = []string{"low"}
	})
	handler.router.options.Logger = log.New(&logs, "", 0)
	for _, test := range []struct {
		prompt, text, workflow, reason string
	}{
		{job, `{"verbosity":"low"}`, agentWorkflow, ""},
		{"<current_datetime>2027-01-02T10:32:29.123-08:00</current_datetime>\n\n" + job +
			"\n\n\n\n<tagged_files>\n* sample.cpp (100 lines)\n</tagged_files>", `{"verbosity":"low"}`, agentWorkflow, ""},
		{"What is C++?", `{"format":{"type":"text"},"verbosity":"medium"}`, chatWorkflow, ""},
		{job, `{"format":{"type":"json_object"},"verbosity":"low"}`, directFlow, "text_format"},
		{job, `{"unknown":"opaque-test"}`, directFlow, "text_options"},
	} {
		logs.Reset()
		query := test.prompt
		if !strings.HasPrefix(query, "<current_datetime>") {
			query = "<context>sample</context><user_query>" + query + "</user_query>"
		}

		body := map[string]any{
			"input": []any{
				textTurn("user", "<system_reminder>Workspace documentation</system_reminder>"),
				map[string]any{"role": "user", "content": []map[string]string{{"type": "input_text", "text": query}}},
			},
			"reasoning": map[string]string{"effort": "low"},
			"text":      json.RawMessage(test.text),
			"tools":     []map[string]string{{"type": "function", "name": "read_file"}},
		}
		out := workflowPost(handler, auth, ResponsesAPI, body, nil)
		if out.Code != http.StatusOK || out.Header().Get(WorkflowHeader) != test.workflow {
			t.Errorf("expected %s for %s, got %d %s: %s",
				test.workflow,
				test.text,
				out.Code,
				out.Header().Get(WorkflowHeader),
				out.Body.String())
		}

		if test.reason != "" && !strings.Contains(logs.String(), "workflow_reason="+test.reason) ||
			strings.Contains(logs.String(), test.prompt) || strings.Contains(logs.String(), job) || strings.Contains(logs.String(), "opaque-test") {
			t.Errorf("missing routing reason or private input in route log: %s", logs.String())
		}

		if strings.Contains(logs.String(), "agent_input=wrapped") != (test.reason == "") {
			t.Errorf("incorrect automatic workflow input diagnostic: %s", logs.String())
		}
	}
}

func TestAdaptiveRouting(t *testing.T) {
	policy, err := (PlannerPolicy{Mode: adaptiveMode}).compile()
	if err != nil {
		t.Fatal(err)
	}

	for _, test := range []struct {
		body, want string
		work       Workload
	}{
		{`{"messages":[{"role":"user","content":"edit"}],"tools":[{}]}`, directFlow, Simple},
		{`{"messages":[{"role":"user","content":"edit"}]}`, delegateFlow, Standard},
		{`{"messages":[{"role":"user","content":"review"}]}`, reviewFlow, Complex},
		{`{"messages":[{"role":"user","content":"edit"}],"tool_choice":"none"}`, directFlow, Complex},
		{`{"messages":[{"role":"user","content":"edit"}],"tools":[{"type":"web_search"}]}`, directFlow, Complex},
		{`{"messages":[{"role":"user","content":"edit"},{"role":"tool","content":"ok"}]}`, directFlow, Complex},
		{`{"messages":[{"role":"user","content":"edit"}],"response_format":{"type":"json_object"}}`, directFlow, Complex},
		{`{"messages":[{"role":"user","content":"edit"}],"text":{"format":{"type":"text"}}}`, reviewFlow, Complex},
		{`{"messages":[{"role":"user","content":"edit"}],"text":{"format":{"type":"json_schema"}}}`, directFlow, Complex},
	} {
		var body map[string]json.RawMessage
		if err := json.Unmarshal([]byte(test.body), &body); err != nil {
			t.Fatal(err)
		}

		task, _, err := inspectTask(ChatAPI, body)
		if err != nil || policy.workflow(test.work, ChatAPI, task, body, "") != test.want {
			t.Fatalf("workflow for %s: wanted %s, err %v", test.body, test.want, err)
		}

		if test.want == directFlow && policy.workflow(test.work, ChatAPI, task, body, parallelFlow) != directFlow {
			t.Fatalf("route overrode direct-only request: %s", test.body)
		}
	}
}

type disconnectedPlanWriter struct{ *httptest.ResponseRecorder }

func (writer disconnectedPlanWriter) Write(data []byte) (int, error) {
	return 0, errors.New("connection closed before receiving the plan")
}

type failedPlanFlush struct{ *httptest.ResponseRecorder }

func (writer failedPlanFlush) FlushError() error {
	return errors.New("connection closed after writing tool calls")
}

func TestInterruptedToolDelivery(t *testing.T) {
	cache, err := documents.New(&documents.Config{Directory: t.TempDir(), QuotaBytes: 4096, LRUPercent: 80, IdleTTL: units.Duration(time.Hour)})
	if err != nil {
		t.Fatal(err)
	}
	defer cache.Close()

	gateway := router{documents: cache, session: "testonly"}
	plan := &planState{
		API:      ChatAPI,
		Messages: []planTurn{textTurn("user", "edit")},
		Pending:  []pendingCall{{Call: adaptiveCall("internal", "apply_patch", `{}`)}},
	}
	reply, _, err := gateway.recordPlan("owner", plan)
	if err != nil {
		t.Fatal(err)
	}

	req := httptest.NewRequest(http.MethodPost, "/v1/"+ChatAPI, nil)
	out := failedPlanFlush{httptest.NewRecorder()}
	activity := requestLog{ResponseWriter: out, deliveryID: plan.savedID}
	gateway.deliverContinuation(req, "owner", ChatAPI, nil, planControl{}, &activity, reply)
	if activity.stage != "interrupted" || !strings.Contains(out.Body.String(), "apply_patch") {
		t.Fatal("flush did not fail after the client could see the tool call")
	}

	if _, ok := gateway.undelivered("owner", ChatAPI, nil, planControl{}, &activity); ok {
		t.Fatal("offered a potentially executed tool to the client again")
	}
}

func TestPlannerGateway(t *testing.T) {
	for _, api := range []string{ChatAPI, ResponsesAPI} {
		t.Run(api, func(t *testing.T) {
			var classifications, workerCalls, plannerCalls, fallbackCalls atomic.Int32
			var reject atomic.Value
			mock := httptest.NewServer(http.HandlerFunc(func(out http.ResponseWriter, req *http.Request) {
				if req.Header.Get("Authorization") != "" {
					t.Error("client authorization reached a model")
				}

				if reject.Load() == "quota:"+req.URL.Path {
					out.WriteHeader(http.StatusTooManyRequests)
					fmt.Fprint(out, `{"error":{"message":"private provider text","code":"insufficient_quota","type":"insufficient_quota"}}`)
					return
				}

				if reject.Load() == req.URL.Path {
					out.WriteHeader(http.StatusBadRequest)
					fmt.Fprint(out, `{"error":{"message":"private provider text","code":"unsupported_parameter","param":"tool_choice","type":"invalid_request_error"}}`)
					return
				}

				if strings.HasSuffix(req.URL.Path, openai.CountAPI) {
					if req.URL.Path != "/astra/"+openai.CountAPI {
						t.Error("locally estimated component contacted an upstream counter")
					}

					if reject.Load() == "unsupported counter" {
						fmt.Fprint(out, `{"error":{"message":"Unexpected endpoint or method. private"}}`)
						return
					}

					fmt.Fprint(out, `{"input_tokens":1500}`)
					return
				}

				if strings.HasPrefix(req.URL.Path, "/classifier/") {
					classifications.Add(1)
					if reject.Load() == "NPU generation error" {
						out.Header().Set("Content-Type", "text/event-stream")
						if api == ResponsesAPI {
							fmt.Fprint(out, "event: error\n")
						}

						fmt.Fprint(out, `data: {"error":{"code":500,"message":"private NPU failure"}}`+"\n\n")
						return
					}

					fmt.Fprint(out, `{"choices":[{"message":{"content":"{\"workload\":\"simple\"}"}}]}`)
					return
				}

				var request struct {
					Messages []planTurn
					Tools    []planTool
					Stream   bool
					Format   json.RawMessage `json:"response_format"`
					Limit    int             `json:"max_completion_tokens"`
					Choice   string          `json:"tool_choice"`
				}
				if err := json.NewDecoder(req.Body).Decode(&request); err != nil {
					t.Error(err)
					return
				}

				if len(request.Tools) == 0 {
					if reject.Load() == "NPU generation error" {
						fallbackCalls.Add(1)
						if req.URL.Path != "/worker/"+ChatAPI || request.Stream || !strings.Contains(string(request.Format), `"workload"`) {
							t.Error("invalid local classification fallback")
						}

						fmt.Fprint(out, `{"choices":[{"message":{"content":"{\"workload\":\"simple\"}"}}]}`)
						return
					}

					fmt.Fprint(out, `{"choices":[{"message":{"content":"direct"}}]}`)
					return
				}

				last := request.Messages[len(request.Messages)-1]
				call := func(id, name, arguments string) functionCall {
					value := functionCall{ID: id, Type: "function"}
					value.Function.Name, value.Function.Arguments = name, arguments
					return value
				}
				reply := func(text string, calls ...functionCall) {
					turn := textTurn("assistant", text)
					turn.ToolCalls = calls
					json.NewEncoder(out).Encode(map[string]any{"choices": []any{map[string]any{"message": turn}}})
				}
				if strings.HasPrefix(req.URL.Path, "/worker/") {
					workerCalls.Add(1)
					if len(request.Tools) != 1 || request.Tools[0].Function.Name != "read" {
						t.Error("worker saw internal tools")
					}

					if request.Limit == 16384 {
						fmt.Fprint(out, `{"choices":[{"finish_reason":"length","message":{"content":"private partial"}}],"usage":{"prompt_tokens":319,"completion_tokens":16384,"completion_tokens_details":{"reasoning_tokens":12000}}}`)
						return
					}

					if turnText(last) == "short budget" {
						fmt.Fprint(out, `{"choices":[{"finish_reason":"length","message":{"content":"private partial","tool_calls":[{"id":"unsafe"}]}}]}`)
						return
					}

					if turnText(last) == "looping work" {
						reply(strings.Repeat("private loop ", 24), call("unsafe", "read", `{}`))
						return
					}

					if turnText(last) == "stalled work" || turnText(last) == "healthy work" {
						if !request.Stream {
							t.Error("watchdog did not request a component stream")
						}

						if turnText(last) == "healthy work" {
							reply("healthy result")
							return
						}

						out.Header().Set("Content-Type", "text/event-stream")
						fmt.Fprintf(out, `data: {"choices":[{"delta":{"reasoning":%q}}]}`+"\n\n", strings.Repeat("private stalled reasoning here. ", 3))
						return
					}

					if turnText(last) == "repeat worker" || last.ToolCallID == "repeat" {
						if strings.Contains(turnText(last), defaultReadGuidance) {
							reply("used existing evidence")
							return
						}

						reply("", call("repeat", "read", `{"path":"same"}`))
						return
					}

					if turnText(last) == "resume timing" {
						reply("", call("initial", "read", `{"page":1}`))
						return
					}

					if last.ToolCallID == "initial" {
						turn := planTurn{Role: "assistant", ToolCalls: []functionCall{call("another", "read", `{"page":2}`)}}
						json.NewEncoder(out).Encode(map[string]any{
							"choices": []any{map[string]any{"message": turn}},
							"usage":   tokenUsage{PromptTokens: 180, CompletionTokens: 12},
							"timings": modelTimings{Prefill: 251, Decode: 32},
						})
						return
					}

					if last.Role == "user" {
						reply("", call("same", "read", `{"target":"worker"}`))
						return
					}

					if last.ToolCallID != "same" || string(last.Content) != `"worker-secret-42"` {
						t.Error("wrong tool result delivered to worker")
					}

					reply("component result")
					return
				}

				plannerCalls.Add(1)
				if len(request.Tools) != 4 || !strings.HasSuffix(req.URL.Path, ChatAPI) || request.Limit != 16384 {
					t.Error("planner missing internal tools or Chat adaptation")
				}

				if last.Role == "user" && request.Choice != "required" {
					t.Error("first step did not require a planner action")
				}

				switch {
				case strings.HasPrefix(last.ToolCallID, callPrefix):
					if request.Choice == "required" || !strings.Contains(string(planJSON(request.Messages)), "worker-secret-42") || turnText(request.Messages[1]) != defaultRecoveryPrompt {
						t.Error("recovery failed to preserve public history or forced a repeated action")
					}

					reply("replanned from public results")

				case turnText(last) == "output rescue":
					reply("", call("truncated", "llmgw_delegate", `{"task":"short budget"}`))

				case last.ToolCallID == "truncated":
					if !strings.Contains(turnText(last), completionLimitCode) || !strings.Contains(turnText(last), defaultOutputRecoveryPrompt) || strings.Contains(turnText(last), "private partial") {
						t.Error("planner missing safe output limit report")
					}

					reply("recovered output")

				case turnText(last) == "response loop rescue":
					reply("", call("loop", "llmgw_delegate", `{"task":"looping work"}`))

				case last.ToolCallID == "loop":
					if !strings.Contains(turnText(last), `"code":"response_loop"`) || !strings.Contains(turnText(last), `"attempts":2`) ||
						strings.Contains(string(planJSON(request.Messages)), "private loop") || strings.Contains(turnText(last), "unsafe") {
						t.Error("planner did not receive a clean response-loop report")
					}

					reply("planner rescued the answer")

				case turnText(last) == "watchdog rescue":
					reply("", call("healthy", "llmgw_delegate", `{"task":"healthy work"}`), call("stall", "llmgw_delegate", `{"task":"stalled work"}`))

				case last.ToolCallID == "stall":
					previous := request.Messages[len(request.Messages)-2]
					if request.Stream || previous.ToolCallID != "healthy" || turnText(previous) != "healthy result" ||
						!strings.Contains(turnText(last), `"code":"reasoning_stalled"`) || !strings.Contains(turnText(last), "Revise this task.") ||
						strings.Contains(string(planJSON(request.Messages)), "private stalled") {
						t.Error("planner did not get a clean failure and successful sibling")
					}

					reply("planner rescued")

				case turnText(last) == "resume timing":
					reply("", call("timing", "llmgw_delegate", `{"task":"resume timing"}`))

				case turnText(last) == "repeat worker":
					reply("", call("repeat-part", "llmgw_delegate", `{"task":"repeat worker"}`), call("planner-read", "read", `{"path":"same"}`))

				case last.ToolCallID == "repeat-part":
					reply(turnText(last))

				case turnText(last) == "repeat planner" || last.ToolCallID == "stuck":
					reply("", call("stuck", "read", `{}`))

				case string(last.Content) == `"tool sequence"` || last.ToolCallID == "next-file":
					if string(last.Content) == `"finished sequence"` {
						reply("sequence complete")
						return
					}

					reply("", call("next-file", "read", fmt.Sprintf(`{"page":%d}`, len(request.Messages))))

				case string(last.Content) == `"skip planning"`:
					reply("unplanned")

				case last.Role == "system" && turnText(last) == defaultMessages.RequiredAction:
					if request.Choice != "required" || turnText(request.Messages[len(request.Messages)-2]) != "skip planning" {
						t.Error("correction dropped the action requirement or replayed rejected text")
					}

					reply("still no action")

				case string(last.Content) == `"recall"`:
					reply("", call("lookup", "llmgw_search", `{"query":"worker-secret-42"}`))

				case last.ToolCallID == "lookup":
					var raw string
					var matches []documents.Match
					if json.Unmarshal(last.Content, &raw) != nil || json.Unmarshal([]byte(raw), &matches) != nil {
						t.Error("bad search results")
					}

					if len(matches) == 0 {
						reply("no matches")
						return
					}

					reply("", call("read-doc", "llmgw_read", fmt.Sprintf(`{"id":%q}`, matches[0].ID)))

				case last.ToolCallID == "read-doc":
					if !strings.Contains(string(last.Content), "worker-secret-42") {
						t.Error("missing recalled result")
					}

					reply("recalled")

				case last.Role == "user":
					reply("", call("part", "llmgw_delegate", `{"task":"inspect worker input"}`), call("same", "read", `{"target":"planner"}`))

				default:
					prior := request.Messages[len(request.Messages)-2]
					if last.ToolCallID != "part" || string(last.Content) != `"component result"` || prior.ToolCallID != "same" || string(prior.Content) != `"planner data"` {
						t.Error("planner received incorrect results")
					}

					reply("synthesized")
				}
			}))
			defer mock.Close()

			config := workloadOnlyConfig()
			config.Router.Default = legacyRouting
			store := testVault(t, &config)
			config.Model("classifier").BaseURL = mock.URL + "/classifier"
			config.Model(DefaultName).BaseURL = mock.URL + "/worker"
			config.Pool("simple").Strategy = fastestStrategy
			astra := *config.Model(DefaultName)
			astra.Name, astra.BaseURL, astra.APIs = "astra", mock.URL+"/astra", []string{ChatAPI}
			astra.ContextTokens, astra.MaxOutputTokens = 272000, 16384
			worker := config.Model(DefaultName)
			worker.ContextTokens, worker.MaxOutputTokens = 115072, 20000
			worker.TokenCounter = openai.Cl100kCount
			config.Models = append(config.Models, astra)
			config.Pools = append(config.Pools, PoolConfig{Name: plannerPool, Members: []Member{{Model: "astra"}}})
			config.PlannerCache = &documents.Config{Directory: t.TempDir(), QuotaBytes: 1 << 20, LRUPercent: 80, IdleTTL: units.Duration(time.Hour)}
			var logs strings.Builder
			handler, err := NewWithOptions(config, Options{Keys: store, Logger: log.New(&logs, "", 0)})
			if err != nil {
				t.Fatal(err)
			}
			defer handler.Close()

			issue := func(name string) string {
				t.Helper()
				token, err := store.IssueFor("alice", name, 0, false)
				if err != nil {
					t.Fatal(err)
				}

				return "Bearer " + string(token)
			}
			owner, sibling := issue("first"), issue("second")
			post := func(auth string, body map[string]any, status int) string {
				t.Helper()
				req := httptest.NewRequest(http.MethodPost, "/v1/"+api, strings.NewReader(string(planJSON(body))))
				req.Header.Set("Authorization", auth)
				out := httptest.NewRecorder()
				handler.ServeHTTP(out, req)
				if out.Code != status {
					t.Fatalf("unexpected HTTP %d: %s", out.Code, out.Body.String())
				}

				return out.Body.String()
			}
			field := "messages"
			tool := `[{"type":"function","function":{"name":"read","parameters":{"type":"object"}}}]`
			if api == ResponsesAPI {
				field = "input"
				tool = `[{"type":"function","name":"read","parameters":{"type":"object"}}]`
			}

			user := textTurn("user", "plan this")
			body := map[string]any{field: []planTurn{user}}
			if !strings.Contains(post(owner, body, 200), "direct") || plannerCalls.Load() != 0 {
				t.Fatal("tool-free request used planner")
			}

			body["tools"] = json.RawMessage(tool)
			first := post(owner, body, 200)
			var reply struct {
				Choices []struct{ Message planTurn }
				Output  []struct {
					CallID string `json:"call_id"`
				}
			}
			if json.Unmarshal([]byte(first), &reply) != nil || strings.Contains(first, "llmgw_delegate") || strings.Count(first, callPrefix) != 2 {
				t.Fatalf("invalid public tool calls: %s", first)
			}

			if api == ChatAPI {
				assistant := reply.Choices[0].Message
				worker, planner := textTurn("tool", "worker-secret-42"), textTurn("tool", "planner data")
				worker.ToolCallID, planner.ToolCallID = assistant.ToolCalls[1].ID, assistant.ToolCalls[0].ID
				body[field] = []planTurn{user, assistant, worker, planner}
			} else {
				body[field] = []any{
					map[string]string{"type": "function_call_output", "call_id": reply.Output[1].CallID, "output": "worker-secret-42"},
					map[string]string{"type": "function_call_output", "call_id": reply.Output[0].CallID, "output": "planner data"},
				}
			}

			t.Run("new gateway", func(t *testing.T) {
				config := config
				config.Planner.MissingToolState = "error"
				var restartLogs strings.Builder
				restarted, err := NewWithOptions(config, Options{Keys: store, Logger: log.New(&restartLogs, "", 0)})
				if err != nil {
					t.Fatal(err)
				}
				defer restarted.Close()

				before := plannerCalls.Load()
				req := httptest.NewRequest(http.MethodPost, "/v1/"+api, strings.NewReader(string(planJSON(body))))
				req.Header.Set("Authorization", owner)
				out := httptest.NewRecorder()
				restarted.ServeHTTP(out, req)
				if out.Code != http.StatusGone || out.Header().Get("Retry-After") != "" || plannerCalls.Load() != before {
					t.Fatalf("unexpected restart continuation: HTTP %d", out.Code)
				}

				if !strings.Contains(restartLogs.String(), "workload=planner") || !strings.Contains(restartLogs.String(), `reason="tool continuation unavailable`) || !strings.Contains(out.Body.String(), "new user message") {
					t.Fatalf("no actionable restart diagnostic: %s %s", restartLogs.String(), out.Body.String())
				}

				if strings.Contains(restartLogs.String()+out.Body.String(), callPrefix) || strings.Contains(restartLogs.String()+out.Body.String(), "worker-secret-42") {
					t.Fatal("diagnostic exposed continuation data")
				}
			})

			t.Run("recover", func(t *testing.T) {
				original := handler
				restarted, err := NewWithOptions(config, Options{Keys: store, Logger: log.New(&logs, "", 0)})
				if err != nil {
					t.Fatal(err)
				}
				defer restarted.Close()
				handler = restarted
				defer func() { handler = original }()
				before := plannerCalls.Load()
				full := map[string]any{"tools": body["tools"], "stream": true, field: body[field]}
				if api == ChatAPI {
					turns := body[field].([]planTurn)
					firstOnly := turns[1]
					firstOnly.ToolCalls = firstOnly.ToolCalls[:1]
					for _, partial := range [][]planTurn{turns[2:], {user, firstOnly, turns[3]}, {user, turns[1], turns[3]}, {user, turns[2], turns[3]}} {
						result := post(owner, map[string]any{field: partial, "stream": true}, 200)
						if !strings.Contains(result, defaultRecoveryReply) || !strings.Contains(result, "[DONE]") || strings.Contains(result, "worker-secret-42") || plannerCalls.Load() != before {
							t.Fatal("partial Chat history should receive only a local streaming reply")
						}
					}

					mixed := turns[2]
					document, _, _ := strings.Cut(strings.TrimPrefix(mixed.ToolCallID, callPrefix), "_")
					mixed.ToolCallID = handoff{id: document}.callID(1)
					post(owner, map[string]any{field: []planTurn{user, turns[1], mixed, turns[3]}}, http.StatusGone)
					post(owner, map[string]any{field: []planTurn{user, turns[1], turns[3], mixed}}, http.StatusGone)

					falseResult := turns[2]
					falseResult.Role = "assistant"
					post(owner, map[string]any{field: []planTurn{falseResult}}, http.StatusBadRequest)

					unmatched := firstOnly
					unmatched.ToolCalls = append([]functionCall(nil), firstOnly.ToolCalls...)
					unmatched.ToolCalls[0].ID = "earlier-call"
					incomplete := append([]planTurn{user, unmatched}, turns...)
					if !strings.Contains(post(owner, map[string]any{field: incomplete}, 200), defaultRecoveryReply) || plannerCalls.Load() != before {
						t.Fatal("unmatched earlier tool request triggered new work")
					}
				} else {
					if !strings.Contains(post(owner, body, 200), defaultRecoveryReply) || plannerCalls.Load() != before {
						t.Fatal("missing history triggered a paid call or failed to explain recovery")
					}

					items := []any{user}
					for _, call := range reply.Output {
						items = append(items, map[string]string{"type": "function_call", "name": "read", "arguments": "{}", "call_id": call.CallID})
					}

					full[field] = append(items, body[field].([]any)...)
				}

				post(sibling, full, http.StatusGone)
				current := restarted.router.session
				restarted.router.session = original.router.session
				post(owner, full, http.StatusGone)
				restarted.router.session = current

				if !strings.Contains(post(owner, full, 200), "replanned from public results") || !strings.Contains(logs.String(), "recovery=replan") {
					t.Fatal("complete public history was not replanned")
				}

				post(owner, full, http.StatusGone)
				if plannerCalls.Load() != before+1 {
					t.Fatal("replayed a recovered handoff")
				}

				if api == ChatAPI {
					var legacy []planTurn
					if err := json.Unmarshal(planJSON(full[field]), &legacy); err != nil {
						t.Fatal(err)
					}

					old := handoff{id: "ABCDEFGHIJKLMNOPQRSTUVWXYZ"}
					for index := range legacy[1].ToolCalls {
						legacy[1].ToolCalls[index].ID = old.callID(index)
						legacy[len(legacy)-1-index].ToolCallID = old.callID(index)
					}

					full[field] = legacy
					if !strings.Contains(post(owner, full, 200), "replanned from public results") {
						t.Fatal("old-format handoff did not recover")
					}
				}
			})

			post(sibling, body, http.StatusGone)
			body["stream"] = true
			interrupted := httptest.NewRequest(http.MethodPost, "/v1/"+api, strings.NewReader(string(planJSON(body))))
			interrupted.Header.Set("Authorization", owner)
			lost := disconnectedPlanWriter{httptest.NewRecorder()}
			handler.ServeHTTP(lost, interrupted)
			if lost.Code != http.StatusOK || lost.Body.Len() != 0 || workerCalls.Load() != 2 {
				t.Fatalf("expected a lost completed response, HTTP %d and %d worker calls", lost.Code, workerCalls.Load())
			}

			beforeRetry := plannerCalls.Load()
			*handler.router.planning.RedeliverInterrupted = false
			post(owner, body, http.StatusGone)
			*handler.router.planning.RedeliverInterrupted = true
			post(sibling, body, http.StatusGone)
			original := body[field]
			body[field] = json.RawMessage(strings.Replace(string(planJSON(original)), "worker-secret-42", "different output", 1))
			post(owner, body, http.StatusGone)
			body[field] = original
			if !strings.Contains(post(owner, body, 200), "synthesized") || workerCalls.Load() != 2 || classifications.Load() != 2 {
				t.Fatal("continuation was not routed to its original worker")
			}

			post(owner, body, http.StatusGone)
			if plannerCalls.Load() != beforeRetry || !strings.Contains(logs.String(), "interrupted delivery saved for retry") || !strings.Contains(logs.String(), "recovery=redeliver") {
				t.Fatal("redelivery repeated a planner call or failed to report the interruption and recovery")
			}

			t.Run("response loop rescue", func(t *testing.T) {
				watched := config
				watched.Rules.ResponseLoop = []decision.Rule[LoopLimits]{{Then: testLoopLimits}}
				rescuer, err := NewWithOptions(watched, Options{Keys: store})
				if err != nil {
					t.Fatal(err)
				}
				defer rescuer.Close()

				original := handler
				handler = rescuer
				defer func() { handler = original }()
				before, calls, plans := classifications.Load(), workerCalls.Load(), plannerCalls.Load()
				result := post(owner, map[string]any{field: []planTurn{textTurn("user", "response loop rescue")}, "tools": body["tools"]}, 200)
				if !strings.Contains(result, "planner rescued the answer") || classifications.Load()-before != 1 || workerCalls.Load()-calls != 2 || plannerCalls.Load()-plans != 2 {
					t.Fatalf("unexpected response-loop recovery: %s", result)
				}
			})

			t.Run("watchdog rescue", func(t *testing.T) {
				watched := config
				watched.Watchdog = ReasoningWatchdog{Models: []string{DefaultName}, WindowWords: 4, RescueMessage: "Revise this task."}
				rescuer, err := NewWithOptions(watched, Options{Keys: store})
				if err != nil {
					t.Fatal(err)
				}
				defer rescuer.Close()

				original := handler
				handler = rescuer
				defer func() { handler = original }()
				before, calls, plans := classifications.Load(), workerCalls.Load(), plannerCalls.Load()
				result := post(owner, map[string]any{field: []planTurn{textTurn("user", "watchdog rescue")}, "tools": body["tools"]}, 200)
				if !strings.Contains(result, "planner rescued") || classifications.Load()-before != 2 || workerCalls.Load()-calls != 3 || plannerCalls.Load()-plans != 2 {
					t.Fatalf("unexpected rescue result: %s", result)
				}
			})

			body[field], body["stream"] = []planTurn{textTurn("user", "recall")}, false
			if !strings.Contains(post(owner, body, 200), "recalled") || !strings.Contains(post(sibling, body, 200), "no matches") {
				t.Fatal("cross-chat recall was not isolated by API key")
			}

			body[field] = []planTurn{textTurn("user", "skip planning")}
			logs.Reset()
			post(owner, body, http.StatusBadGateway)
			if !strings.Contains(logs.String(), "planner did not delegate") || strings.Count(logs.String(), "reason=missing_action") != 1 {
				t.Errorf("missing planner validation reason: %s", logs.String())
			}

			if api == ChatAPI {
				sequence := map[string]any{field: []planTurn{textTurn("user", "tool sequence")}, "tools": body["tools"]}
				for index := range 20 {
					var result struct{ Choices []struct{ Message planTurn } }
					if json.Unmarshal([]byte(post(owner, sequence, http.StatusOK)), &result) != nil || len(result.Choices) != 1 || len(result.Choices[0].Message.ToolCalls) != 1 {
						t.Fatalf("lost tool handoff at step %d", index)
					}

					output := textTurn("tool", "next")
					if index == 19 {
						output = textTurn("tool", "finished sequence")
					}

					output.ToolCallID = result.Choices[0].Message.ToolCalls[0].ID
					sequence[field] = append(sequence[field].([]planTurn), result.Choices[0].Message, output)
				}

				if !strings.Contains(post(owner, sequence, http.StatusOK), "sequence complete") {
					t.Error("tool results should resume the existing plan")
				}
			}

			t.Run("resumed component timing", func(t *testing.T) {
				logs.Reset()
				times := handler.router.workers.memberships()[membership{"simple", DefaultName}].worker.latency
				priorSamples := len(times.samples)
				input := map[string]any{field: []planTurn{textTurn("user", "resume timing")}, "tools": body["tools"]}
				var handoff struct {
					Choices []struct{ Message planTurn }
					Output  []struct {
						ID string `json:"call_id"`
					}
				}
				if err := json.Unmarshal([]byte(post(owner, input, 200)), &handoff); err != nil {
					t.Fatal(err)
				}

				if !strings.Contains(logs.String(), `generation role=planner endpoint="astra"`) || strings.Contains(logs.String(), "tok/s") {
					t.Error("expected planner duration without estimated token rates when usage is absent")
				}

				if api == ChatAPI {
					input[field] = []planTurn{{Role: "tool", ToolCallID: handoff.Choices[0].Message.ToolCalls[0].ID, Content: planJSON("private output")}}
				} else {
					input[field] = []any{map[string]string{"type": "function_call_output", "call_id": handoff.Output[0].ID, "output": "private output"}}
				}

				logs.Reset()
				before := plannerCalls.Load()
				post(owner, input, 200)
				for _, expected := range []string{
					"classify_input=resume", `generation role=component endpoint="local"`, "upstream_status=200 elapsed=", "slot_wait=",
					"in=180 out=12", "prefill=251.0tok/s decode=32.0tok/s", `done workload=planner endpoint="local"`,
				} {
					if !strings.Contains(logs.String(), expected) {
						t.Errorf("missing %q from %s", expected, logs.String())
					}
				}

				if plannerCalls.Load() != before || strings.Contains(logs.String(), "private output") {
					t.Error("tool handoff unexpectedly called the planner or exposed private data")
				}

				if len(times.samples) != priorSamples+2 {
					t.Error("fresh and resumed component generations should both update the pool's response times")
				}
			})

			t.Run("read loop", func(t *testing.T) {
				for _, task := range []string{"repeat worker", "repeat planner"} {
					input := map[string]any{field: []planTurn{textTurn("user", task)}, "tools": body["tools"]}
					before := plannerCalls.Load()
					wantReads := 2
					if task == "repeat worker" {
						// One planner read, then the worker's own two attempts.
						wantReads++
					}

					for count := 0; count < wantReads; {
						var handoff struct {
							Choices []struct{ Message planTurn }
							Output  []struct {
								ID string `json:"call_id"`
							}
						}
						if err := json.Unmarshal([]byte(post(owner, input, 200)), &handoff); err != nil {
							t.Fatal(err)
						}

						var results []any
						for _, choice := range handoff.Choices {
							for _, call := range choice.Message.ToolCalls {
								results = append(results, planTurn{Role: "tool", ToolCallID: call.ID, Content: planJSON("evidence")})
							}
						}

						for _, item := range handoff.Output {
							results = append(results, map[string]string{"type": "function_call_output", "call_id": item.ID, "output": "evidence"})
						}

						if len(results) == 0 || count+len(results) > wantReads {
							t.Fatalf("expected %d admitted reads", wantReads)
						}

						count += len(results)
						input[field] = results
					}

					logs.Reset()
					input["stream"] = true
					answer := post(owner, input, 200)
					if strings.Contains(answer, callPrefix) || !strings.Contains(logs.String(), "reads_denied=") {
						t.Fatal("denied call reached client or was not logged")
					}

					if task == "repeat worker" && !strings.Contains(answer, "used existing evidence") {
						t.Fatal("worker did not receive the local denial")
					}

					if task == "repeat planner" && (!strings.Contains(answer, "read_loop.max_identical = 2") ||
						!strings.Contains(logs.String(), "read_limit=max_identical:2") || plannerCalls.Load()-before != 4) {
						t.Fatal("planner did not stop after one correction")
					}
				}
			})

			limitKey := "max_completion_tokens"
			if api == ResponsesAPI {
				limitKey = "max_output_tokens"
			}

			logs.Reset()
			rescue := map[string]any{field: []planTurn{textTurn("user", "output rescue")}, "tools": body["tools"], "stream": true}
			if result := post(owner, rescue, http.StatusOK); !strings.Contains(result, "recovered output") || strings.Contains(result+logs.String(), "private partial") || !strings.Contains(logs.String(), "output_recovery") {
				t.Fatal("planner did not recover the truncated worker")
			}

			handler.router.planning.OutputRecoveries = new(0)
			logs.Reset()
			limited := map[string]any{field: []planTurn{user}, "tools": body["tools"], limitKey: 16384, "stream": true}
			response := post(owner, limited, http.StatusBadRequest)
			_, failure, _ := strings.Cut(logs.String(), "failed workload=")
			for _, field := range []string{`endpoint="` + DefaultName + `"`, "role=component", "round=2", "api=chat/completions", "limit=16384", "limited_by=client", "in=319", "out=16384", "reasoning=12000"} {
				if !strings.Contains(failure, field) {
					t.Errorf("missing %q in %s", field, failure)
				}
			}

			if strings.Contains(response+logs.String(), "private partial") || strings.Contains(response, callPrefix) || !strings.Contains(response, "completion_token_limit") || !strings.Contains(response, "A delegated component") {
				t.Fatal("truncation should fail before any pending tool call or partial text is sent")
			}

			reject.Store("unsupported counter")
			logs.Reset()
			before := plannerCalls.Load()
			response = post(owner, body, http.StatusBadGateway)
			_, failure, _ = strings.Cut(logs.String(), "failed workload=")
			if plannerCalls.Load() != before || !strings.Contains(failure, `endpoint="astra"`) ||
				!strings.Contains(failure, "does not support the input token count endpoint") || strings.Contains(failure+response, "private") {
				t.Fatalf("missing or unsafe HTTP 200 count failure diagnostic: %s", failure)
			}

			expireQuota := func() {
				workers := handler.router.workers
				workers.mu.Lock()
				defer workers.mu.Unlock()
				now := workers.now().Add(time.Duration(workers.runtime.QuotaCooldown))
				workers.now = func() time.Time { return now }
			}
			for _, upstream := range []string{openai.CountAPI, ChatAPI} {
				reject.Store("quota:/astra/" + upstream)
				logs.Reset()
				quota := post(owner, body, http.StatusPaymentRequired)
				if !strings.Contains(quota, `"code":"insufficient_quota"`) || !strings.Contains(quota, `"retryable":false`) || !strings.Contains(quota, "credits") || strings.Contains(quota+logs.String(), "private provider text") {
					t.Fatalf("expected sanitized provider quota error for %s: %s", upstream, quota)
				}

				reject.Store("/astra/" + upstream)
				post(owner, body, http.StatusPaymentRequired)
				expireQuota()
				logs.Reset()
				response := post(owner, body, http.StatusBadGateway)
				_, reason, _ := strings.Cut(logs.String(), "stage=planner reason=")
				for _, detail := range []string{upstream, "HTTP 400", "type=invalid_request_error", "code=unsupported_parameter", "param=tool_choice"} {
					if !strings.Contains(reason, detail) {
						t.Errorf("missing %q in planner failure: %s", detail, logs.String())
					}
				}

				if strings.Contains(logs.String()+response, "private provider text") || strings.Contains(logs.String(), "skip planning") || strings.Contains(response, "unsupported_parameter") {
					t.Error("planner failure exposed private text")
				}
			}

			body[field] = []planTurn{textTurn("user", "classify this")}
			for _, route := range []string{"/classifier/", "/worker/"} {
				reject.Store("quota:" + route + ChatAPI)
				response := post(owner, body, http.StatusPaymentRequired)
				if !strings.Contains(response, `"code":"insufficient_quota"`) || strings.Contains(response, "private provider text") {
					t.Fatalf("missing quota error from %s: %s", route, response)
				}

				expireQuota()
			}

			reject.Store("/classifier/" + ChatAPI)
			logs.Reset()
			post(owner, body, http.StatusBadGateway)
			if !strings.Contains(logs.String(), "component classifier") || !strings.Contains(logs.String(), "classifier returned HTTP 400") {
				t.Errorf("missing component classifier failure: %s", logs.String())
			}

			t.Run("planner context retry", func(t *testing.T) {
				reject.Store("")
				profile := config
				profile.Pools = append([]PoolConfig(nil), config.Pools...)
				small := *profile.Model("astra")
				small.Name, small.BaseURL = "small-planner", mock.URL+"/small-planner"
				small.ContextTokens, small.MaxOutputTokens, small.TokenCounter = 128, 64, openai.Cl100kCount
				profile.Models = append(profile.Models, small)
				profile.Pool(plannerPool).Members = []Member{
					{Model: small.Name, Settings: Settings{Priority: new(1)}},
					{Model: "astra", Settings: Settings{Priority: new(2)}},
				}
				logs.Reset()
				alternate, err := NewWithOptions(profile, Options{Keys: store, Logger: log.New(&logs, "", 0)})
				if err != nil {
					t.Fatal(err)
				}

				defer alternate.Close()
				original := handler
				handler = alternate
				defer func() { handler = original }()
				plans, attempts := plannerCalls.Load(), classifications.Load()
				input := map[string]any{field: []planTurn{textTurn("user", "tool sequence")}, "tools": json.RawMessage(tool)}
				result := post(owner, input, http.StatusOK)
				if plannerCalls.Load()-plans != 1 || classifications.Load() != attempts || !strings.Contains(result, callPrefix) ||
					!strings.Contains(logs.String(), `context_retry previous="small-planner" pool="planner" endpoint="astra"`) ||
					!strings.Contains(logs.String(), `done workload=planner endpoint="astra"`) {
					t.Fatalf("unexpected planner retry: %s", logs.String())
				}
			})

			t.Run("NPU generation error", func(t *testing.T) {
				reject.Store("NPU generation error")
				handler.router.workers.classifiers.slots[0].worker.NPU = &npu.Config{}
				logs.Reset()
				plans, attempts, calls := plannerCalls.Load(), classifications.Load(), workerCalls.Load()
				input := map[string]any{field: []planTurn{textTurn("user", "classify this")}, "tools": json.RawMessage(tool)}
				result := post(owner, input, http.StatusOK)
				if plannerCalls.Load()-plans != 1 || classifications.Load()-attempts != 3 || fallbackCalls.Load() != 1 || workerCalls.Load()-calls != 1 ||
					strings.Count(result, callPrefix) != 2 || strings.Count(logs.String(), "retry=npu") != 2 ||
					!strings.Contains(logs.String(), "retry=local_standard") || strings.Contains(result+logs.String(), "private NPU failure") {
					t.Fatalf("unexpected component recovery: %s", logs.String())
				}
			})

			if err := handler.Close(); err != nil {
				t.Fatal(err)
			}

			if entries, err := os.ReadDir(config.PlannerCache.Directory); err != nil || len(entries) != 0 {
				t.Fatal("handler did not remove the cache")
			}
		})
	}
}

func TestPlannerIntent(t *testing.T) {
	for _, invalid := range []PlannerPolicy{
		{MissingToolState: "retry"},
		{RecoveryPrompt: " "},
		{RecoveryReply: "\t"},
		{MaxQueuedCalls: -1},
		{ToolCallRetries: new(-1)},
		{ToolCallRetryPrompt: " "},
		{OutputRecoveries: new(-1)},
		{CapacityRecoveries: new(-1)},
		{CapacityPrompt: " "},
		{OutputRecoveryPrompt: " "},
	} {
		if _, err := invalid.compile(); err == nil {
			t.Fatalf("accepted invalid planner recovery policy: %+v", invalid)
		}
	}

	policy, err := (PlannerPolicy{}).compile()
	if err != nil {
		t.Fatal(err)
	}

	for _, request := range []string{"Please continue until completion", "Do not stop until you're finished.", "Implement it and keep going until done!", "<userRequest>Work until it's complete</userRequest>"} {
		if !policy.finish.MatchString(userRequest(request)) {
			t.Errorf("missed instruction: %s", request)
		}
	}

	for _, request := range []string{"Don't keep going until done", "Avoid saying 'keep going until done'", "keep going until done?", "continue", "Keep going until done. <userRequest>Pause</userRequest>"} {
		if policy.finish.MatchString(userRequest(request)) {
			t.Errorf("unexpected authorization: %s", request)
		}
	}

	for _, bad := range []PlannerPolicy{{SoftRounds: new(-1)}, {ContinuePattern: "["}, {FinishPattern: ".*"}, {ReadPageBytes: 1}} {
		if _, err := bad.compile(); err == nil {
			t.Error("accepted invalid planner policy")
		}
	}
}

func TestPlannerCheckpoint(t *testing.T) {
	var failNext atomic.Bool
	provider := httptest.NewServer(http.HandlerFunc(func(out http.ResponseWriter, req *http.Request) {
		var body struct{ Messages []planTurn }
		if json.NewDecoder(req.Body).Decode(&body) != nil || req.Header.Get(RunHeader) != "" || req.Header.Get(ResumeHeader) != "" {
			t.Error("invalid upstream request or leaked local controls")
		}

		if failNext.Swap(false) {
			out.WriteHeader(http.StatusServiceUnavailable)
			return
		}

		var lookups int
		for _, turn := range body.Messages {
			if turn.Role == "tool" {
				lookups++
			}
		}

		if lookups == 0 && strings.HasPrefix(turnText(body.Messages[1]), "Use client") {
			fmt.Fprint(out, `{"choices":[{"message":{"tool_calls":[{"id":"client","type":"function","function":{"name":"read","arguments":"{}"}}]}}]}`)
			return
		}

		if lookups == 2 {
			fmt.Fprint(out, `{"choices":[{"message":{"content":"final answer"}}]}`)
			return
		}

		fmt.Fprintf(out, `{"choices":[{"message":{"tool_calls":[{"id":"search%d","type":"function","function":{"name":"llmgw_search","arguments":"{\"query\":\"private-query\"}"}}]}}]}`, lookups)
	}))
	defer provider.Close()
	config := DefaultConfig()
	config.Router.Default = legacyRouting
	config.Model("classifier").BaseURL = provider.URL
	store := testVault(t, &config)
	config.Planner.SoftRounds = new(1)
	config.PlannerCache = config.PlannerCache.WithDefaults()
	config.PlannerCache.Persistent, config.PlannerCache.Directory = new(true), t.TempDir()
	config.Model(DefaultName).BaseURL = provider.URL
	config.Pools = append(config.Pools, PoolConfig{Name: plannerPool, Members: []Member{{Model: DefaultName}}})
	handler, err := NewWithOptions(config, Options{Keys: store})
	if err != nil {
		t.Fatal(err)
	}

	defer func() { handler.Close() }()
	issue := func(name string) string {
		token, err := store.IssueFor("test", name, 0, false)
		if err != nil {
			t.Fatal(err)
		}

		return "Bearer " + string(token)
	}
	owner, sibling := issue("owner"), issue("sibling")
	for _, api := range []string{ChatAPI, ResponsesAPI} {
		t.Run(api, func(t *testing.T) {
			post := func(auth string, turns []planTurn, mode, handle string, stream bool, want int) *httptest.ResponseRecorder {
				t.Helper()
				body := map[string]any{"stream": stream}
				if api == ChatAPI {
					body["messages"] = turns
				} else {
					body["input"] = turns
				}

				if len(turns) == 1 && handle == "" {
					if api == ChatAPI {
						body["tools"] = json.RawMessage(`[{"type":"function","function":{"name":"read"}}]`)
					} else {
						body["tools"] = json.RawMessage(`[{"type":"function","name":"read"}]`)
					}
				}

				req := httptest.NewRequest(http.MethodPost, "/v1/"+api, strings.NewReader(string(planJSON(body))))
				req.Header.Set("Authorization", auth)
				req.Header.Set(RunHeader, mode)
				req.Header.Set(ResumeHeader, handle)
				out := httptest.NewRecorder()
				handler.ServeHTTP(out, req)
				if out.Code != want {
					t.Fatalf("unexpected HTTP %d: %s", out.Code, out.Body.String())
				}

				return out
			}

			turns := []planTurn{textTurn("user", "Review deployment")}
			post(owner, turns, "unknown", "", false, 400)
			old := post(sibling, turns, "", "", false, http.StatusOK).Header().Get(ResumeHeader)
			rotated, err := store.IssueFor("test", "sibling", 0, true)
			if err != nil || old == "" {
				t.Fatal("could not rotate a key with a pending checkpoint")
			}

			post(sibling, turns, "", old, false, http.StatusUnauthorized)
			sibling = "Bearer " + string(rotated)
			post(sibling, turns, "", old, false, http.StatusGone)
			first := post(owner, turns, "", "", false, 200)
			var reply struct {
				Choices []struct{ Message planTurn }
				Output  []planTurn
			}
			if json.Unmarshal(first.Body.Bytes(), &reply) != nil || first.Header().Get(ResumeHeader) == "" || strings.Contains(first.Body.String(), "private-query") || strings.Contains(first.Body.String(), "round") || !strings.Contains(first.Body.String(), "Review deployment") {
				t.Fatalf("invalid progress reply: %s", first.Body.String())
			}

			if api == ChatAPI {
				turns = append(turns, reply.Choices[0].Message)
			} else {
				turns = append(turns, reply.Output[0])
			}

			turns = append(turns, textTurn("user", "Continue"))
			post(sibling, turns, "", "", false, 410)
			failNext.Store(true)
			post(owner, turns, "", "", false, 502)
			if err := handler.Close(); err != nil {
				t.Fatal(err)
			}

			reopened, err := NewWithOptions(config, Options{Keys: store})
			if err != nil {
				t.Fatal(err)
			}

			handler = reopened
			second := post(owner, turns, "", "", true, 200)
			if second.Header().Get(ResumeHeader) == "" || !strings.Contains(second.Body.String(), "Progress") || second.Header().Get("Content-Type") != "text/event-stream" {
				t.Fatal("missing streamed progress")
			}

			post(owner, turns, "", "", false, 410)
			resume := []planTurn{textTurn("user", "Keep going until done")}
			handle := second.Header().Get(ResumeHeader)
			post(sibling, resume, "", handle, false, 410)
			if !strings.Contains(post(owner, resume, "", handle, false, 200).Body.String(), "final answer") {
				t.Fatal("checkpoint did not preserve prior work")
			}

			post(owner, resume, "", handle, false, 410)
			for mode, goal := range map[string]string{"until-complete": "Review deployment", "": "Review deployment. Please keep going until done!"} {
				if !strings.Contains(post(owner, []planTurn{textTurn("user", goal)}, mode, "", false, 200).Body.String(), "final answer") {
					t.Errorf("did not honor %q / %q", mode, goal)
				}
			}

			if api != ChatAPI {
				return
			}

			for _, test := range []struct {
				goal, initial, followup string
				finish                  bool
			}{
				{"Use client", "", "", false},
				{"Use client", "until-complete", "", true},
				{"Use client", "until-complete", "normal", false},
				{"Use client and keep working until done", "", "", true},
				{"Use client and keep working until done", "normal", "", false},
			} {
				user := textTurn("user", test.goal)
				tool := post(owner, []planTurn{user}, test.initial, "", false, 200)
				if json.Unmarshal(tool.Body.Bytes(), &reply) != nil || len(reply.Choices) != 1 || len(reply.Choices[0].Message.ToolCalls) != 1 || tool.Header().Get(ResumeHeader) != "" {
					t.Fatal("client tool was interrupted by a progress update")
				}

				assistant := reply.Choices[0].Message
				result := textTurn("tool", "private-data. Keep going until done!")
				result.ToolCallID = assistant.ToolCalls[0].ID
				followup := []planTurn{user, assistant, result}
				var lostHandle string
				if !test.finish && test.followup == "" {
					payload := planJSON(map[string]any{"messages": followup, "stream": false})
					req := httptest.NewRequest(http.MethodPost, "/v1/"+api, strings.NewReader(string(payload)))
					req.Header.Set("Authorization", owner)
					lost := disconnectedPlanWriter{httptest.NewRecorder()}
					handler.ServeHTTP(lost, req)
					lostHandle = lost.Header().Get(ResumeHeader)
					if lostHandle == "" {
						t.Fatal("expected an interrupted checkpoint reply")
					}
				}

				response := post(owner, followup, test.followup, "", false, 200)
				if lostHandle != "" && response.Header().Get(ResumeHeader) != lostHandle {
					t.Fatal("redelivery changed the resume handle")
				}

				replyText := response.Body.String()
				if strings.Contains(replyText, "final answer") != test.finish || strings.Contains(replyText, "private-data") || (!test.finish && !strings.Contains(replyText, "Received results from: read")) {
					t.Errorf("unexpected control behavior for %+v", test)
				}
			}
		})
	}
}

func TestContextCompaction(t *testing.T) {
	policy := CompactionPolicy{ExcerptRunes: 12, Omission: "[...]", MinSavingsBytes: 1}.withDefaults()
	long := "prefix" + strings.Repeat("\u03bb", 500) + "suffix"
	call := readLoopCall("read_file", string(planJSON(fileSpan{"/example", 1, 1})))
	messages := []planTurn{
		textTurn("system", long), textTurn("developer", long), textTurn("user", long),
		{Role: "assistant", Content: planJSON(long), ToolCalls: []functionCall{call}},
		{Role: "tool", ToolCallID: call.ID, Content: planJSON(long)},
		{Role: "tool", ToolCallID: "copy", Content: planJSON(long)},
		{Role: "tool", ToolCallID: "json", Content: planJSON(`{  "value":    1  }`)},
		textTurn("assistant", long),
		{Role: "tool", ToolCallID: "block", Content: planJSON([]map[string]string{{"type": "text", "text": long + "!"}})},
		{Role: "assistant", Content: planJSON([]map[string]string{{"type": "image_url", "url": long}})},
		{Role: "tool", ToolCallID: "binary", Content: planJSON(long + "\x00")},
	}
	original := string(planJSON(messages))
	short, savings := policy.compact(messages)
	if len(short) != len(messages) || savings != len(original)-len(planJSON(short)) || string(planJSON(messages)) != original {
		t.Fatal("compaction changed the source history, turn indexes or measured size incorrectly")
	}

	for _, index := range []int{0, 1, 2, 3, 9, 10} {
		if string(planJSON(short[index])) != string(planJSON(messages[index])) {
			t.Fatal("changed instructions, user input, a tool call or a multimodal block")
		}
	}

	if turnText(short[4]) != "prefix[...]suffix" || short[4].ToolCallID != call.ID || !strings.Contains(turnText(short[5]), call.ID) || turnText(short[6]) != `{"value":1}` || turnText(short[7]) != "prefix[...]suffix" || turnText(short[8]) != "prefix[...]uffix!" {
		t.Fatal("expected tool and assistant excerpts, compact JSON and a duplicate reference")
	}

	policy.Retries = new(0)
	plan := planState{}
	if plan.compactRetry(t.Context(), policy, messages, nil, &requestLog{}) != nil || plan.Compactions != 0 {
		t.Fatal("disabled compaction consumed a retry")
	}

	policy.Methods = []string{compaction.JSON}
	if limited, saved := policy.compact(messages); saved == 0 || turnText(limited[4]) != long || turnText(limited[7]) != long {
		t.Fatal("unselected methods changed plain text")
	}

	policy.MinSavingsBytes = 1024
	if limited, _ := policy.compact(messages); limited != nil {
		t.Fatal("insufficient savings must not trigger a retry")
	}
}

func TestProviderOutputRecovery(t *testing.T) {
	const prompt = "Give a concise answer with a single next action."
	const marker = "[shortened]"
	longResult := "start" + strings.Repeat("private tool data ", 256) + "end"
	var calls atomic.Int32
	provider := httptest.NewServer(http.HandlerFunc(func(out http.ResponseWriter, req *http.Request) {
		var body struct {
			Messages []planTurn
			Limit    *int `json:"max_completion_tokens"`
		}
		if json.NewDecoder(req.Body).Decode(&body) != nil || len(body.Messages) < 2 || body.Limit != nil {
			t.Error("expected a planner turn with no gateway output cap")
			return
		}

		attempt := calls.Add(1)
		if strings.Contains(turnText(body.Messages[0]), prompt) != (attempt == 2) || strings.Contains(string(planJSON(body.Messages)), "partial text") {
			t.Error("recovery instructions or partial output leaked into other turns")
		}

		switch attempt {
		case 1, 3, 5:
			if attempt > 1 && turnText(body.Messages[3]) != longResult {
				t.Error("the retry changed the saved tool result")
			}

			fmt.Fprint(out, `{"choices":[{"finish_reason":"length","message":{"content":"partial text"}}]}`)

		case 2, 4:
			if attempt == 4 && (len(body.Messages) != 4 || body.Messages[3].ToolCallID != "call-read_file" || !strings.Contains(turnText(body.Messages[3]), marker) || len(turnText(body.Messages[3])) >= len(longResult)) {
				t.Error("missing compacted result or original call ID")
			}

			call := readLoopCall("read_file", string(planJSON(fileSpan{"/workspace/example.go", int(attempt), int(attempt)})))
			if attempt == 4 {
				call.ID = "second"
			}

			sendPlan(out, ChatAPI, false, planTurn{Role: "assistant", ToolCalls: []functionCall{call}})

		default:
			t.Error("tool continuation reset the output recovery budget")
		}
	}))
	defer provider.Close()

	config := DefaultConfig()
	config.Router.Default = legacyRouting
	config.Model("classifier").BaseURL = provider.URL
	config.Model(DefaultName).BaseURL = provider.URL
	store := testVault(t, &config)
	config.Planner.OutputRecoveryPrompt = prompt
	config.Planner.Compaction.Omission = marker
	worker := *config.Model(DefaultName)
	worker.Name, worker.BaseURL = "coordinator", provider.URL
	worker.ContextTokens, worker.MaxOutputTokens = 0, 0
	config.Models = append(config.Models, worker)
	config.Pools = append(config.Pools, PoolConfig{Name: plannerPool, Members: []Member{{Model: worker.Name}}})
	var logs strings.Builder
	handler, err := NewWithOptions(config, Options{Keys: store, Logger: log.New(&logs, "", 0)})
	if err != nil {
		t.Fatal(err)
	}
	defer handler.Close()

	token, err := store.IssueFor("alice", "editor", 0, false)
	if err != nil {
		t.Fatal(err)
	}

	post := func(messages ...planTurn) *httptest.ResponseRecorder {
		body := planJSON(map[string]any{"messages": messages, "tools": fileTools()})
		req := httptest.NewRequest(http.MethodPost, "/v1/"+ChatAPI, strings.NewReader(string(body)))
		req.Header.Set("Authorization", "Bearer "+string(token))
		out := httptest.NewRecorder()
		handler.ServeHTTP(out, req)
		return out
	}

	user := textTurn("user", "inspect the input")
	out := post(user)
	var reply struct{ Choices []struct{ Message planTurn } }
	if out.Code != http.StatusOK || calls.Load() != 2 || json.Unmarshal(out.Body.Bytes(), &reply) != nil || len(reply.Choices) != 1 || len(reply.Choices[0].Message.ToolCalls) != 1 {
		t.Fatalf("expected a recovered tool handoff: %d %s", out.Code, out.Body.String())
	}

	assistant := reply.Choices[0].Message
	result := textTurn("tool", longResult)
	result.ToolCallID = assistant.ToolCalls[0].ID
	out = post(user, assistant, result)
	if out.Code != http.StatusOK || calls.Load() != 4 || json.Unmarshal(out.Body.Bytes(), &reply) != nil || len(reply.Choices) != 1 || len(reply.Choices[0].Message.ToolCalls) != 1 {
		t.Fatalf("expected a recovered handoff after compaction: %d %s", out.Code, out.Body.String())
	}

	second := reply.Choices[0].Message
	output := textTurn("tool", "second result")
	output.ToolCallID = second.ToolCalls[0].ID
	out = post(user, assistant, result, second, output)
	if out.Code != http.StatusBadRequest || calls.Load() != 5 || !strings.Contains(out.Body.String(), "provider's output limit") || !strings.Contains(out.Body.String(), completionLimitCode) {
		t.Fatalf("expected provider limit after one recovery and one compaction: %d %s", out.Code, out.Body.String())
	}

	if strings.Count(logs.String(), "output_recovery ") != 1 || strings.Count(logs.String(), "context_compaction ") != 1 || !strings.Contains(logs.String(), "limited_by=provider") || strings.Contains(logs.String()+out.Body.String(), "partial text") || strings.Contains(logs.String(), "private tool data") {
		t.Fatal("missing or unsafe recovery diagnostics")
	}
}

func TestPlannerInputCompatibility(t *testing.T) {
	for _, test := range []struct {
		name, param               string
		chat, disableTools, retry bool
	}{
		{"dual API", "input", true, false, true},
		{"Responses only", "input", false, false, false},
		{"Chat tools disabled", "input", true, true, false},
		{"fallback disabled", "input", true, false, false},
		{"unrelated parameter", "tools", true, false, false},
	} {
		t.Run(test.name, func(t *testing.T) {
			var responses, chats atomic.Int32
			provider := httptest.NewServer(http.HandlerFunc(func(out http.ResponseWriter, req *http.Request) {
				var body map[string]json.RawMessage
				if err := json.NewDecoder(req.Body).Decode(&body); err != nil {
					t.Error(err)
					return
				}

				switch req.URL.Path {
				case "/" + ResponsesAPI:
					responses.Add(1)
					out.WriteHeader(http.StatusBadRequest)
					fmt.Fprintf(out, `{"error":{"type":"invalid_request_error","code":"invalid_union","param":%q,"message":"private diagnostic"}}`, test.param)
				case "/" + ChatAPI:
					chats.Add(1)
					if body["input"] != nil || body["include"] != nil || body["max_output_tokens"] != nil || string(body["max_completion_tokens"]) != "128" ||
						!strings.Contains(string(body["messages"]), `"tool_call_id":"call-read_file"`) || body["tools"] == nil {
						t.Error("Chat retry lost tool history or reused the Responses payload")
					}

					workflowReply(out, "recovered")
				default:
					t.Errorf("unexpected endpoint %s", req.URL.Path)
				}
			}))
			defer provider.Close()
			config := DefaultConfig()
			if test.name == "fallback disabled" {
				config.Planner.ChatInputFallback = new(false)
			}

			model := *config.Model(DefaultName)
			model.Name, model.BaseURL, model.PlanningAPI = "coordinator", provider.URL, ResponsesAPI
			model.APIs = []string{ResponsesAPI}
			if test.chat {
				model.APIs = append(model.APIs, ChatAPI)
			}

			model.DisableChatTools = test.disableTools
			model.ContextTokens, model.MaxOutputTokens = 0, 128
			config.Models = append(config.Models, model)
			config.Pools = append(config.Pools, PoolConfig{Name: plannerPool, Members: []Member{{Model: model.Name}}})
			gateway := router{workers: newPool(config), planning: planningPolicy{PlannerPolicy: config.Planner.withDefaults()}}
			needs := requirements{planning: true, chatTools: true}
			worker, release, err := gateway.workers.acquirePlanner(t.Context(), ResponsesAPI, needs)
			if err != nil {
				t.Fatal(err)
			}

			selected := reservation{worker: worker, release: release, facts: requestFacts{API: ResponsesAPI}}
			call := readLoopCall("read_file", `{}`)
			messages := []planTurn{textTurn("user", "inspect"), {Role: "assistant", ToolCalls: []functionCall{call}}, {Role: "tool", ToolCallID: call.ID, Content: planJSON("result")}}
			body := map[string]json.RawMessage{"messages": planJSON(messages), "tools": planJSON(fileTools())}
			turn, status, err := gateway.complete(t.Context(), &selected, body, &needs, &responseHistory{}, &requestLog{})
			if responses.Load() != 1 || gateway.workers.models[model.Name].active != 0 {
				t.Fatal("expected a single Responses attempt and a released reservation")
			}

			if test.retry {
				if err != nil || status != 0 || chats.Load() != 1 || turnText(turn) != "recovered" {
					t.Fatalf("expected one Chat recovery, got %d attempts, status %d: %v",
						chats.Load(),
						status,
						err)
				}
			} else if err == nil || status != http.StatusBadGateway || chats.Load() != 0 {
				t.Fatal("unexpected Chat retry for a restricted route or unrelated failure")
			}
		})
	}
}

func TestResponsesPlanner(t *testing.T) {
	var calls atomic.Int32
	var counts atomic.Int32
	provider := httptest.NewServer(http.HandlerFunc(func(out http.ResponseWriter, req *http.Request) {
		var body map[string]json.RawMessage
		if err := json.NewDecoder(req.Body).Decode(&body); err != nil {
			t.Error(err)
			return
		}

		if string(body["reasoning"]) != `{"effort":"xhigh"}` || body["reasoning_effort"] != nil || body["input"] == nil || body["messages"] != nil {
			t.Error("expected a Responses request with xhigh reasoning")
		}

		path := req.URL.Path
		if calls.Load() == 5 {
			if !strings.HasPrefix(path, "/ordinary/") {
				t.Error("missing-state recovery used the initial planner")
			}

			path = strings.TrimPrefix(path, "/ordinary")
		}

		if path == "/"+openai.CountAPI {
			counts.Add(1)
			fmt.Fprint(out, `{"input_tokens":1500}`)
			return
		}

		if path != "/"+ResponsesAPI || string(body["store"]) != "false" || string(body["max_output_tokens"]) != "16384" {
			t.Error("expected a stateless, budgeted Responses generation")
		}

		switch calls.Add(1) {
		case 1:
			if string(body["tool_choice"]) != `"required"` || !strings.Contains(string(body["tools"]), `"name":"llmgw_search"`) {
				t.Error("missing required planner tools")
			}

			if string(body["stream"]) != "true" {
				t.Error("expected tracked planner to stream upstream")
			}

			out.Header().Set("Content-Type", "text/event-stream")
			fmt.Fprint(out, `data: {"type":"response.output_item.added","item":{"type":"reasoning"}}

data: {"type":"response.reasoning_summary_text.delta","delta":"private planner reasoning"}

data: {"type":"response.completed","response":{"status":"completed","output":[{"type":"reasoning","id":"rs_test","summary":[],"encrypted_content":"opaque-test"},{"type":"function_call","id":"fc_lookup","call_id":"call_lookup","name":"llmgw_search","arguments":"{\"query\":\"test\"}"}]}}

`)
		case 2:
			if string(body["stream"]) != "false" {
				t.Error("disabled upstream progress changed the buffered request")
			}

			if !strings.Contains(string(body["input"]), `"type":"function_call_output"`) || strings.Count(string(body["input"]), `"call_id":"call_lookup"`) != 2 || !strings.Contains(string(body["input"]), "opaque-test") {
				t.Error("missing matching function call and output")
			}

			fmt.Fprint(out, `{"status":"completed","output":[{"type":"function_call","id":"fc_client","call_id":"call_client","name":"read","arguments":"{}"}]}`)
		case 3:
			if string(body["stream"]) != "true" {
				t.Error("expected a streaming request for the JSON fallback")
			}

			if strings.Count(string(body["input"]), `"call_id":"call_client"`) != 2 || !strings.Contains(string(body["input"]), "opaque-test") || !strings.Contains(string(body["input"]), "client data") {
				t.Error("client continuation lost provider history")
			}

			fmt.Fprint(out, `{"status":"completed","output":[{"type":"message","role":"assistant","content":[{"type":"output_text","text":"synthesized"}]}]}`)
		case 4:
			fmt.Fprint(out, `{"status":"incomplete","incomplete_details":{"reason":"max_output_tokens"},"usage":{"input_tokens":1500,"output_tokens":16384,"output_tokens_details":{"reasoning_tokens":16384}},"output":[{"type":"function_call","call_id":"partial-call","name":"read","arguments":"{}"}]}`)
		case 5:
			if !strings.Contains(string(body["input"]), defaultOutputRecoveryPrompt) || strings.Contains(string(body["input"]), "partial-call") || string(body["tool_choice"]) != `"required"` {
				t.Error("output recovery lost first-action constraint or replayed partial calls")
			}

			fmt.Fprint(out, `{"status":"completed","usage":{"input_tokens":1500,"output_tokens":16384,"output_tokens_details":{"reasoning_tokens":16384}},"output":[{"type":"reasoning","summary":[]}]}`)
		case 6:
			input := string(body["input"])
			if strings.Count(input, callPrefix) != 2 || !strings.Contains(input, "client data") || !strings.Contains(input, "rebuild public work") || strings.Contains(input, "opaque-test") || strings.Contains(input, "call_lookup") || body["tool_choice"] != nil {
				t.Error("recovery must use only public calls and outputs without requiring another action")
			}

			fmt.Fprint(out, `{"status":"completed","output":[{"type":"message","role":"assistant","content":[{"type":"output_text","text":"recovered with Responses"}]}]}`)
		default:
			t.Error("unexpected additional model call")
		}
	}))
	defer provider.Close()

	config := DefaultConfig()
	config.Router.Default = legacyRouting
	config.Model("classifier").BaseURL = provider.URL
	config.Model(DefaultName).BaseURL = provider.URL
	store := testVault(t, &config)
	config.Planner.SoftRounds = new(1)
	config.PlannerCache = config.PlannerCache.WithDefaults()
	config.PlannerCache.Persistent, config.PlannerCache.Directory = new(true), t.TempDir()
	astra := *config.Model(DefaultName)
	astra.Name, astra.BaseURL, astra.APIs = "astra", provider.URL, []string{ChatAPI}
	astra.PlanningAPI = ResponsesAPI
	astra.DisableChatTools = true
	astra.ReasoningEffort = "xhigh"
	astra.ContextTokens, astra.MaxOutputTokens = 272000, 16384
	config.Models = append(config.Models, astra)
	config.Pool(exceptionalPool).Members = []Member{{Model: "astra"}}
	config.Pools = append(config.Pools, PoolConfig{Name: plannerPool, Members: []Member{{Model: "astra"}}})
	var logs strings.Builder
	handler, err := NewWithOptions(config, Options{Keys: store, Logger: log.New(&logs, "", 0)})
	if err != nil {
		t.Fatal(err)
	}
	defer handler.Close()

	token, err := store.IssueFor("alice", "planner", 0, false)
	if err != nil {
		t.Fatal(err)
	}

	const input = `{"messages":[{"role":"user","content":"look up test"}],"tools":[{"type":"function","function":{"name":"read","parameters":{"type":"object"}}}]}`
	req := httptest.NewRequest(http.MethodPost, "/v1/"+ChatAPI, strings.NewReader(input))
	req.Header.Set("Authorization", "Bearer "+string(token))
	out := httptest.NewRecorder()
	handler.ServeHTTP(out, req)
	handle := out.Header().Get(ResumeHeader)
	if out.Code != http.StatusOK || calls.Load() != 1 || handle == "" || strings.Contains(out.Body.String(), "opaque-test") || strings.Contains(out.Body.String(), "private planner reasoning") {
		t.Fatal("native replay not checkpointed privately")
	}

	config.Planner.StreamUpstreamResponses = new(false)
	restart := func() {
		t.Helper()
		if err := handler.Close(); err != nil {
			t.Fatal(err)
		}

		reopened, err := config.APIKeys.Open(nil)
		if err != nil {
			t.Fatal(err)
		}

		handler, err = NewWithOptions(config, Options{Keys: reopened, Logger: log.New(&logs, "", 0)})
		if err != nil {
			t.Fatal(err)
		}

		t.Cleanup(func() { handler.Close() })
	}
	restart()
	req = httptest.NewRequest(http.MethodPost, "/v1/"+ChatAPI, strings.NewReader(`{"messages":[{"role":"user","content":"continue"}]}`))
	req.Header.Set("Authorization", "Bearer "+string(token))
	req.Header.Set(ResumeHeader, handle)
	out = httptest.NewRecorder()
	handler.ServeHTTP(out, req)
	var first struct{ Choices []struct{ Message planTurn } }
	if out.Code != http.StatusOK || json.Unmarshal(out.Body.Bytes(), &first) != nil || len(first.Choices) != 1 || len(first.Choices[0].Message.ToolCalls) != 1 || strings.Contains(out.Body.String(), "opaque-test") {
		t.Fatalf("unexpected client tool request: %d %s", out.Code, out.Body.String())
	}

	output := textTurn("tool", "client data")
	output.ToolCallID = first.Choices[0].Message.ToolCalls[0].ID
	config.Planner.StreamUpstreamResponses = nil
	restart()
	continuation := planJSON(map[string]any{"messages": []planTurn{textTurn("user", "look up test"), first.Choices[0].Message, output}})
	req = httptest.NewRequest(http.MethodPost, "/v1/"+ChatAPI, strings.NewReader(string(continuation)))
	req.Header.Set("Authorization", "Bearer "+string(token))
	out = httptest.NewRecorder()
	handler.ServeHTTP(out, req)
	if out.Code != http.StatusOK || calls.Load() != 3 || counts.Load() != 3 || !strings.Contains(out.Body.String(), `"choices"`) || !strings.Contains(out.Body.String(), "synthesized") {
		t.Fatalf("unexpected Chat response: %d %s", out.Code, out.Body.String())
	}

	if strings.Count(logs.String(), "api=responses effort=xhigh") != 3 || strings.Contains(logs.String(), "opaque-test") {
		t.Errorf("unexpected planner diagnostics: %s", logs.String())
	}

	restart()
	req = httptest.NewRequest(http.MethodPost, "/v1/"+ChatAPI, strings.NewReader(string(continuation)))
	req.Header.Set("Authorization", "Bearer "+string(token))
	out = httptest.NewRecorder()
	handler.ServeHTTP(out, req)
	if out.Code != http.StatusGone || calls.Load() != 3 {
		t.Fatal("a previously consumed tool result was accepted after restart")
	}

	logs.Reset()
	req = httptest.NewRequest(http.MethodPost, "/v1/"+ChatAPI, strings.NewReader(input))
	req.Header.Set("Authorization", "Bearer "+string(token))
	out = httptest.NewRecorder()
	handler.ServeHTTP(out, req)
	if out.Code != http.StatusBadRequest || calls.Load() != 5 || out.Header().Get("Retry-After") != "" || !strings.Contains(out.Body.String(), `"code":"completion_token_limit"`) || !strings.Contains(out.Body.String(), "The planner") {
		t.Fatalf("expected a non-retryable output limit: %d %s", out.Code, out.Body.String())
	}

	_, failure, _ := strings.Cut(logs.String(), "failed workload=")
	if snapshot := handler.Status(); snapshot.OutputTokens < 16384 || snapshot.Failed == 0 {
		t.Error("missing truncated planner generation usage or failed request")
	}

	for _, field := range []string{`endpoint="astra"`, "role=planner", "round=1", "api=responses", "effort=xhigh", "limit=16384", "limited_by=model", "in=1500", "out=16384", "reasoning=16384"} {
		if !strings.Contains(failure, field) {
			t.Errorf("missing %q in %s", field, failure)
		}
	}

	if strings.Contains(logs.String()+out.Body.String(), "partial-call") || strings.Contains(out.Body.String(), callPrefix) {
		t.Fatal("incomplete generation exposed a tool call")
	}

	if err := handler.Close(); err != nil {
		t.Fatal(err)
	}

	config.PlannerCache.Persistent = new(false)
	config.Planner.FollowupWorkload = Complex
	ordinary := config.Model(DefaultName)
	ordinary.BaseURL, ordinary.PlanningAPI = provider.URL+"/ordinary", ResponsesAPI
	ordinary.ContextTokens, ordinary.MaxOutputTokens = astra.ContextTokens, astra.MaxOutputTokens
	ordinary.ReasoningEffort, ordinary.DisableChatTools = astra.ReasoningEffort, true
	config.Planner.RecoveryPrompt = "rebuild public work"
	config.Planner.RecoveryReply = "Please restate the task."
	for _, mode := range []string{"reply", "replan"} {
		t.Run(mode, func(t *testing.T) {
			config := config
			config.Planner.MissingToolState = mode
			var recoveryLogs strings.Builder
			restarted, err := NewWithOptions(config, Options{Keys: store, Logger: log.New(&recoveryLogs, "", 0)})
			if err != nil {
				t.Fatal(err)
			}

			defer restarted.Close()
			post := func(payload json.RawMessage, resume string) *httptest.ResponseRecorder {
				req := httptest.NewRequest(http.MethodPost, "/v1/"+ChatAPI, strings.NewReader(string(payload)))
				req.Header.Set("Authorization", "Bearer "+string(token))
				req.Header.Set(ResumeHeader, resume)
				out := httptest.NewRecorder()
				restarted.ServeHTTP(out, req)
				return out
			}

			before := calls.Load()
			if out := post(json.RawMessage(input), handle); out.Code != http.StatusGone || !strings.Contains(out.Body.String(), "planner_continuation_unavailable") || calls.Load() != before {
				t.Fatal("an unavailable explicit checkpoint must not start new work")
			}

			want, expected := config.Planner.RecoveryReply, before
			if mode == "replan" {
				want = "recovered with Responses"
				expected++
			}

			out := post(continuation, "")
			if out.Code != http.StatusOK || !strings.Contains(out.Body.String(), want) || calls.Load() != expected || counts.Load() != expected {
				t.Fatalf("unexpected restart reply: HTTP %d %s", out.Code, out.Body.String())
			}

			if !strings.Contains(recoveryLogs.String(), "recovery="+mode) || strings.Contains(recoveryLogs.String(), "client data") || strings.Contains(recoveryLogs.String(), callPrefix) {
				t.Fatalf("unexpected recovery diagnostic: %s", recoveryLogs.String())
			}
		})
	}
}

func TestWatchdogHandoff(t *testing.T) {
	t.Run("reasoning", func(t *testing.T) { testStallHandoff(t, false) })
	t.Run("response then reasoning", func(t *testing.T) { testStallHandoff(t, true) })
}

func testStallHandoff(t *testing.T, loopFirst bool) {
	var calls atomic.Int32
	mock := httptest.NewServer(http.HandlerFunc(func(out http.ResponseWriter, req *http.Request) {
		var request struct{ Messages []planTurn }
		if err := json.NewDecoder(req.Body).Decode(&request); err != nil {
			t.Error(err)
			return
		}

		attempt := calls.Add(1)
		if (attempt == 1) != strings.HasPrefix(req.URL.Path, "/original/") || attempt > 3 {
			t.Errorf("unexpected worker %s at generation %d", req.URL.Path, attempt)
		}

		if attempt == 1 && loopFirst {
			fmt.Fprintf(out, `{"choices":[{"message":{"content":%q}}]}`, strings.Repeat("discard this ", 24))
			return
		}

		if attempt == 2 {
			out.Header().Set("Content-Type", "text/event-stream")
			fmt.Fprint(out, `data: {"choices":[{"delta":{"tool_calls":[{"index":0,"id":"read-one","type":"function","function":{"name":"read","arguments":"{}"}}]},"finish_reason":"tool_calls"}]}`+"\n\ndata: [DONE]\n\n")
			return
		}

		if attempt == 3 && request.Messages[len(request.Messages)-1].ToolCallID != "read-one" {
			t.Error("missing resumed tool result")
		}

		fmt.Fprintf(out, `{"choices":[{"message":{"reasoning_content":%q,"content":"discard this"}}]}`, strings.Repeat("check the same result. ", 3))
	}))
	defer mock.Close()

	config := DefaultConfig()
	config.Model(DefaultName).BaseURL = mock.URL + "/original"
	replacement := *config.Model(DefaultName)
	replacement.Name, replacement.BaseURL = "replacement", mock.URL+"/replacement"
	config.Models = append(config.Models, replacement)
	group := config.Pool("simple")
	group.Members = append(group.Members, Member{Model: replacement.Name})
	config.Watchdog = ReasoningWatchdog{Models: []string{DefaultName, replacement.Name}, WindowWords: 4}
	if loopFirst {
		config.Rules.ResponseLoop = []decision.Rule[LoopLimits]{{Then: testLoopLimits}}
	}

	gateway := router{workers: newPool(config), planning: planningPolicy{PlannerPolicy: config.Planner.withDefaults()}}
	plan := planState{
		API: ChatAPI, Options: make(map[string]json.RawMessage),
		Tools: []planTool{{Type: "function", Function: functionSpec{Name: "read"}}},
		Components: []component{{
			CallID: "part", Pool: "simple", Worker: DefaultName, Work: Simple,
			Messages: []planTurn{textTurn("user", "inspect")},
			Replay:   responseHistory{Worker: DefaultName, Turns: map[int][]json.RawMessage{0: {json.RawMessage(`"old-provider"`)}}},
		}},
	}
	if _, err := gateway.runComponents(t.Context(), "key", &plan, requestLog{}); err != nil || len(plan.Pending) != 1 {
		t.Fatalf("missing handoff: %v", err)
	}

	var resumed planState
	data := planJSON(plan)
	if json.Unmarshal(data, &resumed) != nil || resumed.Components[0].Worker != replacement.Name || resumed.Components[0].Stalls != 1 ||
		strings.Contains(string(data), "old-provider") || strings.Contains(string(data), "discard this") {
		t.Fatal("handoff retained the wrong worker, stall count or provider data")
	}

	resumed.toolResult(resumed.Pending[0], json.RawMessage(`"result"`))
	resumed.Pending = nil
	if _, err := gateway.runComponents(t.Context(), "key", &resumed, requestLog{}); err != nil || calls.Load() != 3 || len(resumed.Completed) != 0 ||
		len(resumed.Messages) != 1 || !strings.Contains(turnText(resumed.Messages[0]), "reasoning_stalled") {
		t.Fatalf("a second stall across handoff must go to the planner: %v", err)
	}
}

func TestPlannedInputCompaction(t *testing.T) {
	t.Run("local", func(t *testing.T) { checkPlannedInputCompaction(t, false) })
	t.Run("escalated", func(t *testing.T) { checkPlannedInputCompaction(t, true) })
}

func checkPlannedInputCompaction(t *testing.T, escalate bool) {
	t.Helper()
	const marker = "[trimmed]"
	const note = "read confirmed"
	result := "head" + strings.Repeat(" private result", 8192) + "tail"
	want := "head" + marker + "tail"
	var expectedSummaries int32
	if escalate {
		want = note
		expectedSummaries = 2
	}

	var generations, summaries atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(out http.ResponseWriter, req *http.Request) {
		var body map[string]json.RawMessage
		if escalate && req.URL.Path == "/special/"+ChatAPI {
			summaries.Add(1)
			if json.NewDecoder(req.Body).Decode(&body) != nil || body["tools"] != nil || !strings.Contains(string(body["messages"]), "private result") ||
				strings.Contains(string(body["messages"]), "private-replay") || strings.Contains(string(body["messages"]), "read-1") {
				t.Error("unexpected specialist history")
			}

			fmt.Fprint(out, summaryReply(note))
			return
		}

		if req.URL.Path != "/"+ResponsesAPI || json.NewDecoder(req.Body).Decode(&body) != nil {
			t.Errorf("expected only local counting and a Responses generation, got %s", req.URL.Path)
			return
		}

		generations.Add(1)
		input := string(body["input"])
		if !strings.Contains(input, "private-replay") || strings.Count(input, `"call_id":"read-1"`) != 2 ||
			!strings.Contains(input, want) || !strings.Contains(input, "inspect") || string(body["max_output_tokens"]) != "127" {
			t.Error("compacted turn lost the tool relationship, replay, user request or output cap")
		}

		fmt.Fprint(out, `{"status":"completed","output":[{"type":"message","role":"assistant","content":[{"type":"output_text","text":"done"}]}]}`)
	}))
	defer server.Close()

	config := DefaultConfig()
	worker := config.Model(DefaultName)
	worker.BaseURL, worker.PlanningAPI = server.URL, ResponsesAPI
	worker.ContextTokens, worker.MaxOutputTokens, worker.TokenCounter = 8192, 512, openai.O200kCount
	config.Pools = append(config.Pools, PoolConfig{Name: plannerPool, Members: []Member{{Model: DefaultName}}})
	config.Planner.Compaction = CompactionPolicy{Omission: marker, ExcerptRunes: 8, Methods: []string{compaction.ToolExcerpts}}
	if escalate {
		const minimum = 64 * 1024
		config.Planner.Compaction.SpecialistEscalation.Enabled = new(true)
		config.Planner.Compaction.ExcerptRunes, config.Planner.Compaction.InputMinExcerptRunes = minimum, minimum
		special := *worker
		special.Name, special.BaseURL, special.ContextTokens = "special", server.URL+"/special", 131072
		config.Models = append(config.Models, special)
		config.Pool(exceptionalPool).Members = []Member{{Model: special.Name}}
	}

	gateway := router{workers: newPool(config), planning: planningPolicy{PlannerPolicy: config.Planner.withDefaults()}}
	cache, err := gateway.openDocuments(config)
	if err != nil {
		t.Fatal(err)
	}
	defer cache.Close()
	gateway.documents = cache
	call := readLoopCall("read_file", string(planJSON(fileSpan{"/example", 1, 1})))
	call.ID = "read-1"
	turns := []planTurn{
		textTurn("user", "inspect"), {Role: "assistant", ToolCalls: []functionCall{call}},
		{Role: "tool", ToolCallID: call.ID, Content: planJSON(result)},
	}
	replay := []json.RawMessage{
		json.RawMessage(`{"type":"reasoning","encrypted_content":"private-replay"}`),
		planJSON(map[string]string{"type": "function_call", "call_id": call.ID, "name": call.Function.Name, "arguments": call.Function.Arguments}),
	}
	plan := planState{
		API: ChatAPI, Options: map[string]json.RawMessage{"max_completion_tokens": planJSON(127)},
		Tools: fileTools(), Messages: turns,
		Replay: responseHistory{Worker: DefaultName, Turns: map[int][]json.RawMessage{2: replay}},
	}
	activity := requestLog{ResponseWriter: httptest.NewRecorder()}
	tools := planTools{ctx: t.Context(), gateway: &gateway, plan: &plan, policy: gateway.planning, activity: &activity}
	answer, status, err := tools.plannerTurn(false)
	if err != nil || turnText(answer) != "done" || turnText(plan.Messages[2]) != result {
		t.Fatalf("planner status=%d, error=%v",
			status,
			err)
	}

	part := component{
		Pool: "simple", Worker: DefaultName, Work: Simple, Messages: turns,
		Replay: responseHistory{Worker: DefaultName, Turns: map[int][]json.RawMessage{1: replay}},
	}
	gateway.workers.now = func() time.Time { return time.Now().Add(time.Hour) }
	status, err = gateway.runComponent(t.Context(), "owner", &plan, &part, part.Messages, false, requestLog{})
	if err != nil || generations.Load() != 2 || summaries.Load() != expectedSummaries || turnText(part.Messages[2]) != result || plan.Compactions != 0 || plan.OutputRecoveries != 0 {
		t.Fatalf("component status=%d, error=%v, generations=%d",
			status,
			err,
			generations.Load())
	}
}

func TestComponentCompaction(t *testing.T) {
	var calls, counts atomic.Int32
	const marker = "[excerpt]"
	longResult := strings.Repeat("private material ", 256)
	server := httptest.NewServer(http.HandlerFunc(func(out http.ResponseWriter, req *http.Request) {
		var body map[string]json.RawMessage
		if json.NewDecoder(req.Body).Decode(&body) != nil {
			t.Error("invalid model request")
			return
		}

		input := string(body["input"])
		if !strings.Contains(input, "private-replay") || strings.Count(input, `"call_id":"previous"`) != 2 || strings.Contains(input, "partial-call") {
			t.Error("lost native replay or call pairing")
		}

		if req.URL.Path == "/"+openai.CountAPI {
			counts.Add(1)
			fmt.Fprint(out, `{"input_tokens":1200}`)
			return
		}

		if req.URL.Path != "/"+ResponsesAPI || string(body["max_output_tokens"]) != "256" {
			t.Error("changed endpoint or raised the client cap")
		}

		switch calls.Add(1) {
		case 1:
			if !strings.Contains(input, longResult) {
				t.Error("original generation lost tool data")
			}

			fmt.Fprint(out, `{"status":"incomplete","incomplete_details":{"reason":"max_output_tokens"},"output":[{"type":"function_call","call_id":"partial-call"}]}`)

		case 2:
			if !strings.Contains(input, marker) || strings.Contains(input, longResult) {
				t.Error("retry included the unabridged tool result")
			}

			fmt.Fprint(out, `{"status":"completed","output":[{"type":"message","role":"assistant","content":[{"type":"output_text","text":"finished"}]}]}`)

		default:
			t.Error("unexpected extra generation")
		}
	}))
	defer server.Close()

	config := DefaultConfig()
	worker := config.Model(DefaultName)
	worker.BaseURL, worker.PlanningAPI = server.URL, ResponsesAPI
	worker.DisableChatTools = true
	worker.ContextTokens, worker.MaxOutputTokens, worker.TokenCounter = 16384, 512, openai.ProviderCount
	config.Planner.Compaction = CompactionPolicy{Omission: marker, ExcerptRunes: 64}
	gateway := router{workers: newPool(config), planning: planningPolicy{PlannerPolicy: config.Planner.withDefaults()}}
	call := readLoopCall("read_file", string(planJSON(fileSpan{"/example", 1, 1})))
	call.ID = "previous"
	plan := planState{
		API: ChatAPI, Options: map[string]json.RawMessage{"max_completion_tokens": planJSON(256)}, Tools: fileTools(),
		OutputRecoveries: defaultOutputRecoveries,
		Components: []component{
			{CallID: "other", Done: true, Messages: []planTurn{textTurn("assistant", "healthy")}},
			{
				CallID: "part", Pool: "simple", Worker: DefaultName, Work: Simple,
				Messages: []planTurn{
					textTurn("user", "inspect"), {Role: "assistant", ToolCalls: []functionCall{call}},
					{Role: "tool", ToolCallID: call.ID, Content: planJSON(longResult)},
				},
				Replay: responseHistory{Worker: DefaultName, Turns: map[int][]json.RawMessage{1: {
					json.RawMessage(`{"type":"reasoning","encrypted_content":"private-replay"}`),
					planJSON(map[string]string{"type": "function_call", "call_id": call.ID, "name": call.Function.Name, "arguments": call.Function.Arguments}),
				}}},
			},
		},
	}
	status, err := gateway.runComponents(t.Context(), "owner", &plan, requestLog{})
	if err != nil || calls.Load() != 2 || counts.Load() != 2 || plan.Compactions != 1 || len(plan.Completed) != 2 || len(plan.Messages) != 1 {
		t.Fatalf("bad component recovery: status=%d error=%v calls=%d counts=%d",
			status,
			err,
			calls.Load(),
			counts.Load())
	}

	if turnText(plan.Completed[1].Messages[2]) != longResult || plan.Messages[0].ToolCallID != "part" || turnText(plan.Messages[0]) != "finished" || len(plan.Pending) != 0 {
		t.Fatal("compaction altered durable results or exposed a partial tool call")
	}

	model := gateway.workers.stats.models[DefaultName]
	if model.Assignments != 0 || model.Continuations != 1 || model.Retries != 1 || model.Calls != 2 {
		t.Fatalf("compacted continuation: %+v", model.ModelStatus)
	}
}

func TestComponentContextRetry(t *testing.T) {
	var classified, categories, generated atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(out http.ResponseWriter, req *http.Request) {
		switch req.URL.Path {
		case "/classifier/" + ChatAPI:
			var body struct {
				Format json.RawMessage `json:"response_format"`
			}
			if err := json.NewDecoder(req.Body).Decode(&body); err != nil {
				t.Error(err)
				return
			}

			if strings.Contains(string(body.Format), `"category"`) {
				categories.Add(1)
				workflowReply(out, `{"category":"implementation"}`)
				return
			}

			classified.Add(1)
			workflowReply(out, `{"workload":"standard"}`)
		case "/large/" + ResponsesAPI:
			generated.Add(1)
			var body map[string]json.RawMessage
			if json.NewDecoder(req.Body).Decode(&body) != nil || !strings.Contains(string(body["input"]), "public task") ||
				strings.Contains(string(body["input"]), "private replay") || body["messages"] != nil {
				t.Error("replacement must use its own API and only public history")
			}

			fmt.Fprint(out, `{"status":"completed","output":[{"type":"message","role":"assistant","content":[{"type":"output_text","text":"done"}]}]}`)
		default:
			t.Errorf("unexpected upstream: %s", req.URL.Path)
		}
	}))
	defer server.Close()

	config := DefaultConfig()
	config.Classification.Labels = map[Workload]Label{"agent-standard": {Disabled: true}}
	config.Model("classifier").BaseURL = server.URL + "/classifier"
	small := config.Model(DefaultName)
	small.BaseURL, small.Priority = server.URL+"/small", new(1)
	small.ContextTokens, small.MaxOutputTokens, small.TokenCounter = 128, 64, openai.Cl100kCount
	large := *small
	large.Name, large.BaseURL, large.Priority = "large", server.URL+"/large", new(2)
	large.ContextTokens, large.PlanningAPI = 262144, ResponsesAPI
	large.DisableChatTools = true
	config.Models = append(config.Models, large)
	standard := config.Pool("standard")
	standard.Capacity = 1
	standard.Members = []Member{{Model: DefaultName}, {Model: large.Name}}
	gateway := router{workers: newPool(config)}
	plan := planState{API: ResponsesAPI, Options: make(map[string]json.RawMessage)}
	if err := json.Unmarshal([]byte(`[{"type":"function","function":{"name":"read","parameters":{"type":"object"}}}]`), &plan.Tools); err != nil {
		t.Fatal(err)
	}

	for _, resume := range []bool{false, true} {
		part := component{CallID: "test", Messages: []planTurn{textTurn("user", "public task")}}
		if resume {
			part.Worker, part.Pool, part.Work = DefaultName, standard.Name, Standard
			part.Replay = responseHistory{Worker: DefaultName, Turns: map[int][]json.RawMessage{0: {planJSON("private replay")}}}
		}

		status, err := gateway.runComponent(t.Context(), "owner", &plan, &part, part.Messages, false, requestLog{})
		if err != nil || part.Worker != large.Name || part.Pool != standard.Name || part.Stalls != 0 || part.Replay.Worker != "" || turnText(part.Messages[len(part.Messages)-1]) != "done" {
			t.Fatalf("resume=%t status=%d: %v, component=%+v", resume, status, err, part)
		}

		if classified.Load() != 1 || categories.Load() != 1 {
			t.Fatalf("resume=%t workload decisions=%d category decisions=%d",
				resume,
				classified.Load(),
				categories.Load())
		}
	}

	if generated.Load() != 2 {
		t.Fatalf("generated=%d", generated.Load())
	}
}

func TestComponentCapacityRecovery(t *testing.T) {
	var calls atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(out http.ResponseWriter, req *http.Request) {
		calls.Add(1)
		fmt.Fprint(out, `{"choices":[{"message":{"role":"assistant","content":"healthy"}}]}`)
	}))
	defer server.Close()

	config := DefaultConfig()
	config.Rules.Queue = []decision.Rule[QueueLimits]{{Then: QueueLimits{MaxWaiters: 0}}}
	config.Planner.CapacityPrompt = "Keep completed results."
	local := config.Model(DefaultName)
	local.BaseURL, local.Capacity = server.URL, 1
	other := *local
	other.Name = "other"
	config.Models = append(config.Models, other)
	config.Pool("simple").Members = []Member{{Model: DefaultName}, {Model: other.Name}}
	gateway := router{workers: newPool(config), planning: planningPolicy{PlannerPolicy: config.Planner.withDefaults()}}
	_, release, err := gateway.workers.resumeComponent(t.Context(), "simple", DefaultName, requestFacts{API: ChatAPI}, requirements{})
	if err != nil {
		t.Fatal(err)
	}
	defer release()

	part := func(id, worker string) component {
		return component{CallID: id, Pool: "simple", Worker: worker, Work: Simple, Messages: []planTurn{textTurn("user", "private task")}}
	}
	plan := planState{API: ChatAPI, Options: make(map[string]json.RawMessage), Components: []component{
		part("busy-a", DefaultName), part("finished", other.Name), part("busy-b", DefaultName),
	}}
	var logs strings.Builder
	activity := requestLog{logger: log.New(&logs, "", 0)}
	if _, err := gateway.runComponents(t.Context(), "owner", &plan, activity); err != nil {
		t.Fatal(err)
	}

	if calls.Load() != 1 || len(plan.Messages) != 3 || len(plan.Completed) != 1 || plan.Completed[0].CallID != "finished" || turnText(plan.Messages[1]) != "healthy" || plan.CapacityRecoveries != 1 || plan.OutputRecoveries != 0 {
		t.Fatal("busy workers discarded a healthy result, reran a generation or consumed the wrong recovery budget")
	}

	for index, id := range map[int]string{0: "busy-a", 2: "busy-b"} {
		var report struct{ Code, Reason, Message string }
		turn := plan.Messages[index]
		if turn.ToolCallID != id || json.Unmarshal([]byte(turnText(turn)), &report) != nil || report.Code != capacityCode || report.Reason != queueDisabled || report.Message != config.Planner.CapacityPrompt {
			t.Fatalf("incorrect capacity report for %s: %+v", id, report)
		}
	}

	if !strings.Contains(logs.String(), "capacity_recovery") || strings.Contains(logs.String(), "private task") {
		t.Fatal("missing or unsafe recovery diagnostics")
	}

	stats := gateway.workers.stats.snapshot(PoolStatus{Name: "simple"}, PoolStatus{Name: "complex"})
	if stats.QueueDisabled != 2 || stats.CapacityRecoveries != 1 || stats.GatewayBusy != 0 || stats.Pools[0].QueueDisabled != 2 || stats.Pools[1].QueueDisabled != 0 {
		t.Fatalf("expected two blocked components, one recovery and no client error: %+v", stats.CapacityStats)
	}

	var resumed planState
	if err := json.Unmarshal(planJSON(plan), &resumed); err != nil {
		t.Fatal(err)
	}

	resumed.Components = []component{part("again", DefaultName)}
	if status, err := gateway.runComponents(t.Context(), "owner", &resumed, requestLog{}); status != http.StatusServiceUnavailable || !errors.Is(err, ErrBusy) || calls.Load() != 1 {
		t.Fatalf("capacity limit was lost across handoff: %d %v", status, err)
	}
}

func TestParallelComponents(t *testing.T) {
	var arrived atomic.Int32
	ready := make(chan struct{})
	worker := httptest.NewServer(http.HandlerFunc(func(out http.ResponseWriter, req *http.Request) {
		if strings.HasPrefix(req.URL.Path, "/classify/") {
			fmt.Fprint(out, `{"choices":[{"message":{"content":"{\"workload\":\"simple\"}"}}]}`)
			return
		}

		if arrived.Add(1) == 2 {
			close(ready)
		}

		select {
		case <-req.Context().Done():
			return

		case <-time.After(3 * time.Second):
			t.Error("components did not overlap")

		case <-ready:
			fmt.Fprint(out, `{"choices":[{"message":{"content":"done"}}]}`)
		}
	}))
	defer worker.Close()
	config := workloadOnlyConfig()
	config.Model("classifier").BaseURL = worker.URL + "/classify"
	config.Model(DefaultName).BaseURL = worker.URL
	config.Model(DefaultName).Capacity = 2
	gateway := router{workers: newPool(config)}
	plan := planState{Options: make(map[string]json.RawMessage)}
	for _, task := range []string{"first", "second"} {
		plan.Components = append(plan.Components, component{CallID: task, Messages: []planTurn{textTurn("user", task)}})
	}

	if _, err := gateway.runComponents(t.Context(), "key", &plan, requestLog{}); err != nil || len(plan.Messages) != 2 {
		t.Fatalf("component batch failed: %v", err)
	}
}

func TestPlannerProtocol(t *testing.T) {
	var body map[string]json.RawMessage
	if err := json.Unmarshal([]byte(`{
		"instructions":"stay local", "tools":[{"type":"function","name":"read","parameters":{"type":"object"}}],
		"input":[{"role":"user","content":[{"type":"input_text","text":"hello"}]},
		{"type":"function_call","call_id":"one","name":"read","arguments":"{}"},
		{"type":"function_call_output","call_id":"one","output":"ok"}]
	}`), &body); err != nil {
		t.Fatal(err)
	}

	turns, err := plannerTurns(ResponsesAPI, body)
	if err != nil || len(turns) != 4 || turns[3].ToolCallID != "one" || turns[0].Role != "developer" {
		t.Fatalf("invalid converted tool history: %v", err)
	}

	tools, err := plannerTools(ResponsesAPI, body["tools"])
	if err != nil || len(tools) != 1 || tools[0].Function.Name != "read" {
		t.Fatalf("invalid converted tools: %v", err)
	}

	for _, api := range []string{ChatAPI, ResponsesAPI} {
		out := httptest.NewRecorder()
		sendPlan(out, api, true, turns[2])
		if !out.Flushed || !strings.Contains(out.Body.String(), `"name":"read"`) || !strings.Contains(out.Body.String(), `"one"`) {
			t.Fatalf("missing streamed function call for %s", api)
		}
	}
}

package gateway

import (
	"context"
	"encoding/json"
	"fmt"
	"log"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/heucuva/llmgw/internal/decision"
	"github.com/tmaxmax/go-sse"
)

func adaptiveCall(id, name, args string) functionCall {
	call := functionCall{ID: id, Type: "function"}
	call.Function.Name, call.Function.Arguments = name, args
	return call
}

func adaptiveHandler(t *testing.T, upstream http.HandlerFunc) (*Handler, string) {
	t.Helper()
	return adaptivePlannerHandler(t, ChatAPI, upstream)
}

func adaptivePlannerHandler(t *testing.T, plannerAPI string, upstream http.HandlerFunc, configure ...func(*Config)) (*Handler, string) {
	t.Helper()
	server := httptest.NewServer(upstream)
	t.Cleanup(server.Close)
	config := workloadOnlyConfig()
	config.Router.Default = legacyRouting
	store := testVault(t, &config)
	config.Model("classifier").BaseURL = server.URL + "/classify"
	config.Model(DefaultName).BaseURL = server.URL + "/small"
	for _, name := range []string{"builder", "critic", "coordinator"} {
		model := *config.Model(DefaultName)
		model.Name, model.Model, model.BaseURL = name, name, server.URL+"/"+name
		config.Models = append(config.Models, model)
	}

	config.Model("coordinator").PlanningAPI = plannerAPI
	config.Pool("standard").Members = []Member{{Model: "builder"}}
	config.Pool("complex").Members = []Member{{Model: "critic"}}
	config.Pools = append(config.Pools, PoolConfig{Name: plannerPool, Members: []Member{{Model: "coordinator"}}})
	config.Planner = PlannerPolicy{
		Mode:           adaptiveMode,
		StreamProgress: new(true),
		RoleRoutes: map[string]Workload{
			"research":       Simple,
			"implementation": Standard,
			reviewRole:       Complex,
		},
	}
	config.PlannerCache = config.PlannerCache.WithDefaults()
	config.PlannerCache.Directory = t.TempDir()
	for _, apply := range configure {
		apply(&config)
	}

	handler, err := NewWithOptions(config, Options{Keys: store})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { handler.Close() })
	token, err := store.IssueFor("test", "compatibility", 0, false)
	if err != nil {
		t.Fatal(err)
	}

	return handler, "Bearer " + string(token)
}

func TestCategoryRouting(t *testing.T) {
	for _, api := range []string{ChatAPI, ResponsesAPI} {
		t.Run(api, func(t *testing.T) {
			var categories, coordinations, preferred, fallback atomic.Int32
			handler, auth := adaptivePlannerHandler(t, ChatAPI, func(out http.ResponseWriter, req *http.Request) {
				var body struct {
					Messages []planTurn
					Format   json.RawMessage `json:"response_format"`
				}
				if err := json.NewDecoder(req.Body).Decode(&body); err != nil {
					t.Error(err)
					return
				}

				switch strings.Split(req.URL.Path, "/")[1] {
				case "classify":
					if !strings.Contains(string(body.Format), `"category"`) {
						fmt.Fprint(out, `{"choices":[{"message":{"content":"{\"workload\":\"simple\"}"}}]}`)
						return
					}

					categories.Add(1)
					category := "programming"
					switch turnText(body.Messages[len(body.Messages)-1]) {
					case "write code":
					case "hello":
						category = "general"
					case "invalid":
						category = "private-unlisted"
					default:
						t.Error("category override did not bypass the classifier")
					}

					fmt.Fprintf(out, `{"choices":[{"message":{"content":"{\"category\":\"%s\"}"}}]}`, category)
					return
				case "coordinator":
					if coordinations.Add(1) == 1 {
						call := adaptiveCall("build", "llmgw_delegate", `{"id":"build","role":"implementation","task":"implement it"}`)
						turn := planTurn{Role: "assistant", ToolCalls: []functionCall{call}}
						json.NewEncoder(out).Encode(map[string]any{"choices": []any{map[string]any{"message": turn}}})
						return
					}
				case "critic":
					preferred.Add(1)
				case "small":
					fallback.Add(1)
				default:
					t.Errorf("unexpected model: %s", req.URL.Path)
				}

				if req.URL.Path == "/critic/"+ResponsesAPI || req.URL.Path == "/small/"+ResponsesAPI {
					fmt.Fprint(out, `{"status":"completed","output":[]}`)
					return
				}

				fmt.Fprint(out, `{"choices":[{"message":{"role":"assistant","content":"done"},"finish_reason":"stop"}]}`)
			}, func(config *Config) {
				for _, name := range []string{"simple", "standard"} {
					group := config.Pool(name)
					group.Members = append(group.Members, Member{Model: "critic"})
				}

				config.Classification.Categories = map[string]Label{
					"programming": {Description: "Code"}, "general": {Description: "Other"}, "translation": {Description: "Translate"},
				}
				config.Rules.Category = []decision.Rule[string]{
					{When: `component && role == "implementation"`, Then: "programming"},
					{When: `text startsWith "[translate]"`, Then: "translation"},
				}
				config.Rules.Route = []decision.Rule[RoutePreference]{
					{When: `category == "programming" && !component && label == "simple"`, Then: RoutePreference{Workflow: delegateFlow, Prefer: []string{"critic"}}},
					{When: `category == "programming" && label == "standard" && role == "implementation"`, Then: RoutePreference{Prefer: []string{"critic"}}},
					{When: `category == "translation"`, Then: RoutePreference{Workflow: directFlow, Prefer: []string{"critic"}}},
				}
			})

			post := func(text, run, category, workflow string, status int) {
				t.Helper()
				field := "messages"
				if api == ResponsesAPI {
					field = "input"
				}

				body := planJSON(map[string]any{field: []planTurn{textTurn("user", text)}})
				req := httptest.NewRequest(http.MethodPost, "/v1/"+api, strings.NewReader(string(body)))
				req.Header.Set("Authorization", auth)
				if run != "" {
					req.Header.Set(RunHeader, run)
				}

				out := httptest.NewRecorder()
				handler.ServeHTTP(out, req)
				if out.Code != status || out.Header().Get(CategoryHeader) != category || out.Header().Get(WorkflowHeader) != workflow ||
					status == http.StatusOK && out.Header().Get(WorkloadHeader) != string(Simple) || strings.Contains(out.Body.String(), "private-unlisted") {
					t.Fatalf("unexpected category route for %q: %d %v %s",
						text,
						out.Code,
						out.Header(),
						out.Body.String())
				}
			}
			post("hello", "", "general", directFlow, http.StatusOK)
			post("context<userRequest>write code</userRequest>", "", "programming", delegateFlow, http.StatusOK)
			post("write code", directFlow, "programming", directFlow, http.StatusOK)
			post("[translate] hello", "", "translation", directFlow, http.StatusOK)
			post("invalid", "", "", "", http.StatusBadGateway)
			if categories.Load() != 4 || coordinations.Load() != 2 || preferred.Load() != 3 || fallback.Load() != 1 {
				t.Fatalf("category=%d coordinator=%d preferred=%d fallback=%d",
					categories.Load(),
					coordinations.Load(),
					preferred.Load(),
					fallback.Load())
			}
		})
	}
}

func TestAdaptiveClients(t *testing.T) {
	for _, api := range []string{ChatAPI, ResponsesAPI} {
		t.Run(api, func(t *testing.T) {
			var coordinations, classifications, builds, reviews atomic.Int32
			var assignment atomic.Value
			var simple atomic.Bool
			handler, auth := adaptivePlannerHandler(t, ChatAPI, func(out http.ResponseWriter, req *http.Request) {
				if strings.HasPrefix(req.URL.Path, "/classify/") {
					label := Complex
					if simple.Load() {
						label = Simple
					}
					classifications.Add(1)
					fmt.Fprintf(out, `{"choices":[{"message":{"content":"{\"workload\":\"%s\"}"}}]}`, label)
					return
				}

				var body struct {
					Messages []planTurn
					Tools    []planTool
				}
				if err := json.NewDecoder(req.Body).Decode(&body); err != nil {
					t.Error(err)
					return
				}

				reply := func(text string, calls ...functionCall) {
					turn := textTurn("assistant", text)
					turn.ToolCalls = calls
					json.NewEncoder(out).Encode(map[string]any{"choices": []any{map[string]any{"message": turn, "finish_reason": "stop"}}})
				}
				if simple.Load() {
					if !strings.HasPrefix(req.URL.Path, "/small/") {
						t.Error("simple request did not bypass planner")
					}
					reply("direct")
					return
				}

				last := body.Messages[len(body.Messages)-1]
				switch strings.Split(req.URL.Path, "/")[1] {
				case "coordinator":
					switch coordinations.Add(1) {
					case 1:
						if !strings.Contains(turnText(body.Messages[0]), "runSubagent") || !strings.Contains(turnText(body.Messages[0]), "manage_todo_list") {
							t.Error("missing native coordination tools")
						}
						reply("", adaptiveCall("progress", "manage_todo_list", `{"todoList":[]}`), adaptiveCall("native", "runSubagent", `{"prompt":"check configuration"}`))
					case 2:
						if last.ToolCallID != "native" || turnText(last) != "config ok" {
							t.Errorf("wrong native result: %+v", last)
						}
						reply("", adaptiveCall("one", "llmgw_delegate", `{"id":"inspect","role":"research","task":"inspect file"}`),
							adaptiveCall("two", "llmgw_delegate", `{"id":"build","parent":"inspect","role":"implementation","task":"implement","criteria":"must compile"}`))
					case 3:
						if last.ToolCallID != "two" || turnText(last) != "compiled" {
							t.Error("missing worker synthesis input")
						}
						reply("private draft")
					case 4:
						if len(body.Tools) != 0 || !strings.Contains(turnText(last), "private critique") {
							t.Error("revision did not receive critique in isolation")
						}
						reply("verified final")
					default:
						t.Error("unexpected coordinator turn")
					}
				case "small":
					if len(body.Tools) != 1 || body.Tools[0].Function.Name != "read_file" {
						t.Error("worker received coordination tools")
					}

					prompt := turnText(body.Messages[1])
					if !strings.Contains(prompt, `"source":"planner/`) || !strings.Contains(prompt, "inspect file") || strings.Contains(prompt, "must compile") {
						t.Error("worker assignment missing or included a sibling task")
					}

					if last.Role == "user" {
						assignment.Store(prompt)
						reply("", adaptiveCall("read", "read_file", `{"filePath":"sample.txt"}`))
						return
					}

					if assignment.Load() != prompt {
						t.Error("worker assignment changed on resume")
					}

					if last.ToolCallID != "read" || turnText(last) != "file contents" {
						t.Error("worker resumed with incorrect tool result")
					}
					reply("found dependency")
				case "builder":
					builds.Add(1)
					if !strings.Contains(turnText(last), "found dependency") || !strings.Contains(turnText(last), "must compile") {
						t.Error("missing prerequisite evidence or completion criteria")
					}
					reply("compiled")
				case "critic":
					reviews.Add(1)
					if len(body.Tools) != 0 || !strings.Contains(turnText(last), "private draft") || !strings.Contains(turnText(last), "compiled") || !strings.Contains(turnText(last), "config ok") {
						t.Error("invalid review context")
					}
					reply("private critique")
				}
			}, func(config *Config) {
				config.Router.Rules = []decision.Rule[string]{}
			})

			field := "messages"
			if api == ResponsesAPI {
				field = "input"
			}
			var tools []any
			for _, name := range []string{"runSubagent", "manage_todo_list", "read_file"} {
				if api == ChatAPI {
					tools = append(tools, planTool{Type: "function", Function: functionSpec{Name: name}})
				} else {
					tools = append(tools, map[string]string{"type": "function", "name": name})
				}
			}
			user := textTurn("user", "implement the change")
			post := func(input any, stream bool, workflow string) string {
				t.Helper()
				body := planJSON(map[string]any{"model": ModelID, field: input, "tools": tools, "stream": stream})
				req := httptest.NewRequest(http.MethodPost, "/v1/"+api, strings.NewReader(string(body)))
				req.Header.Set("Authorization", auth)
				out := httptest.NewRecorder()
				handler.ServeHTTP(out, req)
				data := out.Body.String()
				if out.Code != 200 || out.Header().Get(WorkflowHeader) != workflow || strings.Contains(data, "private") || strings.Contains(data, "llmgw_delegate") {
					t.Fatalf("unexpected reply: %d %s %s", out.Code, out.Header().Get(WorkflowHeader), data)
				}
				return data
			}
			results := func(data string, want map[string]string) []any {
				t.Helper()
				var response struct {
					Choices []struct{ Message planTurn }
					Output  []struct {
						Name   string
						CallID string `json:"call_id"`
					}
				}
				if err := json.Unmarshal([]byte(data), &response); err != nil {
					t.Fatal(err)
				}
				var returned []any
				if api == ChatAPI {
					assistant := response.Choices[0].Message
					returned = append(returned, user, assistant)
					slices.Reverse(assistant.ToolCalls)
					for _, call := range assistant.ToolCalls {
						output := textTurn("tool", want[call.Function.Name])
						output.ToolCallID = call.ID
						returned = append(returned, output)
						delete(want, call.Function.Name)
					}
				} else {
					for _, call := range response.Output {
						returned = append(returned, map[string]string{"type": "function_call_output", "call_id": call.CallID, "output": want[call.Name]})
						delete(want, call.Name)
					}
				}
				if len(want) != 0 {
					t.Fatalf("missing client calls: %v", want)
				}
				return returned
			}
			first := post([]planTurn{user}, false, reviewFlow)
			second := post(results(first, map[string]string{"runSubagent": "config ok", "manage_todo_list": "updated"}), false, reviewFlow)
			inventory := handler.documents.Inventory("")
			if len(inventory) != 1 || inventory[0].Consumed {
				t.Fatal("superseded handoff still retained")
			}

			data, err := handler.documents.Inspect(inventory[0])
			if err != nil || strings.Count(string(data), "inspect file") != 1 || strings.Count(string(data), `"source":`) != 2 {
				t.Fatalf("assignment was not stored once with component references: %v", err)
			}

			contents, err := documentContents(handler.documents, inventory[0])
			if err != nil || strings.Count(contents.Text, "Assignment: planner/") != 4 || strings.Count(contents.Text, "inspect file") != 1 {
				t.Fatalf("missing transcript references: %v", err)
			}

			if builds.Load() != 0 || reviews.Load() != 0 {
				t.Fatal("ran dependent work before the tool completed")
			}
			final := post(results(second, map[string]string{"read_file": "file contents"}), true, reviewFlow)
			for _, stage := range []string{"workers", "coordinator", "review", "revision"} {
				if !strings.Contains(final, ": llmgw stage="+stage) {
					t.Fatalf("no %s progress: %s", stage, final)
				}
			}

			if !strings.Contains(final, "verified final") || builds.Load() != 1 || reviews.Load() != 1 || classifications.Load() != 1 {
				t.Fatalf("wrong workflow: %s; classifications=%d builds=%d reviews=%d", final, classifications.Load(), builds.Load(), reviews.Load())
			}
			simple.Store(true)
			before := classifications.Load()
			post([]planTurn{user}, false, directFlow)
			if classifications.Load()-before != 1 || coordinations.Load() != 4 {
				t.Fatal("direct request classified twice or started a planner")
			}
		})
	}
}

func TestQueuedToolCalls(t *testing.T) {
	for _, api := range []string{ChatAPI, ResponsesAPI} {
		t.Run(api, func(t *testing.T) {
			var turns atomic.Int32
			handler, auth := adaptivePlannerHandler(t, ChatAPI, func(out http.ResponseWriter, req *http.Request) {
				if strings.HasPrefix(req.URL.Path, "/classify/") {
					fmt.Fprint(out, `{"choices":[{"message":{"content":"{\"workload\":\"standard\"}"}}]}`)
					return
				}

				var body struct{ Messages []planTurn }
				if err := json.NewDecoder(req.Body).Decode(&body); err != nil {
					t.Error(err)
					return
				}

				if turns.Add(1) == 1 {
					answer := planTurn{Role: "assistant"}
					for index := range 3 {
						answer.ToolCalls = append(answer.ToolCalls, adaptiveCall(fmt.Sprintf("original%d", index), "runSubagent", fmt.Sprintf(`{"prompt":"task%d"}`, index)))
					}

					sendPlan(out, ChatAPI, false, answer)
					return
				}

				messages := body.Messages
				if len(messages) < 4 || len(messages[len(messages)-4].ToolCalls) != 3 {
					t.Error("lost the original assistant batch")
					return
				}

				for index, result := range messages[len(messages)-3:] {
					if result.ToolCallID != fmt.Sprintf("original%d", index) || turnText(result) != fmt.Sprintf("result%d", index) {
						t.Errorf("mismatched result: %+v", result)
					}
				}

				sendPlan(out, ChatAPI, false, textTurn("assistant", "finished"))
			}, func(config *Config) {
				config.Planner.MaxCalls = 2
				config.Planner.MaxQueuedCalls = 2
				config.Workflows = map[string]WorkflowDefinition{agentWorkflow: {
					ClientDelegation: new(true), Steps: []WorkflowStep{{Name: "plan", Type: plannerPool}},
				}}
			})

			user := textTurn("user", "run the three tasks")
			body := map[string]any{"messages": []planTurn{user}, "tools": []planTool{{Type: "function", Function: functionSpec{Name: "runSubagent"}}}}
			width := 2
			if api == ResponsesAPI {
				body = map[string]any{"input": "run the three tasks", "tools": []any{map[string]string{"type": "function", "name": "runSubagent"}}, "parallel_tool_calls": false}
				width = 1
			}

			for offset := 0; ; offset += width {
				req := httptest.NewRequest(http.MethodPost, "/v1/"+api, strings.NewReader(string(planJSON(body))))
				req.Header.Set("Authorization", auth)
				out := httptest.NewRecorder()
				handler.ServeHTTP(out, req)
				if out.Code != http.StatusOK || strings.Contains(out.Body.String(), "original") {
					t.Fatalf("wave at %d: HTTP %d %s", offset, out.Code, out.Body.String())
				}

				if offset >= 3 {
					if turns.Load() != 2 || !strings.Contains(out.Body.String(), "finished") {
						t.Fatalf("unexpected completion: %s", out.Body.String())
					}
					break
				}

				var assistant planTurn
				if api == ChatAPI {
					var reply struct{ Choices []struct{ Message planTurn } }
					if err := json.Unmarshal(out.Body.Bytes(), &reply); err != nil || len(reply.Choices) != 1 {
						t.Fatalf("invalid Chat response: %s", out.Body.String())
					}

					assistant = reply.Choices[0].Message
				} else {
					var err error
					assistant, err = responsesPlanTurn(out.Body.Bytes())
					if err != nil {
						t.Fatal(err)
					}
				}

				calls := assistant.ToolCalls
				if turns.Load() != 1 || len(calls) != min(width, 3-offset) {
					t.Fatalf("invalid wave at %d: %s", offset, out.Body.String())
				}

				var results []any
				if api == ChatAPI {
					results = append(results, user, assistant)
				}

				for index := len(calls) - 1; index >= 0; index-- {
					call := calls[index]
					if !strings.Contains(call.Function.Arguments, fmt.Sprintf("task%d", offset+index)) {
						t.Fatalf("unexpected order: %s", call.Function.Arguments)
					}

					result := fmt.Sprintf("result%d", offset+index)
					if api == ChatAPI {
						results = append(results, planTurn{Role: "tool", ToolCallID: call.ID, Content: planJSON(result)})
					} else {
						results = append(results, map[string]string{"type": "function_call_output", "call_id": call.ID, "output": result})
					}
				}

				delete(body, "parallel_tool_calls")
				if api == ChatAPI {
					body["messages"] = results
				} else {
					body["input"] = results
				}
			}
		})
	}
}

func TestQueuedWorkerCalls(t *testing.T) {
	var coordinator, worker atomic.Int32
	handler, auth := adaptivePlannerHandler(t, ResponsesAPI, func(out http.ResponseWriter, req *http.Request) {
		switch strings.Split(req.URL.Path, "/")[1] {
		case "classify":
			fmt.Fprint(out, `{"choices":[{"message":{"content":"{\"workload\":\"standard\"}"}}]}`)
		case "coordinator":
			if coordinator.Add(1) != 1 {
				t.Error("resumed workflow returned to the initial planner")
				return
			}

			fmt.Fprint(out, `{"status":"completed","output":[{"type":"reasoning","encrypted_content":"private-plan"},{"type":"function_call","call_id":"progress","name":"manage_todo_list","arguments":"{\"todoList\":[]}"},{"type":"function_call","call_id":"delegate","name":"llmgw_delegate","arguments":"{\"task\":\"inspect both\",\"role\":\"implementation\"}"}]}`)
		case "critic":
			coordinator.Add(1)
			var body struct {
				Input     json.RawMessage
				Reasoning struct{ Effort string }
			}
			if err := json.NewDecoder(req.Body).Decode(&body); err != nil {
				t.Error(err)
				return
			}

			input := string(body.Input)
			if req.URL.Path != "/critic/"+ResponsesAPI || body.Reasoning.Effort != "low" || strings.Contains(input, "private-plan") || !strings.Contains(input, "inspected") || !strings.Contains(input, "output0") {
				t.Error("follow-up lost the Responses route, mapped effort or public evidence, or replayed private planner reasoning")
			}

			sendPlan(out, ResponsesAPI, false, textTurn("assistant", "finished"))
		case "builder":
			if worker.Add(1) == 1 {
				fmt.Fprint(out, `{"status":"completed","output":[{"type":"reasoning","encrypted_content":"private"},{"type":"function_call","call_id":"first","name":"inspect","arguments":"{\"item\":1}"},{"type":"function_call","call_id":"second","name":"inspect","arguments":"{\"item\":2}"}]}`)
				return
			}

			var body struct{ Input json.RawMessage }
			if err := json.NewDecoder(req.Body).Decode(&body); err != nil {
				t.Error(err)
				return
			}

			input := string(body.Input)
			if strings.Count(input, `"encrypted_content":"private"`) != 1 || strings.Count(input, `"type":"function_call_output"`) != 2 || !strings.Contains(input, "output1") || !strings.Contains(input, "output2") {
				t.Error("worker did not receive both outputs with its original private replay")
			}

			sendPlan(out, ResponsesAPI, false, textTurn("assistant", "inspected"))
		default:
			t.Errorf("unexpected endpoint %s", req.URL.Path)
		}
	}, func(config *Config) {
		config.Planner.Workflows = map[Workload]string{Standard: parallelFlow}
		config.Planner.MaxCalls, config.Planner.MaxQueuedCalls = 1, 1
		config.Planner.FollowupWorkload = Complex
		config.Model("builder").PlanningAPI = ResponsesAPI
		config.Model("critic").PlanningAPI = ResponsesAPI
		config.Model("critic").DisableChatTools = true
		config.Model("critic").ReasoningEfforts = []string{"low"}
		config.Pool("complex").ReasoningEffortMap = map[string]string{"default": "low"}
	})

	tools := []any{map[string]string{"type": "function", "name": "manage_todo_list"}, map[string]string{"type": "function", "name": "inspect"}}
	body := map[string]any{"input": "inspect both", "tools": tools}
	post := func(want int) planTurn {
		t.Helper()
		req := httptest.NewRequest(http.MethodPost, "/v1/"+ResponsesAPI, strings.NewReader(string(planJSON(body))))
		req.Header.Set("Authorization", auth)
		out := httptest.NewRecorder()
		handler.ServeHTTP(out, req)
		if out.Code != want || strings.Contains(out.Body.String(), "private") || strings.Contains(out.Body.String(), "llmgw_delegate") {
			t.Fatalf("HTTP %d: %s", out.Code, out.Body.String())
		}

		if want != http.StatusOK {
			return planTurn{}
		}

		turn, err := responsesPlanTurn(out.Body.Bytes())
		if err != nil {
			t.Fatal(err)
		}

		return turn
	}

	for index, name := range []string{"manage_todo_list", "inspect", "inspect"} {
		if index == 2 {
			body["tools"] = tools[:1]
			post(http.StatusBadRequest)
			body["tools"] = tools
		}

		turn := post(http.StatusOK)
		if len(turn.ToolCalls) != 1 || turn.ToolCalls[0].Function.Name != name || worker.Load() != int32(min(index, 1)) || coordinator.Load() != 1 {
			t.Fatalf("unexpected wave %d: %+v", index, turn)
		}

		body["input"] = []any{map[string]string{"type": "function_call_output", "call_id": turn.ToolCalls[0].ID, "output": fmt.Sprintf("output%d", index)}}
	}

	if turnText(post(http.StatusOK)) != "finished" || worker.Load() != 2 || coordinator.Load() != 2 {
		t.Fatal("worker and coordinator did not resume exactly once")
	}
}

func TestPlannerToolCallRecovery(t *testing.T) {
	var turns atomic.Int32
	handler, auth := adaptivePlannerHandler(t, ChatAPI, func(out http.ResponseWriter, req *http.Request) {
		if strings.HasPrefix(req.URL.Path, "/classify/") {
			fmt.Fprint(out, `{"choices":[{"message":{"content":"{\"workload\":\"standard\"}"}}]}`)
			return
		}

		var body struct {
			Parallel *bool  `json:"parallel_tool_calls"`
			Effort   string `json:"reasoning_effort"`
		}
		if err := json.NewDecoder(req.Body).Decode(&body); err != nil {
			t.Error(err)
			return
		}

		answer := planTurn{Role: "assistant"}
		switch turns.Add(1) {
		case 1:
			answer.ToolCalls = []functionCall{adaptiveCall("task", "llmgw_delegate", `{"task":"inspect the files","role":"implementation"}`)}
		case 2:
			for index := range defaultCalls + 2 {
				answer.ToolCalls = append(answer.ToolCalls, adaptiveCall(fmt.Sprintf("discard%d", index), "read_file", `{}`))
			}
		case 3:
			if body.Parallel == nil || *body.Parallel || body.Effort != "low" || !strings.HasPrefix(req.URL.Path, "/builder/") {
				t.Error("retry did not preserve the worker and effort with a single tool call")
			}

			answer.ToolCalls = []functionCall{adaptiveCall("accepted", "read_file", `{"path":"only.txt"}`)}
		default:
			t.Error("unexpected generation")
		}

		sendPlan(out, ChatAPI, false, answer)
	}, func(config *Config) {
		config.Planner.MaxQueuedCalls = 1
		config.Pool("standard").ReasoningEffortMap = map[string]string{"default": "low", "low": "none"}
		config.Model("builder").ReasoningEfforts = []string{"low"}
	})
	payload := `{"messages":[{"role":"user","content":"inspect the files"}],"tools":[{"type":"function","function":{"name":"read_file","parameters":{"type":"object"}}}],"parallel_tool_calls":true}`
	req := httptest.NewRequest(http.MethodPost, "/v1/"+ChatAPI, strings.NewReader(payload))
	req.Header.Set("Authorization", auth)
	req.Header.Set("Content-Type", "application/json")
	out := httptest.NewRecorder()
	handler.ServeHTTP(out, req)
	if out.Code != http.StatusOK || turns.Load() != 3 || !strings.Contains(out.Body.String(), "only.txt") || strings.Contains(out.Body.String(), "discard") {
		t.Fatalf("HTTP %d after %d turns: %s", out.Code, turns.Load(), out.Body.String())
	}
}

func TestResponsesToolCallLimit(t *testing.T) {
	const correction = "Request a single operation."
	for _, test := range []struct {
		name     string
		retries  int
		parallel bool
		accept   bool
		queued   int
	}{
		{"client_serial", 1, false, true, 0},
		{"profile_serial", 1, true, true, 0},
		{"exhausted", 2, false, false, 0},
		{"disabled", 0, false, false, 0},
		{"queue_full", 1, false, false, 1},
	} {
		t.Run(test.name, func(t *testing.T) {
			var turns atomic.Int32
			handler, auth := adaptivePlannerHandler(t, ResponsesAPI, func(out http.ResponseWriter, req *http.Request) {
				if strings.HasPrefix(req.URL.Path, "/classify/") {
					fmt.Fprint(out, `{"choices":[{"message":{"content":"{\"workload\":\"standard\"}"}}]}`)
					return
				}

				var body map[string]json.RawMessage
				if err := json.NewDecoder(req.Body).Decode(&body); err != nil {
					t.Error(err)
					return
				}

				attempt := int(turns.Add(1))
				input := string(body["input"])
				if string(body["parallel_tool_calls"]) != "false" || string(body["tool_choice"]) != `"required"` {
					t.Error("lost the single-call or first-action constraint")
				}

				if strings.Contains(input, "rejected") || strings.Contains(input, correction) != (attempt > 1) {
					t.Error("replayed a rejected batch or sent incorrect retry feedback")
				}

				if test.queued > 0 && attempt == 1 {
					sendPlan(out, ResponsesAPI, false, planTurn{ToolCalls: []functionCall{
						adaptiveCall("rejected1", "manage_todo_list", `{}`),
						adaptiveCall("rejected2", "manage_todo_list", `{}`),
						adaptiveCall("rejected3", "manage_todo_list", `{}`),
					}})
					return
				}

				if test.accept && attempt == 2 {
					fmt.Fprint(out, `{"status":"completed","output":[{"type":"function_call","call_id":"accepted","name":"manage_todo_list","arguments":"{\"todoList\":[]}"}]}`)
					return
				}

				fmt.Fprint(out, `{"status":"completed","output":[{"type":"reasoning","encrypted_content":"rejected-private"},{"type":"function_call","call_id":"rejected1","name":"manage_todo_list","arguments":"{}"},{"type":"function_call","call_id":"rejected2","name":"manage_todo_list","arguments":"{}"}]}`)
			}, func(config *Config) {
				config.Planner.ToolCallRetries = new(test.retries)
				config.Planner.ToolCallRetryPrompt = correction
				config.Planner.MaxQueuedCalls = test.queued
				if test.parallel {
					config.Planner.MaxCalls = 1
				}
			})

			payload := fmt.Sprintf(`{"input":"update tasks","tools":[{"type":"function","name":"manage_todo_list","parameters":{"type":"object"}}],"parallel_tool_calls":%t}`, test.parallel)
			req := httptest.NewRequest(http.MethodPost, "/v1/"+ResponsesAPI, strings.NewReader(payload))
			req.Header.Set("Authorization", auth)
			out := httptest.NewRecorder()
			handler.ServeHTTP(out, req)
			want, marker := http.StatusBadGateway, "got 2, allowed 1"
			if test.accept {
				want, marker = http.StatusOK, "todoList"
			}

			if out.Code != want || int(turns.Load()) != test.retries+1 || !strings.Contains(out.Body.String(), marker) || strings.Contains(out.Body.String(), "rejected") {
				t.Fatalf("HTTP %d after %d turns: %s", out.Code, turns.Load(), out.Body.String())
			}
		})
	}
}

func TestAdaptiveEditStream(t *testing.T) {
	for _, api := range []string{ChatAPI, ResponsesAPI} {
		t.Run(api, func(t *testing.T) {
			const arguments = `{"filePath":"sample.txt","content":"edited"}`
			var steps atomic.Int32
			handler, auth := adaptiveHandler(t, func(out http.ResponseWriter, req *http.Request) {
				if strings.HasPrefix(req.URL.Path, "/classify/") {
					fmt.Fprint(out, `{"choices":[{"message":{"content":"{\"workload\":\"standard\"}"}}]}`)
					return
				}

				var body struct {
					Messages []planTurn
					Tools    []planTool
				}
				if err := json.NewDecoder(req.Body).Decode(&body); err != nil {
					t.Error(err)
					return
				}

				last := body.Messages[len(body.Messages)-1]
				answer := planTurn{Role: "assistant"}
				switch steps.Add(1) {
				case 1:
					if strings.Contains(turnText(body.Messages[0]), "runSubagent") {
						t.Error("advertised an unavailable agent")
					}

					answer.ToolCalls = []functionCall{adaptiveCall("task", "llmgw_delegate", `{"task":"create the file","role":"implementation"}`)}
				case 2:
					if len(body.Tools) != 1 || body.Tools[0].Function.Name != "create_file" {
						t.Error("wrong worker capabilities")
					}

					answer.ToolCalls = []functionCall{adaptiveCall("edit", "create_file", arguments)}
				case 3:
					if last.ToolCallID != "edit" || turnText(last) != "edited" {
						t.Error("wrong edit result")
					}

					answer = textTurn("assistant", "private worker result")
				case 4:
					answer = textTurn("assistant", "complete")
				default:
					answer.ToolCalls = []functionCall{adaptiveCall("unsupported", "runSubagent", `{}`)}
				}

				sendPlan(out, ChatAPI, false, answer)
			})
			server := httptest.NewServer(handler)
			defer server.Close()
			client := server.Client()
			client.Timeout = 5 * time.Second
			field := "messages"
			tool := map[string]any{"name": "create_file", "parameters": map[string]string{"type": "object"}}
			if api == ChatAPI {
				tool = map[string]any{"type": "function", "function": tool}
			} else {
				tool["type"], field = "function", "input"
			}

			post := func(input any, want int) []string {
				t.Helper()
				payload := planJSON(map[string]any{field: input, "tools": []any{tool}, "stream": true, "model": ModelID, "parallel_tool_calls": false})
				req, err := http.NewRequestWithContext(t.Context(), http.MethodPost, server.URL+"/v1/"+api, strings.NewReader(string(payload)))
				if err != nil {
					t.Fatal(err)
				}

				req.Header.Set("Authorization", auth)
				req.Header.Set("Content-Type", "application/json")
				response, err := client.Do(req)
				if err != nil {
					t.Fatal(err)
				}

				defer response.Body.Close()
				if response.StatusCode != want {
					t.Fatalf("unexpected HTTP %d, want %d", response.StatusCode, want)
				}

				if want != http.StatusOK {
					return nil
				}

				if response.Header.Get(WorkflowHeader) != delegateFlow || response.Header.Get("Content-Type") != "text/event-stream" {
					t.Fatal("missing streaming workflow headers")
				}

				var frames []string
				for event, err := range sse.Read(response.Body, nil) {
					if err != nil {
						t.Fatal(err)
					}

					if strings.Contains(event.Data, "private") || strings.Contains(event.Data, "llmgw_delegate") {
						t.Fatal("private planning data in stream")
					}

					frames = append(frames, event.Data)
				}

				return frames
			}

			user := textTurn("user", "create sample.txt")
			first := post([]planTurn{user}, http.StatusOK)
			var call functionCall
			for _, frame := range first {
				if frame == "[DONE]" {
					continue
				}

				var event struct {
					Type    string
					Choices []struct{ Delta planTurn }
					Item    struct {
						CallID          string `json:"call_id"`
						Name, Arguments string
					}
				}
				if err := json.Unmarshal([]byte(frame), &event); err != nil {
					t.Fatal(err)
				}

				if event.Type == "response.output_item.done" {
					call = adaptiveCall(event.Item.CallID, event.Item.Name, event.Item.Arguments)
				} else if len(event.Choices) == 1 && len(event.Choices[0].Delta.ToolCalls) == 1 {
					call = event.Choices[0].Delta.ToolCalls[0]
				}
			}

			if !strings.HasPrefix(call.ID, callPrefix) || call.Function.Name != "create_file" || call.Function.Arguments != arguments || steps.Load() != 2 {
				t.Fatalf("unexpected edit handoff: %v", first)
			}

			var edit struct{ FilePath, Content string }
			if err := json.Unmarshal([]byte(call.Function.Arguments), &edit); err != nil {
				t.Fatal(err)
			}

			path := filepath.Join(t.TempDir(), edit.FilePath)
			if err := os.WriteFile(path, []byte(edit.Content), 0600); err != nil {
				t.Fatal(err)
			}

			data, err := os.ReadFile(path)
			if err != nil {
				t.Fatal(err)
			}

			result := textTurn("tool", string(data))
			result.ToolCallID = call.ID
			var next any = []planTurn{user, {Role: "assistant", ToolCalls: []functionCall{call}}, result}
			if api == ResponsesAPI {
				next = []map[string]string{{"type": "function_call_output", "call_id": call.ID, "output": string(data)}}
			}

			final := strings.Join(post(next, http.StatusOK), "\n")
			if !strings.Contains(final, `"complete"`) || steps.Load() != 4 {
				t.Fatalf("wrong final answer: %s", final)
			}

			post(next, http.StatusGone)
			failure := strings.Join(post([]planTurn{user}, http.StatusOK), "\n")
			if !strings.Contains(failure, "gateway_error") || strings.Contains(failure, "runSubagent") || strings.Contains(failure, "[DONE]") || strings.Contains(failure, "response.completed") {
				t.Fatalf("missing stream failure: %s", failure)
			}
		})
	}
}

func TestAgentPlannerBudgetExceeded(t *testing.T) {
	handler, auth := adaptivePlannerHandler(t, ResponsesAPI, func(out http.ResponseWriter, req *http.Request) {
		if req.URL.Path != "/coordinator/"+ResponsesAPI {
			t.Errorf("unexpected endpoint: %s", req.URL.Path)
		}

		out.WriteHeader(http.StatusTooManyRequests)
		fmt.Fprint(out, `{"error":{"type":"budget_exceeded","code":"user_budget_exceeded","message":"private account data"}}`)
	}, func(config *Config) {
		config.Planner.StreamProgress = new(false)
	})

	out := workflowPost(handler, auth, ResponsesAPI, map[string]any{
		"input":  "inspect",
		"tools":  []map[string]string{{"type": "function", "name": "runSubagent"}},
		"stream": true,
	}, nil)
	body := out.Body.String()
	if out.Code != http.StatusPaymentRequired || !strings.Contains(body, `"code":"insufficient_quota"`) || !strings.Contains(body, `"retryable":false`) || strings.Contains(body, "private") {
		t.Fatalf("expected sanitized planner quota error, got HTTP %d %s", out.Code, body)
	}
}

func TestAgentPlannerUpstreamStreamFailure(t *testing.T) {
	for _, test := range []struct {
		name, data, cause string
		status            int
	}{
		{"budget", `{"error":{"type":"budget_exceeded","code":"user_budget_exceeded","message":"private"}}`, quotaCode, http.StatusPaymentRequired},
		{"truncated", `{"type":"response.created","response":{"id":"private"}}`, "invalid_stream", http.StatusBadGateway},
	} {
		t.Run(test.name, func(t *testing.T) {
			handler, auth := adaptivePlannerHandler(t, ResponsesAPI, func(out http.ResponseWriter, req *http.Request) {
				var request struct{ Stream bool }
				if req.URL.Path != "/coordinator/"+ResponsesAPI || json.NewDecoder(req.Body).Decode(&request) != nil || !request.Stream {
					t.Error("expected a streaming planner request")
				}

				out.Header().Set("Content-Type", "text/event-stream")
				fmt.Fprintf(out, "data: %s\n\n", test.data)
			}, func(config *Config) {
				config.Planner.StreamProgress = new(false)
			})
			var logs strings.Builder
			handler.router.options.Logger = log.New(&logs, "", 0)
			out := workflowPost(handler, auth, ResponsesAPI, map[string]any{
				"input":  "inspect",
				"tools":  []map[string]string{{"type": "function", "name": "runSubagent"}},
				"stream": true,
			}, nil)
			body := out.Body.String()
			if out.Code != test.status || strings.Contains(body+logs.String(), "private") {
				t.Fatalf("unexpected planner response: HTTP %d %s\n%s", out.Code, body, logs.String())
			}

			if test.status == http.StatusPaymentRequired && (!strings.Contains(body, `"code":"insufficient_quota"`) || !strings.Contains(body, `"retryable":false`)) {
				t.Fatalf("missing non-retryable quota response: %s", body)
			}

			if !strings.Contains(logs.String(), "upstream_status=200 ") || !strings.Contains(logs.String(), "cause="+test.cause) {
				t.Errorf("missing upstream status or cause: %s", logs.String())
			}
		})
	}
}

func TestAgentQuotaFailover(t *testing.T) {
	var plans, assignments, rejected, backups atomic.Int32
	handler, auth := adaptivePlannerHandler(t, ResponsesAPI, func(out http.ResponseWriter, req *http.Request) {
		switch strings.Split(req.URL.Path, "/")[1] {
		case "coordinator":
			plans.Add(1)
			out.Header().Set("Content-Type", "text/event-stream")
			fmt.Fprint(out, `data: {"type":"error","code":"insufficient_quota","message":"private"}`+"\n\n")
		case "alternate":
			if backups.Load() != 0 {
				workflowReply(out, "finished")
				return
			}

			workflowReply(out, "", adaptiveCall("one", "llmgw_delegate", `{"id":"inspect","task":"inspect","title":"Inspect","role":"research"}`))
		case "small":
			assignments.Add(1)
			out.WriteHeader(http.StatusPaymentRequired)
		case "builder":
			if req.URL.Path == "/builder/"+ResponsesAPI {
				rejected.Add(1)
				out.WriteHeader(http.StatusBadRequest)
				fmt.Fprint(out, `{"error":{"type":"invalid_request_error","code":"invalid_union","param":"input","message":"private"}}`)
				return
			}

			backups.Add(1)
			workflowReply(out, "worker result")
		default:
			t.Errorf("unexpected route: %s", req.URL.Path)
		}
	}, func(config *Config) {
		alternate := *config.Model("coordinator")
		alternate.Name, alternate.Model, alternate.PlanningAPI = "alternate", "alternate", ChatAPI
		alternate.BaseURL = strings.TrimSuffix(alternate.BaseURL, "/coordinator") + "/alternate"
		config.Models = append(config.Models, alternate)
		config.Pool(plannerPool).Members = append(config.Pool(plannerPool).Members, Member{Model: alternate.Name})
		config.Model("builder").PlanningAPI = ResponsesAPI
		config.Pool("simple").Members = append(config.Pool("simple").Members, Member{Model: "builder"})
	})

	out := workflowPost(handler, auth, ResponsesAPI, map[string]any{
		"input":  "inspect",
		"tools":  []map[string]string{{"type": "function", "name": "runSubagent"}},
		"stream": true,
	}, nil)
	stream := out.Body.String()
	if out.Code != http.StatusOK || !strings.Contains(stream, "finished") || strings.Contains(stream, quotaCode) || strings.Contains(stream, "private") ||
		plans.Load() != 1 || assignments.Load() != 1 || rejected.Load() != 1 || backups.Load() != 1 {
		t.Fatalf("expected planner and component failover, got HTTP %d: %s", out.Code, stream)
	}
}

func TestAgentQuotaStream(t *testing.T) {
	for _, api := range []string{ChatAPI, ResponsesAPI} {
		t.Run(api, func(t *testing.T) {
			handler, auth := adaptiveHandler(t, func(out http.ResponseWriter, req *http.Request) {
				switch strings.Split(req.URL.Path, "/")[1] {
				case "coordinator":
					workflowReply(out, "", adaptiveCall("one", "llmgw_delegate", `{"id":"inspect","task":"inspect","title":"Inspect","role":"research"}`))
				case "small":
					out.WriteHeader(http.StatusTooManyRequests)
					fmt.Fprint(out, `{"error":{"type":"insufficient_quota","message":"private account data"}}`)
				default:
					t.Errorf("unexpected endpoint: %s", req.URL.Path)
				}
			})

			body := map[string]any{"stream": true}
			if api == ResponsesAPI {
				body["input"] = "inspect"
				body["tools"] = []map[string]string{{"type": "function", "name": "runSubagent"}}
			} else {
				body["messages"] = []planTurn{textTurn("user", "inspect")}
				body["tools"] = []planTool{{Type: "function", Function: functionSpec{Name: "runSubagent"}}}
			}

			out := workflowPost(handler, auth, api, body, nil)
			stream := out.Body.String()
			if out.Code != http.StatusOK || !strings.Contains(stream, ": llmgw stage=") || strings.Count(stream, `"code":"insufficient_quota"`) != 1 || !strings.Contains(stream, `"retryable":false`) {
				t.Fatalf("missing quota error after progress: HTTP %d %s", out.Code, stream)
			}

			if strings.Contains(stream, "private") || strings.Contains(stream, "[DONE]") || strings.Contains(stream, "response.completed") || (api == ResponsesAPI) != strings.Contains(stream, "event: error") {
				t.Fatalf("invalid terminal quota event: %s", stream)
			}
		})
	}
}

func TestAdaptiveDirectOverride(t *testing.T) {
	handler, auth := adaptiveHandler(t, func(out http.ResponseWriter, req *http.Request) {
		switch strings.Split(req.URL.Path, "/")[1] {
		case "classify":
			fmt.Fprint(out, `{"choices":[{"message":{"content":"{\"workload\":\"standard\"}"}}]}`)
		case "builder":
			fmt.Fprint(out, `{"choices":[{"message":{"role":"assistant","content":"done"}}]}`)
		default:
			t.Error("direct request entered planner")
		}
	})
	for _, test := range []struct {
		body string
		want int
	}{
		{`{"messages":[{"role":"user","content":"subtask"}],"tools":[{"type":"function","function":{"name":"read_file"}}]}`, 200},
		{`{"messages":[{"role":"tool","tool_call_id":"call_llmgw_private","content":"tool result"}]}`, 400},
	} {
		req := httptest.NewRequest(http.MethodPost, "/v1/"+ChatAPI, strings.NewReader(test.body))
		req.Header.Set("Authorization", auth)
		req.Header.Set(RunHeader, directFlow)
		out := httptest.NewRecorder()
		handler.ServeHTTP(out, req)
		if out.Code != test.want || test.want == 200 && out.Header().Get(WorkflowHeader) != directFlow {
			t.Fatalf("unexpected direct result: %d %s", out.Code, out.Body.String())
		}
	}
}

func TestAdaptiveDelegationRetry(t *testing.T) {
	for _, test := range []struct {
		name, invalid, reason string
		retries               *int
		attempts              int32
		recover               bool
	}{
		{"role", `{"task":"private","role":"builder"}`, "invalid adaptive task role", nil, 2, true},
		{"duplicate", `{"task":"private","id":"work"}`, "duplicate adaptive task id", nil, 2, true},
		{"oversized", `{"task":"private","title":"` + strings.Repeat("x", 100) + `"}`, "arguments exceed 100 bytes", nil, 2, true},
		{"exhausted", `{"task":"private","id":" invalid"}`, "leading or trailing whitespace", new(2), 3, false},
		{"disabled", `{"task":"private","role":"builder"}`, "invalid adaptive task role", new(0), 1, false},
	} {
		t.Run(test.name, func(t *testing.T) {
			var attempts, workers atomic.Int32
			handler, auth := adaptiveHandler(t, func(out http.ResponseWriter, req *http.Request) {
				if strings.HasPrefix(req.URL.Path, "/classify/") {
					fmt.Fprint(out, `{"choices":[{"message":{"content":"{\"workload\":\"standard\"}"}}]}`)
					return
				}

				var body struct {
					Messages []planTurn
					Choice   string `json:"tool_choice"`
				}
				if err := json.NewDecoder(req.Body).Decode(&body); err != nil {
					t.Error(err)
					return
				}

				last := body.Messages[len(body.Messages)-1]
				if strings.HasPrefix(req.URL.Path, "/small/") {
					workers.Add(1)
					if !strings.Contains(turnText(last), `"task":"corrected"`) || !strings.Contains(turnText(last), `"source":"planner/2/1"`) {
						t.Error("worker received a rejected task or the wrong source")
					}

					sendPlan(out, ChatAPI, false, textTurn("assistant", "done"))
					return
				}

				expected := "/critic/"
				if attempts.Load() == 0 {
					expected = "/coordinator/"
				}

				if !strings.HasPrefix(req.URL.Path, expected) {
					t.Errorf("unexpected delegation route: %s", req.URL.Path)
				}

				if last.Role == "tool" {
					sendPlan(out, ChatAPI, false, textTurn("assistant", "finished"))
					return
				}

				attempt := attempts.Add(1)
				if attempt > 1 {
					prompt := turnText(body.Messages[0])
					if len(body.Messages) != 2 || body.Choice != "required" || !strings.Contains(prompt, test.reason) || !strings.Contains(prompt, "correct this batch") || strings.Contains(prompt, "private") {
						t.Error("retry lost the first-action constraint or included invalid feedback")
					}
				}

				calls := []functionCall{
					adaptiveCall("client", "manage_todo_list", `{"todoList":[]}`),
					adaptiveCall("one", "llmgw_delegate", `{"id":"work","task":"discarded"}`),
					adaptiveCall("two", "llmgw_delegate", test.invalid),
				}
				if test.recover && attempt == test.attempts {
					calls = []functionCall{adaptiveCall("fixed", "llmgw_delegate", `{"id":"work","task":"corrected","role":"research"}`)}
				}

				sendPlan(out, ChatAPI, false, planTurn{Role: "assistant", ToolCalls: calls})
			})
			handler.router.planning.ComponentBytes = 100
			handler.router.planning.FollowupWorkload = Complex
			handler.router.planning.DelegationRetryPrompt = "correct this batch"
			if test.retries != nil {
				handler.router.planning.DelegationRetries = test.retries
			}

			req := httptest.NewRequest(http.MethodPost, "/v1/"+ChatAPI, strings.NewReader(`{"messages":[{"role":"user","content":"plan"}],"tools":[{"type":"function","function":{"name":"manage_todo_list"}}]}`))
			req.Header.Set("Authorization", auth)
			out := httptest.NewRecorder()
			handler.ServeHTTP(out, req)
			if attempts.Load() != test.attempts || strings.Contains(out.Body.String(), "private") || strings.Contains(out.Body.String(), "manage_todo_list") {
				t.Fatalf("unexpected attempts or leaked call: %d, %s", attempts.Load(), out.Body)
			}

			if test.attempts > 1 && (out.Header().Get(WorkloadHeader) != string(Complex) || out.Header().Get(PoolHeader) != string(Complex) || out.Header().Get(EndpointHeader) != "critic") {
				t.Fatalf("incorrect follow-up route: %v", out.Header())
			}

			for _, pool := range handler.Status().Pools {
				if pool.Name == plannerPool && (pool.Members[0].Calls != 1 || pool.Members[0].Retries != 0) {
					t.Fatalf("unexpected initial planner usage: %+v", pool.Members[0])
				}

				if pool.Name == string(Complex) && pool.Members[0].Retries != int64(test.attempts-1) {
					t.Fatalf("follow-up retry count: %+v", pool.Members[0])
				}
			}

			if !test.recover {
				if out.Code != http.StatusBadGateway || !strings.Contains(out.Body.String(), test.reason) || workers.Load() != 0 || len(handler.documents.Inventory("")) != 0 {
					t.Fatalf("rejected batch was not isolated: %d %s", out.Code, out.Body)
				}
				return
			}

			if out.Code != http.StatusOK || workers.Load() != 1 || !strings.Contains(out.Body.String(), "finished") {
				t.Fatalf("failed to recover: %d %s", out.Code, out.Body)
			}
		})
	}
}

func TestAdaptiveGeneratedIDs(t *testing.T) {
	policy, err := (PlannerPolicy{Mode: adaptiveMode}).compile()
	if err != nil {
		t.Fatal(err)
	}

	plan := planState{
		Workflow:  delegateFlow,
		Rounds:    6,
		Completed: []component{{ID: "task-6-1", Done: true}},
		Blocked:   []component{{ID: "task-6-2", Criteria: "unrelated"}},
	}
	calls := []functionCall{
		adaptiveCall("first", "llmgw_delegate", `{"task":"new work","depends_on":["task-6-1"]}`),
		adaptiveCall("second", "llmgw_delegate", `{"task":"another task"}`),
	}
	if err := plan.queueDelegations(calls, policy); err != nil {
		t.Fatal(err)
	}

	if len(plan.Components) != 2 || plan.Components[0].ID != "task-6-3" || plan.Components[1].ID != "task-6-4" || plan.Components[1].Criteria != "" {
		t.Fatal("generated ID collided with a completed, blocked or newly queued task")
	}
}

func TestAdaptiveCompletedIDConflict(t *testing.T) {
	var calls, workers atomic.Int32
	handler, auth := adaptivePlannerHandler(t, ResponsesAPI, func(out http.ResponseWriter, req *http.Request) {
		if strings.HasPrefix(req.URL.Path, "/classify/") {
			fmt.Fprint(out, `{"choices":[{"message":{"content":"{\"workload\":\"standard\"}"}}]}`)
			return
		}

		if !strings.HasPrefix(req.URL.Path, "/coordinator/") {
			workers.Add(1)
			sendPlan(out, ChatAPI, false, textTurn("assistant", "verified result"))
			return
		}

		if strings.HasSuffix(req.URL.Path, "/input_tokens") {
			fmt.Fprint(out, `{"input_tokens":1500}`)
			return
		}

		var body struct{ Input []json.RawMessage }
		if err := json.NewDecoder(req.Body).Decode(&body); err != nil {
			t.Error(err)
			return
		}

		if req.URL.Path != "/coordinator/"+ResponsesAPI || len(body.Input) == 0 {
			t.Error("expected a Responses coordinator request")
			return
		}

		var answer planTurn
		step := calls.Add(1)
		var system planTurn
		if err := json.Unmarshal(body.Input[0], &system); err != nil {
			t.Error(err)
			return
		}

		prompt := turnText(system)
		input := string(planJSON(body.Input))
		if step > 1 && (!strings.Contains(prompt, `Completed task IDs (prerequisites only): ["private-id"]`) ||
			!strings.Contains(input, "accepted-replay") || strings.Count(input, "verified result") != 1 || strings.Contains(input, "different work")) {
			t.Error("lost the completed task or replayed rejected work")
		}

		if step == 3 && (!strings.Contains(prompt, `Conflicting completed task ID: "private-id"`) || !strings.Contains(prompt, "task-2-1")) {
			t.Error("retry did not identify the conflict and a fresh ID")
		}

		switch step {
		case 1:
			fmt.Fprint(out, `{"status":"completed","output":[{"type":"reasoning","id":"rs_initial","summary":[],"encrypted_content":"accepted-replay"},{"type":"function_call","id":"fc_initial","call_id":"initial","name":"llmgw_delegate","arguments":"{\"id\":\"private-id\",\"task\":\"verify\"}"}]}`)
			return
		case 2, 3:
			answer.ToolCalls = []functionCall{adaptiveCall("conflict", "llmgw_delegate", `{"id":"private-id","task":"different work"}`)}
		case 4:
			if !strings.Contains(input, "continue") || strings.Contains(prompt, "Conflicting completed task ID:") {
				t.Error("resume lost the new instruction or persisted transient retry feedback")
			}
			answer = textTurn("assistant", "finished")
		default:
			t.Error("unbounded delegation retry")
		}

		answer.Role = "assistant"
		sendPlan(out, ResponsesAPI, false, answer)
	})
	post := func(message, handle string) *httptest.ResponseRecorder {
		body := planJSON(map[string]any{"messages": []planTurn{textTurn("user", message)}})
		req := httptest.NewRequest(http.MethodPost, "/v1/"+ChatAPI, strings.NewReader(string(body)))
		req.Header.Set("Authorization", auth)
		req.Header.Set(ResumeHeader, handle)
		out := httptest.NewRecorder()
		handler.ServeHTTP(out, req)
		return out
	}

	first := post("verify changes", "")
	handle := first.Header().Get(ResumeHeader)
	if first.Code != http.StatusOK || handle == "" || calls.Load() != 3 || workers.Load() != 1 || !strings.Contains(first.Body.String(), "reused a completed task ID") ||
		strings.Contains(first.Body.String(), "private-id") || strings.Contains(first.Body.String(), "accepted-replay") {
		t.Fatalf("repeated completed ID did not checkpoint safely: %d %s", first.Code, first.Body)
	}

	last := post("continue", handle)
	if last.Code != http.StatusOK || !strings.Contains(last.Body.String(), "finished") || workers.Load() != 1 || calls.Load() != 4 {
		t.Fatalf("resume repeated work or failed: %d %s", last.Code, last.Body)
	}
}

func TestAdaptiveBlockedCheckpoint(t *testing.T) {
	var steps atomic.Int32
	handler, auth := adaptivePlannerHandler(t, ChatAPI, func(out http.ResponseWriter, req *http.Request) {
		if strings.HasPrefix(req.URL.Path, "/classify/") {
			fmt.Fprint(out, `{"choices":[{"message":{"content":"{\"workload\":\"standard\"}"}}]}`)
			return
		}

		var answer planTurn
		switch steps.Add(1) {
		case 1, 4:
			answer = planTurn{Role: "assistant", ToolCalls: []functionCall{
				adaptiveCall("check", "llmgw_delegate", `{"id":"check","task":"verify","criteria":"passes"}`),
				adaptiveCall("after", "llmgw_delegate", `{"id":"after","task":"summarize","depends_on":["check"]}`),
			}}
		case 2:
			answer = textTurn("assistant", `{"llmgw_status":"blocked","reason":"check unavailable"}`)
		case 3:
			answer = textTurn("assistant", "premature success")
		case 5, 6:
			answer = textTurn("assistant", "passed")
		case 7:
			answer = textTurn("assistant", "verified")
		default:
			t.Error("unexpected inference")
		}

		sendPlan(out, ChatAPI, false, answer)
	}, func(config *Config) {
		config.Classification.Categories = map[string]Label{"verification": {Description: "Check changes"}, "other": {Description: "Other"}}
		config.Rules.Category = []decision.Rule[string]{{When: `text == "verify changes"`, Then: "verification"}, {Then: "other"}}
	})
	post := func(message, handle string) *httptest.ResponseRecorder {
		t.Helper()
		body := planJSON(map[string]any{"messages": []planTurn{textTurn("user", message)}})
		req := httptest.NewRequest(http.MethodPost, "/v1/"+ChatAPI, strings.NewReader(string(body)))
		req.Header.Set("Authorization", auth)
		req.Header.Set(ResumeHeader, handle)
		out := httptest.NewRecorder()
		handler.ServeHTTP(out, req)
		if out.Code != http.StatusOK || out.Header().Get(WorkflowHeader) != delegateFlow || out.Header().Get(CategoryHeader) != "verification" {
			t.Fatalf("unexpected checkpoint reply: %d %s", out.Code, out.Body.String())
		}

		return out
	}
	first := post("verify changes", "")
	handle := first.Header().Get(ResumeHeader)
	if handle == "" || steps.Load() != 3 || !strings.Contains(first.Body.String(), "2 blocked") || strings.Contains(first.Body.String(), "premature success") {
		t.Fatalf("failed to checkpoint blocked work: %s", first.Body.String())
	}

	last := post("continue", handle)
	if steps.Load() != 7 || !strings.Contains(last.Body.String(), "verified") || last.Header().Get(ResumeHeader) != "" {
		t.Fatalf("retry did not finish: %s", last.Body.String())
	}
}

func TestAdaptiveDependencies(t *testing.T) {
	policy, err := (PlannerPolicy{Mode: adaptiveMode}).compile()
	if err != nil {
		t.Fatal(err)
	}

	plan := planState{Workflow: parallelFlow, Options: make(map[string]json.RawMessage)}
	add := func(args string) error {
		calls := []functionCall{adaptiveCall("call", "llmgw_delegate", args)}
		if err := plan.queueDelegations(calls, policy); err != nil {
			return err
		}

		plan.Messages = append(plan.Messages, planTurn{Role: "assistant", ToolCalls: calls})
		return nil
	}
	for _, args := range []string{
		`{"task":"inspect","id":"first"}`,
		`{"task":"test","id":"test","depends_on":["first"],"criteria":"verified"}`,
		`{"task":"other","id":"independent"}`,
	} {
		if err := add(args); err != nil {
			t.Fatal(err)
		}
	}

	for _, args := range []string{
		`{"task":"duplicate","id":"test"}`,
		`{"task":"self","id":"self","parent":"self"}`,
		`{"task":"cycle","id":"first","depends_on":["test"]}`,
		`{"task":"missing","depends_on":["future"]}`,
		`{"task":"bad role","role":"planner"}`,
	} {
		if err := add(args); err == nil {
			t.Fatalf("accepted %s", args)
		}
	}

	for _, test := range []struct {
		workflow string
		parallel bool
		want     []int
	}{
		{delegateFlow, true, []int{0}},
		{parallelFlow, false, []int{0}},
		{parallelFlow, true, []int{0, 2}},
	} {
		batch := plan
		batch.Components = slices.Clone(plan.Components)
		for index := range batch.Components {
			batch.Components[index].Messages = slices.Clone(batch.Components[index].Messages)
		}

		batch.Options = map[string]json.RawMessage{"parallel_tool_calls": planJSON(test.parallel)}
		batch.Workflow = test.workflow
		if ready := batch.readyComponents(policy); !slices.Equal(ready, test.want) {
			t.Fatalf("%s: got %v, want %v", test.workflow, ready, test.want)
		}
	}

	plan.Components[0].Done, plan.Components[0].Failed = true, true
	plan.Components[2].Done = true
	gateway := router{planning: policy}
	if _, err := gateway.runComponents(t.Context(), "owner", &plan, requestLog{}); err != nil {
		t.Fatal(err)
	}

	if len(plan.Blocked) != 2 || len(plan.Completed) != 1 || plan.Completed[0].ID != "independent" {
		t.Fatal("failed prerequisite completed a dependent task")
	}

	if add(`{"task":"retry","id":"test"}`) == nil {
		t.Fatal("retry bypassed failed prerequisite")
	}

	if add(`{"task":"retry","id":"first"}`) != nil || add(`{"task":"retry","id":"test"}`) != nil || plan.Components[1].Criteria != "verified" {
		t.Fatal("retry did not retain criteria")
	}

	messages, err := plan.componentMessages(&plan.Components[0])
	if err != nil || !strings.Contains(turnText(messages[1]), `"task":"inspect"`) || !strings.Contains(turnText(messages[1]), `"retry_guidance":"retry"`) {
		t.Fatalf("retry replaced original assignment: %v", err)
	}

	plan.Components[0].Source = &assignmentRef{Turn: len(plan.Messages)}
	if _, err := plan.componentMessages(&plan.Components[0]); err == nil {
		t.Fatal("accepted a missing planner source")
	}
}

func TestAdaptiveCancellation(t *testing.T) {
	started := make(chan struct{})
	stopped := make(chan struct{})
	handler, auth := adaptiveHandler(t, func(out http.ResponseWriter, req *http.Request) {
		if strings.HasPrefix(req.URL.Path, "/classify/") {
			fmt.Fprint(out, `{"choices":[{"message":{"content":"{\"workload\":\"standard\"}"}}]}`)
			return
		}
		var payload json.RawMessage
		json.NewDecoder(req.Body).Decode(&payload)
		close(started)
		select {
		case <-req.Context().Done():
			close(stopped)
		case <-time.After(5 * time.Second):
			t.Error("client cancellation did not stop planner")
		}
	})
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	req := httptest.NewRequestWithContext(ctx, http.MethodPost, "/v1/"+ChatAPI, strings.NewReader(`{"messages":[{"role":"user","content":"plan"}]}`))
	req.Header.Set("Authorization", auth)
	done := make(chan struct{})
	go func() {
		defer close(done)
		handler.ServeHTTP(httptest.NewRecorder(), req)
	}()
	select {
	case <-started:
	case <-done:
		t.Fatal("planner did not start")
	case <-time.After(5 * time.Second):
		t.Fatal("planner start timed out")
	}

	view := func(ref string) *httptest.ResponseRecorder {
		request := httptest.NewRequest(http.MethodGet, "/api/cache/"+ref+"?view=contents", nil)
		request.SetPathValue("ref", ref)
		response := httptest.NewRecorder()
		handler.ServeAdminCache(response, request)
		return response
	}
	var rows []CacheNamespace
	listing := view("")
	if err := json.Unmarshal(listing.Body.Bytes(), &rows); err != nil || len(rows) != 1 || len(rows[0].Items) != 1 {
		t.Fatalf("missing active planner document: %s", listing.Body)
	}

	item := rows[0].Items[0]
	if !item.Live || item.State != "in progress" || !item.Details || item.Bytes != 0 || !item.Expires.IsZero() || handler.documents.Usage().Documents != 0 {
		t.Fatalf("expected an unsaved preview, got %+v", item)
	}

	var contents DocumentContents
	if err := json.Unmarshal(view(item.Label).Body.Bytes(), &contents); err != nil || !strings.Contains(contents.Text, "[user]\nplan") {
		t.Fatalf("missing active request: %q, %v", contents.Text, err)
	}

	cancel()
	<-done
	if view(item.Label).Code != http.StatusNotFound || len(handler.documents.Inventory("")) != 0 {
		t.Fatal("canceled request left a preview or saved snapshot")
	}

	select {
	case <-stopped:
	case <-time.After(5 * time.Second):
		t.Fatal("planner did not stop")
	}
}

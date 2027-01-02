package gateway

import (
	"encoding/json"
	"log"
	"maps"
	"net/http"
	"slices"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/heucuva/llmgw/internal/toolmenu"
)

func menuFixture(api, input string, names ...string) map[string]any {
	var tools []any
	for _, name := range names {
		function := map[string]any{"name": name, "description": "private definition", "parameters": map[string]string{"type": "object"}, "strict": true}
		if api == ResponsesAPI {
			function["type"] = "function"
			tools = append(tools, function)
		} else {
			tools = append(tools, map[string]any{"type": "function", "function": function})
		}
	}

	if api == ResponsesAPI {
		return map[string]any{"input": input, "tools": tools}
	}

	return map[string]any{"messages": []planTurn{textTurn("user", input)}, "tools": tools}
}

func TestToolMenuChatAndDirect(t *testing.T) {
	for _, api := range []string{ChatAPI, ResponsesAPI} {
		t.Run(api, func(t *testing.T) {
			var calls, decisions atomic.Int32
			inventory := []string{"bash", "apply_patch", "runTests", "tool_search", "web_fetch", "read_file"}
			handler, auth := adaptivePlannerHandler(t, ChatAPI, func(out http.ResponseWriter, req *http.Request) {
				var body map[string]json.RawMessage
				if err := json.NewDecoder(req.Body).Decode(&body); err != nil {
					t.Error(err)
					return
				}

				if strings.HasPrefix(req.URL.Path, "/classify/") {
					if strings.Contains(string(body["response_format"]), `"tool_family"`) {
						messages := string(body["messages"])
						if strings.Contains(messages, "private definition") || !strings.Contains(messages, "Fixture families: ") ||
							!strings.Contains(messages, "test") || strings.Contains(messages, "{families}") {
							t.Error("tool classifier did not receive just the configured family prompt and request")
						}

						if decisions.Add(1) == 1 {
							workflowReply(out, `{"family":"test"}`)
						} else {
							workflowReply(out, `{"family":"invented"}`)
						}
						return
					}

					workflowReply(out, `{"workload":"simple"}`)
					return
				}

				tools, err := plannerTools(api, body["tools"])
				if err != nil {
					t.Error(err)
				}

				var got []string
				for _, tool := range tools {
					got = append(got, tool.Function.Name)
					if tool.Function.Strict == nil || !*tool.Function.Strict || tool.Function.Description != "private definition" {
						t.Error("a selected schema changed")
					}
				}

				want := []string{"runTests", "tool_search"}
				switch calls.Add(1) {
				case 3:
					want = []string{"tool_search", "read_file"}
				case 4:
					want = inventory
				}
				if !slices.Equal(got, want) {
					t.Errorf("sent %v, want %v", got, want)
				}
				sendPlan(out, api, false, textTurn("assistant", "answer"))
			}, func(cfg *Config) {
				cfg.Router = WorkflowRouting{}
				cfg.Planner.ToolSelection.ClassifierMin = new(6)
				cfg.Planner.ToolSelection.ClassifierPrompt = "Fixture families: {families}"
			})

			for index, prompt := range []string{"Run tests", "What about this?", "Something else?", "Run tests"} {
				headers := map[string]string{}
				want := chatWorkflow
				if index == 3 {
					headers[RunHeader] = directFlow
					want = directFlow
				}

				out := workflowPost(handler, auth, api, menuFixture(api, prompt, inventory...), headers)
				if out.Code != http.StatusOK || out.Header().Get(WorkflowHeader) != want {
					t.Fatalf("request %d: %d %s", index, out.Code, out.Body.String())
				}
			}

			if calls.Load() != 4 || decisions.Load() != 2 {
				t.Fatalf("generations=%d extra decisions=%d", calls.Load(), decisions.Load())
			}
		})
	}
}

func TestToolMenuContinuity(t *testing.T) {
	messages := []planTurn{
		textTurn("user", "run tests"),
		{Role: "assistant", ToolCalls: []functionCall{adaptiveCall("a", "runTests", `{}`)}},
		{Role: "tool", ToolCallID: "a", Content: planJSON("passed")},
		textTurn("assistant", "passed"), textTurn("user", "Run that again!"),
	}
	p := (toolmenu.Policy{MinTools: 1}).WithDefaults()
	names := []string{"runTests", "read_file", "grep_search", "apply_patch"}
	menu := func() []string {
		window := newToolWindow("chat", "chat", "", messages)
		current := p.Select(names, window.task, "", window.recent, true, 0, nil)
		return p.Retain(current, names, window.previous, []int{100, 100, 100, 100}).Names
	}
	if got := menu(); !slices.Equal(got, []string{"runTests"}) {
		t.Fatalf("repeat menu: %v", got)
	}

	messages[2].ToolError = true
	if slices.Contains(menu(), "runTests") {
		t.Fatal("retained a failed tool")
	}

	messages[2].ToolError = false
	messages[4] = textTurn("user", "read a file")
	if slices.Contains(menu(), "runTests") {
		t.Fatal("unrelated request retained a tool by default")
	}

	p.RetainBytes = 101
	if !slices.Contains(menu(), "runTests") {
		t.Fatal("prior schema was not retained")
	}

	p.Exclude = []string{"runTests"}
	if slices.Contains(menu(), "runTests") {
		t.Fatal("retained an excluded tool")
	}

	p.Exclude, p.RetainBytes = nil, 100
	if slices.Contains(menu(), "runTests") {
		t.Fatal("exceeded retention budget")
	}

	p.Always, p.MaxTools = []string{"read_file"}, 1
	if selection := p.Select(names, "runTests", "", nil, false, 0, nil); selection.Discovery || !slices.Equal(selection.Names, p.Always) {
		t.Fatalf("futile discovery: %+v", selection)
	}
}

func TestToolMenuIsolation(t *testing.T) {
	policy, err := (PlannerPolicy{ToolSelection: toolmenu.Policy{
		MinTools: 1, Exclude: []string{"runSubagent"}, DiscoveryRounds: new(1),
		Rules: []toolmenu.Rule{{Model: "fallback", Exclude: []string{"runSubagent", "apply_patch"}}},
	}}).compile()
	if err != nil {
		t.Fatal(err)
	}

	client := []planTool{
		{Type: "function", Function: functionSpec{Name: "runSubagent"}},
		{Type: "function", Function: functionSpec{Name: "read_file"}},
		{Type: "function", Function: functionSpec{Name: "apply_patch"}},
	}
	plan := planState{Tools: client, Workflow: agentWorkflow, Options: map[string]json.RawMessage{}}
	messages := []planTurn{textTurn("system", plan.coordinatorPrompt(policy)), textTurn("user", "read the file")}
	window := newToolWindow("coordinator", plan.Workflow, "", messages)
	window.hint = func(names []string) string {
		return coordinationHint(policy.ClientPrompt, policy.ClientTools, client, names)
	}

	original := plan.request(messages, slices.Concat(client, internalTools), policy, false)
	body := maps.Clone(original)
	selected := reservation{worker: Endpoint{Name: "local"}}
	window.project(t.Context(), &router{planning: policy}, &selected, body, &requestLog{})
	if strings.Contains(string(body["messages"]), "runSubagent") || strings.Contains(string(body["tools"]), "runSubagent") ||
		!strings.Contains(string(body["tools"]), discoverTools) || !strings.Contains(turnText(messages[0]), "runSubagent") {
		t.Fatal("filtered coordination function still advertised or original instructions changed")
	}

	find := adaptiveCall("find", discoverTools, `{"query":"edit"}`)
	hidden := adaptiveCall("edit", "apply_patch", `{}`)
	blank := adaptiveCall("blank", discoverTools, `{"query":" "}`)
	for _, calls := range [][]functionCall{{hidden}, {find, hidden}, {blank}} {
		if _, _, err := window.discover(planTurn{ToolCalls: calls}, body, &responseHistory{}, "local"); err == nil {
			t.Fatal("accepted an undisclosed tool or a mixed discovery call")
		}
	}

	discover := planTurn{Role: "assistant", ToolCalls: []functionCall{find}}
	refreshed, history, err := window.discover(discover, original, &responseHistory{}, "local")
	if err != nil {
		t.Fatal(err)
	}

	window.project(t.Context(), &router{planning: policy}, &selected, refreshed, &requestLog{})
	if !strings.Contains(string(refreshed["tools"]), "apply_patch") || strings.Contains(string(refreshed["tools"]), discoverTools) {
		t.Fatal("last discovery round failed to replace the menu")
	}

	if _, _, err := window.discover(discover, refreshed, history, "local"); err == nil {
		t.Fatal("accepted discovery after the configured limit")
	}

	selected.worker.Name = "fallback"
	window.project(t.Context(), &router{planning: policy}, &selected, original, &requestLog{})
	if strings.Contains(string(original["tools"]), "apply_patch") || strings.Contains(string(original["tools"]), "runSubagent") {
		t.Fatal("model retry reused a capability excluded on the fallback endpoint")
	}
}

func TestPlannedBatchCorrection(t *testing.T) {
	const custom = "Fixture correction: nothing ran."
	const schema = `{"type":"object","required":["path"],"properties":{"path":{"type":"string"}},"additionalProperties":false}`
	spec := functionSpec{Name: "lookup", Strict: new(true), Parameters: json.RawMessage(schema)}
	tools := []planTool{{Type: "function", Function: spec}}
	plan := planState{Tools: tools}
	for _, args := range []string{`{}`, `[]`, `null`, `{"path":false}`, `{"path":"a","n":1}`, `{"path":1,"path":"a"}`} {
		if plan.acceptsQueued(adaptiveCall("id", "lookup", args)) {
			t.Fatalf("queued call survived schema change: %s", args)
		}
	}

	for _, api := range []string{ChatAPI, ResponsesAPI} {
		t.Run(api, func(t *testing.T) {
			var attempts atomic.Int32
			handler, auth := adaptivePlannerHandler(t, api, func(out http.ResponseWriter, req *http.Request) {
				if strings.HasPrefix(req.URL.Path, "/classify/") {
					workflowReply(out, `{"workload":"workflow:agent"}`)
					return
				}

				var body map[string]json.RawMessage
				if err := json.NewDecoder(req.Body).Decode(&body); err != nil {
					t.Error(err)
				}

				n := attempts.Add(1)
				payload := string(planJSON(body))
				if strings.Contains(payload, custom) != (n%2 == 0) || strings.Contains(payload, "No calls from your last response were run") {
					t.Error("wrong correction context")
				}

				call := adaptiveCall("rejected", "lookup", `{"path":false}`)
				switch n {
				case 2, 4:
					call = adaptiveCall("corrected", "lookup", `{"path":"a"}`)
				case 3:
					call = adaptiveCall("rejected", "invented", `{}`)
				case 5, 6:
					call = adaptiveCall("rejected", "hidden", `{}`)
				}

				sendPlan(out, api, false, planTurn{Role: "assistant", ToolCalls: []functionCall{call}})
			}, func(cfg *Config) {
				cfg.Router = WorkflowRouting{}
				cfg.Prompts.ToolCallCorrection = custom
				cfg.Planner.ToolSelection.Exclude = []string{"hidden"}
			})
			for i, status := range []int{200, 200, 502} {
				body := menuFixture(ChatAPI, "lookup", "lookup", "hidden")
				body["tools"] = append(tools, planTool{Type: "function", Function: functionSpec{Name: "hidden"}})
				out := workflowPost(handler, auth, ChatAPI, body, nil)
				if out.Code != status || attempts.Load() != 2*int32(i+1) || strings.Contains(out.Body.String(), "rejected") ||
					strings.Contains(out.Body.String(), `\"path\":\"a\"`) != (status == 200) {
					t.Fatalf("attempts=%d response=%d %s", attempts.Load(), out.Code, out.Body.String())
				}
			}
		})
	}
}

func TestRequiredActionCorrection(t *testing.T) {
	const correction = "Fixture action required."
	for _, api := range []string{ChatAPI, ResponsesAPI} {
		t.Run(api, func(t *testing.T) {
			var attempts atomic.Int32
			handler, auth := adaptivePlannerHandler(t, api, func(out http.ResponseWriter, req *http.Request) {
				if strings.HasPrefix(req.URL.Path, "/classify/") {
					workflowReply(out, `{"workload":"workflow:agent"}`)
					return
				}

				var request map[string]json.RawMessage
				if err := json.NewDecoder(req.Body).Decode(&request); err != nil {
					t.Error(err)
					return
				}

				n := attempts.Add(1)
				payload := string(planJSON(request))
				if strings.Contains(payload, correction) != (n%2 == 0) || strings.Contains(payload, "private non-action") ||
					!strings.Contains(string(request["tools"]), "lookup") || string(request["tool_choice"]) != `"required"` {
					t.Errorf("attempt %d lost the required tools or used the wrong private correction", n)
				}

				switch n {
				case 2:
					sendPlan(out, api, false, planTurn{Role: "assistant", ToolCalls: []functionCall{adaptiveCall("fixed", "lookup", `{}`)}})
				case 4:
					sendPlan(out, api, false, planTurn{Role: "assistant", ToolCalls: []functionCall{adaptiveCall("bad", "invented", `{}`)}})
				default:
					sendPlan(out, api, false, textTurn("assistant", "private non-action"))
				}
			}, func(cfg *Config) {
				cfg.Router = WorkflowRouting{}
				cfg.Prompts.RequiredAction = correction
				cfg.Planner.ToolCallRetries = new(1)
			})
			for i, code := range []string{"", "invalid_tool_batch", "missing_action"} {
				out := workflowPost(handler, auth, ChatAPI, menuFixture(ChatAPI, "Continue.", "lookup"), nil)
				recent := handler.AdminFailures()
				if len(recent) != i || attempts.Load() != int32(2*(i+1)) || strings.Contains(out.Body.String(), "private non-action") {
					t.Fatalf("unexpected history or retries: calls=%d failures=%+v", attempts.Load(), recent)
				}

				if code == "" {
					if out.Code != http.StatusOK || !strings.Contains(out.Body.String(), "lookup") {
						t.Fatal("missing corrected tool call")
					}

					continue
				}

				failure := recent[0]
				if out.Code != http.StatusBadGateway || failure.Code != code || failure.Status != out.Code ||
					failure.UpstreamStatus != http.StatusOK || failure.Model != "coordinator" || failure.Workflow != agentWorkflow {
					t.Fatalf("expected %s, got %d %+v", code, out.Code, failure)
				}
			}
		})
	}
}

func TestToolMenuAgentDiscovery(t *testing.T) {
	const feedback = "Only use \"offered\" tools.\nDo not guess."
	var planner, worker atomic.Int32
	var logs strings.Builder
	handler, auth := adaptivePlannerHandler(t, ChatAPI, func(out http.ResponseWriter, req *http.Request) {
		var body struct {
			Tools    []planTool
			Messages []planTurn
		}
		if err := json.NewDecoder(req.Body).Decode(&body); err != nil {
			t.Error(err)
			return
		}

		var got []string
		for _, tool := range body.Tools {
			got = append(got, tool.Function.Name)
			if tool.Function.Name == discoverTools && tool.Function.Description != "Fixture discovery" {
				t.Error("missing discovery description override")
			}
		}

		switch strings.Split(req.URL.Path, "/")[1] {
		case "classify":
			workflowReply(out, `{"workload":"workflow:agent"}`)
		case "coordinator":
			if !slices.Equal(got, []string{"read_file", "grep_search", "apply_patch", "llmgw_delegate", "llmgw_search", "llmgw_read", discoverTools}) {
				t.Errorf("coordinator received %v", got)
			}

			if planner.Add(1) == 1 {
				workflowReply(out, "", adaptiveCall("delegate", "llmgw_delegate", `{"task":"Implement the changes","role":"implementation"}`))
				return
			}

			if strings.Contains(string(planJSON(body.Messages)), "private-discovery") {
				t.Error("discovery transcript leaked to the coordinator")
			}
			workflowReply(out, "done")
		case "builder":
			if worker.Add(1) == 1 {
				if !slices.Equal(got, []string{"read_file", "apply_patch", discoverTools}) {
					t.Errorf("wrong worker menu: %v", got)
				}

				workflowReply(out, "", adaptiveCall("private-discovery", discoverTools, `{"query":"run tests"}`))
				return
			}

			if !slices.Equal(got, []string{"runTests"}) || body.Messages[len(body.Messages)-1].ToolCallID != "private-discovery" {
				t.Errorf("expected a refreshed menu with only tests, got %v", got)
			}

			var result struct{ Status, Instruction string }
			if json.Unmarshal([]byte(turnText(body.Messages[len(body.Messages)-1])), &result) != nil ||
				result.Status != "search complete" || result.Instruction != feedback {
				t.Error("invalid or missing private discovery instruction")
			}
			workflowReply(out, "verified")
		default:
			t.Errorf("unexpected route %s", req.URL.Path)
		}
	}, func(cfg *Config) {
		cfg.Router = WorkflowRouting{}
		cfg.Prompts.DiscoveryFeedback = feedback
		cfg.Planner.ToolSelection.DiscoveryPrompt = "Fixture discovery"
		cfg.Planner.ToolSelection.Rules = []toolmenu.Rule{
			{Stage: "worker", Role: "implementation", Model: "builder", MaxTools: 2, DiscoveryRounds: new(1)},
		}
	})
	handler.router.options.Logger = log.New(&logs, "", 0)
	body := menuFixture(ResponsesAPI, "Complete the conversion from C++ to Go.", "read_file", "grep_search", "apply_patch", "replace_string_in_file", "runTests", "bash", "web_fetch", "runSubagent")
	out := workflowPost(handler, auth, ResponsesAPI, body, nil)
	if out.Code != http.StatusOK || !strings.Contains(out.Body.String(), "done") || strings.Contains(out.Body.String(), discoverTools) ||
		planner.Load() != 2 || worker.Load() != 2 || strings.Contains(logs.String(), "private-discovery") || !strings.Contains(logs.String(), "offered=1") {
		t.Fatalf("unexpected routing or discovery: %d %s %s", out.Code, out.Body.String(), logs.String())
	}
}

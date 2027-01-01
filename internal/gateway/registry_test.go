package gateway

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/heucuva/llmgw/internal/codec"
	"github.com/heucuva/llmgw/internal/decision"
	"github.com/heucuva/llmgw/internal/workflow/inference"
)

func workflowPost(handler http.Handler, auth, api string, body any, headers map[string]string) *httptest.ResponseRecorder {
	request := httptest.NewRequest(http.MethodPost, "/v1/"+api, strings.NewReader(string(planJSON(body))))
	request.Header.Set("Authorization", auth)
	for name, value := range headers {
		request.Header.Set(name, value)
	}
	out := httptest.NewRecorder()
	handler.ServeHTTP(out, request)
	return out
}

func workflowReply(out http.ResponseWriter, content string, calls ...functionCall) {
	turn := textTurn("assistant", content)
	turn.ToolCalls = calls
	json.NewEncoder(out).Encode(map[string]any{"choices": []any{map[string]any{"message": turn, "finish_reason": "stop"}}})
}

func TestWorkflowExample(t *testing.T) {
	data, err := os.ReadFile(filepath.Join("..", "..", "examples", "routing", "workflows.yaml"))
	if err != nil {
		t.Fatal(err)
	}
	fragment, err := codec.YAMLToJSON(data)
	if err != nil {
		t.Fatal(err)
	}

	var rounds, reviews atomic.Int32
	handler, auth := adaptivePlannerHandler(t, ChatAPI, func(out http.ResponseWriter, req *http.Request) {
		var body struct {
			Messages []planTurn
			Tools    []planTool
		}
		if err := json.NewDecoder(req.Body).Decode(&body); err != nil {
			t.Error(err)
			return
		}
		last := turnText(body.Messages[len(body.Messages)-1])
		switch strings.Split(req.URL.Path, "/")[1] {
		case "coordinator":
			if rounds.Add(1) != 1 {
				t.Error("draft or revision returned to the initial planner")
			}

			prompt := turnText(body.Messages[0])
			tools := string(planJSON(body.Tools))
			if strings.Contains(tools, "runSubagent") || !strings.Contains(tools, `"analysis"`) || !strings.Contains(prompt, "analysis, implementation") || !strings.Contains(prompt, "limit of 2") {
				t.Error("custom roles, effective concurrency or tool permissions not reflected in planner")
			}

			workflowReply(out, "", adaptiveCall("a", "llmgw_delegate", `{"task":"check","role":"analysis"}`))
		case "builder":
			if strings.Contains(last, "facts") && strings.Contains(last, "gaps") {
				workflowReply(out, "report")
				return
			}

			switch rounds.Add(1) {
			case 2:
				if last != "evidence" {
					t.Error("missing private result")
				}
				workflowReply(out, "draft")
			case 3:
				if len(body.Tools) != 0 || !strings.Contains(last, "critique") {
					t.Error("missing review or allowed tools in revision")
				}
				workflowReply(out, "revised")
			}
		case "small":
			workflowReply(out, "evidence")
		case "critic":
			if !strings.Contains(last, "draft") || !strings.Contains(last, "evidence") || len(body.Tools) > 0 {
				t.Error("incorrect independent review")
			}
			reviews.Add(1)
			workflowReply(out, "critique")
		default:
			t.Errorf("unexpected model %s", req.URL.Path)
		}
	}, func(config *Config) {
		if err := codec.Decode(fragment, config); err != nil {
			t.Fatal(err)
		}
		path := filepath.Join(t.TempDir(), "profile.yaml")
		if err := config.Save(path); err != nil {
			t.Fatal(err)
		}
		loaded, err := Load(path)
		if err != nil {
			t.Fatal(err)
		}
		config.Router, config.Workflows = loaded.Router, loaded.Workflows
	})
	if _, overridden := handler.config.Workflows[chatWorkflow]; overridden {
		t.Fatal("the example should use built-in Chat")
	}

	ctx := WithWorkflowInputs(manualContext(t, handler, auth), map[string]string{"tier": "low"})
	req := httptest.NewRequestWithContext(ctx, http.MethodPost, "/v1/"+ChatAPI, strings.NewReader(`{"messages":[{"role":"user","content":"hello"}]}`))
	reply := httptest.NewRecorder()
	handler.ServeConsoleChat(reply, req)
	if reply.Code != http.StatusOK || reply.Header().Get(PoolHeader) != "simple" {
		t.Fatalf("chat example: %d %v %s",
			reply.Code,
			reply.Header(),
			reply.Body)
	}

	for _, test := range []struct{ prompt, name, answer string }{{"fix it", "agent", "revised"}, {"[summary] notes", "summary", "report"}} {
		body := map[string]any{"messages": []planTurn{textTurn("user", test.prompt)}, "tools": []planTool{{Type: "function", Function: functionSpec{Name: "runSubagent"}}}}
		out := workflowPost(handler, auth, ChatAPI, body, map[string]string{MaxConcurrentHeader: "2"})
		if out.Code != 200 || out.Header().Get(WorkflowHeader) != test.name || !strings.Contains(out.Body.String(), test.answer) {
			t.Fatalf("unexpected example run: %d %v %s", out.Code, out.Header(), out.Body.String())
		}
	}
	if rounds.Load() != 3 || reviews.Load() != 1 {
		t.Fatal("expected exactly one review and revision")
	}
}

func TestWorkflowPool(t *testing.T) {
	var calls atomic.Int32
	handler, auth := adaptivePlannerHandler(t, ChatAPI, func(out http.ResponseWriter, req *http.Request) {
		calls.Add(1)
		if !strings.HasPrefix(req.URL.Path, "/builder/") {
			t.Errorf("unexpected upstream %s", req.URL.Path)
		}

		workflowReply(out, "selected")
	}, func(config *Config) {
		config.Pools = append(config.Pools, PoolConfig{Name: "low", Classifications: []Workload{}, Members: []Member{{Model: "builder"}}})
		config.Router.Selectable = []string{chatWorkflow}
		if err := codec.Decode([]byte(`{"workflows":{"chat":{"steps":[{"name":"respond","type":"direct","pool":"low"}]}}}`), config); err != nil {
			t.Fatal(err)
		}
	})
	body := map[string]any{"messages": []planTurn{textTurn("user", "question")}}
	out := workflowPost(handler, auth, ChatAPI, body, map[string]string{WorkflowHeader: chatWorkflow})
	if out.Code != http.StatusOK || out.Header().Get(PoolHeader) != "low" || calls.Load() != 1 {
		t.Fatalf("expected a single call in low: %d %v %s", out.Code, out.Header(), out.Body)
	}

	for _, action := range []string{"disable", "delete", "restore"} {
		if _, err := handler.config.ChangeWorkflow(chatWorkflow, action, nil); err != nil {
			t.Fatalf("%s with a dedicated pool: %v", action, err)
		}
	}
}

func TestWorkflowPoolValidation(t *testing.T) {
	config := DefaultConfig()
	config.Pools = append(config.Pools, PoolConfig{Name: "offline", Disabled: true, Members: []Member{{Model: DefaultName}}})
	if err := config.Validate(); err == nil || !strings.Contains(err.Error(), "no classifications") {
		t.Fatalf("omitted classifications: %v", err)
	}

	config.Pool("offline").Classifications = []Workload{}
	for _, step := range []WorkflowStep{
		{Name: "respond", Type: directFlow, Pool: "unknown"},
		{Name: "respond", Type: directFlow, Pool: "offline"},
		{Name: "respond", Type: directFlow, Pool: classifierPool},
		{Name: "respond", Type: directFlow, Pool: plannerPool},
		{Name: "respond", Type: directFlow, Pool: exceptionalPool},
		{Name: "respond", Type: directFlow, Pool: "simple", Workload: Simple},
		{Name: "respond", Type: directFlow, Pool: "simple", PoolFrom: "tier"},
		{Name: "respond", Type: directFlow, PoolFrom: "missing"},
	} {
		config.Workflows = map[string]WorkflowDefinition{chatWorkflow: {Steps: []WorkflowStep{step}}}
		if err := config.Validate(); err == nil || !strings.Contains(err.Error(), "workflows.chat") {
			t.Fatalf("unexpected validation for %+v: %v", step, err)
		}
	}

	for _, mapping := range []map[string]string{
		{"not-a-task": "simple"}, {"debugging": plannerPool}, {"*": exceptionalPool}, {"analysis": "offline"},
	} {
		definition := config.enrolledBuiltins()[agentWorkflow]
		definition.Steps[2].CategoryPools = mapping
		config.Workflows = map[string]WorkflowDefinition{agentWorkflow: definition}
		if err := config.Validate(); err == nil || !strings.Contains(err.Error(), "workflows.agent") {
			t.Fatalf("unexpected category pool validation for %v: %v", mapping, err)
		}
	}
}

func TestBuiltinChatTiers(t *testing.T) {
	config := DefaultConfig()
	check := func(wantMax bool) {
		t.Helper()
		if err := config.Validate(); err != nil {
			t.Fatal(err)
		}

		registry, err := config.registry()
		if err != nil {
			t.Fatal(err)
		}

		chat := registry.definitions[chatWorkflow]
		input := chat.Inputs["tier"]
		if input.Type != "select" || input.Default != "auto" || chat.Steps[0].PoolFrom != "tier" {
			t.Fatalf("missing built-in tier selector: %+v", input)
		}

		for value, want := range map[string]string{"auto": "", "low": "simple", "medium": "standard", "high": "complex", "max": "max"} {
			selection, err := chat.resolveInputs(map[string]string{"tier": value})
			if value == "max" && !wantMax {
				if err == nil {
					t.Fatal("Maximum offered without an enabled max pool")
				}

				continue
			}

			if err != nil || chat.Steps[0].TargetPool(selection.pools) != want || selection.classify != (value == "auto") {
				t.Fatalf("%s: got %v: %v",
					value,
					selection,
					err)
			}
		}
	}

	check(false)
	config.Pools = append(config.Pools, PoolConfig{Name: "max", Classifications: []Workload{}, Members: []Member{{Model: DefaultName}}})
	check(true)
	config.Pool("max").Members[0].Disabled = true
	check(false)
}

func TestBuiltinChatClassifier(t *testing.T) {
	var classifications, categories atomic.Int32
	handler, auth := adaptivePlannerHandler(t, ChatAPI, func(out http.ResponseWriter, req *http.Request) {
		switch strings.Split(req.URL.Path, "/")[1] {
		case "classify":
			var body struct {
				Format json.RawMessage `json:"response_format"`
			}
			if err := json.NewDecoder(req.Body).Decode(&body); err != nil {
				t.Error(err)
				return
			}

			if strings.Contains(string(body.Format), `"category"`) {
				categories.Add(1)
				workflowReply(out, `{"category":"casual-conversation"}`)
				return
			}

			classifications.Add(1)
			workflowReply(out, `{"workload":"standard"}`)
		case "small", "builder", "critic":
			workflowReply(out, "result")
		default:
			t.Errorf("unexpected route %s", req.URL.Path)
		}
	}, func(config *Config) {
		config.Router.Workloads = []decision.Rule[Workload]{{When: `text == "hello"`, Then: Simple}}
		config.Router.CacheWorkloads = new(true)
		config.Classification.Categories = nil
		config.Rules.Route = []decision.Rule[RoutePreference]{{When: `category == "casual-conversation"`, Then: RoutePreference{Workflow: chatWorkflow}}}
		config.Pool("standard").Priority = 20
		config.Pools = append(config.Pools, PoolConfig{
			Name: "writing", Classifications: []Workload{Standard}, Priority: 5,
			Members: []Member{{Model: "builder"}},
		})
	})

	post := func(inputs map[string]string, pool string, count int32) {
		t.Helper()
		ctx := WithWorkflowInputs(manualContext(t, handler, auth), inputs)
		req := httptest.NewRequestWithContext(ctx, http.MethodPost, "/v1/"+ChatAPI, strings.NewReader(`{"messages":[{"role":"user","content":"hello"}]}`))
		out := httptest.NewRecorder()
		handler.ServeConsoleChat(out, req)
		if out.Code != http.StatusOK || out.Header().Get(PoolHeader) != pool || classifications.Load() != count {
			t.Fatalf("inputs %v: HTTP %d, pool %q, classifier calls %d",
				inputs,
				out.Code,
				out.Header().Get(PoolHeader),
				classifications.Load())
		}
	}

	post(nil, "writing", 1)
	post(map[string]string{"tier": "auto"}, "writing", 2)
	post(map[string]string{"tier": "high"}, "complex", 2)

	for index, text := range []string{"hello", "another request", "another request"} {
		body := map[string]any{"messages": []planTurn{textTurn("user", text)}}
		out := workflowPost(handler, auth, ChatAPI, body, nil)
		if out.Code != http.StatusOK || out.Header().Get(WorkflowHeader) != chatWorkflow || out.Header().Get(PoolHeader) != "writing" || classifications.Load() != int32(index+3) {
			t.Fatalf("late selection %d: HTTP %d, headers %v, classifier calls %d",
				index,
				out.Code,
				out.Header(),
				classifications.Load())
		}
	}

	if categories.Load() != classifications.Load() {
		t.Fatalf("expected one category pass per Automatic request, got %d for %d requests",
			categories.Load(),
			classifications.Load())
	}
}

func TestWorkflowTierProfile(t *testing.T) {
	config := DefaultConfig()
	config.Pools = append(config.Pools, PoolConfig{Name: "max", Classifications: []Workload{}, Members: []Member{{Model: DefaultName}}})
	input := inference.Input{Type: "select", Label: "Tier", Default: "auto", Options: []inference.Option{
		{Value: "auto", Label: "Automatic"},
		{Value: "max", Label: "Maximum"},
	}}
	config.Workflows = map[string]WorkflowDefinition{chatWorkflow: {
		Inputs: map[string]inference.Input{"tier": input},
		Steps:  []WorkflowStep{{Name: "respond", Type: directFlow, PoolFrom: "tier"}},
	}}
	for _, explicit := range []bool{false, true} {
		config.ExplicitDefaults = explicit
		path := filepath.Join(t.TempDir(), "tiers.yaml")
		if err := config.Save(path); err != nil {
			t.Fatal(err)
		}

		loaded, err := Load(path)
		if err != nil {
			t.Fatal(err)
		}

		definition := loaded.Workflows[chatWorkflow]
		for value, want := range map[string]string{"auto": "", "max": "max"} {
			selection, err := definition.resolveInputs(map[string]string{"tier": value})
			if err != nil || definition.Steps[0].TargetPool(selection.pools) != want {
				t.Fatalf("explicit=%t: %s resolved to %v: %v",
					explicit,
					value,
					selection,
					err)
			}
		}

		if _, err := loaded.ChangeWorkflow(chatWorkflow, "restore", nil); err != nil {
			t.Fatal(err)
		}
	}

	for _, invalid := range []func(*inference.Input){
		func(input *inference.Input) { input.Type = "text" },
		func(input *inference.Input) { input.Options = nil },
		func(input *inference.Input) { input.Default = "missing" },
		func(input *inference.Input) { input.Options[0].Pool = "max" },
		func(input *inference.Input) { input.Options[0].Route = "unknown" },
		func(input *inference.Input) {
			input.Options[1].Pool = "max"
			input.Options[1].Route = inference.ClassifierRoute
		},
		func(input *inference.Input) { input.Options[1].Value = "auto" },
		func(input *inference.Input) { input.Options[1].Pool = exceptionalPool },
		func(input *inference.Input) { input.Options[1].Pool = "unknown" },
	} {
		choice := input
		choice.Options = append([]inference.Option(nil), input.Options...)
		invalid(&choice)
		config.Workflows[chatWorkflow].Inputs["tier"] = choice
		if err := config.Validate(); err == nil || !strings.Contains(err.Error(), "inputs.tier") {
			t.Fatalf("unexpected validation for %+v: %v",
				choice,
				err)
		}
	}

	inputs, _ := inference.Chat[Workload]()
	config.Workflows[chatWorkflow] = WorkflowDefinition{
		Inputs: inputs,
		Steps:  []WorkflowStep{{Name: "query", Type: queryStage, Prompt: "test", PoolFrom: "tier"}},
	}
	if err := config.Validate(); err == nil || !strings.Contains(err.Error(), "classifier routing requires a direct step") {
		t.Fatalf("unexpected classifier route validation: %v", err)
	}
}

func TestWorkflowSelect(t *testing.T) {
	var calls atomic.Int32
	handler, auth := adaptivePlannerHandler(t, ChatAPI, func(out http.ResponseWriter, req *http.Request) {
		calls.Add(1)
		workflowReply(out, req.URL.Path)
	}, func(config *Config) {
		config.Router.Workloads = []decision.Rule[Workload]{{Then: Simple}}
		if err := codec.Decode([]byte(`{"workflows":{"chat":{
			"inputs":{"tier":{"type":"select","label":"Tier","default":"standard","options":[
				{"value":"auto","label":"Automatic"},
				{"value":"standard","label":"Medium"},{"value":"high","label":"High","pool":"complex"}]}},
			"steps":[{"name":"respond","type":"direct","pool_from":"tier"}]}}}`), config); err != nil {
			t.Fatal(err)
		}
	})
	post := func(inputs map[string]string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(http.MethodPost, "/v1/"+ChatAPI, strings.NewReader(`{"messages":[{"role":"user","content":"hello"}]}`))
		out := httptest.NewRecorder()
		handler.ServeConsoleChat(out, req.WithContext(WithWorkflowInputs(manualContext(t, handler, auth), inputs)))
		return out
	}

	for _, invalid := range []map[string]string{{"tier": "exceptional"}, {"tier": "complex"}, {"unknown": "high"}, {"tier": ""}} {
		if out := post(invalid); out.Code != http.StatusBadRequest || calls.Load() != 0 {
			t.Fatalf("accepted invalid choice: %v, HTTP %d", invalid, out.Code)
		}
	}

	if out := post(nil); out.Code != http.StatusOK || out.Header().Get(PoolHeader) != "standard" {
		t.Fatalf("default route: %d %v %s", out.Code, out.Header(), out.Body)
	}

	if out := post(map[string]string{"tier": "high"}); out.Code != http.StatusOK || out.Header().Get(PoolHeader) != "complex" || calls.Load() != 2 {
		t.Fatalf("selected route: %d %v %s", out.Code, out.Header(), out.Body)
	}

	if out := post(map[string]string{"tier": "auto"}); out.Code != http.StatusOK || out.Header().Get(PoolHeader) != "simple" || calls.Load() != 3 {
		t.Fatalf("automatic workload route: %d %v %s",
			out.Code,
			out.Header(),
			out.Body)
	}
}

func TestAgentCategoryFallback(t *testing.T) {
	var calls atomic.Int32
	classifier := httptest.NewServer(http.HandlerFunc(func(out http.ResponseWriter, req *http.Request) {
		switch calls.Add(1) {
		case 1:
			workflowReply(out, `{"category":"debugging"}`)
		case 2:
			workflowReply(out, `{"workload":"simple"}`)
		default:
			t.Error("repeated classification")
		}
	}))
	defer classifier.Close()
	config := DefaultConfig()
	config.Model("classifier").BaseURL = classifier.URL
	config.Model(DefaultName).Capacity = 2
	config.Pools = append(config.Pools, PoolConfig{Name: "agent-standard", Classifications: []Workload{}, Members: []Member{{Model: DefaultName, Capacity: 1}}})
	registry, err := config.registry()
	if err != nil {
		t.Fatal(err)
	}

	gateway := router{registry: registry, workers: newPool(config)}
	step := registry.definitions[agentWorkflow].program.Stage(inference.Execute)
	needs := requirements{workflow: agentWorkflow, planning: true, categoryStep: step}
	selected, _, err := gateway.assign(t.Context(), ChatAPI, nil, taskInput{user: "debug"}, &needs, &requestLog{component: true})
	if err != nil || selected.worker.Pool != "simple" || needs.category != "debugging" || calls.Load() != 2 {
		t.Fatalf("unexpected fallback: pool=%s category=%s calls=%d: %v",
			selected.worker.Pool,
			needs.category,
			calls.Load(),
			err)
	}

	selected.release()
	needs.category = "implementation"
	needs.targetPool = step.CategoryPool(needs.category)
	_, release, err := gateway.workers.acquire(Simple, ChatAPI, needs)
	if err != nil {
		t.Fatal(err)
	}
	defer release()
	if _, _, err := gateway.workers.acquire(Simple, ChatAPI, needs); err != ErrBusy {
		t.Fatalf("busy category tier escaped to workload routing: %v", err)
	}

	_, ordinary, err := gateway.workers.acquire(Simple, ChatAPI, requirements{})
	if err != nil {
		t.Fatalf("ordinary fallback must still have spare capacity: %v", err)
	}

	ordinary()
}

func TestAgentCategoryDispatch(t *testing.T) {
	for _, api := range []string{ChatAPI, ResponsesAPI} {
		t.Run(api, func(t *testing.T) {
			want := []string{"coordinator", "classify", "small", "small", "classify", "builder", "classify", "critic", "critic"}
			var calls atomic.Int32
			handler, auth := adaptivePlannerHandler(t, ChatAPI, func(out http.ResponseWriter, req *http.Request) {
				index := int(calls.Add(1)) - 1
				if index >= len(want) || !strings.HasPrefix(req.URL.Path, "/"+want[index]+"/") {
					t.Errorf("unexpected model on call %d: %s", index+1, req.URL.Path)
					return
				}

				var body struct {
					Messages []planTurn
					Format   json.RawMessage `json:"response_format"`
				}
				if err := json.NewDecoder(req.Body).Decode(&body); err != nil || len(body.Messages) == 0 {
					t.Error("missing request messages", err)
					return
				}

				last := body.Messages[len(body.Messages)-1]
				switch index {
				case 0:
					workflowReply(out, "",
						adaptiveCall("lookup", "llmgw_delegate", `{"id":"lookup","task":"extract values","role":"review"}`),
						adaptiveCall("build", "llmgw_delegate", `{"id":"build","task":"implement change","role":"research","depends_on":["lookup"]}`),
						adaptiveCall("fix", "llmgw_delegate", `{"id":"fix","task":"debug failure","role":"implementation","depends_on":["build"]}`))
				case 1, 4, 6:
					category := map[int]string{1: "extraction", 4: "implementation", 6: "debugging"}[index]
					task := map[int]string{1: "extract values", 4: "implement change", 6: "debug failure"}[index]
					if turnText(last) != task {
						t.Errorf("expected only the assignment %q, got %q", task, turnText(last))
					}

					if !strings.Contains(string(body.Format), `"category"`) || !strings.Contains(string(body.Format), `"`+category+`"`) {
						t.Error("expected only a task category decision")
					}

					workflowReply(out, `{"category":"`+category+`"}`)
				case 2:
					workflowReply(out, "", adaptiveCall("read", "read_file", `{"filePath":"sample.txt"}`))
				case 3:
					if last.ToolCallID != "read" || turnText(last) != "file contents" {
						t.Error("wrong tool result on pinned worker")
					}

					workflowReply(out, "values")
				case 5:
					workflowReply(out, "implemented")
				case 7:
					workflowReply(out, "fixed")
				case 8:
					if last.ToolCallID != "fix" || turnText(last) != "fixed" {
						t.Error("synthesis did not receive final worker result")
					}

					workflowReply(out, "finished")
				}
			}, func(config *Config) {
				config.Router.Default = directFlow
				config.Classification.Categories = nil
				config.Pools = append(config.Pools,
					PoolConfig{Name: "agent-simple", Classifications: []Workload{}, Members: []Member{{Model: DefaultName}}},
					PoolConfig{Name: "agent-standard", Classifications: []Workload{}, Members: []Member{{Model: "builder"}}},
					PoolConfig{Name: "agent-complex", Classifications: []Workload{}, Members: []Member{{Model: "critic"}}})
			})

			var tools []any
			field := "messages"
			for _, name := range []string{"read_file", "apply_patch"} {
				if api == ResponsesAPI {
					field = "input"
					tools = append(tools, map[string]string{"type": "function", "name": name})
				} else {
					tools = append(tools, planTool{Type: "function", Function: functionSpec{Name: name}})
				}
			}

			user := textTurn("user", "complete three tasks")
			body := map[string]any{field: []planTurn{user}, "tools": tools}
			first := workflowPost(handler, auth, api, body, nil)
			var reply struct {
				Choices []struct{ Message planTurn }
				Output  []struct {
					CallID string `json:"call_id"`
				}
			}
			if first.Code != 200 || first.Header().Get(WorkflowHeader) != agentWorkflow || calls.Load() != 3 ||
				json.Unmarshal(first.Body.Bytes(), &reply) != nil || !strings.Contains(first.Body.String(), "read_file") {
				t.Fatalf("unexpected handoff: %d %s", first.Code, first.Body.String())
			}

			if api == ChatAPI {
				assistant := reply.Choices[0].Message
				result := textTurn("tool", "file contents")
				result.ToolCallID = assistant.ToolCalls[0].ID
				body[field] = []planTurn{user, assistant, result}
			} else {
				body[field] = []map[string]string{{"type": "function_call_output", "call_id": reply.Output[0].CallID, "output": "file contents"}}
			}

			final := workflowPost(handler, auth, api, body, nil)
			if final.Code != 200 || !strings.Contains(final.Body.String(), "finished") || int(calls.Load()) != len(want) {
				t.Fatalf("unexpected result after %d calls: %d %s", calls.Load(), final.Code, final.Body.String())
			}
		})
	}
}

func TestWorkflowStagePools(t *testing.T) {
	var calls atomic.Int32
	handler, auth := adaptivePlannerHandler(t, ChatAPI, func(out http.ResponseWriter, req *http.Request) {
		want := []string{"small", "builder", "critic", "small", "builder", "small"}
		index := int(calls.Add(1)) - 1
		if index >= len(want) || !strings.HasPrefix(req.URL.Path, "/"+want[index]+"/") {
			t.Errorf("unexpected model on call %d: %s", index+1, req.URL.Path)
			return
		}

		if index == 1 {
			workflowReply(out, "", adaptiveCall("task", "llmgw_delegate", `{"task":"investigate","role":"research"}`))
			return
		}

		workflowReply(out, "result")
	}, func(config *Config) {
		if err := codec.Decode([]byte(`{"workflows":{"agent":{
			"inputs":{"tier":{"type":"select","label":"Tier","default":"auto","options":[
				{"value":"auto","label":"Automatic"},{"value":"low","label":"Low","pool":"simple"}]}},
			"steps":[{"name":"facts","type":"query","pool_from":"tier","prompt":"inspect"},
				{"name":"plan","type":"plan","pool":"standard","depends_on":["facts"]},
				{"name":"build","type":"build","depends_on":["plan"]},
				{"name":"execute","type":"execute","pool":"complex","depends_on":["build"]},
				{"name":"answer","type":"synthesize","pool_from":"tier","depends_on":["execute"]},
				{"name":"check","type":"review","pool":"standard","depends_on":["answer"]}]}}}`), config); err != nil {
			t.Fatal(err)
		}
	})
	library := WorkflowLibrary{Enabled: true, config: handler.config, access: AdminWorkflowPermissions}
	ctx := WithWorkflowInputs(manualContext(t, handler, auth), map[string]string{"tier": "low"})
	result, err := library.Run(ctx, handler, "tester", agentWorkflow, "question")
	if err != nil || result.Output != "result" || result.Inputs["tier"] != "low" || calls.Load() != 6 {
		t.Fatalf("unexpected pipeline: %+v %v", result, err)
	}
}

func TestWorkflowReplacement(t *testing.T) {
	started, refill := make(chan struct{}), make(chan struct{})
	var calls atomic.Int32
	handler, auth := adaptivePlannerHandler(t, ChatAPI, func(out http.ResponseWriter, req *http.Request) {
		var body struct {
			Messages []planTurn
			Tools    []planTool
		}
		if err := json.NewDecoder(req.Body).Decode(&body); err != nil || len(body.Tools) != 0 || len(body.Messages) == 0 {
			t.Errorf("invalid private query: %+v", body)
			return
		}
		calls.Add(1)
		last := turnText(body.Messages[len(body.Messages)-1])
		switch turnText(body.Messages[0]) {
		case "slow":
			close(started)
			select {
			case <-refill:
			case <-time.After(3 * time.Second):
				t.Error("free slot not filled until slow sibling completed")
			}
			workflowReply(out, "slow result")
		case "fast":
			select {
			case <-started:
			case <-time.After(3 * time.Second):
				t.Error("independent queries did not run concurrently")
			}
			workflowReply(out, "fast result")
		case "next":
			if !strings.Contains(last, "fast result") || !strings.HasPrefix(req.URL.Path, "/critic/") {
				t.Errorf("wrong dependency or route: %s %s", req.URL.Path, last)
			}
			close(refill)
			workflowReply(out, "next result")
		case "join":
			if !strings.Contains(last, "slow result") || !strings.Contains(last, "next result") || strings.Contains(last, "fast result") {
				t.Errorf("incorrect final inputs: %s", last)
			}
			workflowReply(out, "aggregate")
		default:
			t.Errorf("unexpected classification or planning: %s", req.URL.Path)
		}
	}, func(config *Config) {
		config.Workflows = map[string]WorkflowDefinition{agentWorkflow: {
			MaxConcurrent: 2, MaxQueued: new(2), MaxTasks: 4,
			Steps: []WorkflowStep{
				{Name: "join", Type: queryStage, Prompt: "join", DependsOn: []string{"slow", "next"}, Role: "implementation"},
				{Name: "slow", Type: queryStage, Prompt: "slow", Role: "research"},
				{Name: "fast", Type: queryStage, Prompt: "fast", Workload: Standard},
				{Name: "next", Type: queryStage, Prompt: "next", DependsOn: []string{"fast"}, Workload: Complex},
			},
		}}
	})
	body := map[string]any{
		"messages": []planTurn{textTurn("user", "go")}, "parallel_tool_calls": false,
		"tools": []planTool{{Type: "function", Function: functionSpec{Name: "runSubagent"}}},
	}
	for _, headers := range []map[string]string{
		{MaxConcurrentHeader: "1"}, {MaxQueuedHeader: "0"}, {MaxConcurrentHeader: "-1"}, {WorkflowHeader: agentWorkflow},
	} {
		out := workflowPost(handler, auth, ChatAPI, body, headers)
		if out.Code != http.StatusBadRequest || calls.Load() != 0 {
			t.Fatalf("invalid request %v started work: %d %s", headers, out.Code, out.Body.String())
		}
	}
	out := workflowPost(handler, auth, ChatAPI, body, map[string]string{MaxConcurrentHeader: "20"})
	if out.Code != 200 || out.Header().Get(WorkflowHeader) != agentWorkflow || out.Header().Get(RunIDHeader) == "" || calls.Load() != 4 || !strings.Contains(out.Body.String(), "aggregate") {
		t.Fatalf("unexpected query pipeline: %d %v %s", out.Code, out.Header(), out.Body.String())
	}
}

func TestWorkflowDisabled(t *testing.T) {
	handler, auth := adaptivePlannerHandler(t, ChatAPI, func(out http.ResponseWriter, req *http.Request) {
		if !strings.HasPrefix(req.URL.Path, "/small/") {
			t.Errorf("disabled workflow invoked %s", req.URL.Path)
		}
		workflowReply(out, "direct")
	}, func(config *Config) {
		config.Workflows = map[string]WorkflowDefinition{agentWorkflow: {Disabled: true}}
		config.Router.Workloads = []decision.Rule[Workload]{{When: `"task" in tools && !component`, Then: Simple}}
	})
	body := map[string]any{"messages": []planTurn{textTurn("user", "test")}, "tools": []planTool{{Type: "function", Function: functionSpec{Name: "task"}}}}
	out := workflowPost(handler, auth, ChatAPI, body, nil)
	if out.Code != 200 || out.Header().Get(WorkflowHeader) != directFlow || !strings.Contains(out.Body.String(), "direct") {
		t.Fatalf("disabled workflow: %d %v %s", out.Code, out.Header(), out.Body.String())
	}
}

func TestWorkflowDisabledReferences(t *testing.T) {
	handler, auth := adaptivePlannerHandler(t, ChatAPI, func(out http.ResponseWriter, req *http.Request) {
		if !strings.HasPrefix(req.URL.Path, "/small/") {
			t.Errorf("disabled workflow invoked %s", req.URL.Path)
		}
		workflowReply(out, "direct")
	}, func(config *Config) {
		config.Router.Selectable = []string{agentWorkflow}
		config.Router.Workloads = []decision.Rule[Workload]{{When: "true", Then: Simple}}
		config.Rules.Route = []decision.Rule[RoutePreference]{{When: "true", Then: RoutePreference{Workflow: agentWorkflow}}}
		next, err := config.ChangeWorkflow(agentWorkflow, "disable", nil)
		if err != nil || next.WorkflowCatalog()[0].Effective.MaxConcurrent == 0 {
			t.Fatal("could not disable and inspect referenced agent", err)
		}

		*config = next
	})
	body := map[string]any{"messages": []planTurn{textTurn("user", "test")}}
	if out := workflowPost(handler, auth, ChatAPI, body, map[string]string{WorkflowHeader: agentWorkflow}); out.Code != http.StatusBadRequest {
		t.Fatal("explicitly selected disabled workflow")
	}

	out := workflowPost(handler, auth, ChatAPI, body, nil)
	if out.Code != http.StatusOK || out.Header().Get(WorkflowHeader) != directFlow {
		t.Fatalf("disabled route: %d %v %s", out.Code, out.Header(), out.Body.String())
	}
}

func TestWorkflowSelectionAndCache(t *testing.T) {
	var classifiers, queries atomic.Int32
	handler, auth := adaptivePlannerHandler(t, ChatAPI, func(out http.ResponseWriter, req *http.Request) {
		switch strings.Split(req.URL.Path, "/")[1] {
		case "classify":
			classifiers.Add(1)
			workflowReply(out, `{"workload":"simple"}`)
		case "small":
			queries.Add(1)
			workflowReply(out, "result")
		default:
			t.Errorf("unexpected route %s", req.URL.Path)
		}
	}, func(config *Config) {
		config.Router = WorkflowRouting{
			Default:        legacyRouting,
			CacheWorkloads: new(true), MaxActivePerKey: 1, Selectable: []string{"summary"},
			Rules: []decision.Rule[string]{{When: `text startsWith "summarize"`, Then: "summary"}},
		}
		config.Workflows = map[string]WorkflowDefinition{"summary": {
			Steps:          []WorkflowStep{{Name: "summarize", Type: queryStage, Prompt: "summary", Workload: Simple}},
			ClientContract: "none",
		}}
	})
	other, err := handler.router.options.Keys.IssueFor("test", "second", 0, false)
	if err != nil {
		t.Fatal(err)
	}
	second := "Bearer " + string(other)
	post := func(key, task, selection, expected string, code int) {
		t.Helper()
		body := map[string]any{"messages": []planTurn{textTurn("user", task)}}
		headers := map[string]string{}
		if selection != "" {
			headers[WorkflowHeader] = selection
		}
		out := workflowPost(handler, key, ChatAPI, body, headers)
		if out.Code != code || out.Header().Get(WorkflowHeader) != expected || out.Header().Get(SnapshotHeader) != "" {
			t.Fatalf("task %s: %d %v %s", task, out.Code, out.Header(), out.Body.String())
		}
	}
	post(auth, "summarize this", "", "summary", 200)
	post(auth, "something else", "summary", "summary", 200)
	post(auth, "anything", agentWorkflow, "", 400)
	entry, err := handler.router.options.Keys.Authenticate(strings.TrimPrefix(auth, "Bearer "))
	if err != nil {
		t.Fatal(err)
	}
	release, ok := handler.router.registry.admit(entry.ID)
	if !ok {
		t.Fatal("active count leaked after response")
	}
	post(auth, "summarize this", "", "", http.StatusTooManyRequests)
	post(second, "summarize this", "", "summary", 200)
	release()
	post(auth, "repeat", "", directFlow, 200)
	post(auth, "repeat", "", directFlow, 200)
	post(second, "repeat", "", directFlow, 200)
	post(auth, "changed", "", directFlow, 200)
	if classifiers.Load() != 3 || queries.Load() != 7 {
		t.Fatalf("classification scope: classifiers=%d queries=%d", classifiers.Load(), queries.Load())
	}
}

func TestWorkflowRunLimits(t *testing.T) {
	config := DefaultConfig()
	steps := config.enrolledBuiltins()[agentWorkflow].Steps
	for index, step := range steps {
		if step.Type == inference.Execute || step.Type == inference.Synthesize {
			steps[index].PoolFrom = "tier"
		}
	}

	tier := inference.Input{Type: "select", Label: "Tier", Default: "auto", Options: []inference.Option{
		{Value: "auto", Label: "Automatic"},
		{Value: "high", Label: "High", Pool: "complex"},
	}}
	config.Workflows = map[string]WorkflowDefinition{agentWorkflow: {
		MaxConcurrent: 3, MaxQueued: new(4), MaxTasks: 3, Priorities: map[string]int{"testing": 10},
		Steps: steps, Inputs: map[string]inference.Input{"tier": tier},
	}}
	registry, err := config.registry()
	if err != nil {
		t.Fatal(err)
	}
	policy, err := config.Planner.compile()
	if err != nil {
		t.Fatal(err)
	}
	gateway := router{registry: registry, planning: policy}
	plan := planState{Workflow: agentWorkflow}
	selection, err := config.Workflows[agentWorkflow].resolveInputs(map[string]string{"tier": "high"})
	if err != nil {
		t.Fatal(err)
	}

	if err := gateway.bindRun(&plan, planControl{concurrent: 1, queued: new(1), pools: selection.pools}); err != nil {
		t.Fatal(err)
	}
	calls := []functionCall{
		adaptiveCall("one", "llmgw_delegate", `{"task":"first","role":"research"}`),
		adaptiveCall("two", "llmgw_delegate", `{"task":"next","role":"testing"}`),
		adaptiveCall("three", "llmgw_delegate", `{"task":"last"}`),
	}
	if err := plan.queueDelegations(calls, policy); err == nil || len(plan.Components) != 0 || plan.Run.Admitted != 0 {
		t.Fatal("accepted part of an oversized batch")
	}
	if err := plan.queueDelegations(calls[:2], policy); err != nil {
		t.Fatal(err)
	}
	var resumed planState
	if err := json.Unmarshal(planJSON(plan), &resumed); err != nil {
		t.Fatal(err)
	}
	if err := gateway.bindRun(&resumed, planControl{concurrent: 12, queued: new(30)}); err != nil {
		t.Fatal(err)
	}
	if ready := resumed.readyComponents(policy); len(ready) != 1 || ready[0] != 1 || resumed.Run.Queued != 1 {
		t.Fatalf("lost priority or raised limits: %+v %+v", ready, resumed.Run)
	}

	_, target := resumed.flow.program.CoordinatorRoute(2, 1, false, Simple, resumed.Run.Pools)
	if target != "complex" || resumed.Components[1].TargetPool != target {
		t.Fatal("resuming without inputs lost the worker or synthesis pool")
	}

	resumed.Components = nil
	if err := resumed.queueDelegations(calls[:2], policy); err == nil {
		t.Fatal("lost cumulative task limit")
	}

	tier.Options[1].Pool = "standard"
	gateway.registry, err = config.registry()
	if err != nil || gateway.bindRun(&resumed, planControl{}) == nil {
		t.Fatalf("changed workflow allowed to resume: %v", err)
	}
}

func TestWorkflowValidation(t *testing.T) {
	for index, definition := range []WorkflowDefinition{
		{}, {Steps: []WorkflowStep{{Name: "host", Type: "shell"}}},
		{Steps: []WorkflowStep{{Name: "patch", Type: "apply"}}},
		{Steps: []WorkflowStep{{Name: "cycle", Type: queryStage, Prompt: "invalid", DependsOn: []string{"cycle"}}}},
		{Steps: []WorkflowStep{{Name: "plan", Type: plannerPool}}, MaxQueued: new(-1)},
		{Steps: []WorkflowStep{{Name: "plan", Type: plannerPool}}, MaxConcurrent: defaultComponents + 1},
		{Steps: []WorkflowStep{{Name: "plan", Type: plannerPool}}, ClientContract: "unknown"},
	} {
		t.Run(fmt.Sprint(index), func(t *testing.T) {
			config := DefaultConfig()
			config.Workflows = map[string]WorkflowDefinition{agentWorkflow: definition}
			if err := config.Validate(); err == nil {
				t.Fatalf("accepted invalid definition: %+v", definition)
			}
		})
	}
}

func TestWorkflowTodoContract(t *testing.T) {
	const parameters = `{"type":"object","required":["todoList"],"properties":{"todoList":{"type":"array","items":{"type":"object","properties":{"id":{"type":"integer"},"title":{"type":"string"},"status":{"type":"string","enum":["not-started","in-progress","completed"]}}}}}}`
	for _, api := range []string{ChatAPI, ResponsesAPI} {
		t.Run(api, func(t *testing.T) {
			var coordinator, workers atomic.Int32
			handler, auth := adaptiveHandler(t, func(out http.ResponseWriter, req *http.Request) {
				var request json.RawMessage
				if err := json.NewDecoder(req.Body).Decode(&request); err != nil || strings.Contains(string(request), "client-only-ack") || strings.Contains(string(request), defaultTodoTool) || strings.Contains(string(request), "runSubagent") {
					t.Errorf("notification leaked to upstream: %s", request)
				}
				switch strings.Split(req.URL.Path, "/")[1] {
				case "coordinator":
					if coordinator.Add(1) == 1 {
						workflowReply(out, "", adaptiveCall("one", "llmgw_delegate", `{"id":"inspect","task":"private assignment","title":"Inspect","role":"research"}`),
							adaptiveCall("two", "llmgw_delegate", `{"id":"build","task":"private implementation","title":"Build","role":"implementation","depends_on":["inspect"]}`))
						return
					}
					workflowReply(out, "final answer")
				case "small", "builder":
					workers.Add(1)
					workflowReply(out, "private work")
				default:
					t.Errorf("unexpected classification: %s", req.URL.Path)
				}
			})
			other, err := handler.router.options.Keys.IssueFor("test", "another-client", 0, false)
			if err != nil {
				t.Fatal(err)
			}
			field := "messages"
			spec := functionSpec{Name: defaultTodoTool, Parameters: json.RawMessage(parameters)}
			var tool any = planTool{Type: "function", Function: spec}
			var native any = planTool{Type: "function", Function: functionSpec{Name: "runSubagent"}}
			if api == ResponsesAPI {
				field = "input"
				tool = map[string]any{"type": "function", "name": spec.Name, "parameters": spec.Parameters}
				native = map[string]string{"type": "function", "name": "runSubagent"}
			}
			user := textTurn("user", "build it")
			body := map[string]any{field: []planTurn{user}, "tools": []any{tool, native}, "parallel_tool_calls": false}
			snapshot := func(out *httptest.ResponseRecorder, key string, expected int) workflowProgress {
				t.Helper()
				req := httptest.NewRequest(http.MethodGet, progressPath+"/"+out.Header().Get(SnapshotHeader), nil)
				req.Header.Set("Authorization", key)
				response := httptest.NewRecorder()
				handler.ServeHTTP(response, req)
				var view workflowProgress
				if response.Code != expected || strings.Contains(response.Body.String(), "private") || json.Unmarshal(response.Body.Bytes(), &view) != nil {
					t.Fatalf("unexpected snapshot %d: %s", response.Code, response.Body.String())
				}
				return view
			}
			var runID string
			for step, expected := range []string{"in-progress", "completed", "final answer"} {
				if step == 1 {
					req := httptest.NewRequest(http.MethodPost, "/v1/"+api, strings.NewReader(string(planJSON(body))))
					req.Header.Set("Authorization", auth)
					lost := disconnectedPlanWriter{httptest.NewRecorder()}
					handler.ServeHTTP(lost, req)
					if lost.Code != http.StatusOK || lost.Header().Get(RunIDHeader) != runID || workers.Load() != 2 {
						t.Fatal("failed to interrupt the second notification")
					}
				}

				out := workflowPost(handler, auth, api, body, nil)
				if step == 0 {
					runID = out.Header().Get(RunIDHeader)
				}
				if out.Code != 200 || runID == "" || out.Header().Get(RunIDHeader) != runID || out.Header().Get(WorkflowHeader) != agentWorkflow || !strings.Contains(out.Body.String(), expected) || strings.Contains(out.Body.String(), "private") {
					t.Fatalf("step %d: %d %v %s", step, out.Code, out.Header(), out.Body.String())
				}
				view := snapshot(out, auth, 200)
				snapshot(out, "Bearer "+string(other), 404)
				if view.ID != runID || len(view.Tasks) != 2 || view.Tasks[0].ID != "inspect" || len(view.Tasks[1].Depends) != 1 || view.Tasks[1].Depends[0] != "inspect" {
					t.Fatalf("missing stable task graph: %+v", view)
				}
				if step == 0 && workers.Load() != 0 || step > 0 && (workers.Load() != 2 || view.Tasks[1].Status != "completed" || len(view.Events) != 6) {
					t.Fatalf("step %d: workers=%d state=%+v", step, workers.Load(), view)
				}
				if step == 2 {
					break
				}
				var reply struct {
					Choices []struct{ Message planTurn }
					Output  []struct {
						CallID string `json:"call_id"`
					}
				}
				if json.Unmarshal(out.Body.Bytes(), &reply) != nil || !strings.Contains(out.Body.String(), defaultTodoTool) || !strings.Contains(out.Body.String(), "Build") {
					t.Fatalf("missing todo: %s", out.Body.String())
				}
				if api == ChatAPI {
					assistant := reply.Choices[0].Message
					ack := textTurn("tool", "client-only-ack")
					ack.ToolCallID = assistant.ToolCalls[0].ID
					body[field] = []planTurn{user, assistant, ack}
				} else {
					body[field] = []any{map[string]string{"type": "function_call_output", "call_id": reply.Output[0].CallID, "output": "client-only-ack"}}
				}
			}
			if duplicate := workflowPost(handler, auth, api, body, nil); duplicate.Code != http.StatusGone || coordinator.Load() != 2 || workers.Load() != 2 {
				t.Fatalf("replayed notification: %d, coordinator=%d workers=%d", duplicate.Code, coordinator.Load(), workers.Load())
			}
		})
	}
}

package gateway

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/heucuva/llmgw/internal/apikey"
)

const testDraft = `{"name":"digest","description":"Produce a concise digest","steps":["Extract main points","Summarize the result"]}`

func TestWorkflowIntent(t *testing.T) {
	for _, api := range []string{ChatAPI, ResponsesAPI} {
		t.Run(api, func(t *testing.T) {
			var decision atomic.Value
			var plans atomic.Int32
			decision.Store("simple")
			handler, auth := adaptivePlannerHandler(t, ChatAPI, func(out http.ResponseWriter, req *http.Request) {
				var body struct {
					Format   json.RawMessage `json:"response_format"`
					Messages []planTurn
				}
				if err := json.NewDecoder(req.Body).Decode(&body); err != nil {
					t.Error(err)
					return
				}

				switch strings.Split(req.URL.Path, "/")[1] {
				case "classify":
					format := string(body.Format)
					if decision.Load() == "workflow:inactive" && !strings.Contains(format, workflowLabel) {
						workflowReply(out, `{"workload":"simple"}`)
						return
					}

					if !strings.Contains(format, "workflow:agent") || !strings.Contains(format, "workflow:reviewer") ||
						strings.Contains(format, "workflow:inactive") || strings.Contains(format, "workflow:hidden") {
						t.Error("classifier was offered the wrong workflows", format)
					}

					messages := string(planJSON(body.Messages))
					if strings.Contains(messages, "review fixture") != (api == ChatAPI) || strings.Contains(messages, "inactive fixture") ||
						strings.Contains(messages, "Fix the build and run the unit tests.") != (api == ResponsesAPI) {
						t.Error("workflow examples were not replaced or filtered by eligibility")
					}

					workflowReply(out, string(planJSON(map[string]any{"workload": decision.Load()})))
				case "small":
					sendPlan(out, api, false, textTurn("assistant", "chat reply"))
				case "coordinator":
					if plans.Add(1) == 1 {
						workflowReply(out, "", adaptiveCall("work", "llmgw_delegate", `{"id":"build","task":"assigned work","role":"implementation"}`))
						return
					}

					if !strings.Contains(string(planJSON(body.Messages)), "worker output") {
						t.Error("coordinator missed the delegated result")
					}

					workflowReply(out, "agent done")
				case "builder":
					if turnText(body.Messages[0]) == "reviewer" {
						workflowReply(out, "reviewer done")
					} else {
						workflowReply(out, "worker output")
					}
				default:
					t.Error("unexpected worker", req.URL.Path)
				}
			}, func(config *Config) {
				config.Planner.Mode = toolsMode
				config.Router = WorkflowRouting{Selectable: []string{"reviewer", "inactive"}}
				if api == ChatAPI {
					config.Router.WorkflowPrompt = "Choose: {workflows}"
					config.Prompts.WorkflowExamples = []WorkflowExample{
						{Task: "review fixture", Workload: "workflow:reviewer"},
						{Task: "inactive fixture", Workload: "workflow:inactive"},
					}
				}

				config.Workflows = make(map[string]WorkflowDefinition)
				for _, name := range []string{"reviewer", "hidden", "inactive"} {
					config.Workflows[name] = WorkflowDefinition{
						Description: "Perform " + name,
						Disabled:    name == "inactive",
						Steps:       []WorkflowStep{{Name: "work", Type: queryStage, Prompt: name, Workload: Standard}},
					}
				}
			})
			field := "messages"
			var tools []any
			for _, name := range []string{"read_file", "apply_patch"} {
				if api == ResponsesAPI {
					field = "input"
					tools = append(tools, map[string]string{"type": "function", "name": name})
				} else {
					tools = append(tools, planTool{Type: "function", Function: functionSpec{Name: name}})
				}
			}

			turns := []planTurn{textTurn("user", "first turn")}
			body := map[string]any{field: turns, "tools": tools}
			out := workflowPost(handler, auth, api, body, nil)
			if out.Code != http.StatusOK || out.Header().Get(WorkflowHeader) != chatWorkflow || !strings.Contains(out.Body.String(), "chat reply") {
				t.Fatalf("chat with tools: %d %v %s", out.Code, out.Header(), out.Body.String())
			}

			body[field] = append(turns, textTurn("assistant", "chat reply"), textTurn("user", "second turn"))
			delete(body, "tools")
			for _, name := range []string{agentWorkflow, "reviewer"} {
				decision.Store(workflowLabel + name)
				out = workflowPost(handler, auth, api, body, nil)
				if out.Code != http.StatusOK || out.Header().Get(WorkflowHeader) != name || out.Header().Get(RunIDHeader) == "" || !strings.Contains(out.Body.String(), name+" done") {
					t.Fatalf("handoff %s: %d %v %s", name, out.Code, out.Header(), out.Body.String())
				}
			}

			decision.Store("workflow:inactive")
			out = workflowPost(handler, auth, api, body, nil)
			if out.Code != http.StatusOK || out.Header().Get(WorkflowHeader) != chatWorkflow || plans.Load() != 2 {
				t.Fatalf("stale selection did not fall back to chat: %d %v %s", out.Code, out.Header(), out.Body.String())
			}
		})
	}
}

func TestListenerAccessWorkflows(t *testing.T) {
	var calls atomic.Int32
	upstream := httptest.NewServer(http.HandlerFunc(func(out http.ResponseWriter, req *http.Request) {
		calls.Add(1)
		var body struct {
			Format json.RawMessage `json:"response_format"`
		}
		if json.NewDecoder(req.Body).Decode(&body) != nil {
			t.Error("invalid request")
		}

		if strings.HasPrefix(req.URL.Path, "/classify/") {
			if strings.Contains(string(body.Format), "workflow:") {
				t.Error("workflow offered during chat-only inference")
			}

			workflowReply(out, `{"workload":"simple"}`)
			return
		}

		workflowReply(out, "ordinary chat")
	}))
	defer upstream.Close()
	config := workloadOnlyConfig()
	store := testVault(t, &config)
	config.Model("classifier").BaseURL = upstream.URL + "/classify"
	config.Model(DefaultName).BaseURL = upstream.URL + "/model"
	config.ListenerAccess = &ListenerAccess{Users: map[string][]string{
		"reader": {scopeChat}, "runner": {scopeChat, scopeRun}, "author": {scopeChat, scopeRun, scopeWrite},
	}}
	handler, err := NewWithOptions(config, Options{Keys: store})
	if err != nil {
		t.Fatal(err)
	}

	defer handler.Close()
	issue := func(user string) string {
		t.Helper()
		key, err := store.IssueFor(user, "editor", 0, false)
		if err != nil {
			t.Fatal(err)
		}

		return "Bearer " + string(key)
	}
	reader := issue("reader")
	request := map[string]any{"messages": []planTurn{textTurn("user", "request")}, "user": "author"}
	for _, headers := range []map[string]string{{WorkflowHeader: listWorkflow}, {ResumeHeader: "private"}, {RunHeader: "until-complete"}} {
		if out := workflowPost(handler, reader, ChatAPI, request, headers); out.Code != http.StatusForbidden {
			t.Fatalf("restricted workflow returned %d", out.Code)
		}
	}

	runner := issue("runner")
	if out := workflowPost(handler, runner, ChatAPI, request, map[string]string{WorkflowHeader: createWorkflow}); out.Code != http.StatusForbidden || calls.Load() != 0 {
		t.Fatal("unauthorized workflow reached the upstream")
	}

	if out := workflowPost(handler, reader, ChatAPI, request, nil); out.Code != http.StatusOK || !strings.Contains(out.Body.String(), "ordinary chat") {
		t.Fatalf("ordinary inference unavailable: %d", out.Code)
	}

	for _, auth := range []string{runner, issue("author")} {
		out := workflowPost(handler, auth, ChatAPI, request, map[string]string{WorkflowHeader: listWorkflow})
		if out.Code != http.StatusOK || strings.Contains(out.Body.String(), createWorkflow) != (auth != runner) {
			t.Fatal("workflow catalog did not respect write permission")
		}
	}
}

func TestPersonalWorkflowChat(t *testing.T) {
	var intent atomic.Value
	intent.Store(createWorkflow)
	var steps atomic.Int32
	upstream := httptest.NewServer(http.HandlerFunc(func(out http.ResponseWriter, req *http.Request) {
		var body struct {
			Messages []planTurn
			Tools    json.RawMessage
			Format   json.RawMessage `json:"response_format"`
		}
		if err := json.NewDecoder(req.Body).Decode(&body); err != nil {
			t.Error(err)
			return
		}

		if strings.HasPrefix(req.URL.Path, "/classify/") {
			format := string(body.Format)
			if strings.Contains(format, "workflow:agent") {
				t.Error("offered agent without a planner")
			}

			label := "simple"
			if strings.Contains(format, "workflow:list-workflows") {
				label = workflowLabel + intent.Load().(string)
				if !strings.Contains(format, label) {
					t.Error("missing workflow choice", label)
				}
			}

			workflowReply(out, string(planJSON(map[string]string{"workload": label})))
			return
		}

		if body.Tools != nil || strings.Contains(string(planJSON(body.Messages)), "unrelated history") {
			t.Error("personal workflow received client tools or assistant history")
		}

		if strings.Contains(string(planJSON(body.Messages)), "prior instructions") != (intent.Load() == createWorkflow) {
			t.Error("only creation should use earlier user instructions")
		}

		steps.Add(1)
		switch turnText(body.Messages[0]) {
		case "Extract main points":
			workflowReply(out, "private intermediate")
		case "Summarize the result":
			if !strings.Contains(turnText(body.Messages[len(body.Messages)-1]), "private intermediate") {
				t.Error("missing prerequisite")
			}

			workflowReply(out, "final digest")
		default:
			workflowReply(out, testDraft)
		}
	}))
	defer upstream.Close()
	config := workloadOnlyConfig()
	keys := testVault(t, &config)
	config.Model("classifier").BaseURL = upstream.URL + "/classify"
	config.Model(DefaultName).BaseURL = upstream.URL + "/model"
	config.Router.Selectable = []string{chatWorkflow, agentWorkflow}
	handler, err := NewWithOptions(config, Options{Keys: keys})
	if err != nil {
		t.Fatal(err)
	}
	defer handler.Close()
	token, err := keys.IssueFor("alice", "first", 0, false)
	if err != nil {
		t.Fatal(err)
	}

	auth := "Bearer " + string(token)
	turns := []planTurn{textTurn("user", "prior instructions"), textTurn("assistant", "unrelated history"), textTurn("user", "current request")}
	post := func(api, name, expected string, stream bool) {
		t.Helper()
		intent.Store(name)
		field := "messages"
		if api == ResponsesAPI {
			field = "input"
		}

		body := map[string]any{field: turns, "stream": stream, "user": "not-alice"}
		out := workflowPost(handler, auth, api, body, nil)
		text := out.Body.String()
		if out.Code != http.StatusOK || out.Header().Get(WorkflowHeader) != name || out.Header().Get(RunIDHeader) == "" ||
			!strings.Contains(text, expected) || strings.Contains(text, "private intermediate") || strings.Contains(text, "agent (global)") {
			t.Fatalf("%s: %d %v %s", name, out.Code, out.Header(), text)
		}

		if stream && out.Header().Get("Content-Type") != "text/event-stream" {
			t.Fatal("missing SSE stream")
		}
	}
	post(ChatAPI, createWorkflow, "alice/digest", false)
	duplicate := workflowPost(handler, auth, ChatAPI, map[string]any{"messages": turns}, map[string]string{WorkflowHeader: createWorkflow})
	if duplicate.Code != http.StatusConflict {
		t.Fatal("duplicate creation was not rejected", duplicate.Code)
	}

	post(ResponsesAPI, listWorkflow, "alice/digest (yours)", true)
	post(ChatAPI, listWorkflow, "chat (global)", false)
	post(ResponsesAPI, "alice/digest", "final digest", false)
	post(ChatAPI, "alice/digest", "final digest", true)
	if steps.Load() != 6 {
		t.Fatal("unexpected worker count", steps.Load())
	}

	bob, err := keys.IssueFor("bob", "other", 0, false)
	if err != nil {
		t.Fatal(err)
	}

	owner := auth
	auth = "Bearer " + string(bob)
	share := func(recipients string) {
		t.Helper()
		req := httptest.NewRequest(http.MethodPatch, "/v1/workflows/digest", strings.NewReader(recipients))
		req.Header.Set("Authorization", owner)
		out := httptest.NewRecorder()
		handler.ServeHTTP(out, req)
		if out.Code != http.StatusNoContent {
			t.Fatal(out.Code, out.Body.String())
		}
	}
	run := func(status int) {
		t.Helper()
		out := workflowPost(handler, auth, ChatAPI, map[string]any{"messages": turns}, map[string]string{WorkflowHeader: "alice/digest"})
		if out.Code != status || status == http.StatusOK && !strings.Contains(out.Body.String(), "final digest") {
			t.Fatalf("explicit shared run: %d %s", out.Code, out.Body.String())
		}
	}
	run(http.StatusBadRequest)
	share(`{"shared_with":["bob"]}`)
	post(ChatAPI, listWorkflow, "alice/digest (shared by alice)", true)
	run(http.StatusOK)
	share(`{"shared_with":[]}`)
	run(http.StatusBadRequest)
	if steps.Load() != 8 {
		t.Fatal("unauthorized or local request reached a worker")
	}
}

func TestWorkflowIntentBoundaries(t *testing.T) {
	var classifications atomic.Int32
	worker := httptest.NewServer(http.HandlerFunc(func(out http.ResponseWriter, req *http.Request) {
		if req.URL.Path == "/model/"+ChatAPI {
			workflowReply(out, "direct answer")
			return
		}

		var body struct {
			Format json.RawMessage `json:"response_format"`
		}
		if err := json.NewDecoder(req.Body).Decode(&body); err != nil {
			t.Error(err)
			return
		}

		classifications.Add(1)
		format := string(body.Format)
		if strings.Contains(format, createWorkflow) || strings.Contains(format, "workflow:agent") {
			t.Error("unavailable workflow offered to unkeyed client")
		}

		if strings.Contains(format, "workflow:list-workflows") {
			workflowReply(out, `{"workload":"workflow:list-workflows"}`)
		} else {
			workflowReply(out, `{"workload":"simple"}`)
		}
	}))
	defer worker.Close()
	config := workloadOnlyConfig()
	config.Model("classifier").BaseURL = worker.URL + "/classify"
	config.Model(DefaultName).BaseURL = worker.URL + "/model"
	handler, err := New(config)
	if err != nil {
		t.Fatal(err)
	}
	defer handler.Close()

	body := map[string]any{"messages": []planTurn{textTurn("user", "a request")}, "user": "alice"}
	for _, name := range []string{createWorkflow, "alice/digest", agentWorkflow} {
		out := workflowPost(handler, "", ChatAPI, body, map[string]string{WorkflowHeader: name})
		if out.Code != http.StatusBadRequest || classifications.Load() != 0 {
			t.Fatalf("unkeyed caller selected %s: %d", name, out.Code)
		}
	}

	out := workflowPost(handler, "", ChatAPI, body, map[string]string{RunHeader: directFlow})
	if out.Code != http.StatusOK || !strings.Contains(out.Body.String(), "direct answer") {
		t.Fatal("direct request was intercepted", out.Body.String())
	}

	request := httptest.NewRequest(http.MethodPost, "/v1/"+ChatAPI, strings.NewReader(string(planJSON(body))))
	out = httptest.NewRecorder()
	handler.ServeConsoleChat(out, request)
	if out.Code != http.StatusOK || out.Header().Get(WorkflowHeader) != listWorkflow || strings.Contains(out.Body.String(), createWorkflow) {
		t.Fatal("automatic console intent", out.Code, out.Body.String())
	}
}

func TestPersonalWorkflows(t *testing.T) {
	config := DefaultConfig()
	keys := testVault(t, &config)
	handler, err := NewWithOptions(config, Options{Keys: keys})
	if err != nil {
		t.Fatal(err)
	}
	defer handler.Close()

	issue := func(username, name string) (string, apikey.Entry) {
		t.Helper()
		token, err := keys.IssueFor(username, name, 0, false)
		if err != nil {
			t.Fatal(err)
		}

		entry, err := keys.Authenticate(string(token))
		if err != nil {
			t.Fatal(err)
		}

		return "Bearer " + string(token), entry
	}
	alice, owner := issue("alice", "primary")
	_, sibling := issue("alice", "other")
	bob, recipient := issue("bob", "primary")
	_, outsider := issue("carol", "primary")
	name, flow, err := personalDefinition([]byte(testDraft), 2)
	if err != nil || len(flow.Steps) != 2 || flow.Steps[1].DependsOn[0] != flow.Steps[0].Name {
		t.Fatal("expected a sequential query workflow", err)
	}

	for _, invalid := range []string{
		strings.Replace(testDraft, "digest", "../private", 1),
		strings.Replace(testDraft, "{", `{"owner":"bob",`, 1),
		strings.Replace(testDraft, "{", `{"shared_with":["bob"],`, 1),
		strings.Replace(testDraft, `"Extract main points"`, `{"type":"planner"}`, 1),
		strings.Replace(testDraft, "Extract main points", "   ", 1),
	} {
		if _, _, err := personalDefinition([]byte(invalid), 2); err == nil {
			t.Fatal("accepted invalid personal workflow", invalid)
		}
	}

	if _, _, err := personalDefinition([]byte(testDraft), 1); err == nil {
		t.Fatal("ignored step limit")
	}

	id := owner.Username + "/" + name
	if err := withPersonalCatalog(keys, true, func(catalog personalCatalog) error {
		catalog[id] = flow
		return nil
	}); err != nil {
		t.Fatal(err)
	}

	sealed, err := os.ReadFile(config.APIKeys.Vault + ".workflows")
	if err != nil || strings.Contains(string(sealed), "Extract main points") {
		t.Fatal("expected encrypted definitions", err)
	}

	visible := func(entry apikey.Entry, want bool) {
		t.Helper()
		catalog, err := handler.router.personalWorkflows(entry)
		if _, found := catalog[id]; err != nil || found != want {
			t.Fatalf("visibility for %s: got %t, want %t (%v)", entry.Username, found, want, err)
		}
	}
	change := func(auth, body string, want int) {
		t.Helper()
		req := httptest.NewRequest(http.MethodPatch, "/v1/workflows/digest", strings.NewReader(body))
		req.Header.Set("Authorization", auth)
		out := httptest.NewRecorder()
		handler.ServeHTTP(out, req)
		if out.Code != want {
			t.Fatalf("change %s: %d %s", body, out.Code, out.Body.String())
		}
	}
	visible(sibling, true)
	visible(recipient, false)
	visible(apikey.Entry{}, false)
	change(alice, `{"shared_with":["bob"]}`, http.StatusNoContent)
	visible(recipient, true)
	visible(outsider, false)
	change(bob, `{"shared_with":["carol"]}`, http.StatusNotFound)
	change(alice, `{"disabled":true}`, http.StatusNoContent)
	visible(recipient, false)
	visible(owner, false)
	change(alice, `{"disabled":false,"shared_with":[]}`, http.StatusNoContent)
	visible(recipient, false)
	visible(owner, true)
}

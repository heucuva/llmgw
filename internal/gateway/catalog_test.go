package gateway

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
)

func TestWorkflowLibrary(t *testing.T) {
	for _, ext := range []string{".yaml", ".json"} {
		path := filepath.Join(t.TempDir(), "profile"+ext)
		if err := DefaultConfig().Save(path); err != nil {
			t.Fatal(err)
		}
		readOnly, err := OpenWorkflowLibrary(path, func(string) WorkflowPermissions { return WorkflowPermissions{View: true} })
		if err != nil {
			t.Fatal(err)
		}
		change := WorkflowChange{Name: agentWorkflow, Action: "disable"}
		if _, err := readOnly.Save(readOnly.Revision, change); !errors.Is(err, os.ErrPermission) {
			t.Fatal("viewer changed profile")
		}
		library, err := OpenWorkflowLibrary(path, AdminWorkflowPermissions)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := library.Save(library.Revision, change); err != nil {
			t.Fatal(err)
		}
		if _, err := library.Save(library.Revision, change); !errors.Is(err, ErrWorkflowConflict) {
			t.Fatal("stale editor overwrote profile")
		}
		updated, err := Load(path)
		if err != nil || !updated.Workflows[agentWorkflow].Disabled {
			t.Fatal("missing override", err)
		}
	}
}

func TestWorkflowLibraryPreservesNeighbors(t *testing.T) {
	path := filepath.Join(t.TempDir(), "profile.yaml")
	if err := DefaultConfig().Save(path); err != nil {
		t.Fatal(err)
	}

	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}

	const marker = "# custom workflow note"
	data = append(data, "\nworkflows:\n  other: "+marker+"\n    steps: [{name: answer, type: direct}]\n"...)
	if err := os.WriteFile(path, data, 0600); err != nil {
		t.Fatal(err)
	}

	for _, action := range []string{"disable", "enable"} {
		library, err := OpenWorkflowLibrary(path, AdminWorkflowPermissions)
		if err != nil {
			t.Fatal(err)
		}

		backup, err := library.Save(library.Revision, WorkflowChange{Name: agentWorkflow, Action: action})
		if err != nil {
			t.Fatal(err)
		}

		original, err := os.ReadFile(filepath.Join(filepath.Dir(path), backup))
		if err != nil || string(original) != string(data) {
			t.Fatal("incorrect profile backup", err)
		}

		data, err = os.ReadFile(path)
		if err != nil || !strings.Contains(string(data), marker) {
			t.Fatal("lost adjacent workflow comment", err)
		}
	}
}

func manualContext(t *testing.T, handler *Handler, auth string) context.Context {
	t.Helper()
	entry, err := handler.router.options.Keys.Authenticate(strings.TrimPrefix(auth, "Bearer "))
	if err != nil || entry.ID == "" {
		t.Fatal("missing test listener identity", err)
	}

	return WithConsoleListener(t.Context(), entry)
}

func TestManualWorkflow(t *testing.T) {
	handler, auth := adaptivePlannerHandler(t, ChatAPI, func(out http.ResponseWriter, req *http.Request) {
		workflowReply(out, "answer")
	}, func(config *Config) {
		config.Workflows = map[string]WorkflowDefinition{"test": {Steps: []WorkflowStep{{Name: "read", Type: queryStage, Workload: Simple, Prompt: "test"}}}}
	})
	body := map[string]any{"messages": []planTurn{textTurn("user", "question")}}
	if out := workflowPost(handler, auth, ChatAPI, body, map[string]string{WorkflowHeader: "test"}); out.Code != http.StatusBadRequest {
		t.Fatal("public workflow selection bypassed allowlist")
	}

	library := WorkflowLibrary{Enabled: true, config: handler.config, access: func(string) WorkflowPermissions { return WorkflowPermissions{View: true} }}
	ctx := manualContext(t, handler, auth)
	if _, err := library.Run(ctx, handler, "tester", "test", "question"); err == nil {
		t.Fatal("viewer ran workflow")
	}

	library.access = AdminWorkflowPermissions
	if _, err := library.Run(t.Context(), handler, "tester", "test", "question"); err == nil {
		t.Fatal("keyed workflow ran without a listener identity")
	}

	result, err := library.Run(ctx, handler, "tester", "test", "question")
	if err != nil || result.Output != "answer" || result.Progress == nil || len(result.Progress.Tasks) != 1 {
		t.Fatalf("manual workflow failed: %+v, %v", result, err)
	}

	library.config.Workflows = map[string]WorkflowDefinition{"test": {Steps: []WorkflowStep{{Name: "changed", Type: directFlow}}}}
	if _, err := library.Run(ctx, handler, "tester", "test", "question"); err == nil {
		t.Fatal("ran a different workflow than the inspected definition")
	}
}

func TestManualAgent(t *testing.T) {
	var planner, workers atomic.Int32
	handler, auth := adaptiveHandler(t, func(out http.ResponseWriter, req *http.Request) {
		switch strings.Split(req.URL.Path, "/")[1] {
		case "coordinator":
			if planner.Add(1)%2 == 1 {
				workflowReply(out, "", adaptiveCall("one", "llmgw_delegate", `{"id":"inspect","task":"private assignment","title":"Inspect","role":"research"}`))
				return
			}

			workflowReply(out, "final answer")
		case "small":
			workers.Add(1)
			workflowReply(out, "private work")
		default:
			t.Errorf("unexpected model %s", req.URL.Path)
		}
	})
	library := WorkflowLibrary{Enabled: true, config: handler.config, access: AdminWorkflowPermissions}
	result, err := library.Run(manualContext(t, handler, auth), handler, "tester", agentWorkflow, "manual question")
	if err != nil || result.State != "completed" || result.Output != "final answer" || planner.Load() != 2 || workers.Load() != 1 {
		t.Fatalf("agent did not delegate and finish: %+v, %v", result, err)
	}

	if result.Progress == nil || len(result.Progress.Tasks) != 1 || result.Progress.Tasks[0].Status != "completed" || len(handler.AdminRoutedRuns()) != 0 {
		t.Fatalf("unexpected manual progress: %+v", result.Progress)
	}

	body := map[string]any{"messages": []planTurn{textTurn("user", "listener question")}, "tools": []planTool{{Type: "function", Function: functionSpec{Name: "runSubagent"}}}}
	out := workflowPost(handler, auth, ChatAPI, body, nil)
	runs := handler.AdminRoutedRuns()
	if out.Code != http.StatusOK || len(runs) != 1 || runs[0].Name != agentWorkflow || runs[0].ID == result.ID || runs[0].Completed != 1 {
		t.Fatalf("unexpected routed history: %+v, %s", runs, out.Body.String())
	}
}

func TestLegacyAgentPipeline(t *testing.T) {
	steps := []WorkflowStep{
		{Name: "synthesize", Type: queryStage, Prompt: "research"},
		{Name: "custom", Type: plannerPool, DependsOn: []string{"synthesize"}, Prompt: "custom prompt"},
		{Name: "check", Type: reviewFlow, DependsOn: []string{"custom"}},
	}
	config := DefaultConfig()
	config.Workflows = map[string]WorkflowDefinition{agentWorkflow: {Steps: steps}}
	before := config.Workflows[agentWorkflow].signature()
	entry := config.WorkflowCatalog()[0]
	if len(entry.Definition.Steps) != len(steps) || entry.Definition.signature() != before || config.Workflows[agentWorkflow].signature() != before {
		t.Fatal("inspecting a legacy workflow changed its source or signature")
	}

	expanded := entry.Effective.Steps
	if len(expanded) != 6 || expanded[1].Name != "custom" || expanded[1].Prompt != steps[1].Prompt || expanded[4].Type != "synthesize" || expanded[5].DependsOn[0] != expanded[4].Name {
		t.Fatalf("unexpected effective steps: %+v", expanded)
	}

	if _, err := entry.Effective.compile(agentWorkflow, config.Planner.withDefaults()); err != nil {
		t.Fatal(err)
	}
}

func TestAgentEnrollment(t *testing.T) {
	config := DefaultConfig()
	config.Pools = append(config.Pools, PoolConfig{Name: "agent-standard", Classifications: []Workload{}, Members: []Member{{Model: DefaultName}}})
	steps := config.enrolledBuiltins()[agentWorkflow].Steps
	if steps[2].CategoryPool("implementation") != "agent-standard" || steps[2].CategoryPool("debugging") != "" || steps[3].Pool != "" {
		t.Fatal("a missing tier must use workload routing, not the wildcard tier")
	}

	config.Pools = append(config.Pools, PoolConfig{Name: "agent-complex", Classifications: []Workload{}, Members: []Member{{Model: DefaultName}}})
	steps = config.enrolledBuiltins()[agentWorkflow].Steps
	if steps[2].CategoryPool("debugging") != "agent-complex" || steps[3].Pool != "agent-complex" {
		t.Fatal("missing complex tier or follow-up pool")
	}

	config.ExplicitDefaults = true
	for _, name := range []string{"profile.json", "profile.yaml"} {
		path := filepath.Join(t.TempDir(), name)
		if err := config.Save(path); err != nil {
			t.Fatal(err)
		}

		loaded, err := Load(path)
		if err != nil {
			t.Fatal(err)
		}

		_, workflows := loaded.workflowDefaults()
		if string(planJSON(workflows[agentWorkflow].Steps)) != string(planJSON(steps)) {
			t.Fatalf("expanded %s changed the enrolled Agent steps", name)
		}
	}

	config.Planner.FollowupWorkload = Standard
	config.Classification.Categories = map[string]Label{}
	steps = config.enrolledBuiltins()[agentWorkflow].Steps
	if len(steps[2].CategoryPools) != 0 || steps[3].Pool != "" {
		t.Fatal("ignored disabled categories or explicit follow-up workload")
	}
}

func TestAgentPipeline(t *testing.T) {
	definition := DefaultConfig().enrolledBuiltins()[agentWorkflow]
	legacy := WorkflowDefinition{Steps: []WorkflowStep{{Name: "plan", Type: plannerPool}}}
	if definition.signature() != legacy.signature() {
		t.Fatal("the equivalent built-in must resume existing checkpoints")
	}

	for index, prompt := range []string{"initial instruction", "assignment rules", "worker instruction", "final instruction"} {
		definition.Steps[index].Prompt = prompt
	}
	definition.Steps[3].Workload = Complex

	if definition.signature() == legacy.signature() {
		t.Fatal("customized steps must invalidate incompatible checkpoints")
	}

	var calls atomic.Int32
	handler, auth := adaptivePlannerHandler(t, ChatAPI, func(out http.ResponseWriter, req *http.Request) {
		var request struct{ Messages []planTurn }
		if err := json.NewDecoder(req.Body).Decode(&request); err != nil || len(request.Messages) == 0 {
			t.Error("missing pipeline messages", err)
			return
		}

		prompt := turnText(request.Messages[0])
		switch calls.Add(1) {
		case 1:
			if !strings.HasPrefix(req.URL.Path, "/coordinator/") {
				t.Errorf("initial plan sent to %s", req.URL.Path)
			}

			if !strings.HasPrefix(prompt, "initial instruction\nassignment rules") {
				t.Errorf("unexpected planner prompt %q", prompt)
			}

			workflowReply(out, "", adaptiveCall("first", "llmgw_delegate", `{"task":"inspect","role":"research"}`))
		case 2:
			if !strings.HasPrefix(req.URL.Path, "/small/") {
				t.Errorf("research sent to %s", req.URL.Path)
			}

			if prompt != "worker instruction" {
				t.Errorf("unexpected worker prompt %q", prompt)
			}

			workflowReply(out, "evidence")
		case 3:
			if !strings.HasPrefix(req.URL.Path, "/critic/") {
				t.Errorf("synthesis ignored its complex workload: %s", req.URL.Path)
			}

			if !strings.HasPrefix(prompt, "final instruction\n") || turnText(request.Messages[len(request.Messages)-1]) != "evidence" {
				t.Error("synthesis did not receive its prompt and evidence")
			}

			workflowReply(out, "answer")
		default:
			t.Error("unexpected extra generation")
		}
	}, func(config *Config) {
		config.Planner.FollowupWorkload = Standard
		config.Workflows = map[string]WorkflowDefinition{agentWorkflow: definition}
	})
	library := WorkflowLibrary{Enabled: true, config: handler.config, access: AdminWorkflowPermissions}
	result, err := library.Run(manualContext(t, handler, auth), handler, "tester", agentWorkflow, "question")
	if err != nil || result.Progress == nil || result.Progress.Stage != "synthesize" || result.Output != "answer" || calls.Load() != 3 {
		t.Fatalf("unexpected pipeline result: %+v, %v", result, err)
	}
}

func TestManualReplyLimit(t *testing.T) {
	reply := workflowReplyBuffer{limit: 2}
	if _, err := io.WriteString(&reply, "ok"); err != nil {
		t.Fatal(err)
	}

	if _, err := io.Copy(&reply, strings.NewReader("more")); err == nil || reply.err == nil || reply.body.String() != "ok" {
		t.Fatal("exceeded workflow reply limit")
	}
}

func TestChatWorkflowCatalog(t *testing.T) {
	config := DefaultConfig()
	definition := WorkflowDefinition{Steps: []WorkflowStep{{Name: "answer", Type: directFlow, Workload: Simple}}}
	for _, action := range []string{"edit", "disable", "enable", "delete", "restore"} {
		next, err := config.ChangeWorkflow(chatWorkflow, action, &definition)
		if err != nil {
			t.Fatal(action, err)
		}

		config = next
		registry, err := config.registry()
		if err != nil || registry.definitions[agentWorkflow] == nil {
			t.Fatal("chat change affected agent", err)
		}

		chat := registry.definitions[chatWorkflow]
		switch action {
		case "disable", "delete":
			if chat != nil {
				t.Fatal("inactive chat still registered")
			}
		case "edit", "enable":
			if chat == nil || chat.Steps[0].Workload != Simple || len(chat.Inputs) != 0 {
				t.Fatal("chat override lost")
			}
		case "restore":
			if chat == nil || chat.Steps[0].Type != directFlow || chat.Steps[0].PoolFrom != "tier" || chat.Inputs["tier"].Default != "auto" {
				t.Fatal("expected built-in direct chat with automatic tier selection")
			}
		}
	}
}

func TestWorkflowCatalog(t *testing.T) {
	config := DefaultConfig()
	path := filepath.Join(t.TempDir(), "profile.yaml")
	replacement := WorkflowDefinition{Steps: []WorkflowStep{{Name: "answer", Type: directFlow}}}
	if entry := config.WorkflowCatalog()[0]; entry.Name != agentWorkflow || entry.Overridden || entry.Effective.MaxConcurrent == 0 {
		t.Fatal("missing built-in workflow or defaults")
	}

	for _, test := range []struct {
		action, status string
		overridden     bool
	}{
		{"edit", "enabled", true}, {"disable", "disabled", true}, {"enable", "enabled", true},
		{"delete", "deleted", false}, {"restore", "enabled", false},
	} {
		next, err := config.ChangeWorkflow(agentWorkflow, test.action, &replacement)
		if err != nil {
			t.Fatal(err)
		}
		if err := next.Save(path); err != nil {
			t.Fatal(err)
		}
		config, err = Load(path)
		if err != nil {
			t.Fatal(err)
		}

		entry := config.WorkflowCatalog()[0]
		registry, err := config.registry()
		if err != nil || entry.Status != test.status || entry.Overridden != test.overridden || (registry.definitions[agentWorkflow] != nil) != (test.status == "enabled") {
			t.Fatalf("incorrect workflow after %s: %v", test.action, err)
		}
	}
}

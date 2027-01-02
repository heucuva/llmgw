package toolmenu

import (
	"slices"
	"testing"
)

func TestToolMenu(t *testing.T) {
	policy := Policy{Rules: []Rule{
		{Workflow: "agent", Stage: "worker", Model: "local", MaxTools: 3, Exclude: []string{"bash"}},
		{Role: "review", Stage: "worker", Exclude: []string{"apply_patch", "replace_string_in_file"}},
	}}.WithDefaults()
	if err := policy.Validate(); err != nil {
		t.Fatal(err)
	}

	inventory := []string{"replace_string_in_file", "bash", "read_file", "grep_search", "apply_patch", "runTests", "mcp_weather_forecast", "tool_search"}
	worker := policy.For("agent", "worker", "implementation", "local")
	first := worker.Select(inventory, "Complete the conversion of the service to Go.", "implementation", nil, false, 0, nil)
	if !slices.Equal(first.Names, []string{"read_file", "grep_search", "apply_patch"}) || !first.Discovery {
		t.Fatalf("expected one scoped editor, reading and search: %+v", first)
	}

	chat := policy.For("chat", "chat", "", "local").Select(inventory, "Run tests", "", nil, true, 0, nil)
	if !slices.Equal(chat.Names, []string{"runTests", "tool_search"}) || chat.Discovery {
		t.Fatalf("expected native tests and client search, not shell or private tools: %+v", chat)
	}

	found := worker.Select(inventory, "weather", "", []string{"bash", "read_file"}, false, 2, nil)
	if !slices.Equal(found.Names, []string{"read_file", "mcp_weather_forecast"}) || found.Discovery {
		t.Fatalf("expected bounded discovery and only eligible recent tools: %+v", found)
	}

	review := policy.For("agent", "worker", "review", "other")
	result := review.Select(inventory, "apply_patch", "review", []string{"apply_patch"}, false, 0, nil)
	if slices.Contains(result.Names, "apply_patch") || !slices.Contains(result.Names, "read_file") {
		t.Fatalf("exclusion lost to a direct mention or history: %+v", result)
	}
}

func TestToolMenuAliases(t *testing.T) {
	inventory := []string{"read_file", "view", "readFile", "grep_search", "rg", "semantic_search", "file_search", "run_tests", "runTests", "bash"}
	var policy Policy
	fallback := policy.Select(inventory, "What about this?", "", nil, true, 0, nil)
	if !slices.Equal(fallback.Names, []string{"read_file", "grep_search"}) {
		t.Fatalf("redundant fallback tools: %+v", fallback)
	}

	for task, want := range map[string]string{"run tests": "runTests", "use run_tests": "run_tests"} {
		menu := policy.Select(inventory, task, "", []string{"bash"}, false, 0, nil)
		if !slices.Equal(menu.Names, []string{want}) {
			t.Errorf("%q: expected only %s, got %v", task, want, menu.Names)
		}
	}

	policy = Policy{ClassifierMin: new(5), Exclude: []string{"bash"}}.For("chat", "chat", "", "local")
	menu := policy.Select(inventory, "Continue", "", []string{"bash", "withdrawn"}, true, 0, func([]string) string { return "test" })
	if !slices.Equal(menu.Names, []string{"runTests"}) || menu.Reason != "classifier" {
		t.Fatalf("unavailable history suppressed classification: %+v", menu)
	}
}

func TestToolMenuValidation(t *testing.T) {
	for _, policy := range []Policy{
		{MaxTools: -1}, {ClassifierMin: new(-1)}, {ClassifierPrompt: "no choices"},
		{Rules: []Rule{{Stage: "typo"}}}, {Always: []string{"llmgw_delegate"}},
		{Families: []Family{{Name: "edit", Tools: []string{"patch"}, Also: []string{"missing"}}}},
	} {
		if policy.WithDefaults().Validate() == nil {
			t.Errorf("accepted invalid policy: %+v", policy)
		}
	}
}

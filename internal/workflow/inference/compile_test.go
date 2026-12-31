package inference

import (
	"slices"
	"testing"
)

func TestAgentCategoryPools(t *testing.T) {
	steps := Agent[string]()
	execute := steps[2]
	for category, want := range map[string]string{
		"extraction":     "agent-simple",
		"implementation": "agent-standard",
		"debugging":      "agent-complex",
		"custom":         "agent-standard",
		"":               "",
	} {
		if got := execute.CategoryPool(category); got != want {
			t.Errorf("category %q: got %q, want %q", category, got, want)
		}
	}

	execute.CategoryPools["debugging"] = "custom"
	if Agent[string]()[2].CategoryPool("debugging") != "agent-complex" {
		t.Fatal("category pool edits escaped the workflow")
	}

	for _, invalid := range []Step[string]{{Type: Plan}, {Type: Execute, Pool: "fixed"}, {Type: Execute, PoolFrom: "tier"}} {
		invalid.CategoryPools = execute.CategoryPools
		if invalid.Validate() == nil {
			t.Fatalf("accepted conflicting category pools on %+v", invalid)
		}
	}
}

func TestCompile(t *testing.T) {
	steps := Agent[string]()
	steps[0].DependsOn = []string{"research"}
	steps = append(steps,
		Step[string]{Name: "research", Type: Query, Prompt: "input"},
		Step[string]{Name: "critique", Type: Review, DependsOn: []string{"synthesize"}})
	slices.Reverse(steps)
	program, err := Compile("agent", steps, nil)
	if err != nil || len(program.Queries) != 1 || len(program.Stages) != 5 || program.Stages[0].Type != Plan || program.Stages[4].Type != Review {
		t.Fatalf("unexpected program: %+v, %v",
			program,
			err)
	}

	legacy, err := Compile("old", []Step[string]{{Name: "custom", Type: Planner, Prompt: "custom"}}, nil)
	if err != nil || len(legacy.Stages) != 4 || legacy.Stage(Plan).Prompt != "custom" {
		t.Fatalf("legacy planner: %+v, %v",
			legacy,
			err)
	}

	for _, invalid := range [][]Step[string]{
		{{Name: "plan", Type: Plan}},
		{{Name: "run", Type: Execute}},
		{{Name: "unsafe", Type: "shell"}},
		{{Name: "plan", Type: Planner}, {Name: "again", Type: Build, DependsOn: []string{"plan"}}},
		{{Name: "plan", Type: Planner}, {Name: "check", Type: Review, DependsOn: []string{"plan"}, Role: "worker"}},
	} {
		if _, err := Compile("bad", invalid, nil); err == nil {
			t.Fatalf("accepted invalid pipeline: %+v", invalid)
		}
	}
}

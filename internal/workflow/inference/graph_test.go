package inference

import (
	"slices"
	"testing"
)

func TestTaskGraph(t *testing.T) {
	graph := Graph{
		Roles:   []string{"testing"},
		Results: []Task{{ID: "done", Done: true}},
		Blocked: []Task{{ID: "check", Parent: "build", Criteria: "verified"}},
	}
	if _, err := graph.Add(Task{ID: "check"}); err == nil {
		t.Fatal("retry skipped original parent")
	}

	for _, task := range []Task{{ID: "build"}, {ID: "check"}, {ID: "extra", Role: "testing"}} {
		if _, err := graph.Add(task); err != nil {
			t.Fatal(err)
		}
	}

	if ready := graph.Ready(2, map[string]int{"testing": 1}, nil); !slices.Equal(ready, []int{2, 0}) || graph.Active[1].Criteria != "verified" {
		t.Fatalf("priority or retry criteria lost: %+v", graph.Active)
	}

	graph.Active[0].Done, graph.Active[0].Failed = true, true
	var blocked string
	graph.Ready(2, nil, func(index int, parent string) { blocked = parent })
	if blocked != "build" || !graph.Active[1].Failed {
		t.Fatal("missing prerequisite failure")
	}

	_, err := graph.Add(Task{ID: "done"})
	if id, ok := CompletedID(err); !ok || id != "done" {
		t.Fatalf("completed task was not protected: %v", err)
	}
}

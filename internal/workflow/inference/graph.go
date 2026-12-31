package inference

import (
	"cmp"
	"errors"
	"fmt"
	"slices"
	"strings"
)

type Graph struct {
	Round   int
	Roles   []string
	Active  []Task
	Blocked []Task
	Results []Task
}

func (graph Graph) lookup(id string) *Task {
	for _, tasks := range [][]Task{graph.Active, graph.Results} {
		for index := range tasks {
			if tasks[index].ID == id {
				return &tasks[index]
			}
		}
	}

	return nil
}

func (graph Graph) NextID() string {
	for position := len(graph.Active) + 1; ; position++ {
		id := fmt.Sprintf("task-%d-%d",
			graph.Round,
			position)
		if graph.lookup(id) == nil && !slices.ContainsFunc(graph.Blocked, func(task Task) bool { return task.ID == id }) {
			return id
		}
	}
}

func (graph *Graph) Add(task Task) (int, error) {
	if task.ID == "" {
		task.ID = graph.NextID()
	}

	switch {
	case task.Role != "" && !slices.Contains(graph.Roles, task.Role):
		return -1, fmt.Errorf("invalid adaptive task role; use one of %s", strings.Join(graph.Roles, ", "))
	case strings.TrimSpace(task.ID) != task.ID:
		return -1, errors.New("adaptive task id must not have leading or trailing whitespace")
	}

	if prior := graph.lookup(task.ID); prior != nil {
		if prior.Done && !prior.Failed {
			return -1, &completedConflict{id: prior.ID}
		}

		return -1, errors.New("duplicate adaptive task id; each new task in this batch needs a distinct id")
	}

	retry := slices.IndexFunc(graph.Blocked, func(prior Task) bool { return prior.ID == task.ID })
	if retry >= 0 {
		prior := graph.Blocked[retry]
		task.Parent, task.Depends, task.Criteria = prior.Parent, prior.Depends, prior.Criteria
		task.Role = cmp.Or(task.Role, prior.Role)
	}

	if task.Parent != "" && !slices.Contains(task.Depends, task.Parent) {
		task.Depends = append(slices.Clip(task.Depends), task.Parent)
	}

	for index, id := range task.Depends {
		if id == "" || graph.lookup(id) == nil || slices.Contains(task.Depends[:index], id) {
			return -1, errors.New("task dependencies must be distinct earlier task ids")
		}
	}

	graph.Active = append(graph.Active, task)
	return retry, nil
}

func (graph Graph) Ready(limit int, priorities map[string]int, block func(int, string)) []int {
	var waiting []int
tasks:
	for index := range graph.Active {
		task := &graph.Active[index]
		if task.Done || task.Busy {
			continue
		}

		for _, id := range task.Depends {
			prior := graph.lookup(id)
			if prior == nil || prior.Failed {
				task.Failed, task.Done = true, true
				block(index, id)
				continue tasks
			}

			if !prior.Done {
				continue tasks
			}
		}

		waiting = append(waiting, index)
		if len(waiting) == limit && len(priorities) == 0 {
			break
		}
	}

	if len(priorities) > 0 {
		slices.SortStableFunc(waiting, func(left, right int) int {
			return cmp.Compare(priorities[graph.Active[right].Role], priorities[graph.Active[left].Role])
		})
	}

	return waiting[:min(len(waiting), limit)]
}

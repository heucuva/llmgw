package gateway

import (
	"errors"
	"strings"
)

type Promotion struct {
	Promote       string       `json:"promote,omitempty"`
	Skip          bool         `json:"skip,omitempty"`
	DeduplicateBy string       `json:"deduplicate_by,omitempty"`
	Judge         *JudgePolicy `json:"judge,omitempty"`
}

func (action Promotion) validate() error {
	if action.Skip {
		if action.Promote != "" || action.DeduplicateBy != "" || action.Judge != nil {
			return errors.New("skip cannot be combined with a promotion")
		}

		return nil
	}

	if !routeName.MatchString(action.Promote) {
		return errors.New("promote requires a reason name")
	}

	if action.DeduplicateBy != "" && action.DeduplicateBy != "task" && action.DeduplicateBy != "answer" {
		return errors.New("deduplicate_by must be task or answer")
	}

	judge := action.Judge
	if judge == nil {
		return nil
	}

	if strings.TrimSpace(judge.Prompt) == "" || judge.Ordinary == judge.Specialist ||
		!routeName.MatchString(judge.Ordinary) || !routeName.MatchString(judge.Specialist) {
		return errors.New("judge requires a prompt and distinct ordinary and specialist names")
	}

	for _, example := range judge.Examples {
		if strings.TrimSpace(example.Task) == "" || (example.Solver != judge.Ordinary && example.Solver != judge.Specialist) {
			return errors.New("judge examples require a task and one of the configured solvers")
		}
	}

	return nil
}

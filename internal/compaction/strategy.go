package compaction

import (
	"encoding/json"
	"fmt"
	"slices"
)

type Strategy interface {
	Passes() int
	Next(body map[string]json.RawMessage) (Pass, bool)
}

type Pass struct {
	SavedBytes   int
	Stage        string
	RemovedTurns int
	ExcerptRunes int
	StopOnStall  bool
}

func (policy Policy) UsesPreparedHistory() bool {
	return policy.Strategy != Excerpts
}

func (policy Policy) NewStrategy(api string, body map[string]json.RawMessage, localCounter bool) (Strategy, error) {
	switch policy.Strategy {
	case Excerpts:
		return policy.excerpts(api, localCounter), nil
	case Middle, Rolling:
		first := policy.KeepFirstTurns
		if policy.Strategy == Rolling {
			first = 0
		}

		window := parseWindow(api, body, first, policy.KeepLastTurns)
		if window.removable == 0 {
			return nil, fmt.Errorf("%s found no safely removable conversation turns", policy.Strategy)
		}

		return &windowStrategy{window: window, middle: policy.Strategy == Middle, passes: min(policy.InputRecounts, window.removable)}, nil
	case Adaptive:
		window := parseWindow(api, body, policy.KeepFirstTurns, policy.KeepLastTurns)
		history := policy.adaptiveHistory(window)
		if localCounter && policy.LocalOmissionFallback != nil && *policy.LocalOmissionFallback && len(history.window.items) > 0 &&
			slices.Contains(policy.Adaptive.Stages, Checkpoint) && slices.Contains(policy.Methods, AssistantExcerpts) {
			policy.Methods = []string{AssistantExcerpts}
			history.fallback = policy.excerpts(api, true)
		}

		return history, nil
	default:
		return nil, fmt.Errorf("unknown planner.compaction.strategy %q", policy.Strategy)
	}
}

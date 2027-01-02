package compaction

import (
	"cmp"
	"errors"
	"fmt"
	"regexp"
	"slices"
	"strings"
)

type AdaptivePolicy struct {
	Stages            []string `json:"stages,omitzero"`
	TriggerPercent    int      `json:"trigger_percent,omitempty"`
	TargetPercent     int      `json:"target_percent,omitempty"`
	KeepRecentTools   *int     `json:"keep_recent_tools,omitempty"`
	CheckpointRunes   int      `json:"checkpoint_runes,omitempty"`
	CheckpointLabel   string   `json:"checkpoint_label,omitempty"`
	SignalPattern     string   `json:"signal_pattern,omitempty"`
	SimilarityPercent *int     `json:"similarity_percent,omitempty"`
	SimilarityWindow  int      `json:"similarity_window,omitempty"`
	ToolErrorPattern  string   `json:"tool_error_pattern,omitempty"`
}

func (adaptive AdaptivePolicy) withDefaults(label string) AdaptivePolicy {
	if adaptive.Stages == nil {
		adaptive.Stages = adaptiveStages()
	}

	if adaptive.KeepRecentTools == nil {
		adaptive.KeepRecentTools = new(defaultRecentTools)
	}

	if adaptive.SimilarityPercent == nil {
		adaptive.SimilarityPercent = new(defaultSimilarityPercent)
	}

	adaptive.TriggerPercent = cmp.Or(adaptive.TriggerPercent, fullBudgetPercent)
	adaptive.TargetPercent = cmp.Or(adaptive.TargetPercent, adaptive.TriggerPercent)
	adaptive.CheckpointRunes = cmp.Or(adaptive.CheckpointRunes, defaultCheckpointRunes)
	adaptive.SimilarityWindow = cmp.Or(adaptive.SimilarityWindow, defaultSimilarityWindow)
	adaptive.CheckpointLabel = cmp.Or(adaptive.CheckpointLabel, label)
	adaptive.SignalPattern = cmp.Or(adaptive.SignalPattern, defaultSignalPattern)
	adaptive.ToolErrorPattern = cmp.Or(adaptive.ToolErrorPattern, defaultToolErrorPattern)
	return adaptive
}

func (adaptive AdaptivePolicy) validate() error {
	if adaptive.TargetPercent < 1 || adaptive.TargetPercent > adaptive.TriggerPercent || adaptive.TriggerPercent > fullBudgetPercent {
		return errors.New("planner.compaction.adaptive requires 1 <= target_percent <= trigger_percent <= 100")
	}

	if adaptive.KeepRecentTools == nil || *adaptive.KeepRecentTools < 0 || adaptive.CheckpointRunes < 1 {
		return errors.New("planner.compaction.adaptive requires nonnegative keep_recent_tools and positive checkpoint_runes")
	}

	if adaptive.SimilarityPercent == nil || *adaptive.SimilarityPercent < 0 || *adaptive.SimilarityPercent > fullBudgetPercent {
		return errors.New("planner.compaction.adaptive.similarity_percent must be between 0 and 100")
	}

	if adaptive.SimilarityWindow < 1 {
		return errors.New("planner.compaction.adaptive.similarity_window must be positive")
	}

	if strings.TrimSpace(adaptive.CheckpointLabel) == "" {
		return errors.New("planner.compaction.adaptive.checkpoint_label must be nonblank")
	}

	if _, err := regexp.Compile(adaptive.SignalPattern); err != nil {
		return fmt.Errorf("planner.compaction.adaptive.signal_pattern: %w", err)
	}

	if _, err := regexp.Compile(adaptive.ToolErrorPattern); err != nil {
		return fmt.Errorf("planner.compaction.adaptive.tool_error_pattern: %w", err)
	}

	if len(adaptive.Stages) == 0 {
		return errors.New("planner.compaction.adaptive.stages cannot be empty")
	}

	order := adaptiveStages()
	for _, stage := range adaptive.Stages {
		index := slices.Index(order, stage)
		if index < 0 {
			return fmt.Errorf("planner.compaction.adaptive.stages: unknown, repeated or out-of-order stage %q", stage)
		}

		order = order[index+1:]
	}

	return nil
}

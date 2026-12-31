package gateway

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"

	"github.com/heucuva/llmgw/internal/codec"
	"github.com/heucuva/llmgw/internal/compaction"
)

type CompactionPolicy compaction.Policy
type AdaptiveCompaction = compaction.AdaptivePolicy
type SpecialistEscalation = compaction.SpecialistEscalation

func (policy *CompactionPolicy) UnmarshalJSON(data []byte) error {
	var stored struct {
		compaction.Policy
		Specialist json.RawMessage `json:"specialist_escalation"`
		Escalate   *bool           `json:"escalate"`
		Edits      *int            `json:"max_edits"`
		Rounds     *int            `json:"max_edit_rounds"`
	}
	stored.Policy = compaction.Policy(*policy)
	if err := codec.Decode(data, &stored); err != nil {
		return err
	}

	if stored.Specialist != nil {
		if stored.Escalate != nil || stored.Edits != nil || stored.Rounds != nil {
			return errors.New("cannot mix planner.compaction.specialist_escalation with flat escalate, max_edits or max_edit_rounds")
		}

		if err := codec.Decode(stored.Specialist, &stored.SpecialistEscalation); err != nil {
			return fmt.Errorf("planner.compaction.specialist_escalation: %w", err)
		}
	} else {
		if stored.Escalate != nil {
			stored.SpecialistEscalation.Enabled = stored.Escalate
		}

		if stored.Edits != nil {
			stored.SpecialistEscalation.MaxEdits = *stored.Edits
		}

		if stored.Rounds != nil {
			stored.SpecialistEscalation.MaxEditRounds = *stored.Rounds
		}
	}

	*policy = CompactionPolicy(stored.Policy)
	return nil
}

func (policy CompactionPolicy) withDefaults() CompactionPolicy {
	messages := defaultMessages.Planner.Compaction
	return CompactionPolicy(compaction.Policy(policy).WithDefaults(compaction.Defaults{
		Omission:        messages.Omission,
		OverflowMessage: messages.OverflowMessage,
		CheckpointLabel: messages.Adaptive.CheckpointLabel,
		SummaryPrompt:   defaultSummaryPrompt,
		SummaryLabel:    summaryLabel,
		SummaryMarker:   summaryMarker,
		EditProtocol:    defaultEditProtocol,
		SpecialistPool:  exceptionalPool,
	}))
}

func (policy CompactionPolicy) validate() error {
	return compaction.Policy(policy).Validate()
}

func (policy CompactionPolicy) validatePools(groups map[string]bool) error {
	specialist := policy.SpecialistEscalation
	for _, field := range []struct {
		name  string
		pools []string
	}{
		{"pools", specialist.Pools},
		{"allowed_source_pools", specialist.AllowedSourcePools},
		{"denied_source_pools", specialist.DeniedSourcePools},
		{"allowed_destination_pools", specialist.AllowedDestinationPools},
		{"denied_destination_pools", specialist.DeniedDestinationPools},
	} {
		for index, name := range field.pools {
			if !groups[name] || name == classifierPool || slices.Contains(field.pools[:index], name) {
				return fmt.Errorf("planner.compaction.specialist_escalation.%s: unknown, reserved or duplicate pool %q",
					field.name,
					name)
			}
		}
	}

	return nil
}

func permitsPool(name string, allowed, denied []string) bool {
	return (allowed == nil || slices.Contains(allowed, name)) && !slices.Contains(denied, name)
}

func (policy CompactionPolicy) allowsSource(worker Endpoint) bool {
	specialist := policy.SpecialistEscalation
	return *specialist.Enabled && !worker.Exceptional && worker.Pool != classifierPool &&
		permitsPool(worker.Pool, specialist.AllowedSourcePools, specialist.DeniedSourcePools)
}

func (policy CompactionPolicy) compact(messages []planTurn) ([]planTurn, int) {
	result := slices.Clone(messages)
	seen := make(map[string]string)
	saved := 0
	for index, turn := range messages {
		if turn.Role != "tool" && turn.Role != "assistant" || len(turn.ToolCalls) != 0 {
			continue
		}

		original, ok := fileText(turn.Content)
		if !ok {
			continue
		}

		text := compaction.Policy(policy).CompactText(original, turn.Role, turn.ToolCallID, seen)
		if original == text {
			continue
		}

		content := planJSON(text)
		if bytes.TrimSpace(turn.Content)[0] == '[' {
			content = planJSON([]map[string]string{{"type": "text", "text": text}})
		}

		if reduction := len(turn.Content) - len(content); reduction > 0 {
			result[index].Content = content
			saved += reduction
		}
	}

	if int64(saved) < int64(policy.MinSavingsBytes) {
		return nil, 0
	}

	return result, saved
}

func (plan *planState) compactRetry(ctx context.Context, policy CompactionPolicy, messages []planTurn, limit *completionLimitError, activity *requestLog) []planTurn {
	if plan.Compactions >= *policy.Retries {
		return nil
	}

	if progress := taskProgress(ctx); progress != nil {
		progress.report(progressStage{Stage: "compacting", Pool: limit.worker.Pool, Pass: plan.Compactions + 1})
		defer progress.report(progressStage{Stage: "planning"})
	}

	short, saved := policy.compact(messages)
	if short == nil {
		return nil
	}

	plan.Compactions++
	if activity.logger != nil {
		activity.printf("#%d context_compaction endpoint=%q pool=%q round=%d retry=%d saved_bytes=%d methods=%s",
			activity.id,
			limit.worker.Name,
			limit.worker.Pool,
			activity.planRound,
			plan.Compactions,
			saved,
			strings.Join(policy.Methods, ","))
	}

	return short
}

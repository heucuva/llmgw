package gateway

import (
	"bytes"
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"unicode/utf8"

	"github.com/heucuva/llmgw/internal/codec"
	"github.com/heucuva/llmgw/internal/units"
)

const (
	compactJSON       = "json"
	compactDuplicates = "deduplicate"
	compactTools      = "tool_excerpts"
	compactAssistant  = "assistant_excerpts"

	defaultCompactionRetries = 1
	defaultInputRecounts     = 3
	defaultExcerptRunes      = 2048
	defaultInputMinExcerpt   = 32
	defaultMinSavings        = 256
	defaultSummaryInputBytes = 128 * 1024
	defaultSummaryMaxTokens  = 2048
	defaultMaxEdits          = 16
	defaultMaxEditRounds     = 4
)

type SpecialistEscalation struct {
	Enabled                 *bool    `json:"enabled,omitempty"`
	LocalOnly               *bool    `json:"local_only,omitempty"`
	Pools                   []string `json:"pools,omitzero"`
	AllowedSourcePools      []string `json:"allowed_source_pools,omitzero"`
	DeniedSourcePools       []string `json:"denied_source_pools,omitzero"`
	AllowedDestinationPools []string `json:"allowed_destination_pools,omitzero"`
	DeniedDestinationPools  []string `json:"denied_destination_pools,omitzero"`
	MaxEdits                int      `json:"max_edits,omitempty"`
	MaxEditsPerRound        int      `json:"max_edits_per_round,omitempty"`
	MaxEditRounds           int      `json:"max_edit_rounds,omitempty"`
	EditProtocol            string   `json:"edit_protocol,omitempty"`
	SummaryLabel            string   `json:"summary_label,omitempty"`
	SummaryMarker           string   `json:"summary_marker,omitempty"`
}

func (specialist SpecialistEscalation) validatePools(groups map[string]bool) error {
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
				return fmt.Errorf("planner.compaction.specialist_escalation.%s: unknown, reserved or duplicate pool %q", field.name, name)
			}
		}
	}

	return nil
}

func permitsPool(name string, allowed, denied []string) bool {
	return (allowed == nil || slices.Contains(allowed, name)) && !slices.Contains(denied, name)
}

func (specialist SpecialistEscalation) allowsSource(worker Endpoint) bool {
	return *specialist.Enabled && !worker.Exceptional && worker.Pool != classifierPool &&
		permitsPool(worker.Pool, specialist.AllowedSourcePools, specialist.DeniedSourcePools)
}

type CompactionPolicy struct {
	Retries              *int                 `json:"retries,omitempty"`
	OnInputOverflow      *bool                `json:"on_input_overflow,omitempty"`
	InputRecounts        int                  `json:"input_recounts,omitempty"`
	InputMinExcerptRunes int                  `json:"input_min_excerpt_runes,omitempty"`
	SpecialistEscalation SpecialistEscalation `json:"specialist_escalation,omitzero"`
	SummaryInputBytes    units.ByteSize       `json:"summary_input_bytes,omitempty"`
	SummaryMaxTokens     units.Count          `json:"summary_max_tokens,omitempty"`
	SummaryPrompt        string               `json:"summary_prompt,omitempty"`
	Methods              []string             `json:"methods,omitempty"`
	ExcerptRunes         int                  `json:"excerpt_runes,omitempty"`
	MinSavingsBytes      units.ByteSize       `json:"min_savings_bytes,omitempty"`
	Omission             string               `json:"omission,omitempty"`
	OverflowMessage      string               `json:"overflow_message,omitempty"`
}

func (policy *CompactionPolicy) UnmarshalJSON(data []byte) error {
	type plain CompactionPolicy
	var stored struct {
		plain
		Specialist json.RawMessage `json:"specialist_escalation"`
		Escalate   *bool           `json:"escalate"`
		Edits      *int            `json:"max_edits"`
		Rounds     *int            `json:"max_edit_rounds"`
	}
	stored.plain = plain(*policy)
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

	*policy = CompactionPolicy(stored.plain)
	return nil
}

func (policy CompactionPolicy) withDefaults() CompactionPolicy {
	if policy.Retries == nil {
		policy.Retries = new(defaultCompactionRetries)
	}

	if policy.OnInputOverflow == nil {
		policy.OnInputOverflow = new(*policy.Retries > 0)
	}

	specialist := &policy.SpecialistEscalation
	if specialist.Enabled == nil {
		specialist.Enabled = new(false)
	}

	if specialist.LocalOnly == nil {
		specialist.LocalOnly = new(false)
	}

	if specialist.Pools == nil {
		specialist.Pools = []string{exceptionalPool}
	}

	specialist.MaxEdits = cmp.Or(specialist.MaxEdits, defaultMaxEdits)
	specialist.MaxEditsPerRound = cmp.Or(specialist.MaxEditsPerRound, specialist.MaxEdits)
	specialist.MaxEditRounds = cmp.Or(specialist.MaxEditRounds, defaultMaxEditRounds)
	specialist.EditProtocol = cmp.Or(specialist.EditProtocol, defaultEditProtocol)
	specialist.SummaryLabel = cmp.Or(specialist.SummaryLabel, summaryLabel)
	specialist.SummaryMarker = cmp.Or(specialist.SummaryMarker, summaryMarker)
	policy.SummaryInputBytes = cmp.Or(policy.SummaryInputBytes, defaultSummaryInputBytes)
	policy.SummaryMaxTokens = cmp.Or(policy.SummaryMaxTokens, defaultSummaryMaxTokens)
	policy.SummaryPrompt = cmp.Or(policy.SummaryPrompt, defaultSummaryPrompt)

	if len(policy.Methods) == 0 {
		policy.Methods = []string{compactJSON, compactDuplicates, compactTools, compactAssistant}
	}

	policy.InputRecounts = cmp.Or(policy.InputRecounts, defaultInputRecounts)
	policy.ExcerptRunes = cmp.Or(policy.ExcerptRunes, defaultExcerptRunes)
	policy.InputMinExcerptRunes = cmp.Or(policy.InputMinExcerptRunes, min(defaultInputMinExcerpt, policy.ExcerptRunes))
	policy.MinSavingsBytes = cmp.Or(policy.MinSavingsBytes, defaultMinSavings)
	policy.Omission = cmp.Or(policy.Omission, defaultMessages.Planner.Compaction.Omission)
	policy.OverflowMessage = cmp.Or(policy.OverflowMessage, defaultMessages.Planner.Compaction.OverflowMessage)
	return policy
}

func (policy CompactionPolicy) validate() error {
	if policy.InputRecounts < 1 {
		return errors.New("planner.compaction.input_recounts must be positive")
	}

	if policy.InputMinExcerptRunes < 1 || policy.InputMinExcerptRunes > policy.ExcerptRunes {
		return errors.New("planner.compaction.input_min_excerpt_runes must be positive and cannot exceed excerpt_runes")
	}

	specialist := policy.SpecialistEscalation
	if len(specialist.Pools) == 0 {
		return errors.New("planner.compaction.specialist_escalation.pools cannot be empty")
	}

	if specialist.MaxEdits < 1 || specialist.MaxEditsPerRound < 1 || specialist.MaxEditRounds < 1 {
		return errors.New("planner.compaction.specialist_escalation requires positive max_edits, max_edits_per_round and max_edit_rounds")
	}

	if strings.TrimSpace(specialist.EditProtocol) == "" || strings.TrimSpace(specialist.SummaryLabel) == "" || strings.TrimSpace(specialist.SummaryMarker) == "" {
		return errors.New("planner.compaction.specialist_escalation requires nonblank edit_protocol, summary_label and summary_marker")
	}

	if policy.SummaryInputBytes < 1 || policy.SummaryMaxTokens < 1 || strings.TrimSpace(policy.SummaryPrompt) == "" {
		return errors.New("planner.compaction needs positive summary_input_bytes and summary_max_tokens and a nonblank summary_prompt")
	}

	if *policy.Retries < 0 || policy.ExcerptRunes < 1 || policy.MinSavingsBytes < 1 || strings.TrimSpace(policy.Omission) == "" {
		return errors.New("planner.compaction needs nonnegative retries, positive sizes and a nonblank omission marker")
	}

	if strings.TrimSpace(policy.OverflowMessage) == "" {
		return errors.New("planner.compaction.overflow_message must be nonblank")
	}

	for index, method := range policy.Methods {
		switch method {
		case compactJSON, compactDuplicates, compactTools, compactAssistant:
		default:
			return fmt.Errorf("unknown planner.compaction method %q", method)
		}

		if slices.Contains(policy.Methods[:index], method) {
			return fmt.Errorf("duplicate planner.compaction method %q", method)
		}
	}

	return nil
}

func (policy CompactionPolicy) excerpt(text string) string {
	if len(text) <= policy.ExcerptRunes || utf8.RuneCountInString(text) <= policy.ExcerptRunes {
		return text
	}

	head := policy.ExcerptRunes - policy.ExcerptRunes/2
	start, end := 0, len(text)
	for range head {
		_, size := utf8.DecodeRuneInString(text[start:])
		start += size
	}

	for range policy.ExcerptRunes - head {
		_, size := utf8.DecodeLastRuneInString(text[:end])
		end -= size
	}

	return text[:start] + policy.Omission + text[end:]
}

func (policy CompactionPolicy) compactTool(text, callID string, seen map[string]string) string {
	original := text
	for _, method := range policy.Methods {
		switch method {
		case compactJSON:
			var buffer bytes.Buffer
			if json.Compact(&buffer, []byte(text)) == nil {
				text = buffer.String()
			}

		case compactDuplicates:
			if callID == "" {
				continue
			}

			if id := seen[original]; id != "" && id != callID {
				return string(planJSON(map[string]string{"duplicate_of": id}))
			}

			seen[original] = callID

		case compactTools:
			text = policy.excerpt(text)
		}
	}

	return text
}

func (policy CompactionPolicy) compactText(text, role, callID string, seen map[string]string) string {
	if role == "tool" {
		return policy.compactTool(text, callID, seen)
	}

	if role == "assistant" && slices.Contains(policy.Methods, compactAssistant) {
		return policy.excerpt(text)
	}

	return text
}

func (policy CompactionPolicy) compactInput(api string, body map[string]json.RawMessage) (int, int) {
	return policy.rewriteInput(api, body, nil)
}

func (policy CompactionPolicy) rewriteInput(api string, body map[string]json.RawMessage, replace func(string, string) (string, bool)) (int, int) {
	field := "messages"
	if api == ResponsesAPI {
		field = "input"
	}

	var items []json.RawMessage
	if json.Unmarshal(body[field], &items) != nil {
		return 0, 0
	}

	seen := make(map[string]string)
	saved, longest := 0, 0
	for index, raw := range items {
		var item map[string]json.RawMessage
		if json.Unmarshal(raw, &item) != nil {
			continue
		}

		var role, callID string
		key := "content"
		switch {
		case api == ResponsesAPI && string(item["type"]) == `"function_call_output"`:
			key, role = "output", "tool"
			if json.Unmarshal(item["call_id"], &callID) != nil || callID == "" {
				continue
			}

		case api == ChatAPI && string(item["role"]) == `"tool"`:
			role = "tool"
			if json.Unmarshal(item["tool_call_id"], &callID) != nil || callID == "" {
				continue
			}

		case string(item["role"]) == `"assistant"` && (item["type"] == nil || string(item["type"]) == `"message"`) &&
			!hasToolEntries(item["tool_calls"]) && item["function_call"] == nil:
			role = "assistant"
		default:
			continue
		}

		content := item[key]
		excerpt := role == "tool" && slices.Contains(policy.Methods, compactTools) ||
			role == "assistant" && slices.Contains(policy.Methods, compactAssistant)
		if replace != nil && !excerpt {
			continue
		}

		replaced := false
		short := compactContent(content, callID, func(text, id string) string {
			if excerpt && replace != nil {
				if replacement, ok := replace(role, text); ok {
					replaced = true
					return replacement
				}
			}

			if excerpt && longest < policy.ExcerptRunes && len(text) > longest {
				longest = min(policy.ExcerptRunes, max(longest, utf8.RuneCountInString(text)))
			}

			return policy.compactText(text, role, id, seen)
		})
		if short == nil || !replaced && len(short) >= len(content) {
			continue
		}

		saved += len(content) - len(short)
		item[key] = short
		items[index] = planJSON(item)
	}

	if int64(saved) < int64(policy.MinSavingsBytes) {
		return 0, longest
	}

	short := planJSON(items)
	saved = len(body[field]) - len(short)
	if int64(saved) < int64(policy.MinSavingsBytes) {
		return 0, longest
	}

	body[field] = short
	return saved, longest
}

func compactContent(content json.RawMessage, callID string, compact func(string, string) string) json.RawMessage {
	if len(content) == 0 {
		return nil
	}

	if content[0] != '[' {
		original, ok := fileText(content)
		if !ok {
			return nil
		}

		if text := compact(original, callID); text != original {
			return planJSON(text)
		}

		return nil
	}

	var parts []map[string]json.RawMessage
	if json.Unmarshal(content, &parts) != nil {
		return nil
	}

	if len(parts) != 1 {
		callID = ""
	}

	changed := false
	for _, part := range parts {
		switch string(part["type"]) {
		case `"text"`, `"input_text"`, `"output_text"`:
		default:
			continue
		}

		original, ok := fileText(part["text"])
		if !ok || hasToolEntries(part["annotations"]) || hasToolEntries(part["logprobs"]) {
			continue
		}

		if text := compact(original, callID); text != original {
			part["text"] = planJSON(text)
			changed = true
		}
	}

	if !changed {
		return nil
	}

	return planJSON(parts)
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

		text := policy.compactText(original, turn.Role, turn.ToolCallID, seen)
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

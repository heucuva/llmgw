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
	defaultInputMinExcerpt   = 128
	defaultMinSavings        = 256
	defaultOmission          = "\n[... omitted by context compaction ...]\n"
)

type CompactionPolicy struct {
	Retries              *int           `json:"retries,omitempty"`
	OnInputOverflow      *bool          `json:"on_input_overflow,omitempty"`
	InputRecounts        int            `json:"input_recounts,omitempty"`
	InputMinExcerptRunes int            `json:"input_min_excerpt_runes,omitempty"`
	Methods              []string       `json:"methods,omitempty"`
	ExcerptRunes         int            `json:"excerpt_runes,omitempty"`
	MinSavingsBytes      units.ByteSize `json:"min_savings_bytes,omitempty"`
	Omission             string         `json:"omission,omitempty"`
}

func (policy CompactionPolicy) withDefaults() CompactionPolicy {
	if policy.Retries == nil {
		policy.Retries = new(defaultCompactionRetries)
	}

	if policy.OnInputOverflow == nil {
		policy.OnInputOverflow = new(*policy.Retries > 0)
	}

	if len(policy.Methods) == 0 {
		policy.Methods = []string{compactJSON, compactDuplicates, compactTools, compactAssistant}
	}

	policy.InputRecounts = cmp.Or(policy.InputRecounts, defaultInputRecounts)
	policy.ExcerptRunes = cmp.Or(policy.ExcerptRunes, defaultExcerptRunes)
	policy.InputMinExcerptRunes = cmp.Or(policy.InputMinExcerptRunes, min(defaultInputMinExcerpt, policy.ExcerptRunes))
	policy.MinSavingsBytes = cmp.Or(policy.MinSavingsBytes, defaultMinSavings)
	policy.Omission = cmp.Or(policy.Omission, defaultOmission)
	return policy
}

func (policy CompactionPolicy) validate() error {
	if policy.InputRecounts < 1 {
		return errors.New("planner.compaction.input_recounts must be positive")
	}

	if policy.InputMinExcerptRunes < 1 || policy.InputMinExcerptRunes > policy.ExcerptRunes {
		return errors.New("planner.compaction.input_min_excerpt_runes must be positive and cannot exceed excerpt_runes")
	}

	if *policy.Retries < 0 || policy.ExcerptRunes < 1 || policy.MinSavingsBytes < 1 || strings.TrimSpace(policy.Omission) == "" {
		return errors.New("planner.compaction needs nonnegative retries, positive sizes and a nonblank omission marker")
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
		short := compactContent(content, callID, func(text, id string) string {
			if excerpt && longest < policy.ExcerptRunes && len(text) > longest {
				longest = min(policy.ExcerptRunes, max(longest, utf8.RuneCountInString(text)))
			}

			return policy.compactText(text, role, id, seen)
		})
		if short == nil || len(short) >= len(content) {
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

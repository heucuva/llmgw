package gateway

import (
	"bytes"
	"cmp"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"unicode/utf8"

	"github.com/heucuva/go-llmgw/internal/units"
)

const (
	compactJSON       = "json"
	compactDuplicates = "deduplicate"
	compactTools      = "tool_excerpts"
	compactAssistant  = "assistant_excerpts"

	defaultCompactionRetries = 1
	defaultExcerptRunes      = 2048
	defaultMinSavings        = 256
	defaultOmission          = "\n[... omitted by context compaction ...]\n"
)

type CompactionPolicy struct {
	Retries         *int           `json:"retries,omitempty"`
	Methods         []string       `json:"methods,omitempty"`
	ExcerptRunes    int            `json:"excerpt_runes,omitempty"`
	MinSavingsBytes units.ByteSize `json:"min_savings_bytes,omitempty"`
	Omission        string         `json:"omission,omitempty"`
}

func (policy CompactionPolicy) withDefaults() CompactionPolicy {
	if policy.Retries == nil {
		policy.Retries = new(defaultCompactionRetries)
	}

	if len(policy.Methods) == 0 {
		policy.Methods = []string{compactJSON, compactDuplicates, compactTools, compactAssistant}
	}

	policy.ExcerptRunes = cmp.Or(policy.ExcerptRunes, defaultExcerptRunes)
	policy.MinSavingsBytes = cmp.Or(policy.MinSavingsBytes, defaultMinSavings)
	policy.Omission = cmp.Or(policy.Omission, defaultOmission)
	return policy
}

func (policy CompactionPolicy) validate() error {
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

		text := original
		if turn.Role == "tool" {
			text = policy.compactTool(original, turn.ToolCallID, seen)
		} else if slices.Contains(policy.Methods, compactAssistant) {
			text = policy.excerpt(original)
		}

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

func (plan *planState) compactRetry(policy CompactionPolicy, messages []planTurn, limit *completionLimitError, activity *requestLog) []planTurn {
	if plan.Compactions >= *policy.Retries {
		return nil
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

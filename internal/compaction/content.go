package compaction

import (
	"encoding/json"
	"slices"
	"strings"
	"unicode/utf8"

	"github.com/heucuva/llmgw/internal/openai"
)

func encode(value any) json.RawMessage {
	data, _ := json.Marshal(value)
	return data
}

func plainText(content json.RawMessage) (string, bool) {
	var text string
	if json.Unmarshal(content, &text) != nil {
		return "", false
	}

	return text, strings.TrimSpace(text) != "" && !strings.ContainsRune(text, '\x00')
}

func hasEntries(raw json.RawMessage) bool {
	var entries []struct{}
	return len(raw) > 0 && json.Unmarshal(raw, &entries) == nil && len(entries) > 0
}

func (policy Policy) RewriteInput(api string, body map[string]json.RawMessage, replace func(string, string) (string, bool)) (int, int) {
	field := historyField(api)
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
		case api == openai.ResponsesAPI && string(item["type"]) == `"function_call_output"`:
			key, role = "output", "tool"
			if json.Unmarshal(item["call_id"], &callID) != nil || callID == "" {
				continue
			}

		case api == openai.ChatAPI && string(item["role"]) == `"tool"`:
			role = "tool"
			if json.Unmarshal(item["tool_call_id"], &callID) != nil || callID == "" {
				continue
			}

		case string(item["role"]) == `"assistant"` && (item["type"] == nil || string(item["type"]) == `"message"`) &&
			!hasEntries(item["tool_calls"]) && item["function_call"] == nil:
			role = "assistant"
		default:
			continue
		}

		content := item[key]
		if policy.Strategy == Adaptive && replace == nil {
			if role != "assistant" {
				continue
			}

			if _, ok := historyText(content); !ok {
				continue
			}
		}

		excerpt := role == "tool" && slices.Contains(policy.Methods, ToolExcerpts) ||
			role == "assistant" && slices.Contains(policy.Methods, AssistantExcerpts)
		if replace != nil && !excerpt {
			continue
		}

		replaced := false
		short := compactContent(content, callID, func(text, id string) string {
			if replace != nil {
				if replacement, ok := replace(role, text); ok {
					replaced = true
					return replacement
				}
			}

			if excerpt && longest < policy.ExcerptRunes && len(text) > longest {
				longest = min(policy.ExcerptRunes, max(longest, utf8.RuneCountInString(text)))
			}

			return policy.CompactText(text, role, id, seen)
		})
		if short == nil || !replaced && len(short) >= len(content) {
			continue
		}

		saved += len(content) - len(short)
		item[key] = short
		items[index] = encode(item)
	}

	if int64(saved) < int64(policy.MinSavingsBytes) {
		return 0, longest
	}

	short := encode(items)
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
		original, ok := plainText(content)
		if !ok {
			return nil
		}

		if text := compact(original, callID); text != original {
			return encode(text)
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

		original, ok := plainText(part["text"])
		if !ok || hasEntries(part["annotations"]) || hasEntries(part["logprobs"]) {
			continue
		}

		if text := compact(original, callID); text != original {
			part["text"] = encode(text)
			changed = true
		}
	}

	if !changed {
		return nil
	}

	return encode(parts)
}

func historyText(content json.RawMessage) (string, bool) {
	if len(content) == 0 || content[0] != '[' {
		return plainText(content)
	}

	var parts []struct {
		Type, Text            string
		Annotations, Logprobs json.RawMessage
	}
	if json.Unmarshal(content, &parts) != nil || len(parts) == 0 {
		return "", false
	}

	var text strings.Builder
	for _, part := range parts {
		if part.Type != "text" && part.Type != "input_text" && part.Type != "output_text" || hasEntries(part.Annotations) || hasEntries(part.Logprobs) {
			return "", false
		}

		if text.Len() > 0 {
			text.WriteByte('\n')
		}

		text.WriteString(part.Text)
	}

	return text.String(), text.Len() > 0
}

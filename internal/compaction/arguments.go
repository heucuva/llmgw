package compaction

import (
	"encoding/json"
	jsonv2 "encoding/json/v2"
	"slices"
	"strings"
	"unicode/utf8"

	"github.com/heucuva/llmgw/internal/openai"
)

// parseWindow requires all calls to have matching results before crossing
// a user boundary. Never project the active turn, or nonstandard call shapes.
func (policy Policy) CompactArguments(api string, body map[string]json.RawMessage) bool {
	if !slices.Contains(policy.Methods, ToolArguments) {
		return false
	}

	window := parseWindow(api, body, 0, max(1, policy.KeepLastTurns))
	if window.removable == 0 {
		return false
	}

	type function struct {
		Name      string `json:"name"`
		Arguments string `json:"arguments"`
	}
	shorten := func(fn *function) bool {
		if fn.Name == "" || strings.HasPrefix(fn.Name, "llmgw_") || utf8.RuneCountInString(fn.Arguments) <= policy.ExcerptRunes {
			return false
		}

		var obj map[string]json.RawMessage
		if jsonv2.Unmarshal([]byte(fn.Arguments), &obj) != nil || obj == nil {
			return false
		}

		marker := string(encode(map[string]int{"llmgw_omitted_argument_bytes": len(fn.Arguments)}))
		if len(marker) >= len(fn.Arguments) {
			return false
		}

		fn.Arguments = marker
		return true
	}

	changed := false
	for i, raw := range window.items {
		if window.turns[i] == 0 || window.turns[i] > window.removable {
			continue
		}

		var item map[string]json.RawMessage
		if json.Unmarshal(raw, &item) != nil || string(item["type"]) == `"reasoning"` {
			return false
		}

		if api == openai.ResponsesAPI && string(item["type"]) == `"function_call"` {
			var call struct {
				function
				Type   string `json:"type"`
				CallID string `json:"call_id"`
				Status string `json:"status,omitempty"`
			}
			if jsonv2.Unmarshal(raw, &call, jsonv2.RejectUnknownMembers(true)) != nil ||
				call.Status != "" && call.Status != "completed" || !shorten(&call.function) {
				continue
			}

			item["arguments"] = encode(call.Arguments)
		} else if api == openai.ChatAPI && string(item["role"]) == `"assistant"` && item["tool_calls"] != nil {
			var turn struct {
				Role    string          `json:"role"`
				Content json.RawMessage `json:"content,omitempty"`
				Calls   []struct {
					ID       string   `json:"id"`
					Type     string   `json:"type"`
					Function function `json:"function"`
				} `json:"tool_calls"`
			}
			if jsonv2.Unmarshal(raw, &turn, jsonv2.RejectUnknownMembers(true)) != nil {
				continue
			}

			replaced := false
			for j := range turn.Calls {
				if turn.Calls[j].Type == "function" && shorten(&turn.Calls[j].Function) {
					replaced = true
				}
			}

			if !replaced {
				continue
			}

			item["tool_calls"] = encode(turn.Calls)
		} else {
			continue
		}

		window.items[i] = encode(item)
		changed = true
	}

	if !changed {
		return false
	}

	short := encode(window.items)
	if int64(len(body[window.field])-len(short)) < int64(policy.MinSavingsBytes) {
		return false
	}

	body[window.field] = short
	return true
}

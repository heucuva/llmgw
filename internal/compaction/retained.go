package compaction

import (
	"encoding/json"
	"fmt"
)

func RetainedBytes(api string, body map[string]json.RawMessage) string {
	var items []json.RawMessage
	if json.Unmarshal(body[historyField(api)], &items) != nil {
		return ""
	}

	var instructions, users, replies, calls, results, other int
	for _, raw := range items {
		var item struct {
			Role, Type string
			ToolCalls  json.RawMessage `json:"tool_calls"`
		}
		if json.Unmarshal(raw, &item) != nil {
			other += len(raw)
			continue
		}

		switch {
		case item.Role == "system" || item.Role == "developer":
			instructions += len(raw)
		case item.Role == "user":
			users += len(raw)
		case item.Role == "tool" || item.Type == "function_call_output":
			results += len(raw)
		case item.Type == "function_call":
			calls += len(raw)
		case item.Role == "assistant":
			calls += len(item.ToolCalls)
			replies += len(raw) - len(item.ToolCalls)
		default:
			other += len(raw)
		}
	}

	return fmt.Sprintf("retained_bytes(instructions=%d user=%d assistant=%d tool_calls=%d tool_results=%d tools=%d other=%d)",
		instructions+len(body["instructions"]),
		users,
		replies,
		calls,
		results,
		len(body["tools"]),
		other)
}

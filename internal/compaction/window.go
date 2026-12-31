package compaction

import (
	"encoding/json"

	"github.com/heucuva/llmgw/internal/openai"
)

type windowStrategy struct {
	window historyWindow
	middle bool
	pass   int
	passes int
}

func (strategy *windowStrategy) Passes() int {
	return strategy.passes
}

func (strategy *windowStrategy) Next(body map[string]json.RawMessage) (Pass, bool) {
	if strategy.pass >= strategy.passes {
		return Pass{}, false
	}

	strategy.pass++
	remove := dropCount(strategy.window.removable, strategy.pass, strategy.passes)
	saved := strategy.window.shorten(body, strategy.middle, remove)
	return Pass{SavedBytes: saved, RemovedTurns: remove}, true
}

type historyWindow struct {
	field     string
	items     []json.RawMessage
	turns     []int
	first     int
	removable int
}

func historyField(api string) string {
	if api == openai.ResponsesAPI {
		return "input"
	}

	return "messages"
}

func parseWindow(api string, body map[string]json.RawMessage, first, last int) historyWindow {
	window := historyWindow{field: historyField(api)}
	if json.Unmarshal(body[window.field], &window.items) != nil {
		return historyWindow{}
	}

	window.turns = make([]int, len(window.items))
	pending := make(map[string]bool)
	turn := 0
	for index, raw := range window.items {
		var item struct {
			Role, Type string
			CallID     string                `json:"call_id"`
			ToolCallID string                `json:"tool_call_id"`
			ToolCalls  []struct{ ID string } `json:"tool_calls"`
			Function   json.RawMessage       `json:"function_call"`
		}
		if json.Unmarshal(raw, &item) != nil || item.Function != nil {
			return historyWindow{}
		}

		switch {
		case item.Role == "system" || item.Role == "developer":
			continue
		case api == openai.ResponsesAPI && item.Type == "function_call":
			if item.CallID == "" || pending[item.CallID] {
				return historyWindow{}
			}

			pending[item.CallID] = true
		case api == openai.ResponsesAPI && item.Type == "function_call_output":
			if !pending[item.CallID] {
				return historyWindow{}
			}

			delete(pending, item.CallID)
		case api == openai.ResponsesAPI && item.Type == "reasoning":
		case item.Type != "" && item.Type != "message":
			return historyWindow{}
		case item.Role == "user":
			if len(pending) != 0 {
				return historyWindow{}
			}

			turn++
		case item.Role == "assistant":
			for _, call := range item.ToolCalls {
				if call.ID == "" || pending[call.ID] {
					return historyWindow{}
				}

				pending[call.ID] = true
			}
		case api == openai.ChatAPI && item.Role == "tool":
			if !pending[item.ToolCallID] {
				return historyWindow{}
			}

			delete(pending, item.ToolCallID)
		default:
			return historyWindow{}
		}

		window.turns[index] = turn
	}

	window.first = min(turn, first)
	window.removable = max(0, turn-window.first-last)
	return window
}

func dropCount(removable, pass, passes int) int {
	if pass == passes {
		return removable
	}

	return 1 + int(int64(pass-1)*int64(removable-1)/int64(passes-1))
}

func (window historyWindow) shorten(body map[string]json.RawMessage, middle bool, remove int) int {
	left := window.first
	if middle {
		left += (window.removable - remove) / 2
	}

	kept := make([]json.RawMessage, 0, len(window.items)-remove)
	for index, turn := range window.turns {
		if turn <= left || turn > left+remove {
			kept = append(kept, window.items[index])
		}
	}

	return window.replace(body, kept)
}

func (window historyWindow) replace(body map[string]json.RawMessage, items []json.RawMessage) int {
	short, err := json.Marshal(items)
	if err != nil {
		return 0
	}

	saved := len(body[window.field]) - len(short)
	body[window.field] = short
	return saved
}

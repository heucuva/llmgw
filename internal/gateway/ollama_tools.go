package gateway

import (
	"crypto/rand"
	"encoding/json"
	jsonv2 "encoding/json/v2"

	"github.com/heucuva/llmgw/internal/codec"
)

type ollamaMessage struct {
	Role     string           `json:"role"`
	Content  string           `json:"content"`
	Calls    []map[string]any `json:"tool_calls,omitempty"`
	ToolName string           `json:"tool_name,omitempty"`
	CallID   string           `json:"tool_call_id,omitempty"`
}

func (generation *ollamaGeneration) messages(body map[string]json.RawMessage) ([]ollamaMessage, bool) {
	enabled := !generation.worker.DisableChatTools
	if enabled {
		if raw := body["tools"]; raw != nil {
			if codec.Decode(raw, &generation.tools) != nil {
				return nil, false
			}

			seen := make(map[string]bool)
			for i := range generation.tools {
				tool := &generation.tools[i]
				name := tool.Function.Name
				if tool.Type != "function" || name == "" || seen[name] {
					return nil, false
				}

				seen[name] = true
				tool.Function.Strict = nil
			}
		}

		switch string(body["tool_choice"]) {
		case "", "null", `"auto"`:
		case `"none"`:
			generation.tools = nil
		default:
			return nil, false
		}

		switch string(body["parallel_tool_calls"]) {
		case "", "true":
		case "false":
			generation.serial = true
		default:
			return nil, false
		}

		delete(body, "tool_choice")
		delete(body, "tools")
		delete(body, "parallel_tool_calls")
	}

	var turns []planTurn
	if codec.Decode(body["messages"], &turns) != nil || len(turns) == 0 {
		return nil, false
	}

	pending := make(map[string]string)
	var result []ollamaMessage
	var text []planTurn
	for _, turn := range turns {
		msg := ollamaMessage{Role: turn.Role}
		if turn.Role != "tool" && (len(pending) != 0 || turn.ToolCallID != "" || turn.ToolError) {
			return nil, false
		}

		if len(turn.ToolCalls) != 0 {
			if !enabled || turn.Role != "assistant" || !validCallBatch(turn.ToolCalls, "tool_calls") {
				return nil, false
			}

			for i, call := range turn.ToolCalls {
				pending[call.ID] = call.Function.Name
				fn := map[string]any{"index": i, "name": call.Function.Name, "arguments": json.RawMessage(call.Function.Arguments)}
				msg.Calls = append(msg.Calls, map[string]any{"id": call.ID, "function": fn})
			}
		}

		switch turn.Role {
		case "tool":
			msg.CallID, msg.ToolName = turn.ToolCallID, pending[turn.ToolCallID]
			if msg.ToolName == "" {
				return nil, false
			}
			delete(pending, turn.ToolCallID)
		case "system", "user", "assistant":
			if len(turn.ToolCalls) == 0 {
				text = append(text, turn)
			}
		default:
			return nil, false
		}

		if len(turn.ToolCalls) == 0 || turn.Content != nil && string(turn.Content) != "null" {
			if string(turn.Content) == "null" || json.Unmarshal(turn.Content, &msg.Content) != nil {
				return nil, false
			}
		}

		result = append(result, msg)
	}

	// Reuse the text adapter's option checks on the remaining plain turns.
	body["messages"] = planJSON(text)
	return result, len(pending) == 0
}

type ollamaBatch struct {
	calls []functionCall
}

// Native NDJSON carries complete argument objects, potentially spread
// across multiple call events. Never release one before the terminal event.
func (batch *ollamaBatch) add(raw []json.RawMessage) bool {
	for _, item := range raw {
		var native struct {
			ID       string `json:"id"`
			Function struct {
				Index     *int            `json:"index"`
				Name      string          `json:"name"`
				Arguments json.RawMessage `json:"arguments"`
			} `json:"function"`
		}
		if jsonv2.Unmarshal(item, &native) != nil || native.Function.Name == "" || !objectArguments(string(native.Function.Arguments)) ||
			native.Function.Index != nil && *native.Function.Index != len(batch.calls) {
			return false
		}

		call := functionCall{Type: "function", ID: native.ID}
		if call.ID == "" {
			call.ID = "call_" + rand.Text()
		}

		call.Function.Name, call.Function.Arguments = native.Function.Name, string(native.Function.Arguments)
		batch.calls = append(batch.calls, call)
	}

	return true
}

func (generation *ollamaGeneration) finishBatch(batch ollamaBatch, reply *messagesReply) bool {
	if len(batch.calls) == 0 {
		return reply.Stop != ""
	}

	if reply.Stop != "end_turn" || generation.serial && len(batch.calls) > 1 || !validCallBatch(batch.calls, "tool_calls") {
		return false
	}

	offered := planState{Tools: generation.tools}
	for _, call := range batch.calls {
		if !offered.accepts(call) {
			return false
		}

		reply.Content = append(reply.Content, messageBlock{
			Type: "tool_use", ID: call.ID, Name: call.Function.Name, Input: json.RawMessage(call.Function.Arguments),
		})
	}

	reply.Stop = "tool_use"
	return true
}

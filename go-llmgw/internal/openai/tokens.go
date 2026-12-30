package openai

import (
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"strings"

	"github.com/heucuva/go-llmgw/internal/codec"
)

const (
	ChatAPI            = "chat/completions"
	ResponsesAPI       = "responses"
	CountAPI           = ResponsesAPI + "/input_tokens"
	DefaultChatReserve = 1024
	DefaultItemReserve = 8
)

func CountPayload(api string, body map[string]json.RawMessage) (map[string]json.RawMessage, int, error) {
	return CountWithReserve(api, body, nil, nil)
}

func CountWithReserve(api string, body map[string]json.RawMessage, base, perItem *int) (map[string]json.RawMessage, int, error) {
	if api == ResponsesAPI {
		payload := make(map[string]json.RawMessage)
		for key, value := range body {
			switch key {
			case "model", "input", "instructions", "reasoning", "text", "tools", "tool_choice", "parallel_tool_calls", "personality", "access_programs", "truncation":
				payload[key] = value
			case "max_output_tokens", "stream", "stream_options", "store", "metadata", "temperature", "top_p", "user", "safety_identifier", "include":
			default:
				return nil, 0, fmt.Errorf("unsupported field %q for budgeted Responses", key)
			}
		}

		return payload, 0, nil
	}

	return chatInputPayload(body, nil, base, perItem)
}

func ChatInputPayload(body map[string]json.RawMessage, replay map[int][]json.RawMessage) (map[string]json.RawMessage, int, error) {
	return chatInputPayload(body, replay, nil, nil)
}

func chatInputPayload(body map[string]json.RawMessage, replay map[int][]json.RawMessage, base, perItem *int) (map[string]json.RawMessage, int, error) {
	payload := make(map[string]json.RawMessage)
	var items int
	for key, value := range body {
		switch key {
		case "model", "parallel_tool_calls":
			payload[key] = value
		case "messages":
			input, err := chatInput(value, replay)
			if err != nil {
				return nil, 0, err
			}

			payload["input"], _ = json.Marshal(input)
			items += len(input)
		case "reasoning_effort":
			payload["reasoning"], _ = json.Marshal(map[string]json.RawMessage{"effort": value})
		case "tools":
			tools, err := chatTools(value)
			if err != nil {
				return nil, 0, err
			}

			payload[key], _ = json.Marshal(tools)
			items += len(tools)
		case "tool_choice":
			choice, err := chatToolChoice(value)
			if err != nil {
				return nil, 0, err
			}

			payload[key] = choice
		case "n":
			if string(value) != "1" {
				return nil, 0, errors.New("budgeted Chat requires a single completion")
			}
		case "max_completion_tokens", "stream", "stream_options", "store", "metadata", "temperature", "top_p", "user", "safety_identifier":
		default:
			return nil, 0, fmt.Errorf("unsupported field %q for budgeted Chat", key)
		}
	}

	if payload["input"] == nil {
		return nil, 0, errors.New("budgeted Chat requires messages")
	}

	reserve, extra := DefaultChatReserve, DefaultItemReserve
	if base != nil {
		reserve = *base
	}

	if perItem != nil {
		extra = *perItem
	}

	if reserve < 0 || extra < 0 || (items > 0 && extra > (math.MaxInt-reserve)/items) {
		return nil, 0, errors.New("invalid chat token reserve")
	}

	return payload, reserve + extra*items, nil
}

type ChatMessage struct {
	Role       string          `json:"role"`
	Content    json.RawMessage `json:"content"`
	ToolCallID string          `json:"tool_call_id"`
	ToolCalls  []struct {
		ID       string `json:"id"`
		Type     string `json:"type"`
		Function struct {
			Name      string  `json:"name"`
			Arguments *string `json:"arguments"`
		} `json:"function"`
	} `json:"tool_calls"`
}

func chatInput(raw json.RawMessage, replay map[int][]json.RawMessage) ([]any, error) {
	var messages []ChatMessage
	if err := codec.Decode(raw, &messages); err != nil || len(messages) == 0 {
		return nil, errors.New("unsupported messages for budgeted Chat")
	}

	input := make([]any, 0, len(messages))
	for index, message := range messages {
		if items := replay[index]; len(items) > 0 && message.Role == "assistant" && len(message.ToolCalls) > 0 {
			for _, item := range items {
				input = append(input, item)
			}

			continue
		}

		if (message.Role == "tool") != (message.ToolCallID != "") || (message.Role != "assistant" && len(message.ToolCalls) > 0) {
			return nil, errors.New("invalid tool history for budgeted Chat")
		}

		if len(message.Content) > 0 && string(message.Content) != "null" {
			content, err := chatContent(message.Content, message.Role == "user")
			if err != nil {
				return nil, err
			}

			switch message.Role {
			case "system", "developer", "user", "assistant":
				input = append(input, map[string]any{"role": message.Role, "content": content})
			case "tool":
				input = append(input, map[string]any{"type": "function_call_output", "call_id": message.ToolCallID, "output": content})
			default:
				return nil, errors.New("unsupported message role for budgeted Chat")
			}
		} else if len(message.ToolCalls) == 0 {
			return nil, errors.New("missing message content for budgeted Chat")
		}

		for _, call := range message.ToolCalls {
			if call.Type != "function" || call.ID == "" || call.Function.Name == "" || call.Function.Arguments == nil {
				return nil, errors.New("invalid function call for budgeted Chat")
			}

			input = append(input, map[string]any{
				"type":      "function_call",
				"call_id":   call.ID,
				"name":      call.Function.Name,
				"arguments": *call.Function.Arguments,
			})
		}
	}

	return input, nil
}

func chatContent(raw json.RawMessage, allowImages bool) (any, error) {
	if raw[0] == '"' {
		return raw, nil
	}

	var parts []struct {
		Type  string  `json:"type"`
		Text  *string `json:"text"`
		Image *struct {
			URL    string `json:"url"`
			Detail string `json:"detail"`
		} `json:"image_url"`
	}

	if err := codec.Decode(raw, &parts); err != nil || len(parts) == 0 {
		return nil, errors.New("unsupported message content for budgeted Chat")
	}

	content := make([]map[string]string, 0, len(parts))
	for _, part := range parts {
		switch {
		case part.Type == "text" && part.Text != nil && part.Image == nil:
			content = append(content, map[string]string{"type": "input_text", "text": *part.Text})
		case allowImages && part.Type == "image_url" && part.Text == nil && part.Image != nil && strings.TrimSpace(part.Image.URL) != "":
			detail := part.Image.Detail
			switch detail {
			case "":
				detail = "auto"
			case "auto", "low", "high", "original":
			default:
				return nil, errors.New("invalid image detail for budgeted Chat")
			}

			content = append(content, map[string]string{"type": "input_image", "image_url": part.Image.URL, "detail": detail})
		default:
			return nil, errors.New("budgeted Chat supports only text and user images")
		}
	}

	return content, nil
}

func chatTools(raw json.RawMessage) ([]map[string]any, error) {
	var tools []struct {
		Type     string `json:"type"`
		Function struct {
			Name        string                     `json:"name"`
			Description string                     `json:"description"`
			Parameters  map[string]json.RawMessage `json:"parameters"`
			Strict      bool                       `json:"strict"`
		} `json:"function"`
	}

	if err := codec.Decode(raw, &tools); err != nil || tools == nil {
		return nil, errors.New("invalid tools for budgeted Chat")
	}

	definitions := make([]map[string]any, 0, len(tools))
	for _, tool := range tools {
		if tool.Type != "function" || tool.Function.Name == "" {
			return nil, errors.New("budgeted Chat requires named function tools")
		}

		definitions = append(definitions, map[string]any{
			"type":        tool.Type,
			"name":        tool.Function.Name,
			"description": tool.Function.Description,
			"parameters":  tool.Function.Parameters,
			"strict":      tool.Function.Strict,
		})
	}

	return definitions, nil
}

func chatToolChoice(raw json.RawMessage) (json.RawMessage, error) {
	switch string(raw) {
	case `"auto"`, `"required"`, `"none"`:
		return raw, nil
	}

	var choice struct {
		Type     string `json:"type"`
		Function struct {
			Name string `json:"name"`
		} `json:"function"`
	}

	if codec.Decode(raw, &choice) != nil || choice.Type != "function" || choice.Function.Name == "" {
		return nil, errors.New("unsupported tool choice for budgeted Chat")
	}

	return json.Marshal(map[string]string{"type": choice.Type, "name": choice.Function.Name})
}

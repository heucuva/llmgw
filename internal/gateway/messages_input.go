package gateway

import (
	"bytes"
	"encoding/json"
	"strings"
)

type messagesInput struct {
	Cache    *requestCache `json:"cache_control"`
	Metadata *struct {
		UserID string `json:"user_id"`
	} `json:"metadata"`
	Thinking *struct {
		Type    string `json:"type"`
		Budget  int    `json:"budget_tokens"`
		Display string `json:"display"`
	} `json:"thinking"`
	Model       string          `json:"model"`
	Max         int             `json:"max_tokens"`
	Stream      bool            `json:"stream"`
	Temperature *float64        `json:"temperature"`
	TopP        *float64        `json:"top_p"`
	Stop        []string        `json:"stop_sequences"`
	System      json.RawMessage `json:"system"`
	Messages    []struct {
		Role    string          `json:"role"`
		Content json.RawMessage `json:"content"`
	} `json:"messages"`
	Tools []struct {
		Cache       *requestCache   `json:"cache_control"`
		Name        string          `json:"name"`
		Description string          `json:"description"`
		Schema      json.RawMessage `json:"input_schema"`
		Strict      *bool           `json:"strict"`
	} `json:"tools"`
	Choice *struct {
		Type    string `json:"type"`
		Name    string `json:"name"`
		Disable bool   `json:"disable_parallel_tool_use"`
	} `json:"tool_choice"`
	Output *struct {
		Effort string `json:"effort"`
		Format *struct {
			Type   string          `json:"type"`
			Schema json.RawMessage `json:"schema"`
		} `json:"format"`
	} `json:"output_config"`
}

func listenerBlocks(raw json.RawMessage) ([]messageBlock, error) {
	var text string
	if json.Unmarshal(raw, &text) == nil && text != "" {
		return []messageBlock{{Type: "text", Text: text}}, nil
	}

	var blocks []messageBlock
	decoder := json.NewDecoder(bytes.NewReader(raw))
	decoder.DisallowUnknownFields()
	if decoder.Decode(&blocks) != nil || len(blocks) == 0 {
		return nil, errMessagesInput
	}

	return blocks, nil
}

func listenerContent(blocks []messageBlock, role string) (json.RawMessage, error) {
	if len(blocks) == 1 && blocks[0].Type == "text" && blocks[0].Text != "" {
		return planJSON(blocks[0].Text), nil
	}

	var parts []any
	for _, block := range blocks {
		switch block.Type {
		case "text":
			if block.Text == "" {
				return nil, errMessagesInput
			}

			parts = append(parts, map[string]string{"type": "text", "text": block.Text})
		case "image", "document":
			if role != "user" && role != "tool" {
				return nil, errMessagesInput
			}

			location := block.Source["url"]
			field := "file_url"
			switch block.Source["type"] {
			case "base64":
				location = "data:" + block.Source["media_type"] + ";base64," + block.Source["data"]
				field = "file_data"
			case "url":
				if !strings.HasPrefix(location, "https://") {
					return nil, errMessagesInput
				}
			default:
				return nil, errMessagesInput
			}

			if _, err := messagesMedia(block.Type, location); err != nil {
				return nil, err
			}

			if block.Type == "image" {
				parts = append(parts, map[string]any{"type": "image_url", "image_url": map[string]string{"url": location}})
			} else {
				parts = append(parts, map[string]any{"type": "file", "file": map[string]string{field: location}})
			}
		default:
			return nil, errMessagesInput
		}
	}

	return planJSON(parts), nil
}

func (input messagesInput) turns() ([]planTurn, error) {
	var turns []planTurn
	if input.System != nil {
		blocks, err := listenerBlocks(input.System)
		if err != nil {
			return nil, err
		}

		content, err := listenerContent(blocks, "system")
		if err != nil {
			return nil, err
		}

		turns = append(turns, planTurn{Role: "system", Content: content})
	}

	for _, message := range input.Messages {
		blocks, err := listenerBlocks(message.Content)
		if err != nil || message.Role != "user" && message.Role != "assistant" {
			return nil, errMessagesInput
		}

		turn := planTurn{Role: message.Role}
		var parts []messageBlock
		for _, block := range blocks {
			switch block.Type {
			case "tool_use":
				if message.Role != "assistant" {
					return nil, errMessagesInput
				}

				call := functionCall{Type: "function", ID: block.ID}
				call.Function.Name, call.Function.Arguments = block.Name, string(block.Input)
				turn.ToolCalls = append(turn.ToolCalls, call)
			case "tool_result":
				if message.Role != "user" || len(parts) != 0 {
					return nil, errMessagesInput
				}

				content := block.Content
				if len(content) > 0 && content[0] == '[' {
					result, err := listenerBlocks(content)
					if err != nil {
						return nil, err
					}

					for _, nested := range result {
						if nested.Cache != nil {
							return nil, errMessagesInput
						}
					}

					content, err = listenerContent(result, "tool")
					if err != nil {
						return nil, err
					}
				}

				turns = append(turns, planTurn{Role: "tool", ToolCallID: block.ToolID, Content: content, ToolError: block.IsError})
			default:
				if len(turn.ToolCalls) != 0 {
					return nil, errMessagesInput
				}

				parts = append(parts, block)
			}
		}

		if len(parts) > 0 {
			turn.Content, err = listenerContent(parts, message.Role)
			if err != nil {
				return nil, err
			}
		}

		if len(turn.ToolCalls) > 0 || len(parts) > 0 {
			turns = append(turns, turn)
		}
	}

	_, _, err := nativeHistory(turns, true)
	return turns, err
}

func (input messagesInput) chat(count bool) ([]byte, error) {
	turns, err := input.turns()
	if err != nil || !count && input.Max <= 0 || count && (input.Stream || input.Max != 0) {
		return nil, errMessagesInput
	}

	body := map[string]any{"model": ModelID, "messages": turns, "stream": input.Stream}
	if !count {
		body["max_completion_tokens"] = input.Max
	}

	if input.Temperature != nil {
		body["temperature"] = input.Temperature
	}

	if input.TopP != nil {
		body["top_p"] = input.TopP
	}

	if len(input.Stop) > 0 {
		body["stop"] = input.Stop
	}

	if input.Output != nil && (input.Output.Effort == "" || input.Output.Format != nil) {
		format := input.Output.Format
		if format == nil || format.Type != "json_schema" || len(format.Schema) == 0 || format.Schema[0] != '{' {
			return nil, errMessagesInput
		}

		body["response_format"] = map[string]any{"type": "json_schema", "json_schema": map[string]any{"name": "output", "schema": format.Schema, "strict": true}}
	}

	var tools []planTool
	names := make(messagesToolNames)
	for _, tool := range input.Tools {
		if !names.add(tool.Name, tool.Schema) {
			return nil, errMessagesInput
		}

		spec := functionSpec{Name: tool.Name, Description: tool.Description, Parameters: tool.Schema, Strict: tool.Strict}
		tools = append(tools, planTool{Type: "function", Function: spec})
	}

	if len(tools) > 0 {
		body["tools"] = tools
	}

	if choice := input.Choice; choice != nil {
		if choice.Type != "tool" && choice.Name != "" || choice.Type == "any" && len(tools) == 0 {
			return nil, errMessagesInput
		}

		switch choice.Type {
		case "auto", "none":
			body["tool_choice"] = choice.Type
		case "any":
			body["tool_choice"] = "required"
		case "tool":
			if !names[choice.Name] {
				return nil, errMessagesInput
			}

			body["tool_choice"] = map[string]any{"type": "function", "function": map[string]string{"name": choice.Name}}
		default:
			return nil, errMessagesInput
		}

		if choice.Disable {
			body["parallel_tool_calls"] = false
		}
	}

	return json.Marshal(body)
}

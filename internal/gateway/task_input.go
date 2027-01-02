package gateway

import (
	"encoding/json"
	"errors"
	"strings"

	"github.com/heucuva/llmgw/internal/routing"
)

func requestedEffort(api string, body map[string]json.RawMessage) (string, error) {
	raw := body["reasoning_effort"]
	if api == ResponsesAPI {
		var reasoning struct{ Effort json.RawMessage }
		if value := body["reasoning"]; value != nil && json.Unmarshal(value, &reasoning) != nil {
			return "", errors.New("reasoning must be an object")
		}

		raw = reasoning.Effort
	}

	if raw == nil || string(raw) == "null" {
		return "", nil
	}

	var effort string
	if json.Unmarshal(raw, &effort) != nil || !routing.ValidEffort(effort) {
		return "", errors.New("invalid reasoning effort")
	}

	return effort, nil
}

type taskTurn struct {
	role string
	text string
}

type taskInput struct {
	user  string
	turns []taskTurn
}

var errMissingUser = errors.New("expected a user message")

func hasToolEntries(raw json.RawMessage) bool {
	var entries []struct{}
	return len(raw) > 0 && json.Unmarshal(raw, &entries) == nil && len(entries) > 0
}

func (rules decisionRules) inspectTask(api string, body map[string]json.RawMessage) (taskInput, requirements, error) {
	effort, err := requestedEffort(api, body)
	needs := requirements{effort: effort, messages: messagesNeeds(body)}
	if err != nil {
		return taskInput{}, needs, err
	}

	input := body["messages"]
	if api == ChatAPI {
		needs.streaming = string(body["stream"]) == "true"
		needs.chatTools = hasToolEntries(body["tools"]) || hasToolEntries(body["functions"])
	}

	if api == ResponsesAPI {
		for _, key := range []string{"previous_response_id", "conversation"} {
			if value := body[key]; value != nil && string(value) != "null" {
				return taskInput{}, needs, errors.New("send full input history; stateful Responses are not supported")
			}
		}

		input = body["input"]
		var text string
		if json.Unmarshal(input, &text) == nil && strings.TrimSpace(text) != "" {
			return taskInput{user: text, turns: []taskTurn{{role: "user", text: userRequest(text)}}}, needs, nil
		}
	}

	var messages []struct {
		Role         string
		Type         string
		Content      json.RawMessage
		Output       json.RawMessage
		ToolCalls    json.RawMessage `json:"tool_calls"`
		FunctionCall json.RawMessage `json:"function_call"`
	}
	if json.Unmarshal(input, &messages) != nil || len(messages) == 0 {
		return taskInput{}, needs, errors.New("expected non-empty messages or Responses input")
	}

	var task taskInput
	for _, message := range messages {
		role, content := message.Role, message.Content
		if api == ChatAPI && !needs.chatTools {
			needs.chatTools = role == "tool" || role == "function" || hasToolEntries(message.ToolCalls) ||
				(len(message.FunctionCall) > 0 && string(message.FunctionCall) != "null")
		}

		if api == ResponsesAPI && message.Type == "function_call_output" {
			role, content = "tool", message.Output
		}

		var text string
		var image bool
		if len(content) > 0 && content[0] == '[' {
			var parts []struct{ Type, Text string }
			if json.Unmarshal(content, &parts) != nil {
				return taskInput{}, needs, errors.New("invalid message parts")
			}

			var texts []string
			for _, part := range parts {
				switch part.Type {
				case "file", "input_file":
					needs.messages.document = true
				case "image_url", "input_image":
					image = true
					needs.vision = true
				case "text", "input_text", "output_text":
					texts = append(texts, part.Text)
				}
			}

			text = strings.Join(texts, "\n")
		} else if len(content) > 0 && content[0] == '"' {
			if err := json.Unmarshal(content, &text); err != nil {
				return taskInput{}, needs, errors.New("invalid message content")
			}
		}

		if role != "user" && role != "tool" && role != "assistant" {
			continue
		}

		text = strings.TrimSpace(text)
		if role == "user" {
			task.user = text
			if text == "" && image {
				task.user = defaultMediaPlaceholder
			}
		}

		switch {
		case text == "" && image:
			text = rules.MediaPlaceholder
		case role == "user":
			text = userRequest(text)
		case role == "tool" && text == "":
			text = rules.ToolPlaceholder
		}

		if text == "" {
			continue
		}

		task.turns = append(task.turns, taskTurn{role: role, text: text})
	}

	if task.user != "" {
		return task, needs, nil
	}

	if api == ResponsesAPI && messages[len(messages)-1].Type == "function_call_output" {
		task.user = defaultToolPlaceholder
		return task, needs, nil
	}

	return taskInput{}, needs, errMissingUser
}

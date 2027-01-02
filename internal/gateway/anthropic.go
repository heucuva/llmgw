package gateway

import (
	"bytes"
	"cmp"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/heucuva/llmgw/internal/openai"
)

const (
	anthropicVersion      = "2023-06-01"
	defaultMessagesOutput = 4096
)

var (
	errMessagesInput = errors.New("request cannot be represented by Anthropic Messages")
	errMessagesReply = errors.New("invalid or unsupported Anthropic Messages reply")
)

type messageBlock struct {
	Cache     *requestCache     `json:"cache_control,omitempty"`
	IsError   bool              `json:"is_error,omitempty"`
	Thinking  *string           `json:"thinking,omitempty"`
	Signature string            `json:"signature,omitempty"`
	Data      string            `json:"data,omitempty"`
	Type      string            `json:"type"`
	Text      string            `json:"text,omitempty"`
	ID        string            `json:"id,omitempty"`
	Name      string            `json:"name,omitempty"`
	Input     json.RawMessage   `json:"input,omitempty"`
	ToolID    string            `json:"tool_use_id,omitempty"`
	Content   json.RawMessage   `json:"content,omitempty"`
	Source    map[string]string `json:"source,omitempty"`
}

type nativeMessage struct {
	Role    string         `json:"role"`
	Content []messageBlock `json:"content"`
}

func messagesMedia(kind, location string) (messageBlock, error) {
	block := messageBlock{Type: kind}
	if !strings.HasPrefix(location, "data:") {
		address, err := url.Parse(location)
		if err != nil || address.Scheme != "https" || address.Hostname() == "" || address.User != nil {
			return messageBlock{}, errMessagesInput
		}

		block.Source = map[string]string{"type": "url", "url": location}
		return block, nil
	}

	media, data, ok := strings.Cut(strings.TrimPrefix(location, "data:"), ";base64,")
	if !ok || data == "" {
		return messageBlock{}, errMessagesInput
	}

	switch media {
	case "image/jpeg", "image/png", "image/gif", "image/webp":
		if kind != "image" {
			return messageBlock{}, errMessagesInput
		}
	case "application/pdf":
		if kind != "document" {
			return messageBlock{}, errMessagesInput
		}
	default:
		return messageBlock{}, errMessagesInput
	}

	if _, err := io.Copy(io.Discard, base64.NewDecoder(base64.StdEncoding, strings.NewReader(data))); err != nil {
		return messageBlock{}, errMessagesInput
	}

	block.Source = map[string]string{"type": "base64", "media_type": media, "data": data}
	return block, nil
}

func messageContent(raw json.RawMessage, role string) ([]messageBlock, error) {
	if len(raw) == 0 || string(raw) == "null" {
		return nil, nil
	}

	var text string
	if json.Unmarshal(raw, &text) == nil {
		if text == "" {
			return nil, nil
		}

		return []messageBlock{{Type: "text", Text: text}}, nil
	}

	var parts []struct {
		Type, Text string
		Image      struct{ URL string } `json:"image_url"`
		File       struct {
			Data string `json:"file_data"`
			URL  string `json:"file_url"`
		} `json:"file"`
	}
	if json.Unmarshal(raw, &parts) != nil {
		return nil, errMessagesInput
	}

	var blocks []messageBlock
	for _, part := range parts {
		switch {
		case part.Type == "text" && part.Text != "":
			blocks = append(blocks, messageBlock{Type: "text", Text: part.Text})
		case (part.Type == "image_url" || part.Type == "file") && (role == "user" || role == "tool"):
			kind, location := "image", part.Image.URL
			if part.Type == "file" {
				if (part.File.Data == "") == (part.File.URL == "") {
					return nil, errMessagesInput
				}

				kind, location = "document", cmp.Or(part.File.Data, part.File.URL)
			}

			block, err := messagesMedia(kind, location)
			if err != nil {
				return nil, err
			}

			blocks = append(blocks, block)
		default:
			return nil, errMessagesInput
		}
	}

	return blocks, nil
}

func nativeHistory(turns []planTurn, vision bool) ([]messageBlock, []nativeMessage, error) {
	var system []messageBlock
	var messages []nativeMessage
	pending := make(map[string]bool)
	for _, turn := range turns {
		role := turn.Role
		if role != "tool" && len(pending) > 0 {
			return nil, nil, errMessagesInput
		}

		blocks, err := messageContent(turn.Content, role)
		if err != nil || role != "assistant" && len(turn.ToolCalls) != 0 {
			return nil, nil, errMessagesInput
		}

		if !vision {
			for _, block := range blocks {
				if block.Type != "text" {
					return nil, nil, errMessagesInput
				}
			}
		}

		switch role {
		case "system", "developer":
			if len(messages) != 0 {
				return nil, nil, errMessagesInput
			}

			system = append(system, blocks...)
			continue
		case "tool":
			if !pending[turn.ToolCallID] || len(turn.Content) == 0 || string(turn.Content) == "null" {
				return nil, nil, errMessagesInput
			}

			delete(pending, turn.ToolCallID)
			role = "user"
			content := turn.Content
			if len(content) > 0 && content[0] == '[' {
				content = planJSON(blocks)
			}

			blocks = []messageBlock{{Type: "tool_result", ToolID: turn.ToolCallID, Content: content, IsError: turn.ToolError}}
		case "assistant":
			for _, call := range turn.ToolCalls {
				input := bytes.TrimSpace([]byte(call.Function.Arguments))
				if call.Type != "function" || call.ID == "" || pending[call.ID] || call.Function.Name == "" || !json.Valid(input) || input[0] != '{' {
					return nil, nil, errMessagesInput
				}

				pending[call.ID] = true
				blocks = append(blocks, messageBlock{Type: "tool_use", ID: call.ID, Name: call.Function.Name, Input: input})
			}
		case "user":
		default:
			return nil, nil, errMessagesInput
		}

		if len(blocks) == 0 {
			return nil, nil, errMessagesInput
		}

		if len(messages) == 0 || messages[len(messages)-1].Role != role {
			messages = append(messages, nativeMessage{Role: role})
		}

		last := &messages[len(messages)-1]
		last.Content = append(last.Content, blocks...)
	}

	if len(messages) == 0 || len(pending) > 0 {
		return nil, nil, errMessagesInput
	}

	return system, messages, nil
}

type messagesToolNames map[string]bool

func (names messagesToolNames) add(name string, schema json.RawMessage) bool {
	var input struct{ Type string }
	if name == "" || names[name] || json.Unmarshal(schema, &input) != nil || input.Type != "object" {
		return false
	}

	names[name] = true
	return true
}

type nativeTools struct {
	specs []functionSpec
	names messagesToolNames
	mode  string
	name  string
}

func (tools *nativeTools) parse(api string, body map[string]json.RawMessage) error {
	var definitions []struct {
		planTool
		functionSpec
	}
	if raw := body["tools"]; raw != nil && json.Unmarshal(raw, &definitions) != nil {
		return errMessagesInput
	}

	tools.names = make(messagesToolNames)
	for _, definition := range definitions {
		spec := definition.Function
		if api == ResponsesAPI {
			spec = definition.functionSpec
		}

		if len(spec.Parameters) == 0 {
			spec.Parameters = json.RawMessage(`{"type":"object","properties":{}}`)
		}

		if definition.Type != "function" || !tools.names.add(spec.Name, spec.Parameters) {
			return errMessagesInput
		}

		tools.specs = append(tools.specs, spec)
	}

	switch raw := body["tool_choice"]; string(raw) {
	case "", `"auto"`, "null":
		tools.mode = "auto"
	case `"none"`:
		tools.mode = "none"
	case `"required"`:
		if len(tools.specs) == 0 {
			return errMessagesInput
		}

		tools.mode = "any"
	default:
		var named struct {
			Type, Name string
			Function   struct{ Name string }
		}
		if json.Unmarshal(raw, &named) != nil || named.Type != "function" || !tools.names[cmp.Or(named.Name, named.Function.Name)] {
			return errMessagesInput
		}

		tools.mode, tools.name = "tool", cmp.Or(named.Name, named.Function.Name)
	}

	return nil
}

func messagesTools(api string, body map[string]json.RawMessage, payload map[string]any) error {
	var tools nativeTools
	if err := tools.parse(api, body); err != nil || len(tools.specs) == 0 || tools.mode == "none" {
		return err
	}

	var definitions []map[string]any
	for _, spec := range tools.specs {
		tool := map[string]any{"name": spec.Name, "description": spec.Description, "input_schema": spec.Parameters}
		if spec.Strict != nil && *spec.Strict {
			tool["strict"] = true
		}

		definitions = append(definitions, tool)
	}

	choice := map[string]any{"type": tools.mode}
	if tools.name != "" {
		choice["name"] = tools.name
	}

	if string(body["parallel_tool_calls"]) == "false" {
		choice["disable_parallel_tool_use"] = true
	}

	payload["tools"], payload["tool_choice"] = definitions, choice
	return nil
}

func (worker Endpoint) nativeInput(api string, body map[string]json.RawMessage) (string, []messageBlock, []nativeMessage, error) {
	if api == openai.CountAPI {
		api = ResponsesAPI
		if body["messages"] != nil {
			api = ChatAPI
		}
	}

	turns, err := providerTurns(api, body, true)
	if err != nil {
		return "", nil, nil, errMessagesInput
	}

	system, messages, err := nativeHistory(turns, worker.Vision)
	if err != nil {
		return "", nil, nil, err
	}

	worker.messagesTurn.restore(system, messages)
	return api, system, messages, nil
}

func (worker Endpoint) nativeLimit(body map[string]json.RawMessage) (int, error) {
	var limit int
	for _, key := range []string{"max_tokens", "max_completion_tokens", "max_output_tokens"} {
		if raw := body[key]; raw != nil && string(raw) != "null" {
			if limit != 0 || json.Unmarshal(raw, &limit) != nil || limit < 1 {
				return 0, errMessagesInput
			}
		}
	}

	if worker.MaxOutputTokens > 0 {
		maximum := int(worker.MaxOutputTokens)
		limit = min(cmp.Or(limit, maximum), maximum)
	}

	return limit, nil
}

func (worker Endpoint) messagesPayload(api string, data []byte) ([]byte, error) {
	var body map[string]json.RawMessage
	if json.Unmarshal(data, &body) != nil {
		return nil, errMessagesInput
	}

	count := api == openai.CountAPI
	api, system, messages, err := worker.nativeInput(api, body)
	if err != nil {
		return nil, err
	}

	payload := map[string]any{"model": worker.Model, "messages": messages}
	if len(system) > 0 {
		payload["system"] = system
	}

	if err := messagesTools(api, body, payload); err != nil {
		return nil, err
	}

	options := worker.Anthropic.withDefaults()
	if worker.messagesControls.disablesThinking() {
		body["reasoning_effort"] = planJSON("none")
	}

	if err := options.apply(api, body, payload, count); err != nil {
		return nil, err
	}

	if !count {
		limit, err := worker.nativeLimit(body)
		if err != nil {
			return nil, err
		}

		payload["max_tokens"] = cmp.Or(limit, options.DefaultOutput)
		if raw := body["stream"]; raw != nil {
			payload["stream"] = raw
		}
	}

	if err := worker.messagesControls.apply(options, payload, system, messages, count); err != nil {
		return nil, err
	}

	return json.Marshal(payload)
}

type messagesReply struct {
	ID       string         `json:"id"`
	Model    string         `json:"model"`
	Content  []messageBlock `json:"content"`
	Stop     string         `json:"stop_reason"`
	Sequence *string        `json:"stop_sequence"`
	Usage    *messagesUsage `json:"usage"`
}

type messagesUsage struct {
	Reasoning int `json:"-"`
	Creation  *struct {
		Short int `json:"ephemeral_5m_input_tokens"`
		Long  int `json:"ephemeral_1h_input_tokens"`
	} `json:"cache_creation"`
	Input  int `json:"input_tokens"`
	Output int `json:"output_tokens"`
	Read   int `json:"cache_read_input_tokens"`
	Write  int `json:"cache_creation_input_tokens"`
}

func (usage *messagesUsage) valid() bool {
	if usage == nil {
		return true
	}

	remaining := math.MaxInt
	for _, tokens := range []int{usage.Input, usage.Read, usage.Write, usage.Output} {
		if tokens < 0 || tokens > remaining {
			return false
		}

		remaining -= tokens
	}

	split := usage.Creation
	return split == nil || split.Short >= 0 && split.Long >= 0 && usage.Write-split.Short == split.Long
}

func (usage messagesUsage) translated(api string) map[string]any {
	input := usage.Input + usage.Read + usage.Write
	inputKey, outputKey := "input_tokens", "output_tokens"
	if api == ChatAPI {
		inputKey, outputKey = "prompt_tokens", "completion_tokens"
	}

	details := map[string]any{"cached_tokens": usage.Read, "cache_write_tokens": usage.Write}
	if usage.Creation != nil {
		details["cache_write_tokens_details"] = map[string]int{
			"ttl_5m_tokens": usage.Creation.Short, "ttl_1h_tokens": usage.Creation.Long,
		}
	}

	result := map[string]any{
		inputKey: input, outputKey: usage.Output, "total_tokens": input + usage.Output,
		inputKey + "_details": details,
	}
	if usage.Reasoning > 0 {
		result[outputKey+"_details"] = map[string]int{"reasoning_tokens": usage.Reasoning}
	}

	return result
}

func (reply messagesReply) outputItem(block messageBlock, index int, status string) map[string]any {
	if block.Type == "tool_use" {
		return map[string]any{
			"type": "function_call", "id": "fc_" + block.ID, "call_id": block.ID,
			"name": block.Name, "arguments": string(block.Input), "status": status,
		}
	}

	return map[string]any{
		"type": "message", "id": fmt.Sprintf("%s_%d", reply.ID, index), "role": "assistant", "status": status,
		"content": []any{map[string]any{"type": "output_text", "text": block.Text, "annotations": []any{}}},
	}
}

func (reply messagesReply) finish() (string, string, error) {
	switch reply.Stop {
	case "end_turn", "stop_sequence":
		return "stop", "completed", nil
	case "tool_use":
		return "tool_calls", "completed", nil
	case "max_tokens", "model_context_window_exceeded":
		return "length", "incomplete", nil
	case "refusal":
		return "content_filter", "incomplete", nil
	case "pause_turn":
		return "pause_turn", "incomplete", nil
	default:
		return "", "", errMessagesReply
	}
}

func (reply messagesReply) translated(api string, metadata *messagesMetadata) (map[string]any, error) {
	finish, status, err := reply.finish()
	if err != nil || !reply.Usage.valid() || (finish == "pause_turn" && api == ChatAPI && metadata == nil) {
		return nil, errMessagesReply
	}

	result := map[string]any{"id": reply.ID, "model": reply.Model}
	if reply.Usage != nil {
		result["usage"] = reply.Usage.translated(api)
	}

	var text strings.Builder
	var calls []functionCall
	output := []any{}
	for _, block := range reply.Content {
		switch block.Type {
		case "text":
			text.WriteString(block.Text)
		case "tool_use":
			if block.Name == "" || block.ID == "" || len(block.Input) == 0 || block.Input[0] != '{' {
				return nil, errMessagesReply
			}

			call := functionCall{ID: block.ID, Type: "function"}
			call.Function.Name, call.Function.Arguments = block.Name, string(block.Input)
			calls = append(calls, call)
		case "thinking", "redacted_thinking":
			continue
		default:
			return nil, errMessagesReply
		}

		if api == ResponsesAPI {
			output = append(output, reply.outputItem(block, len(output), status))
		}
	}

	if (finish == "tool_calls") != (len(calls) > 0) {
		return nil, errMessagesReply
	}

	if metadata != nil {
		metadata.terminal.Store(&messagesTerminal{reason: reply.Stop, sequence: reply.Sequence})
	}

	if api == ChatAPI {
		turn := textTurn("assistant", text.String())
		turn.ToolCalls = calls
		result["object"], result["created"] = "chat.completion", time.Now().Unix()
		result["choices"] = []any{map[string]any{"index": 0, "message": turn, "finish_reason": finish}}
	} else {
		result["object"], result["created_at"] = "response", time.Now().Unix()
		result["status"], result["output"] = status, output
		if status == "incomplete" {
			reason := "max_output_tokens"
			if finish == "content_filter" || finish == "pause_turn" {
				reason = finish
			}

			result["incomplete_details"] = map[string]string{"reason": reason}
		}
	}

	return result, nil
}

func messagesErrorCode(failure providerFailure) string {
	if failure.insufficientQuota() || failure.Type == "billing_error" ||
		failure.Type == "invalid_request_error" && strings.Contains(strings.ToLower(failure.Message), "credit balance is too low") {
		return quotaCode
	}

	switch failure.Type {
	case "invalid_request_error", "authentication_error", "permission_error", "not_found_error", "request_too_large", "rate_limit_error", "overloaded_error", "api_error":
		return failure.Type
	}

	return "upstream_error"
}

func (worker Endpoint) messagesError(response *http.Response) (*http.Response, error) {
	defer response.Body.Close()
	failure, _ := readProviderFailure(response.Body, int64(worker.settings().ErrorBytes))
	code := messagesErrorCode(failure)
	switch {
	case response.StatusCode == http.StatusPaymentRequired:
		code = quotaCode
	case response.StatusCode == 529 || code == "overloaded_error":
		response.StatusCode, code = http.StatusServiceUnavailable, "overloaded_error"
	case response.StatusCode == http.StatusTooManyRequests && code != quotaCode:
		code = "rate_limit_error"
	}

	data := planJSON(map[string]any{"error": map[string]string{"type": code, "code": code, "message": "Anthropic Messages: " + code}})
	return providerJSON(response, data), nil
}

func (worker Endpoint) messagesResponse(api string, response *http.Response) (*http.Response, error) {
	if strings.HasPrefix(response.Header.Get("Content-Type"), "text/event-stream") {
		worker.messagesStream(api, response)
		return response, nil
	}

	defer response.Body.Close()
	limit := int64(worker.settings().ReplyBytes)
	data, err := io.ReadAll(io.LimitReader(response.Body, limit+1))
	var reply messagesReply
	if err != nil || int64(len(data)) > limit || json.Unmarshal(data, &reply) != nil {
		return nil, errMessagesReply
	}

	result, err := reply.translated(api, worker.messagesMetadata)
	if err != nil {
		return nil, err
	}

	worker.messagesTurn.remember(reply)
	data, err = json.Marshal(result)
	if err != nil {
		return nil, err
	}

	return providerJSON(response, data), nil
}

func providerJSON(response *http.Response, data []byte) *http.Response {
	response.Body = io.NopCloser(bytes.NewReader(data))
	response.ContentLength = int64(len(data))
	response.Header.Del("Content-Length")
	response.Header.Set("Content-Type", "application/json")
	return response
}

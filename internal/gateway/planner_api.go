package gateway

import (
	"crypto/rand"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"time"

	"github.com/heucuva/llmgw/internal/openai"
)

type functionCall struct {
	ID       string `json:"id"`
	Type     string `json:"type"`
	Function struct {
		Name      string `json:"name"`
		Arguments string `json:"arguments"`
	} `json:"function"`
}

type planTurn struct {
	Role       string          `json:"role"`
	Content    json.RawMessage `json:"content,omitempty"`
	ToolCallID string          `json:"tool_call_id,omitempty"`
	ToolError  bool            `json:"is_error,omitempty"`
	ToolCalls  []functionCall  `json:"tool_calls,omitempty"`
	replay     []json.RawMessage
}

type functionSpec struct {
	Name        string          `json:"name"`
	Description string          `json:"description,omitempty"`
	Parameters  json.RawMessage `json:"parameters,omitempty"`
	Strict      *bool           `json:"strict,omitempty"`
}

type planTool struct {
	Type     string       `json:"type"`
	Function functionSpec `json:"function"`
}

func planJSON(value any) json.RawMessage {
	data, _ := json.Marshal(value)
	return data
}

func textTurn(role, text string) planTurn {
	return planTurn{Role: role, Content: planJSON(text)}
}

func plannerTools(api string, raw json.RawMessage) ([]planTool, error) {
	var definitions []struct {
		planTool
		functionSpec
	}
	if len(raw) != 0 && json.Unmarshal(raw, &definitions) != nil {
		return nil, errors.New("expected a tools array")
	}

	var tools []planTool
	seen := make(map[string]bool)
	for _, definition := range definitions {
		tool := definition.planTool
		if api == ResponsesAPI {
			tool.Function = definition.functionSpec
		}

		name := tool.Function.Name
		if tool.Type != "function" || name == "" || strings.HasPrefix(name, "llmgw_") || seen[name] {
			return nil, errors.New("planner requires unique client function tools outside the llmgw_ namespace")
		}

		seen[name] = true
		tools = append(tools, tool)
	}

	return tools, nil
}

func responseContent(raw json.RawMessage, role string, native bool) (json.RawMessage, error) {
	if len(raw) > 0 && raw[0] == '"' {
		return raw, nil
	}

	var parts []struct {
		Type, Text, Detail string
		ImageURL           string `json:"image_url"`
		FileData           string `json:"file_data"`
		FileURL            string `json:"file_url"`
	}
	if json.Unmarshal(raw, &parts) != nil || len(parts) == 0 {
		return nil, errors.New("invalid Responses message content")
	}

	var content []map[string]any
	for _, part := range parts {
		switch part.Type {
		case "input_text", "output_text", "text":
			content = append(content, map[string]any{"type": "text", "text": part.Text})

		case "input_file":
			if !native || role != "user" && role != "tool" {
				return nil, errors.New("unsupported document input")
			}

			file := map[string]string{"file_data": part.FileData, "file_url": part.FileURL}
			content = append(content, map[string]any{"type": "file", "file": file})

		case "input_image":
			if role != "user" && !(native && role == "tool") || part.ImageURL == "" {
				return nil, errors.New("planner requires user images with image_url")
			}

			image := map[string]string{"url": part.ImageURL}
			if part.Detail != "" {
				image["detail"] = part.Detail
			}

			content = append(content, map[string]any{"type": "image_url", "image_url": image})

		default:
			return nil, errors.New("unsupported Responses content for planner")
		}
	}

	return planJSON(content), nil
}

func plannerTurns(api string, body map[string]json.RawMessage) ([]planTurn, error) {
	return providerTurns(api, body, false)
}

func providerTurns(api string, body map[string]json.RawMessage, native bool) ([]planTurn, error) {
	var turns []planTurn
	if api == ChatAPI {
		if err := json.Unmarshal(body["messages"], &turns); err != nil {
			return nil, errors.New("invalid Chat history for planner")
		}

		return turns, nil
	}

	if instructions := body["instructions"]; len(instructions) > 0 && string(instructions) != "null" {
		turns = append(turns, planTurn{Role: "developer", Content: instructions})
	}

	input := body["input"]
	if len(input) > 0 && input[0] == '"' {
		return append(turns, planTurn{Role: "user", Content: input}), nil
	}

	var items []struct {
		Role, Type, Name, Arguments string
		ToolError                   bool   `json:"is_error"`
		CallID                      string `json:"call_id"`
		Output, Content             json.RawMessage
	}
	if err := json.Unmarshal(input, &items); err != nil {
		return nil, errors.New("invalid Responses history for planner")
	}

	for _, item := range items {
		switch item.Type {
		case "function_call":
			call := functionCall{Type: "function", ID: item.CallID}
			call.Function.Name, call.Function.Arguments = item.Name, item.Arguments
			if len(turns) == 0 || len(turns[len(turns)-1].ToolCalls) == 0 {
				turns = append(turns, planTurn{Role: "assistant"})
			}

			last := &turns[len(turns)-1]
			last.ToolCalls = append(last.ToolCalls, call)

		case "function_call_output", "message", "":
			role, raw := item.Role, item.Content
			if item.Type == "function_call_output" {
				role, raw = "tool", item.Output
			}

			content, err := responseContent(raw, role, native)
			if err != nil {
				return nil, err
			}

			turns = append(turns, planTurn{Role: role, Content: content, ToolCallID: item.CallID, ToolError: native && item.ToolError})

		case "reasoning":
			continue

		default:
			return nil, errors.New("unsupported Responses item for planner")
		}
	}

	return turns, nil
}

func plannerOptions(api string, body map[string]json.RawMessage) (map[string]json.RawMessage, error) {
	options := make(map[string]json.RawMessage)
	for _, key := range []string{"temperature", "top_p", "parallel_tool_calls", "tool_choice", "max_completion_tokens", "max_tokens", "reasoning_effort"} {
		if value := body[key]; value != nil {
			options[key] = value
		}
	}

	if count := body["n"]; count != nil && string(count) != "1" {
		return nil, errors.New("planning supports a single completion")
	}

	if api == ResponsesAPI {
		if limit := body["max_output_tokens"]; limit != nil {
			options["max_completion_tokens"] = limit
		}

		if effort, err := requestedEffort(api, body); err != nil {
			return nil, err
		} else if effort != "" {
			options["reasoning_effort"] = planJSON(effort)
		}

		if choice := body["tool_choice"]; len(choice) > 0 && choice[0] == '{' {
			var selected struct{ Type, Name string }
			if json.Unmarshal(choice, &selected) != nil || selected.Type != "function" || selected.Name == "" {
				return nil, errors.New("unsupported planner tool choice")
			}

			options["tool_choice"] = planJSON(map[string]any{"type": "function", "function": map[string]string{"name": selected.Name}})
		}
	}

	return options, nil
}

type responseHistory struct {
	Worker string                    `json:"worker"`
	Turns  map[int][]json.RawMessage `json:"turns"`
}

func (history *responseHistory) remember(worker string, index int, turn planTurn) {
	if len(turn.replay) == 0 || len(turn.ToolCalls) == 0 {
		return
	}

	if history.Worker != worker {
		history.Worker = worker
		history.Turns = make(map[int][]json.RawMessage)
	}

	history.Turns[index] = turn.replay
}

func responsesPlanRequest(body map[string]json.RawMessage, replay map[int][]json.RawMessage) (map[string]json.RawMessage, error) {
	limit := body["max_completion_tokens"]
	if legacy := body["max_tokens"]; legacy != nil {
		if limit != nil {
			return nil, errors.New("specify only one completion token limit")
		}

		limit = legacy
		delete(body, "max_tokens")
	}

	request, _, err := openai.ChatInputPayload(body, replay)
	if err != nil {
		return nil, err
	}

	if limit != nil && string(limit) != "null" {
		request["max_output_tokens"] = limit
	}

	if effort := string(body["reasoning_effort"]); effort == "" || effort == `"none"` {
		for _, key := range []string{"temperature", "top_p"} {
			if value := body[key]; value != nil && string(value) != "null" {
				request[key] = value
			}
		}
	}

	request["stream"], request["store"] = json.RawMessage("false"), json.RawMessage("false")
	request["include"] = json.RawMessage(`["reasoning.encrypted_content"]`)
	return request, nil
}

func responsesPlanTurn(data []byte) (planTurn, error) {
	var result struct {
		Status     string                  `json:"status"`
		Incomplete struct{ Reason string } `json:"incomplete_details"`
		Output     []json.RawMessage       `json:"output"`
	}

	if json.Unmarshal(data, &result) != nil {
		return planTurn{}, planFailure("invalid Responses result")
	}

	if result.Status == "incomplete" && result.Incomplete.Reason == "max_output_tokens" {
		return planTurn{}, errCompletionLimit
	}

	if result.Status != "completed" {
		return planTurn{}, planFailure("expected a completed Responses result")
	}

	var text strings.Builder
	var turn planTurn
	for _, raw := range result.Output {
		var item struct {
			Type, Role, Name, Arguments, Status string
			CallID                              string `json:"call_id"`
			Encrypted                           string `json:"encrypted_content"`
			Content                             []struct{ Type, Text string }
		}
		if json.Unmarshal(raw, &item) != nil {
			return planTurn{}, planFailure("invalid Responses output item")
		}

		if item.Status != "" && item.Status != "completed" {
			return planTurn{}, planFailure("incomplete Responses output item")
		}

		switch item.Type {
		case "reasoning":
			if item.Encrypted != "" {
				turn.replay = result.Output
			}

			continue
		case "function_call":
			call := functionCall{ID: item.CallID, Type: "function"}
			call.Function.Name, call.Function.Arguments = item.Name, item.Arguments
			turn.ToolCalls = append(turn.ToolCalls, call)
		case "message":
			if item.Role != "assistant" {
				return planTurn{}, planFailure("unexpected Responses message role")
			}

			for _, part := range item.Content {
				if part.Type != "output_text" {
					return planTurn{}, planFailure("expected Responses output text")
				}

				text.WriteString(part.Text)
			}
		default:
			return planTurn{}, planFailure("unexpected Responses output item")
		}
	}

	if text.Len() > 0 {
		turn.Content = planJSON(text.String())
	}

	return turn, nil
}

func (activity *requestLog) planProgress(stage string) error {
	if activity.status == 0 {
		activity.Header().Set("Content-Type", "text/event-stream")
		activity.Header().Set("Cache-Control", "no-cache")
		activity.Header().Add("Trailer", EndpointHeader)
		activity.Header().Add("Trailer", ResumeHeader)
		if activity.Header().Get(RunIDHeader) != "" {
			activity.Header().Add("Trailer", SnapshotHeader)
		}
	}

	_, err := fmt.Fprintf(streamWriter{activity}, ": llmgw stage=%s round=%d\n\n", stage, activity.planRound)
	return err
}

func (gateway *router) planStreamError(activity *requestLog, api string, status int, cause error) {
	activity.stage = "stream_error"
	failure := map[string]any{"type": "gateway_error", "code": "gateway_error", "message": gateway.planning.StreamErrorMessage}
	if errors.Is(cause, errInsufficientQuota) {
		status = gateway.workers.runtime.QuotaStatus
		failure = gateway.workers.runtime.quotaError()
	}

	activity.cause = cause
	activity.errorStatus = status
	activity.plannerError = fmt.Sprintf("planner HTTP %d round=%d code=%s", status, activity.planRound, failure["code"])
	var busy *capacityError
	if errors.As(cause, &busy) {
		activity.capacityFailure(busy)
	}

	if api == ResponsesAPI {
		failure["type"], failure["sequence_number"], failure["param"] = "error", 0, nil
		fmt.Fprintf(streamWriter{activity}, "event: error\ndata: %s\n\n", planJSON(failure))
		return
	}

	fmt.Fprintf(streamWriter{activity}, "data: %s\n\n", planJSON(map[string]any{"error": failure}))
}

func sendPlan(out http.ResponseWriter, api string, stream bool, turn planTurn) {
	if stream {
		out.Header().Set("Content-Type", "text/event-stream")
	} else {
		out.Header().Set("Content-Type", "application/json")
	}

	out.WriteHeader(http.StatusOK)
	writePlanBody(out, api, stream, turn)
}

func writePlanBody(out http.ResponseWriter, api string, stream bool, turn planTurn) {
	if api == ResponsesAPI {
		sendPlanResponse(out, stream, turn, responsePrefix{})
		return
	}

	writePlanChat(out, stream, turn, "")
}

func writePlanChat(out http.ResponseWriter, stream bool, turn planTurn, id string) {
	finish := "stop"
	if len(turn.ToolCalls) > 0 {
		finish = "tool_calls"
	}

	choice := map[string]any{"index": 0, "finish_reason": finish, "message": turn}
	if id == "" {
		id = "chatcmpl-" + rand.Text()
	}

	response := map[string]any{
		"id": id, "model": ModelID, "created": time.Now().Unix(),
		"object": "chat.completion", "choices": []any{choice},
	}
	if !stream {
		json.NewEncoder(out).Encode(response)
		return
	}

	response["object"] = "chat.completion.chunk"
	delete(choice, "message")
	delta := map[string]any{"role": "assistant", "content": turn.Content}
	if len(turn.ToolCalls) > 0 {
		var calls []map[string]any
		for index, call := range turn.ToolCalls {
			calls = append(calls, map[string]any{"index": index, "id": call.ID, "type": "function", "function": call.Function})
		}

		delta["tool_calls"] = calls
	}

	choice["delta"], choice["finish_reason"] = delta, nil
	writer := streamWriter{out}
	fmt.Fprintf(writer, "data: %s\n\n", planJSON(response))
	choice["delta"], choice["finish_reason"] = map[string]any{}, finish
	fmt.Fprintf(writer, "data: %s\n\ndata: [DONE]\n\n", planJSON(response))
}

type responsePrefix struct {
	id       string
	sequence int
	count    int
	items    []json.RawMessage
}

func sendPlanResponse(out http.ResponseWriter, stream bool, turn planTurn, prefix responsePrefix) {
	var output []map[string]any
	for _, call := range turn.ToolCalls {
		output = append(output, map[string]any{
			"type": "function_call", "id": "fc_" + rand.Text(), "call_id": call.ID, "status": "completed",
			"name": call.Function.Name, "arguments": call.Function.Arguments,
		})
	}

	part := map[string]any{"type": "output_text", "text": turn.Content, "annotations": []any{}}
	if len(output) == 0 {
		output = append(output, map[string]any{
			"type": "message", "id": "msg_" + rand.Text(), "role": "assistant", "status": "completed", "content": []any{part},
		})
	}

	response := map[string]any{
		"object": "response", "id": "resp_" + rand.Text(), "model": ModelID, "created_at": time.Now().Unix(),
		"output": output, "status": "completed", "error": nil,
	}
	if !stream {
		json.NewEncoder(out).Encode(response)
		return
	}

	sequence := prefix.sequence
	emit := func(event string, fields map[string]any) {
		fields["type"], fields["sequence_number"] = event, sequence
		sequence++
		fmt.Fprintf(streamWriter{out}, "event: %s\ndata: %s\n\n", event, planJSON(fields))
	}
	response["status"], response["output"] = "in_progress", []any{}
	if prefix.id != "" {
		response["id"] = prefix.id
	}

	if sequence == 0 {
		emit("response.created", map[string]any{"response": response})
		emit("response.in_progress", map[string]any{"response": response})
	}

	for index, item := range output {
		index += prefix.count
		added := map[string]any{"id": item["id"], "type": item["type"], "status": "in_progress"}
		if item["type"] == "function_call" {
			added["call_id"], added["name"], added["arguments"] = item["call_id"], item["name"], ""
		} else {
			added["role"], added["content"] = "assistant", []any{}
		}

		emit("response.output_item.added", map[string]any{"output_index": index, "item": added})
		fields := map[string]any{"output_index": index, "item_id": item["id"]}
		if item["type"] == "function_call" {
			fields["delta"] = item["arguments"]
			emit("response.function_call_arguments.delta", fields)
			delete(fields, "delta")
			fields["arguments"] = item["arguments"]
			emit("response.function_call_arguments.done", fields)
		} else {
			fields["content_index"] = 0
			fields["part"] = map[string]any{"type": "output_text", "text": "", "annotations": []any{}}
			emit("response.content_part.added", fields)
			delete(fields, "part")
			fields["delta"] = turn.Content
			emit("response.output_text.delta", fields)
			delete(fields, "delta")
			fields["text"] = turn.Content
			emit("response.output_text.done", fields)
			delete(fields, "text")
			fields["part"] = part
			emit("response.content_part.done", fields)
		}

		emit("response.output_item.done", map[string]any{"output_index": index, "item": item})
		prefix.items = append(prefix.items, planJSON(item))
	}

	response["status"], response["output"] = "completed", prefix.items
	emit("response.completed", map[string]any{"response": response})
}

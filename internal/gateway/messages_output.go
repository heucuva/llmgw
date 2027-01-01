package gateway

import (
	"encoding/json"
	"fmt"
	"io"
	"maps"
	"net/http"
	"slices"
	"strings"

	"github.com/tmaxmax/go-sse"
)

type listenerStream struct {
	metadata  *messagesMetadata
	initial   *tokenUsage
	completed bool
	out       http.ResponseWriter
	model     string
	started   bool
	textOpen  bool
	index     int
	err       error
}

func (stream *listenerStream) emit(kind string, fields map[string]any) {
	if stream.err != nil {
		return
	}

	if !stream.started {
		stream.started = true
		stream.out.Header().Set("Content-Type", "text/event-stream")
		message := newListenerMessage(stream.model, nil, stream.initial)
		if stream.metadata != nil {
			if usage := stream.metadata.opening.Load(); usage != nil {
				message["usage"] = *usage
			}
		}

		stream.emit("message_start", map[string]any{"message": message})
	}

	fields["type"] = kind
	if strings.HasPrefix(kind, "content_block_") {
		fields["index"] = stream.index
	}

	_, stream.err = fmt.Fprintf(streamWriter{stream.out}, "event: %s\ndata: %s\n\n", kind, planJSON(fields))
}

func (stream *listenerStream) text(delta string) {
	if !stream.textOpen {
		stream.emit("content_block_start", map[string]any{"content_block": map[string]string{"type": "text", "text": ""}})
		stream.textOpen = true
	}

	stream.emit("content_block_delta", map[string]any{"delta": map[string]string{"type": "text_delta", "text": delta}})
}

func (stream *listenerStream) endText() {
	if stream.textOpen {
		stream.emit("content_block_stop", map[string]any{})
		stream.textOpen = false
		stream.index++
	}
}

func (stream *listenerStream) tool(id, name string, parts []string) {
	stream.endText()
	stream.emit("content_block_start", map[string]any{"content_block": map[string]any{"type": "tool_use", "id": id, "name": name, "input": map[string]any{}}})
	for _, part := range parts {
		stream.emit("content_block_delta", map[string]any{"delta": map[string]string{"type": "input_json_delta", "partial_json": part}})
	}

	stream.emit("content_block_stop", map[string]any{})
	stream.index++
}

func (stream *listenerStream) finish(stop messagesTerminal, usage *tokenUsage) {
	stream.endText()
	stream.emit("message_delta", map[string]any{"delta": map[string]any{"stop_reason": stop.reason, "stop_sequence": stop.sequence}, "usage": listenerUsage(usage)})
	stream.emit("message_stop", map[string]any{})
	stream.completed = true
}

func (stream *listenerStream) read(reader io.Reader, limit, eventBytes int) {
	input := &io.LimitedReader{R: reader, N: int64(limit) + 1}
	var usage *tokenUsage
	var choice chatAssembly
	parts := make(map[int][]string)
	complete := false
	for event, err := range sse.Read(input, &sse.ReadConfig{MaxEventSize: eventBytes}) {
		if err != nil || input.N == 0 || stream.err != nil {
			break
		}

		if event.Data == "[DONE]" {
			complete = choice.finish != ""
			break
		}

		var chunk struct {
			chatUsageFields
			Choices []chatFragment
			Error   *json.RawMessage
		}
		if json.Unmarshal([]byte(event.Data), &chunk) != nil || chunk.Error != nil || chunk.Groq.Error != "" || event.Type == "error" || len(chunk.Choices) > 1 {
			break
		}

		usage = chunk.streamUsage(usage)
		if len(chunk.Choices) == 0 {
			continue
		}

		fragment := chunk.Choices[0]
		if fragment.Index != 0 || choice.finish != "" || fragment.Delta.Function != nil {
			break
		}

		if fragment.Delta.Content != "" {
			stream.text(fragment.Delta.Content)
		}

		if fragment.Delta.Refusal != "" {
			stream.text(fragment.Delta.Refusal)
		}

		for _, call := range fragment.Delta.Calls {
			if call.Function.Arguments != "" {
				parts[call.Index] = append(parts[call.Index], call.Function.Arguments)
			}
		}

		if len(fragment.Delta.Calls) > 0 {
			choice.append(fragment)
		}

		choice.finish = fragment.Finish
	}

	if complete {
		for _, index := range slices.Sorted(maps.Keys(choice.calls)) {
			call := choice.calls[index]
			args := strings.TrimSpace(call.args.String())
			if call.call.ID == "" || call.call.Function.Name == "" || !strings.HasPrefix(args, "{") || !json.Valid([]byte(args)) {
				complete = false
				break
			}

			stream.tool(call.call.ID, call.call.Function.Name, parts[index])
		}
	}

	if !complete || choice.finish == "tool_calls" && len(choice.calls) == 0 {
		stream.emit("error", map[string]any{"error": map[string]string{"type": "api_error", "message": "interrupted or invalid worker stream"}})
		return
	}

	stream.finish(stream.metadata.stop(choice.finish, len(choice.calls) > 0), usage)
}

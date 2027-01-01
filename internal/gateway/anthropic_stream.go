package gateway

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"time"

	"github.com/tmaxmax/go-sse"
)

type messagesStream struct {
	metadata  *messagesMetadata
	turn      *messagesTurn
	visible   int
	signature bytes.Buffer
	opened    bool
	api       string
	out       io.Writer
	err       error
	reply     messagesReply
	created   int64
	sequence  int
	next      int
	block     messageBlock
	fragment  bytes.Buffer
	calls     int
}

type messagesEvent struct {
	Type    string
	Index   int
	Message messagesReply
	Block   messageBlock `json:"content_block"`
	Delta   struct {
		Thinking, Signature string
		Type, Text          string
		JSON                string  `json:"partial_json"`
		Stop                string  `json:"stop_reason"`
		Sequence            *string `json:"stop_sequence"`
	}
	Usage json.RawMessage
}

type messagesBody struct {
	*io.PipeReader
	source io.Closer
}

func (body messagesBody) Close() error {
	body.PipeReader.Close()
	return body.source.Close()
}

func translateTextStream(api string, response *http.Response, read func(io.Reader, *messagesStream) string, invalid error) {
	source := response.Body
	reader, writer := io.Pipe()
	response.Body = messagesBody{reader, source}
	response.ContentLength = -1
	response.Header.Del("Content-Length")
	response.Header.Set("Content-Type", "text/event-stream")
	go func() {
		defer writer.Close()
		stream := messagesStream{api: api, out: writer, created: time.Now().Unix()}
		if code := read(source, &stream); code != "" {
			stream.fail(code, invalid)
		}
	}()
}

func (worker Endpoint) messagesStream(api string, response *http.Response) {
	source := response.Body
	reader, writer := io.Pipe()
	response.Body = messagesBody{reader, source}
	response.ContentLength = -1
	response.Header.Del("Content-Length")
	settings := worker.settings()
	go func() {
		defer writer.Close()
		stream := messagesStream{api: api, out: writer, created: time.Now().Unix(), turn: worker.messagesTurn, metadata: worker.messagesMetadata}
		input := &io.LimitedReader{R: source, N: int64(settings.ReplyBytes) + 1}
		for event, err := range sse.Read(input, &sse.ReadConfig{MaxEventSize: int(settings.EventBytes)}) {
			var data messagesEvent
			if err != nil || input.N == 0 || json.Unmarshal([]byte(event.Data), &data) != nil {
				break
			}

			if data.Type == "error" {
				stream.failure(parseProviderFailure([]byte(event.Data)))
				return
			}

			if err := stream.accept(data); err != nil {
				break
			}

			if data.Type == "message_stop" || stream.err != nil {
				return
			}
		}

		stream.failure(providerFailure{})
	}()
}

func (stream *messagesStream) emit(event string, fields map[string]any) {
	if stream.err != nil {
		return
	}

	if event == "" {
		_, stream.err = fmt.Fprintf(stream.out, "data: %s\n\n", planJSON(fields))
		return
	}

	fields["type"], fields["sequence_number"] = event, stream.sequence
	stream.sequence++
	_, stream.err = fmt.Fprintf(stream.out, "event: %s\ndata: %s\n\n", event, planJSON(fields))
}

func (stream *messagesStream) failure(failure providerFailure) {
	stream.fail(messagesErrorCode(failure), errMessagesReply)
}

func (stream *messagesStream) fail(code string, err error) {
	fields := map[string]any{"code": code, "message": err.Error()}
	if stream.api == ChatAPI {
		fields["type"] = code
		stream.emit("", map[string]any{"error": fields})
	} else {
		stream.emit("error", fields)
	}
}

func (stream *messagesStream) chat(delta map[string]any, finish any) {
	if !stream.opened {
		stream.opened = true
		delta["role"] = "assistant"
	}

	chunk := map[string]any{
		"object": "chat.completion.chunk", "id": stream.reply.ID, "created": stream.created, "model": stream.reply.Model,
		"choices": []any{map[string]any{"index": 0, "delta": delta, "finish_reason": finish}},
	}
	if finish != nil && stream.reply.Usage != nil {
		chunk["usage"] = stream.reply.Usage.translated(ChatAPI)
	}

	stream.emit("", chunk)
}

func (stream *messagesStream) start(reply messagesReply) {
	stream.reply = reply
	if stream.metadata != nil && reply.Usage != nil {
		stream.metadata.opening.Store(new(planJSON(reply.Usage)))
	}

	if stream.api == ResponsesAPI {
		response := map[string]any{
			"id": reply.ID, "object": "response", "model": reply.Model,
			"created_at": stream.created, "status": "in_progress", "output": []any{},
		}
		stream.emit("response.created", map[string]any{"response": response})
		stream.emit("response.in_progress", map[string]any{"response": response})
	}
}

func (stream *messagesStream) complete() error {
	result, err := stream.reply.translated(stream.api, stream.metadata)
	if err != nil || stream.block.Type != "" {
		return errMessagesReply
	}

	stream.turn.remember(stream.reply)
	if stream.api == ChatAPI {
		finish, _, _ := stream.reply.finish()
		stream.chat(map[string]any{}, finish)
		_, stream.err = io.WriteString(stream.out, "data: [DONE]\n\n")
	} else {
		result["created_at"] = stream.created
		stream.emit("response."+result["status"].(string), map[string]any{"response": result})
	}

	return stream.err
}

func (stream *messagesStream) accept(event messagesEvent) error {
	if event.Type == "ping" {
		return nil
	}

	if event.Type == "message_start" {
		if stream.reply.ID != "" || event.Message.ID == "" || len(event.Message.Content) != 0 || !event.Message.Usage.valid() {
			return errMessagesReply
		}

		stream.start(event.Message)
		return nil
	}

	if stream.reply.ID == "" {
		return errMessagesReply
	}

	switch event.Type {
	case "content_block_start", "content_block_delta", "content_block_stop":
		if stream.reply.Stop != "" || event.Index != stream.next {
			return errMessagesReply
		}

		return stream.content(event)
	case "message_delta":
		if stream.block.Type != "" {
			return errMessagesReply
		}

		if event.Delta.Stop != "" {
			stream.reply.Stop = event.Delta.Stop
			stream.reply.Sequence = event.Delta.Sequence
		}

		if event.Usage != nil && json.Unmarshal(event.Usage, &stream.reply.Usage) != nil {
			return errMessagesReply
		}
	case "message_stop":
		return stream.complete()
	}

	return nil
}

func (stream *messagesStream) content(event messagesEvent) error {
	start := event.Type == "content_block_start"
	stop := event.Type == "content_block_stop"
	if start != (stream.block.Type == "") {
		return errMessagesReply
	}

	if start {
		stream.block = event.Block
		stream.fragment.Reset()
		stream.signature.Reset()
	}

	block := stream.block
	if stop {
		stream.block = messageBlock{}
		stream.next++
	}

	var delta string
	switch block.Type {
	case "thinking", "redacted_thinking":
		if start {
			if block.Thinking != nil {
				stream.fragment.WriteString(*block.Thinking)
			}

			stream.signature.WriteString(block.Signature)
		} else if stop {
			if block.Type == "thinking" {
				block.Thinking, block.Signature = new(stream.fragment.String()), stream.signature.String()
			}

			stream.reply.Content = append(stream.reply.Content, block)
		} else {
			stream.fragment.WriteString(event.Delta.Thinking)
			stream.signature.WriteString(event.Delta.Signature)
		}

		return nil
	case "text":
		if start {
			delta = block.Text
		} else if !stop {
			if event.Delta.Type != "text_delta" {
				return errMessagesReply
			}

			delta = event.Delta.Text
		}
	case "tool_use":
		if block.Name == "" || block.ID == "" || !start && !stop && event.Delta.Type != "input_json_delta" {
			return errMessagesReply
		}

		delta = event.Delta.JSON
		if stop && stream.fragment.Len() == 0 {
			delta = string(block.Input)
		}
	default:
		return errMessagesReply
	}

	stream.fragment.WriteString(delta)
	if stop {
		if block.Type == "text" {
			block.Text = stream.fragment.String()
		} else {
			block.Input = bytes.Clone(stream.fragment.Bytes())
			if !json.Valid(block.Input) || block.Input[0] != '{' {
				return errMessagesReply
			}
		}
	}

	stream.writeBlock(block, delta, start, stop)
	return stream.err
}

func (stream *messagesStream) writeBlock(block messageBlock, delta string, start, stop bool) {
	if stream.api == ChatAPI {
		if block.Type == "text" && delta != "" {
			stream.chat(map[string]any{"content": delta}, nil)
		} else if block.Type == "tool_use" && (start || delta != "") {
			function := map[string]any{"arguments": delta}
			call := map[string]any{"index": stream.calls, "function": function}
			if start {
				call["id"], call["type"], function["name"] = block.ID, "function", block.Name
			}

			stream.chat(map[string]any{"tool_calls": []any{call}}, nil)
		}
	} else {
		stream.responseBlock(block, stream.visible, delta, start, stop)
	}

	if stop {
		stream.visible++
		stream.reply.Content = append(stream.reply.Content, block)
		if block.Type == "tool_use" {
			stream.calls++
		}
	}
}

func (stream *messagesStream) responseBlock(block messageBlock, index int, delta string, start, stop bool) {
	item := stream.reply.outputItem(block, index, "completed")
	fields := map[string]any{"output_index": index, "item_id": item["id"]}
	if start {
		item["status"] = "in_progress"
		if block.Type == "text" {
			item["content"] = []any{}
		} else {
			item["arguments"] = ""
		}

		stream.emit("response.output_item.added", map[string]any{"output_index": index, "item": item})
	}

	kind := "response.function_call_arguments"
	if block.Type == "text" {
		kind = "response.output_text"
		fields["content_index"] = 0
		if start {
			fields["part"] = map[string]any{"type": "output_text", "text": "", "annotations": []any{}}
			stream.emit("response.content_part.added", fields)
			delete(fields, "part")
		}
	}

	if delta != "" {
		fields["delta"] = delta
		stream.emit(kind+".delta", fields)
		delete(fields, "delta")
	}

	if stop {
		if block.Type == "text" {
			fields["text"] = block.Text
			stream.emit(kind+".done", fields)
			delete(fields, "text")
			fields["part"] = item["content"].([]any)[0]
			stream.emit("response.content_part.done", fields)
		} else {
			fields["arguments"] = string(block.Input)
			stream.emit(kind+".done", fields)
		}

		stream.emit("response.output_item.done", map[string]any{"output_index": index, "item": item})
	}
}

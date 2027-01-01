package gateway

import (
	"bufio"
	"crypto/rand"
	"encoding/binary"
	"encoding/json"
	"io"
	"net/http"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws/protocol/eventstream"
	"github.com/heucuva/llmgw/internal/codec"
)

func (generation *bedrockGeneration) stream(api string, response *http.Response) {
	source := response.Body
	reader, writer := io.Pipe()
	response.Body = messagesBody{reader, source}
	response.ContentLength = -1
	response.Header.Del("Content-Length")
	response.Header.Set("Content-Type", "text/event-stream")
	go func() {
		defer writer.Close()
		stream := messagesStream{api: api, out: writer, created: time.Now().Unix()}
		if code := generation.readStream(source, &stream); code != "" {
			stream.fail(code, errBedrockReply)
		}
	}()
}

func (generation *bedrockGeneration) readStream(source io.Reader, stream *messagesStream) string {
	const invalid = "upstream_error"
	settings := generation.worker.settings()
	input := &io.LimitedReader{R: source, N: int64(settings.ReplyBytes) + 1}
	reader := bufio.NewReader(input)
	decoder := eventstream.NewDecoder()
	var metadata bool
	for {
		prefix, err := reader.Peek(4)
		if err == io.EOF && len(prefix) == 0 {
			break
		}

		if err != nil || metadata || input.N == 0 || int64(binary.BigEndian.Uint32(prefix)) > int64(settings.EventBytes) {
			return invalid
		}

		frame, err := decoder.Decode(reader, nil)
		if err != nil || input.N == 0 {
			return invalid
		}

		if frame.Headers.Get(":message-type") != eventstream.StringValue("event") {
			if frame.Headers.Get(":exception-type") == eventstream.StringValue("throttlingException") {
				return "rate_limit_error"
			}

			return invalid
		}

		kind, ok := frame.Headers.Get(":event-type").(eventstream.StringValue)
		if !ok || stream.reply.ID == "" && kind != "messageStart" || stream.reply.Stop != "" && kind != "metadata" {
			return invalid
		}

		var event struct {
			Role              string
			ContentBlockIndex *int
			Delta             json.RawMessage
			StopReason        string
			Usage             *bedrockUsage
		}
		if json.Unmarshal(frame.Payload, &event) != nil {
			return invalid
		}

		switch kind {
		case "messageStart":
			if stream.reply.ID != "" || event.Role != "assistant" {
				return invalid
			}

			stream.start(messagesReply{Model: generation.worker.Model, ID: "bedrock_" + rand.Text()})

		case "contentBlockDelta":
			var delta struct {
				Text *string `json:"text"`
			}
			if event.ContentBlockIndex == nil || *event.ContentBlockIndex != stream.visible || codec.Decode(event.Delta, &delta) != nil || delta.Text == nil {
				return invalid
			}

			if *delta.Text != "" {
				stream.writeBlock(messageBlock{Type: "text"}, *delta.Text, stream.fragment.Len() == 0, false)
				stream.fragment.WriteString(*delta.Text)
			}

		case "contentBlockStop":
			if event.ContentBlockIndex == nil || *event.ContentBlockIndex != stream.visible || stream.fragment.Len() == 0 {
				return invalid
			}

			stream.writeBlock(messageBlock{Type: "text", Text: stream.fragment.String()}, "", false, true)
			stream.fragment.Reset()

		case "messageStop":
			stream.reply.Stop = bedrockStop(event.StopReason)
			if stream.reply.Stop == "" || stream.fragment.Len() != 0 || stream.visible == 0 && stream.reply.Stop == "end_turn" {
				return invalid
			}

		case "metadata":
			if stream.reply.Stop == "" {
				return invalid
			}

			stream.reply.Usage, err = event.Usage.translated()
			if err != nil {
				return invalid
			}

			metadata = true

		default:
			return invalid
		}

		if stream.err != nil {
			return invalid
		}
	}

	if input.N == 0 || !metadata || stream.complete() != nil {
		return invalid
	}

	return ""
}

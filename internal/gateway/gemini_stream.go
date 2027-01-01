package gateway

import (
	"crypto/rand"
	"encoding/json"
	"io"
	"net/http"
	"time"

	"github.com/tmaxmax/go-sse"
)

func (generation *geminiGeneration) stream(api string, response *http.Response) {
	source := response.Body
	reader, writer := io.Pipe()
	response.Body = messagesBody{reader, source}
	response.ContentLength = -1
	response.Header.Del("Content-Length")
	go func() {
		defer writer.Close()
		stream := messagesStream{api: api, out: writer, created: time.Now().Unix()}
		if code := generation.readStream(source, &stream); code != "" {
			stream.fail(code, errGeminiReply)
		}
	}()
}

func (generation *geminiGeneration) readStream(source io.Reader, stream *messagesStream) string {
	const invalid = "upstream_error"
	settings := generation.worker.settings()
	input := &io.LimitedReader{R: source, N: int64(settings.ReplyBytes) + 1}
	var original []messageBlock
	var pending []messageBlock
	var id string
	for event, err := range sse.Read(input, &sse.ReadConfig{MaxEventSize: int(settings.EventBytes)}) {
		var native geminiReply
		if err != nil || input.N == 0 || json.Unmarshal([]byte(event.Data), &native) != nil {
			return invalid
		}

		if native.Error != nil {
			return native.Error.code(native.Error.Code)
		}

		blocks, stop, err := generation.blocks(native)
		if err != nil || len(native.Candidates) == 0 && stop == "" && native.Usage == nil {
			return invalid
		}

		if native.ID != "" {
			if id != "" && id != native.ID {
				return invalid
			}

			id = native.ID
		}

		if stream.reply.ID == "" {
			reply := messagesReply{ID: id, Model: generation.worker.Model}
			if reply.ID == "" {
				reply.ID = "gemini_" + rand.Text()
			}

			stream.start(reply)
		}

		if native.Usage != nil {
			stream.reply.Usage, err = native.Usage.translated()
			if err != nil {
				return invalid
			}
		}

		if stream.reply.Stop != "" {
			if len(native.Candidates) != 0 || stop != "" {
				return invalid
			}

			continue
		}

		stream.reply.Stop = stop
		original = append(original, blocks...)
		for _, block := range blocks {
			if block.Type == "thinking" || block.Type == "text" && block.Text == "" {
				continue
			}

			if block.Type == "tool_use" || len(pending) > 0 {
				pending = append(pending, block)
				continue
			}

			stream.writeBlock(messageBlock{Type: "text"}, block.Text, stream.fragment.Len() == 0, false)
			stream.fragment.WriteString(block.Text)
		}

		if stream.err != nil {
			return invalid
		}
	}

	if input.N == 0 || stream.reply.Stop == "" || stream.reply.Stop == "end_turn" && stream.fragment.Len() == 0 {
		return invalid
	}

	if stream.fragment.Len() > 0 {
		stream.writeBlock(messageBlock{Type: "text", Text: stream.fragment.String()}, "", false, true)
	}

	if stream.reply.Stop == "tool_use" {
		for _, block := range pending {
			delta := block.Text
			if block.Type == "tool_use" {
				delta = string(block.Input)
			}

			stream.writeBlock(block, delta, true, true)
		}

		if stream.err == nil {
			generation.worker.messagesTurn.remember(messagesReply{Stop: "tool_use", Content: original})
		}
	}

	if stream.complete() != nil {
		return invalid
	}

	return ""
}

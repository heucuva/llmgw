package gateway

import (
	"bufio"
	"crypto/rand"
	"encoding/json"
	"errors"
	"io"
	"mime"
	"net/http"
	"net/netip"
	"net/url"
	"regexp"
	"slices"
	"strings"
)

const OllamaChat = "ollama-chat"

var (
	ollamaModel    = regexp.MustCompile(`^([a-zA-Z0-9][a-zA-Z0-9._-]*/)*[a-zA-Z0-9][a-zA-Z0-9._-]*(:[a-zA-Z0-9][a-zA-Z0-9._-]*)?$`)
	errOllamaInput = errors.New("native Ollama Chat requires text messages and supported generation options")
	errOllamaReply = errors.New("invalid or unsupported Ollama Chat reply")
)

func (worker Endpoint) validateOllama() error {
	base, err := url.Parse(worker.BaseURL)
	if err != nil || base.Scheme != "http" && base.Scheme != "https" || worker.BaseURL != base.Scheme+"://"+base.Host {
		return errors.New("native Ollama requires an HTTP(S) server URL without a path, credentials, query or fragment")
	}

	address, err := netip.ParseAddrPort(base.Host)
	if err != nil || address.Port() == 0 || address.Addr().Zone() != "" || !address.Addr().IsLoopback() || address.String() != base.Host {
		return errors.New("native Ollama requires a numeric loopback address and port")
	}

	model := strings.ToLower(worker.Model)
	if worker.Remote || worker.Account != "" || worker.KeyEnv != "" || !ollamaModel.MatchString(model) ||
		strings.HasSuffix(model, ":cloud") || strings.HasSuffix(model, "-cloud") {
		return errors.New("native Ollama requires a local model and no credentials")
	}

	if worker.NPU != nil || worker.IsClassifier() || worker.Vision ||
		!slices.Equal(worker.APIs, []string{ChatAPI}) || worker.ReasoningEffort != "" || len(worker.ReasoningEfforts) != 0 {
		return errors.New("native Ollama requires Chat only, without vision or reasoning overrides")
	}

	return nil
}

type ollamaGeneration struct {
	worker    Endpoint
	streaming bool
	tools     []planTool
	serial    bool
}

func (generation *ollamaGeneration) payload(api string, data []byte) ([]byte, error) {
	worker := generation.worker
	if err := worker.validateOllama(); err != nil {
		return nil, err
	}

	var body map[string]json.RawMessage
	if api != ChatAPI || json.Unmarshal(data, &body) != nil {
		return nil, errOllamaInput
	}

	turns, ok := generation.messages(body)
	if !ok || !worker.nativeTextInput(api, body) {
		return nil, errOllamaInput
	}

	if raw := body["stream"]; raw != nil && json.Unmarshal(raw, &generation.streaming) != nil {
		return nil, errOllamaInput
	}

	options := make(map[string]any)
	limit, err := worker.nativeLimit(body)
	if err != nil {
		return nil, errOllamaInput
	}

	if limit > 0 {
		options["num_predict"] = limit
	}

	for _, field := range []string{"temperature", "top_p"} {
		if raw := body[field]; raw != nil {
			var value float64
			if string(raw) == "null" || json.Unmarshal(raw, &value) != nil || value < 0 || field == "top_p" && value > 1 {
				return nil, errOllamaInput
			}

			options[field] = value
		}
	}

	if raw := body["stop"]; raw != nil && string(raw) != "null" {
		stops, ok := nativeStops(raw)
		if !ok {
			return nil, errOllamaInput
		}

		options["stop"] = stops
	}

	payload := map[string]any{"model": worker.Model, "messages": turns, "stream": generation.streaming, "options": options}
	if len(generation.tools) != 0 {
		payload["tools"] = generation.tools
	}

	return json.Marshal(payload)
}

type ollamaEvent struct {
	Error   json.RawMessage `json:"error"`
	Done    *bool           `json:"done"`
	Reason  string          `json:"done_reason"`
	Input   *int            `json:"prompt_eval_count"`
	Output  *int            `json:"eval_count"`
	Message struct {
		Role    string            `json:"role"`
		Content *string           `json:"content"`
		Calls   []json.RawMessage `json:"tool_calls"`
		Images  []json.RawMessage `json:"images"`
	} `json:"message"`
}

func (event ollamaEvent) accept(reply *messagesReply) bool {
	if event.Error != nil || event.Done == nil || reply.Stop != "" || event.Message.Role != "assistant" ||
		event.Message.Content == nil && len(event.Message.Calls) == 0 || len(event.Message.Images) > 0 {
		return false
	}

	if !*event.Done {
		return event.Reason == ""
	}

	switch event.Reason {
	case "stop":
		reply.Stop = "end_turn"
	case "length":
		reply.Stop = "max_tokens"
	default:
		return false
	}

	if event.Input == nil && event.Output == nil {
		return true
	}

	if event.Input == nil || event.Output == nil {
		return false
	}

	reply.Usage = &messagesUsage{Input: *event.Input, Output: *event.Output}
	return reply.Usage.valid()
}

func (generation *ollamaGeneration) response(response *http.Response) (*http.Response, error) {
	if response.StatusCode != http.StatusOK {
		defer response.Body.Close()
		return providerJSON(response, []byte(`{"error":{"type":"upstream_error","message":"Ollama Chat request failed"}}`)), nil
	}

	mediaType, _, err := mime.ParseMediaType(response.Header.Get("Content-Type"))
	if err != nil || generation.streaming && mediaType != "application/x-ndjson" || !generation.streaming && mediaType != "application/json" {
		response.Body.Close()
		return nil, errOllamaReply
	}

	if generation.streaming {
		translateTextStream(ChatAPI, response, generation.readStream, errOllamaReply)
		return response, nil
	}

	defer response.Body.Close()
	limit := int64(generation.worker.settings().ReplyBytes)
	data, err := io.ReadAll(io.LimitReader(response.Body, limit+1))
	var event ollamaEvent
	reply := messagesReply{Model: generation.worker.Model, ID: "ollama_" + rand.Text()}
	var batch ollamaBatch
	if err != nil || int64(len(data)) > limit || json.Unmarshal(data, &event) != nil || !event.accept(&reply) ||
		reply.Stop == "" || len(event.Message.Calls) != 0 && reply.Stop != "end_turn" {
		return nil, errOllamaReply
	}

	if !batch.add(event.Message.Calls) || !generation.finishBatch(batch, &reply) {
		return nil, errInvalidBatch
	}

	if text := event.Message.Content; text != nil && *text != "" {
		reply.Content = append([]messageBlock{{Type: "text", Text: *text}}, reply.Content...)
	}
	if reply.Stop == "end_turn" && len(reply.Content) == 0 {
		return nil, errOllamaReply
	}

	result, err := reply.translated(ChatAPI, nil)
	if err != nil {
		return nil, errOllamaReply
	}

	return providerJSON(response, planJSON(result)), nil
}

func (generation *ollamaGeneration) readStream(source io.Reader, stream *messagesStream) string {
	const invalid = "upstream_error"
	settings := generation.worker.settings()
	input := &io.LimitedReader{R: source, N: int64(settings.ReplyBytes) + 1}
	scanner := bufio.NewScanner(input)
	scanner.Buffer(nil, int(settings.EventBytes)+1)
	stream.start(messagesReply{Model: generation.worker.Model, ID: "ollama_" + rand.Text()})
	var batch ollamaBatch
	for scanner.Scan() {
		var event ollamaEvent
		if input.N == 0 || len(scanner.Bytes()) > int(settings.EventBytes) || json.Unmarshal(scanner.Bytes(), &event) != nil || !event.accept(&stream.reply) {
			return invalid
		}

		if len(event.Message.Calls) != 0 && len(generation.tools) == 0 || !batch.add(event.Message.Calls) {
			return invalid
		}

		if text := event.Message.Content; text != nil && *text != "" {
			stream.chat(map[string]any{"content": *text}, nil)
			if stream.err != nil {
				return invalid
			}
		}
	}

	if input.N == 0 || scanner.Err() != nil || !generation.finishBatch(batch, &stream.reply) || stream.reply.Stop == "end_turn" && !stream.opened {
		return invalid
	}

	for index, call := range batch.calls {
		delta := map[string]any{"index": index, "id": call.ID, "type": call.Type, "function": call.Function}
		stream.chat(map[string]any{"tool_calls": []any{delta}}, nil)
	}

	if stream.err != nil || stream.complete() != nil {
		return invalid
	}

	return ""
}

package gateway

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/json"
	jsonv2 "encoding/json/v2"
	"io"
	"net/http"
	"slices"
	"strings"
	"sync/atomic"
)

const messagesSDKVersion = "2026-10-21"

type messagesRequestKey struct{}

type messagesMetadata struct {
	opening  atomic.Pointer[json.RawMessage]
	terminal atomic.Pointer[messagesTerminal]
}

type messagesTerminal struct {
	reason   string
	sequence *string
}

type messagesWriter struct {
	controls   *messagesControls
	metadata   *messagesMetadata
	cancel     context.CancelFunc
	out        http.ResponseWriter
	model      string
	eventBytes int
	pipe       *io.PipeWriter
	done       chan struct{}
	header     http.Header
	status     int
	limit      int
	body       bytes.Buffer
	oversized  bool
}

func (writer *messagesWriter) Header() http.Header {
	return writer.header
}

func (writer *messagesWriter) WriteHeader(status int) {
	if writer.status != 0 {
		return
	}

	writer.status = status
	if status == http.StatusOK && strings.HasPrefix(writer.header.Get("Content-Type"), "text/event-stream") {
		writer.copyHeaders()
		reader, pipe := io.Pipe()
		writer.pipe, writer.done = pipe, make(chan struct{})
		go func() {
			defer close(writer.done)
			defer reader.Close()
			stream := listenerStream{out: writer.out, model: writer.model, metadata: writer.metadata}
			stream.read(reader, writer.limit, writer.eventBytes)
			if stream.err != nil || !stream.completed {
				writer.cancel()
			}

			io.Copy(io.Discard, reader)
		}()
	}
}

func (writer *messagesWriter) copyHeaders() {
	for _, header := range []string{"Retry-After", EndpointHeader, PoolHeader, WorkloadHeader, CategoryHeader, WorkflowHeader, ResumeHeader, RunIDHeader} {
		if value := writer.header.Get(header); value != "" {
			writer.out.Header().Set(header, value)
		}
	}
}

func (writer *messagesWriter) Flush() {}

func (writer *messagesWriter) close() {
	if writer.pipe != nil {
		writer.pipe.Close()
		<-writer.done
	}
}

func (writer *messagesWriter) Write(data []byte) (int, error) {
	if writer.status == 0 {
		writer.WriteHeader(http.StatusOK)
	}

	if writer.pipe != nil {
		return writer.pipe.Write(data)
	}

	if writer.body.Len() > writer.limit-len(data) {
		writer.oversized = true
		writer.cancel()
		return len(data), nil
	}

	return writer.body.Write(data)
}

func (handler *Handler) serveMessages(out http.ResponseWriter, req *http.Request) {
	settings := handler.router.workers.runtime
	data, err := io.ReadAll(http.MaxBytesReader(out, req.Body, int64(settings.RequestBytes)))
	if err != nil {
		messagesListenerError(out, http.StatusRequestEntityTooLarge, "request exceeds configured limit")
		return
	}

	var input messagesInput
	if jsonv2.Unmarshal(data, &input, jsonv2.RejectUnknownMembers(true)) != nil {
		messagesListenerError(out, http.StatusBadRequest, "invalid or unsupported Messages request")
		return
	}

	handler.mu.Lock()
	known := input.Model == ModelID || slices.Contains(handler.config.AnthropicAliases, input.Model)
	handler.mu.Unlock()
	if !known {
		messagesListenerError(out, http.StatusNotFound, "unknown model")
		return
	}

	count := req.URL.Path == "/v1/messages/count_tokens"
	controls, err := input.controls(req.Header.Get("Anthropic-Beta"))
	if err != nil || controls != nil && (!directInferenceHeaders(req.Header) || !controls.available(handler.config)) {
		messagesListenerError(out, http.StatusBadRequest, "requested native features require a compatible enabled direct worker")
		return
	}

	body, err := input.chat(count)
	if err != nil {
		messagesListenerError(out, http.StatusBadRequest, "invalid or unsupported Messages content")
		return
	}

	ctx, cancel := context.WithCancel(req.Context())
	defer cancel()
	internal := req.Clone(ctx)
	internal.Header.Del("Authorization")
	internal.Header.Del("X-Api-Key")
	internal.Header.Del("Anthropic-Beta")
	if controls != nil {
		internal.Header.Set(RunHeader, directFlow)
	}

	internal.Body = io.NopCloser(bytes.NewReader(body))
	internal.ContentLength = int64(len(body))
	if !count {
		internal.URL.Path = "/v1/" + ChatAPI
	}

	writer := messagesWriter{out: out, model: input.Model, header: make(http.Header), limit: int(settings.ReplyBytes), eventBytes: int(settings.EventBytes)}
	writer.cancel = cancel
	writer.controls = controls
	defer writer.close()
	handler.router.route(&writer, internal)
	if writer.pipe != nil {
		return
	}

	writer.copyHeaders()
	if writer.status >= http.StatusBadRequest {
		messagesListenerError(out, writer.status, http.StatusText(writer.status))
		return
	}

	if writer.oversized || writer.status != http.StatusOK {
		messagesListenerError(out, http.StatusBadGateway, "invalid or oversized upstream reply")
		return
	}

	out.Header().Set("Content-Type", "application/json")
	if count {
		out.Write(writer.body.Bytes())
		return
	}

	var completion struct {
		Choices []struct {
			Message planTurn
			Finish  string `json:"finish_reason"`
		}
		Usage *tokenUsage
	}
	if json.Unmarshal(writer.body.Bytes(), &completion) != nil || len(completion.Choices) != 1 {
		messagesListenerError(out, http.StatusBadGateway, "invalid worker response")
		return
	}

	choice := completion.Choices[0]
	blocks, err := messageContent(choice.Message.Content, "assistant")
	if err != nil {
		messagesListenerError(out, http.StatusBadGateway, "unsupported worker response")
		return
	}

	for _, call := range choice.Message.ToolCalls {
		args := bytes.TrimSpace([]byte(call.Function.Arguments))
		if call.ID == "" || call.Function.Name == "" || !json.Valid(args) || args[0] != '{' {
			messagesListenerError(out, http.StatusBadGateway, "invalid worker tool call")
			return
		}

		blocks = append(blocks, messageBlock{Type: "tool_use", ID: call.ID, Name: call.Function.Name, Input: args})
	}

	stop := writer.metadata.stop(choice.Finish, len(choice.Message.ToolCalls) > 0)
	if input.Stream {
		stream := listenerStream{out: out, model: input.Model, initial: completion.Usage}
		for _, block := range blocks {
			if block.Type == "text" {
				stream.text(block.Text)
			} else {
				stream.tool(block.ID, block.Name, []string{string(block.Input)})
			}
		}

		stream.finish(stop, completion.Usage)
		return
	}

	result := newListenerMessage(input.Model, blocks, completion.Usage)
	result["stop_reason"], result["stop_sequence"] = stop.reason, stop.sequence
	json.NewEncoder(out).Encode(result)
}

func (metadata *messagesMetadata) stop(finish string, tools bool) messagesTerminal {
	if metadata != nil && !tools {
		if stop := metadata.terminal.Load(); stop != nil {
			switch {
			case finish == "stop" && stop.reason == "stop_sequence":
				return *stop
			case finish == "length" && stop.reason == "model_context_window_exceeded", finish == "pause_turn" && stop.reason == "pause_turn":
				return messagesTerminal{reason: stop.reason}
			}
		}
	}

	switch finish {
	case "length":
		return messagesTerminal{reason: "max_tokens"}
	case "content_filter":
		return messagesTerminal{reason: "refusal"}
	}

	if tools {
		return messagesTerminal{reason: "tool_use"}
	}

	return messagesTerminal{reason: "end_turn"}
}

func newListenerMessage(model string, content []messageBlock, usage *tokenUsage) map[string]any {
	if content == nil {
		content = []messageBlock{}
	}

	return map[string]any{
		"id": "msg_" + rand.Text(), "type": "message", "role": "assistant", "model": model,
		"content": content, "stop_reason": nil, "stop_sequence": nil, "usage": listenerUsage(usage),
	}
}

func listenerUsage(usage *tokenUsage) map[string]any {
	tokens, _ := usage.billableTokens()
	result := map[string]any{
		"input_tokens": tokens.input, "output_tokens": tokens.output, "cache_read_input_tokens": tokens.cached,
		"cache_creation_input_tokens": tokens.writes + tokens.writes5m + tokens.writes1h + tokens.writes12h,
	}
	if tokens.writes5m != 0 || tokens.writes1h != 0 {
		result["cache_creation"] = map[string]int64{"ephemeral_5m_input_tokens": tokens.writes5m, "ephemeral_1h_input_tokens": tokens.writes1h}
	}

	return result
}

func messagesSurface(next http.Handler) http.Handler {
	return http.HandlerFunc(func(out http.ResponseWriter, req *http.Request) {
		path := req.URL.Path
		messages := req.Method == http.MethodPost && (path == "/v1/messages" || path == "/v1/messages/count_tokens")
		models := req.Method == http.MethodGet && req.Header.Values("Anthropic-Version") != nil &&
			(path == "/v1/models" || strings.HasPrefix(path, "/v1/models/"))
		if !messages && !models {
			next.ServeHTTP(out, req)
			return
		}

		out.Header().Set("Request-Id", "req_"+rand.Text())
		out.Header().Set("Cache-Control", "no-store")
		version := req.Header.Get("Anthropic-Version")
		betas := req.Header.Values("Anthropic-Beta")
		if len(req.Header.Values("Anthropic-Version")) != 1 || version != anthropicVersion && version != messagesSDKVersion ||
			len(betas) > 0 && (models || len(betas) != 1 || !reviewedBetas(betas[0])) {
			messagesListenerError(out, http.StatusBadRequest, "unsupported Anthropic version or beta feature")
			return
		}

		keys := req.Header.Values("X-Api-Key")
		req.Header.Del("X-Api-Key")
		auth := req.Header.Values("Authorization")
		if len(keys) > 1 || len(auth) > 1 || len(keys) != 0 && len(auth) != 0 {
			messagesListenerError(out, http.StatusBadRequest, "use a single listener credential")
			return
		}

		if len(keys) == 1 {
			req.Header.Set("Authorization", "Bearer "+keys[0])
		}

		next.ServeHTTP(out, req.WithContext(context.WithValue(req.Context(), messagesRequestKey{}, true)))
	})
}

func listenerError(out http.ResponseWriter, req *http.Request, status int, message string) {
	if req.Method == http.MethodGet && (req.URL.Path == livePath || req.URL.Path == readyPath) {
		out.WriteHeader(status)
		return
	}

	if req.Context().Value(messagesRequestKey{}) != nil {
		messagesListenerError(out, status, message)
		return
	}

	writeError(out, status, message)
}

func messagesListenerError(out http.ResponseWriter, status int, message string) {
	kind := "api_error"
	switch status {
	case http.StatusBadRequest, http.StatusUnprocessableEntity:
		kind = "invalid_request_error"
	case http.StatusUnauthorized:
		kind = "authentication_error"
	case http.StatusForbidden:
		kind = "permission_error"
	case http.StatusNotFound:
		kind = "not_found_error"
	case http.StatusRequestEntityTooLarge:
		kind = "request_too_large"
	case http.StatusTooManyRequests:
		kind = "rate_limit_error"
	case http.StatusServiceUnavailable:
		kind = "overloaded_error"
	}

	out.Header().Set("Content-Type", "application/json")
	out.WriteHeader(status)
	json.NewEncoder(out).Encode(map[string]any{
		"type": "error", "request_id": out.Header().Get("Request-Id"), "error": map[string]string{"type": kind, "message": message},
	})
}

func messagesModels(out http.ResponseWriter, req *http.Request, aliases []string) {
	out.Header().Set("Content-Type", "application/json")
	var models []map[string]string
	for _, name := range append([]string{ModelID}, aliases...) {
		model := map[string]string{"id": name, "type": "model", "display_name": name, "created_at": "1970-01-01T00:00:00Z"}
		if req.PathValue("model") == name {
			json.NewEncoder(out).Encode(model)
			return
		}

		models = append(models, model)
	}

	if req.PathValue("model") != "" {
		messagesListenerError(out, http.StatusNotFound, "unknown model")
		return
	}

	json.NewEncoder(out).Encode(map[string]any{"data": models, "has_more": false, "first_id": ModelID, "last_id": models[len(models)-1]["id"]})
}

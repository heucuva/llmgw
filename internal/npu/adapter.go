package npu

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/tmaxmax/go-sse"
)

const (
	maxRequest       = 8 << 20
	maxBufferedReply = 16 << 20
)

func (service *Service) modelInfo() (map[string]any, error) {
	path := service.launch.path
	info, err := os.Stat(path)
	if err != nil {
		return nil, err
	}

	digest := strings.TrimPrefix(filepath.Base(path), "sha256-")
	if !modelDigest.MatchString("sha256:" + digest) {
		file, err := os.Open(path)
		if err != nil {
			return nil, err
		}

		defer file.Close()
		hash := sha256.New()
		if _, err := io.Copy(hash, file); err != nil {
			return nil, err
		}

		digest = hex.EncodeToString(hash.Sum(nil))
	}

	details := map[string]any{"format": "gguf"}
	if service.meta.Params > 0 {
		details["parameter_size"] = fmt.Sprintf("%.2fM", float64(service.meta.Params)/1e6)
	}

	if service.meta.Type != nil {
		details["quantization_level"] = service.meta.Type
	}

	return map[string]any{
		"name": service.Name(), "model": service.Name(), "size": info.Size(), "digest": digest,
		"modified_at": info.ModTime().UTC(), "details": details, "context_length": service.meta.Context,
	}, nil
}

func reply(out http.ResponseWriter, status int, data any) {
	out.Header().Set("Content-Type", "application/json")
	out.WriteHeader(status)
	json.NewEncoder(out).Encode(data)
}

func (service *Service) Handler(tokens int) (http.Handler, error) {
	model, err := service.modelInfo()
	if err != nil {
		return nil, err
	}

	mux := http.NewServeMux()
	mux.HandleFunc("GET /{$}", func(out http.ResponseWriter, req *http.Request) {
		io.WriteString(out, "Ollama is running")
	})
	mux.HandleFunc("GET /api/version", func(out http.ResponseWriter, req *http.Request) {
		reply(out, http.StatusOK, map[string]string{"version": "0.0.0-winnpu"})
	})
	mux.HandleFunc("GET /v1/models", func(out http.ResponseWriter, req *http.Request) {
		reply(out, http.StatusOK, map[string]any{"object": "list", "data": []map[string]string{{"id": service.Name(), "object": "model"}}})
	})
	mux.HandleFunc("GET /api/tags", func(out http.ResponseWriter, req *http.Request) {
		reply(out, http.StatusOK, map[string]any{"models": []any{model}})
	})
	mux.HandleFunc("GET /api/ps", func(out http.ResponseWriter, req *http.Request) {
		loaded := maps.Clone(model)
		loaded["expires_at"] = "9999-12-31T00:00:00Z"
		reply(out, http.StatusOK, map[string]any{"models": []any{loaded}})
	})
	for _, path := range []string{chatPath, "/chat/completions", "/api/chat", "/api/generate", "/api/show"} {
		mux.HandleFunc("POST "+path, func(out http.ResponseWriter, req *http.Request) {
			service.handle(out, req, tokens, model["details"])
		})
	}

	return mux, nil
}

func (service *Service) handle(out http.ResponseWriter, req *http.Request, tokens int, details any) {
	settings := service.launch.config.WithDefaults()
	data, err := io.ReadAll(http.MaxBytesReader(out, req.Body, int64(settings.RequestBytes)))
	var body map[string]json.RawMessage
	var request struct {
		Model  string
		Name   string
		Stream *bool
	}
	if err != nil || json.Unmarshal(data, &body) != nil || body == nil || json.Unmarshal(data, &request) != nil {
		reply(out, http.StatusBadRequest, map[string]string{"error": "expected a JSON object within the configured request size"})
		return
	}

	name := service.Name()
	if request.Model == "" {
		request.Model = request.Name
	}

	if request.Model != name && request.Model != strings.TrimSuffix(name, ":latest") {
		reply(out, http.StatusNotFound, map[string]string{"error": "model not loaded"})
		return
	}

	if req.URL.Path == "/api/show" {
		reply(out, http.StatusOK, map[string]any{"capabilities": []string{"completion"}, "details": details})
		return
	}

	if body["stream"] != nil && request.Stream == nil {
		reply(out, http.StatusBadRequest, map[string]string{"error": "stream must be a boolean"})
		return
	}

	openAI := req.URL.Path == chatPath || req.URL.Path == "/chat/completions"
	path := chatPath
	chat := req.URL.Path == "/api/chat"
	if !openAI {
		path, body, err = completion(data, body, chat, tokens)
		if err != nil {
			reply(out, http.StatusBadRequest, map[string]string{"error": err.Error()})
			return
		}

		if body == nil {
			frame := ollamaFrame(name, chat, "", true)
			frame["done_reason"] = "load"
			reply(out, http.StatusOK, frame)
			return
		}
	}

	body["model"], _ = json.Marshal(name)
	payload, _ := json.Marshal(body)
	response, err := service.post(req.Context(), path, payload)
	if err != nil {
		reply(out, http.StatusBadGateway, map[string]string{"error": "NPU worker request failed"})
		return
	}

	defer response.Body.Close()
	if openAI {
		contentType := response.Header.Get("Content-Type")
		if contentType == "" {
			contentType = "application/json"
		}

		out.Header().Set("Content-Type", contentType)
		out.WriteHeader(response.StatusCode)
		var dest io.Writer = out
		if strings.HasPrefix(contentType, "text/event-stream") {
			dest = flushWriter{out}
		}

		if _, err := io.Copy(dest, response.Body); err != nil {
			panic(http.ErrAbortHandler)
		}

		return
	}

	if response.StatusCode != http.StatusOK {
		message, _ := io.ReadAll(io.LimitReader(response.Body, int64(settings.ProbeBytes)))
		reply(out, response.StatusCode, map[string]string{"error": string(message)})
		return
	}

	stream := request.Stream == nil || *request.Stream
	if err := settings.relayOllama(out, response.Body, name, chat, stream); err != nil {
		failure := map[string]string{"error": "NPU completion interrupted"}
		if stream {
			json.NewEncoder(out).Encode(failure)
		} else {
			reply(out, http.StatusBadGateway, failure)
		}
	}
}

func completion(data []byte, fields map[string]json.RawMessage, chat bool, tokens int) (string, map[string]json.RawMessage, error) {
	var input struct {
		Options                map[string]json.RawMessage
		Format                 json.RawMessage
		Tools, Images, Context []json.RawMessage
		Raw                    bool
		Prompt, System         string
		Messages               []struct {
			Content *string
			Images  []json.RawMessage
		}
	}
	if json.Unmarshal(data, &input) != nil || len(input.Tools)+len(input.Images)+len(input.Context) != 0 {
		return "", nil, errors.New("expected a text-only Ollama request")
	}

	body := make(map[string]json.RawMessage)
	for _, key := range []string{"temperature", "top_k", "top_p", "min_p", "seed", "repeat_penalty", "stop"} {
		if value := input.Options[key]; value != nil {
			body[key] = value
		}
	}

	body["max_tokens"] = input.Options["num_predict"]
	if body["max_tokens"] == nil {
		body["max_tokens"], _ = json.Marshal(tokens)
	}

	body["stream"] = json.RawMessage("true")
	switch string(input.Format) {
	case "", "null", `""`:
	case `"json"`:
		body["response_format"] = json.RawMessage(`{"type":"json_object"}`)
	default:
		if input.Format[0] != '{' {
			return "", nil, errors.New("format must be json or a JSON schema")
		}

		body["response_format"], _ = json.Marshal(map[string]any{"type": "json_schema", "json_schema": map[string]any{"name": "response", "schema": input.Format}})
	}

	if chat {
		if string(fields["messages"]) == "null" {
			return "", nil, errors.New("expected a list of text messages")
		}

		if len(input.Messages) == 0 {
			return "", nil, nil
		}

		for _, message := range input.Messages {
			if message.Content == nil || len(message.Images) != 0 {
				return "", nil, errors.New("expected text messages without images")
			}
		}

		body["messages"] = fields["messages"]
	} else if string(fields["prompt"]) == "null" {
		return "", nil, errors.New("prompt must be text")
	} else if input.Prompt == "" {
		return "", nil, nil
	} else if input.Raw {
		body["prompt"], _ = json.Marshal(input.Prompt)
		return completionPath, body, nil
	} else {
		var messages []map[string]string
		if input.System != "" {
			messages = append(messages, map[string]string{"role": "system", "content": input.System})
		}

		messages = append(messages, map[string]string{"role": "user", "content": input.Prompt})
		body["messages"], _ = json.Marshal(messages)
	}

	return chatPath, body, nil
}

type flushWriter struct{ http.ResponseWriter }

func (out flushWriter) Write(data []byte) (int, error) {
	written, err := out.ResponseWriter.Write(data)
	if err == nil {
		err = http.NewResponseController(out.ResponseWriter).Flush()
	}

	return written, err
}

func ollamaFrame(name string, chat bool, text string, done bool) map[string]any {
	frame := map[string]any{"model": name, "created_at": time.Now().UTC(), "done": done}
	if chat {
		frame["message"] = map[string]string{"role": "assistant", "content": text}
	} else {
		frame["response"] = text
	}

	return frame
}

func (config Config) relayOllama(out http.ResponseWriter, src io.Reader, name string, chat, stream bool) error {
	if stream {
		out.Header().Set("Content-Type", "application/x-ndjson")
	}

	encoder := json.NewEncoder(flushWriter{out})
	var content strings.Builder
	var reason string
	var metrics struct {
		Prompt   int     `json:"prompt_n"`
		Output   int     `json:"predicted_n"`
		PromptMS float64 `json:"prompt_ms"`
		OutputMS float64 `json:"predicted_ms"`
	}
	for event, err := range sse.Read(src, &sse.ReadConfig{MaxEventSize: int(config.EventBytes)}) {
		if err != nil {
			return err
		}

		if event.Data == "[DONE]" {
			break
		}

		var packet struct {
			Error   json.RawMessage
			Timings json.RawMessage
			Choices []struct {
				Text   string
				Delta  struct{ Content string }
				Finish string `json:"finish_reason"`
			}
		}
		if json.Unmarshal([]byte(event.Data), &packet) != nil || packet.Error != nil && string(packet.Error) != "null" {
			return errors.New("invalid NPU event")
		}

		if packet.Timings != nil {
			json.Unmarshal(packet.Timings, &metrics)
		}

		for _, choice := range packet.Choices {
			if choice.Finish != "" {
				reason = choice.Finish
			}

			text := choice.Text
			if text == "" {
				text = choice.Delta.Content
			}

			if !stream {
				if len(text) > int(config.ReplyBytes)-content.Len() {
					return errors.New("NPU completion exceeds the buffered reply limit")
				}

				content.WriteString(text)
			} else if text != "" {
				if err := encoder.Encode(ollamaFrame(name, chat, text, false)); err != nil {
					return err
				}
			}
		}
	}

	if reason == "" {
		return io.ErrUnexpectedEOF
	}

	final := ollamaFrame(name, chat, content.String(), true)
	final["done_reason"], final["eval_count"], final["prompt_eval_count"] = reason, metrics.Output, metrics.Prompt
	final["eval_duration"] = int64(metrics.OutputMS * float64(time.Millisecond))
	final["prompt_eval_duration"] = int64(metrics.PromptMS * float64(time.Millisecond))
	if !stream {
		reply(out, http.StatusOK, final)
		return nil
	}

	return encoder.Encode(final)
}

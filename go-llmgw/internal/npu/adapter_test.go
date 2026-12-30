package npu

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestAdapterCancellation(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	stopped := make(chan struct{})
	backend := httptest.NewServer(http.HandlerFunc(func(out http.ResponseWriter, req *http.Request) {
		io.Copy(io.Discard, req.Body)
		out.Header().Set("Content-Type", "text/event-stream")
		io.WriteString(out, "data: {\"choices\":[{\"delta\":{\"content\":\"hi\"}}]}\n\n")
		http.NewResponseController(out).Flush()
		select {
		case <-req.Context().Done():
			close(stopped)

		case <-ctx.Done():
		}
	}))
	defer backend.Close()
	service := Service{launch: launcher{name: "tiny:latest"}, current: &worker{url: backend.URL}}
	adapter := httptest.NewServer(http.HandlerFunc(func(out http.ResponseWriter, req *http.Request) {
		service.handle(out, req, DefaultTokens, nil)
	}))
	defer adapter.Close()
	requestCtx, stop := context.WithCancel(ctx)
	defer stop()
	req, err := http.NewRequestWithContext(requestCtx, http.MethodPost, adapter.URL+"/api/generate", strings.NewReader(`{"model":"tiny","prompt":"hello"}`))
	if err != nil {
		t.Fatal(err)
	}

	response, err := adapter.Client().Do(req)
	if err != nil {
		t.Fatal(err)
	}

	defer response.Body.Close()
	var frame struct{ Response string }
	if json.NewDecoder(response.Body).Decode(&frame) != nil || frame.Response != "hi" {
		t.Fatal("first token was not flushed")
	}

	stop()
	select {
	case <-stopped:
	case <-ctx.Done():
		t.Fatal("client cancellation did not reach the NPU worker")
	}
}

func TestAdapter(t *testing.T) {
	const events = `data: {"choices":[{"delta":{"content":"hi"}}]}` + "\n\n" +
		`data: {"choices":[{"finish_reason":"stop"}],"timings":{"prompt_n":11,"predicted_n":2,"predicted_ms":1.5}}` + "\n\ndata: [DONE]\n\n"
	backend := httptest.NewServer(http.HandlerFunc(func(out http.ResponseWriter, req *http.Request) {
		var body map[string]json.RawMessage
		if req.Header.Get("Authorization") != "Bearer worker-only" || json.NewDecoder(req.Body).Decode(&body) != nil || string(body["model"]) != `"tiny:latest"` {
			t.Error("invalid adapter request")
		}

		if req.URL.Path == completionPath {
			if string(body["max_tokens"]) != "23" || body["prompt"] == nil || !strings.Contains(string(body["response_format"]), "json_schema") {
				t.Error("lost raw generation parameters")
			}
		} else if req.URL.Path != chatPath || body["messages"] == nil {
			t.Error("missing Chat input")
		}

		out.Header().Set("Content-Type", "text/event-stream")
		io.WriteString(out, events)
	}))
	defer backend.Close()
	path := filepath.Join(t.TempDir(), "tiny.gguf")
	if err := os.WriteFile(path, []byte("GGUF"), 0600); err != nil {
		t.Fatal(err)
	}

	service := Service{launch: launcher{path: path, name: "tiny:latest"}, current: &worker{url: backend.URL, key: "worker-only"}}
	handler, err := service.Handler(DefaultTokens)
	if err != nil {
		t.Fatal(err)
	}

	const chat = `{"model":"tiny","messages":[{"role":"user","content":"hey"}],"stream":true}`
	for _, test := range []struct {
		path, body, contains string
		status               int
	}{
		{"/", "", "Ollama is running", 200},
		{"/api/ps", "", "expires_at", 200},
		{"/api/version", "", "winnpu", 200},
		{"/api/tags", "", "tiny:latest", 200},
		{"/api/show", `{"name":"tiny"}`, "completion", 200},
		{"/api/chat", chat, `"content":"hi"`, 200},
		{"/api/chat", `{"model":"tiny","messages":null}`, "text messages", 400},
		{"/api/generate", `{"model":"tiny","prompt":null}`, "prompt must be text", 400},
		{chatPath, `{"model":"tiny","stream":null}`, "boolean", 400},
		{"/api/chat", `{"model":"tiny"}`, `"done_reason":"load"`, 200},
		{"/api/generate", `{"model":"tiny","prompt":"hello","stream":false}`, `"response":"hi"`, 200},
		{"/api/generate", `{"model":"tiny","raw":true,"prompt":"hello","format":{"type":"object"},"options":{"num_predict":23}}`, `"eval_duration":1500000`, 200},
		{"/api/generate", `{"model":"tiny","images":["unused"]}`, "text-only", 400},
		{"/api/chat", `{"model":"other"}`, "not loaded", 404},
		{chatPath, chat, events, 200},
		{"/chat/completions", chat, events, 200},
	} {
		method := http.MethodPost
		if test.body == "" {
			method = http.MethodGet
		}

		req := httptest.NewRequest(method, test.path, strings.NewReader(test.body))
		out := httptest.NewRecorder()
		handler.ServeHTTP(out, req)
		if out.Code != test.status || !strings.Contains(out.Body.String(), test.contains) {
			t.Errorf("%s: HTTP %d %s", test.path, out.Code, out.Body)
		}
	}
}

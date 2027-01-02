package gateway

import (
	"bufio"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestMessagesClaudeCode(t *testing.T) {
	binary := os.Getenv("LLMGW_CLAUDE_CODE_FIXTURE")
	if binary == "" {
		t.Skip("set LLMGW_CLAUDE_CODE_FIXTURE to an authorized Claude Code executable")
	}

	if !filepath.IsAbs(binary) {
		t.Fatal("expected absolute fixture path")
	}

	provider := httptest.NewServer(http.HandlerFunc(func(out http.ResponseWriter, req *http.Request) {
		switch req.URL.Path {
		case "/classifier/chat/completions":
			io.WriteString(out, `{"choices":[{"message":{"content":"{\"workload\":\"simple\"}"}}]}`)
		case "/v1/messages":
			var fields map[string]json.RawMessage
			if json.NewDecoder(req.Body).Decode(&fields) != nil || fields["thinking"] == nil || fields["output_config"] == nil ||
				fields["metadata"] != nil || !strings.Contains(req.Header.Get("Anthropic-Beta"), "claude-code-20250219") || req.Header.Get("X-Api-Key") != "" {
				t.Error("missing Claude Code controls or leaked listener metadata")
			}

			io.WriteString(out, `{"id":"msg_fixture","stop_reason":"end_turn","content":[{"type":"text","text":"loopback-reply-8421"}],"usage":{"input_tokens":5,"output_tokens":2}}`)
		case "/v1/messages/count_tokens":
			io.WriteString(out, `{"input_tokens":5}`)
		default:
			t.Errorf("unexpected path %s", req.URL.Path)
		}
	}))
	defer provider.Close()
	cfg := workloadOnlyConfig()
	cfg.AnthropicListener = true
	cfg.Model("classifier").BaseURL = provider.URL + "/classifier"
	cfg.Model(DefaultName).Target = Target{BaseURL: provider.URL, Model: "test", Protocol: AnthropicMessages, Anthropic: &AnthropicOptions{
		AdaptiveThinking: true, RequestCache: true, Betas: "claude-code-20250219,interleaved-thinking-2025-05-14,effort-2025-11-24",
	}}
	h, err := New(cfg)
	if err != nil {
		t.Fatal(err)
	}

	defer h.Close()
	listener := httptest.NewServer(h)
	defer listener.Close()
	ctx, cancel := context.WithTimeout(t.Context(), 45*time.Second)
	defer cancel()
	dir := t.TempDir()
	cmd := exec.CommandContext(ctx, binary, "--bare", "--no-session-persistence", "--strict-mcp-config", "--disable-slash-commands",
		"--tools", "", "--model", ModelID, "--system-prompt", "Answer the test.", "-p", "Send a test response.")
	cmd.Dir = dir
	cmd.Env = []string{"HOME=" + dir, "USERPROFILE=" + dir, "APPDATA=" + dir, "LOCALAPPDATA=" + dir,
		"TMP=" + dir, "TEMP=" + dir, "TMPDIR=" + dir, "CLAUDE_CONFIG_DIR=" + dir, "ANTHROPIC_BASE_URL=" + listener.URL,
		"ANTHROPIC_API_KEY=test-fixture", "CLAUDE_CODE_DISABLE_NONESSENTIAL_TRAFFIC=1", "DISABLE_AUTOUPDATER=1",
		"CLAUDE_CODE_DISABLE_EXPERIMENTAL_BETAS=1", "DISABLE_PROMPT_CACHING=1", "DISABLE_TELEMETRY=1",
		"HTTP_PROXY=http://127.0.0.1:1", "HTTPS_PROXY=http://127.0.0.1:1", "NO_PROXY=127.0.0.1"}
	output, err := cmd.CombinedOutput()
	if err != nil || !strings.Contains(string(output), "loopback-reply-8421") {
		t.Fatalf("Claude Code loopback: %v %.400s", err, output)
	}
}

func TestMessagesReviewedControls(t *testing.T) {
	const beta = "prompt-caching-2024-07-31"
	const body = `{"model":"llmgw","max_tokens":2048,"thinking":{"type":"enabled","budget_tokens":1024},
	"tools":[{"name":"lookup","input_schema":{"type":"object"},"cache_control":{"type":"ephemeral","ttl":"1h"}}],
	"system":[{"type":"text","text":"guide","cache_control":{"type":"ephemeral","ttl":"5m"}}],
	"messages":[{"role":"user","content":[{"type":"text","text":"hello","cache_control":{"type":"ephemeral"}}]}],
	"cache_control":{"type":"ephemeral"}}`
	provider := httptest.NewServer(http.HandlerFunc(func(out http.ResponseWriter, req *http.Request) {
		if req.URL.Path == "/classifier/"+ChatAPI {
			io.WriteString(out, `{"choices":[{"message":{"content":"{\"workload\":\"simple\"}"}}]}`)
			return
		}

		data, _ := io.ReadAll(req.Body)
		if req.Header.Get("Anthropic-Beta") != beta || !strings.Contains(string(data), `"budget_tokens":1024`) {
			t.Error("lost beta or thinking controls")
		}

		count := strings.Count(string(data), `"cache_control"`)
		if req.URL.Path == "/v1/messages/count_tokens" {
			if count != 0 {
				t.Error("count carried cache markers")
			}

			io.WriteString(out, `{"input_tokens":5}`)
			return
		}

		if req.URL.Path != "/v1/messages" || count != 4 {
			t.Errorf("wrong route or cache placement %s %d", req.URL.Path, count)
		}

		io.WriteString(out, `{"id":"msg_fixture","stop_reason":"end_turn","content":[{"type":"text","text":"answer"}],"usage":{"input_tokens":5,"output_tokens":2}}`)
	}))
	defer provider.Close()
	cfg := workloadOnlyConfig()
	cfg.AnthropicListener = true
	cfg.Model("classifier").BaseURL = provider.URL + "/classifier"
	cfg.Model(DefaultName).BaseURL = provider.URL + "/unapproved"
	options := &AnthropicOptions{AdaptiveThinking: true, Betas: beta}
	model := *cfg.Model(DefaultName)
	model.Name = "approved"
	model.Target = Target{BaseURL: provider.URL, Model: "native", Protocol: AnthropicMessages, Anthropic: options}
	cfg.Models = append(cfg.Models, model)
	group := cfg.Pool("simple")
	group.Members = append(group.Members, Member{Model: model.Name})
	call := func(handler *Handler, path, betas, input string, want int) {
		t.Helper()
		req := httptest.NewRequest("POST", "/v1/messages"+path, strings.NewReader(input))
		req.Header.Set("Anthropic-Version", anthropicVersion)
		req.Header.Set("Anthropic-Beta", betas)
		out := httptest.NewRecorder()
		handler.ServeHTTP(out, req)
		if out.Code != want {
			t.Fatalf("got %d want %d: %s", out.Code, want, out.Body.String())
		}
	}
	h, err := New(cfg)
	if err != nil {
		t.Fatal(err)
	}
	call(h, "", beta, body, 400)
	h.Close()
	options.RequestCache = true
	h, err = New(cfg)
	if err != nil {
		t.Fatal(err)
	}

	defer h.Close()
	for _, bad := range []string{"other", beta + "," + beta, "claude-code-20250219"} {
		call(h, "", bad, body, 400)
	}
	for _, bad := range []string{strings.Replace(body, "1h", "2h", 1), strings.Replace(body, "2048", "1024", 1),
		strings.Replace(body, `"cache_control":{"type":"ephemeral"}}`, `"cache_control":{"type":"ephemeral","ttl":"1h"}}`, 1)} {
		call(h, "", beta, bad, 400)
	}
	call(h, "", beta, body, 200)
	call(h, "/count_tokens", beta, strings.Replace(body, `"max_tokens":2048,`, "", 1), 200)
}

func TestMessagesListenerRoutes(t *testing.T) {
	for _, protocol := range []string{"", AnthropicMessages, GeminiGenerateContent} {
		server := httptest.NewServer(http.HandlerFunc(func(out http.ResponseWriter, req *http.Request) {
			switch req.URL.Path {
			case "/classifier/chat/completions":
				io.WriteString(out, `{"choices":[{"message":{"content":"{\"workload\":\"simple\"}"}}]}`)
			case "/v1/chat/completions":
				io.WriteString(out, `{"choices":[{"message":{"role":"assistant","content":"done"},"finish_reason":"stop"}],"usage":{"prompt_tokens":5,"completion_tokens":2}}`)
			case "/v1beta/models/fixture:generateContent":
				io.WriteString(out, `{"candidates":[{"content":{"parts":[{"text":"done"}]},"finishReason":"STOP"}],"usageMetadata":{"promptTokenCount":5,"candidatesTokenCount":2}}`)
			case "/v1beta/models/fixture:countTokens":
				data, _ := io.ReadAll(req.Body)
				if !strings.Contains(string(data), `"thinkingBudget":0`) || !strings.Contains(string(data), `"name":"lookup"`) {
					t.Error("missing native Gemini tool count settings")
				}

				io.WriteString(out, `{"totalTokens":5}`)
			case "/v1/messages":
				io.WriteString(out, `{"id":"msg_test","stop_reason":"end_turn","content":[{"type":"text","text":"done"}],"usage":{"input_tokens":5,"output_tokens":2}}`)
			case "/v1/messages/count_tokens":
				var count struct {
					Thinking struct{ Type string }
					Tools    []json.RawMessage
					Max      *int `json:"max_tokens"`
				}
				if json.NewDecoder(req.Body).Decode(&count) != nil || count.Thinking.Type != "disabled" || len(count.Tools) != 1 || count.Max != nil {
					t.Error("count did not use the prepared tool request")
				}

				io.WriteString(out, `{"input_tokens":5}`)
			default:
				t.Errorf("unexpected upstream path %s", req.URL.Path)
			}
		}))
		defer server.Close()
		config := workloadOnlyConfig()
		config.AnthropicListener = true
		config.Model("classifier").BaseURL = server.URL + "/classifier"
		config.Model(DefaultName).Target = Target{Model: "fixture", BaseURL: server.URL + "/v1", Protocol: protocol}
		if protocol == GeminiGenerateContent {
			config.Model(DefaultName).BaseURL = server.URL
		}

		config.Model(DefaultName).ChatToolReasoningEffort = "none"
		handler, err := New(config)
		if err != nil {
			t.Fatal(err)
		}

		defer handler.Close()
		for _, count := range []bool{false, true} {
			path := "/v1/messages"
			body := `{"model":"llmgw","messages":[{"role":"user","content":"hello"}]`
			if count {
				path += "/count_tokens"
				body += `,"tools":[{"name":"lookup","input_schema":{"type":"object"}}]`
			} else {
				body += `,"max_tokens":32`
			}

			out := httptest.NewRecorder()
			req := httptest.NewRequest("POST", path, strings.NewReader(body+`}`))
			req.Header.Set("Anthropic-Version", anthropicVersion)
			handler.ServeHTTP(out, req)
			if count && protocol == "" {
				if out.Code != 400 || !strings.Contains(out.Body.String(), "invalid_request_error") {
					t.Error("claimed an exact Chat count")
				}

				continue
			}

			var reply messagesReply
			if out.Code != 200 || json.Unmarshal(out.Body.Bytes(), &reply) != nil || !strings.Contains(out.Body.String(), `"input_tokens":5`) ||
				!count && (reply.Stop != "end_turn" || len(reply.Content) != 1 || reply.Content[0].Text != "done") {
				t.Fatalf("%s %s: %d %s", protocol, path, out.Code, out.Body)
			}
		}
	}
}

func TestMessagesListenerRejectsUnsupported(t *testing.T) {
	config := workloadOnlyConfig()
	server := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {
		t.Error("invalid input reached a worker")
	}))
	defer server.Close()
	config.Model("classifier").BaseURL = server.URL
	config.Model(DefaultName).BaseURL = server.URL
	for _, enabled := range []bool{false, true} {
		config.AnthropicListener = enabled
		handler, err := New(config)
		if err != nil {
			t.Fatal(err)
		}

		defer handler.Close()
		const tool = `{"name":"lookup","input_schema":{"type":"object"}}`
		for _, extra := range []string{
			`"tools":[` + tool + `],"tool_choice":{"type":"tool","name":"missing"}`,
			`"tools":[` + tool + `,` + tool + `]`,
			`"tools":[{"name":"invalid","input_schema":{"type":"string"}}]`,
			`"tool_choice":{"type":"any"}`,
			`"thinking":{"type":"adaptive"}`,
			`"cache_control":{"type":"ephemeral"}`,
			"Anthropic-Beta", "Anthropic-Version",
		} {
			body := `{"model":"llmgw","max_tokens":16,"messages":[{"role":"user","content":"test"}]`
			if !strings.HasPrefix(extra, "Anthropic-") {
				body += "," + extra
			}

			req := httptest.NewRequest(http.MethodPost, "/v1/messages", strings.NewReader(body+"}"))
			req.Header.Set("Anthropic-Version", anthropicVersion)
			if strings.HasPrefix(extra, "Anthropic-") {
				req.Header.Add(extra, anthropicVersion)
			}

			out := httptest.NewRecorder()
			handler.ServeHTTP(out, req)
			if !enabled && out.Code != http.StatusNotFound || enabled && (out.Code != http.StatusBadRequest || !strings.Contains(out.Body.String(), "invalid_request_error")) {
				t.Errorf("enabled=%v, %s: unexpected status %d",
					enabled,
					extra,
					out.Code)
			}
		}
	}
}

func TestMessagesAtomicToolStream(t *testing.T) {
	const batch = `data: {"choices":[{"delta":{"content":"checking","tool_calls":[{"index":0,"id":"first","function":{"name":"read","arguments":"{}"}},{"index":1,"id":"second","function":{"name":"read","arguments":"{\"path\":1}"}}]},"finish_reason":"tool_calls"}]}`
	const end = "\n\ndata: [DONE]\n\n"
	for i, data := range []string{
		batch + end, batch + "\n\n",
		strings.Replace(batch, "second", "first", 1) + end,
		strings.Replace(batch, `{\"path\":1}`, `[]`, 1) + end,
		strings.Replace(batch, `{\"path\":1}`, `{`, 1) + end,
		strings.Replace(batch, `"finish_reason":"tool_calls"`, `"finish_reason":"length"`, 1) + end,
		strings.Replace(batch, `"finish_reason":"tool_calls"`, `"finish_reason":"content_filter"`, 1) + end,
	} {
		out := httptest.NewRecorder()
		stream := listenerStream{out: out}
		stream.read(strings.NewReader(data), 4096, 4096)
		result := out.Body.String()
		want := 0
		if i == 0 {
			want = 2
		}

		if strings.Count(result, `"type":"tool_use"`) != want || !strings.Contains(result, "checking") ||
			strings.Contains(result, "event: error") != (i != 0) || strings.Contains(result, "event: message_stop") != (i == 0) {
			t.Fatalf("batch %d: %s", i, result)
		}
	}
}

func TestMessagesListenerToolStream(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(out http.ResponseWriter, req *http.Request) {
		if req.Header.Get("X-Api-Key") != "" || req.Header.Get("Authorization") != "" {
			t.Error("listener credentials sent to a worker")
		}

		if req.URL.Path == "/classifier/chat/completions" {
			io.WriteString(out, `{"choices":[{"message":{"content":"{\"workload\":\"simple\"}"}}]}`)
			return
		}

		var request struct {
			Messages []planTurn
			Stream   bool
			Tools    []planTool
		}
		if err := json.NewDecoder(req.Body).Decode(&request); err != nil {
			t.Error(err)
			return
		}

		if !request.Stream {
			if len(request.Messages) != 3 || request.Messages[2].ToolCallID != "tool_1" {
				t.Error("missing tool result")
			}

			io.WriteString(out, `{"choices":[{"message":{"role":"assistant","content":"finished"},"finish_reason":"stop"}]}`)
			return
		}

		if len(request.Tools) != 1 || request.Tools[0].Function.Name != "lookup" {
			t.Error("tool schema missing")
		}

		out.Header().Set("Content-Type", "text/event-stream")
		io.WriteString(out, `data: {"choices":[{"index":0,"delta":{"content":"checking"}}]}

data: {"choices":[{"index":0,"delta":{"tool_calls":[{"index":0,"id":"tool_1","type":"function","function":{"name":"lookup","arguments":"{\"key\":"}}]}}]}

data: {"choices":[{"index":0,"delta":{"tool_calls":[{"index":0,"function":{"arguments":"42}"}}]},"finish_reason":"tool_calls"}]}

data: {"choices":[],"usage":{"prompt_tokens":5,"completion_tokens":2}}

data: [DONE]

`)
	}))
	defer server.Close()
	config := workloadOnlyConfig()
	config.AnthropicListener = true
	config.Model("classifier").BaseURL = server.URL + "/classifier"
	config.Model(DefaultName).BaseURL = server.URL + "/v1"
	keys := testVault(t, &config)
	token, err := keys.IssueFor("fixture", "sdk", 0, false)
	if err != nil {
		t.Fatal(err)
	}

	handler, err := NewWithOptions(config, Options{Keys: keys})
	if err != nil {
		t.Fatal(err)
	}

	defer handler.Close()
	for _, stream := range []bool{true, false} {
		body := `{"model":"llmgw","max_tokens":128,"tools":[{"name":"lookup","input_schema":{"type":"object"}}],"messages":[{"role":"user","content":"hello"}`
		if stream {
			body += `],"stream":true}`
		} else {
			body += `,{"role":"assistant","content":[{"type":"text","text":"checking"},{"type":"tool_use","name":"lookup","id":"tool_1","input":{"key":42}}]},{"role":"user","content":[{"type":"tool_result","tool_use_id":"tool_1","content":"done"}]}]}`
		}

		req := httptest.NewRequest("POST", "/v1/messages", strings.NewReader(body))
		req.Header.Set("Anthropic-Version", anthropicVersion)
		req.Header.Set("X-Api-Key", string(token))
		out := httptest.NewRecorder()
		handler.ServeHTTP(out, req)
		result := out.Body.String()
		if out.Code != 200 || stream && (strings.Count(result, "input_json_delta") != 2 || !strings.Contains(result, "event: message_stop") || !strings.Contains(result, `"output_tokens":2`) || !strings.Contains(result, `"stop_reason":"tool_use"`)) ||
			!stream && !strings.Contains(result, "finished") {
			t.Fatalf("HTTP %d: %s", out.Code, result)
		}
	}
}

func TestMessagesListenerCancel(t *testing.T) {
	for _, malformed := range []bool{false, true} {
		ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
		defer cancel()
		closed := make(chan struct{})
		upstream := httptest.NewServer(http.HandlerFunc(func(out http.ResponseWriter, req *http.Request) {
			if req.URL.Path == "/classifier/chat/completions" {
				io.WriteString(out, `{"choices":[{"message":{"content":"{\"workload\":\"simple\"}"}}]}`)
				return
			}

			out.Header().Set("Content-Type", "text/event-stream")
			io.WriteString(out, `data: {"choices":[{"index":0,"delta":{"content":"first"}}]}`+"\n\n")
			if malformed {
				io.WriteString(out, "data: invalid\n\n")
			}

			http.NewResponseController(out).Flush()
			select {
			case <-req.Context().Done():
				close(closed)
			case <-ctx.Done():
			}
		}))
		defer upstream.Close()
		config := workloadOnlyConfig()
		config.AnthropicListener = true
		config.Model("classifier").BaseURL = upstream.URL + "/classifier"
		config.Model(DefaultName).BaseURL = upstream.URL + "/v1"
		handler, err := New(config)
		if err != nil {
			t.Fatal(err)
		}

		defer handler.Close()
		listener := httptest.NewServer(handler)
		defer listener.Close()
		body := `{"model":"llmgw","messages":[{"role":"user","content":"test"}],"max_tokens":32,"stream":true}`
		req, err := http.NewRequestWithContext(ctx, http.MethodPost, listener.URL+"/v1/messages", strings.NewReader(body))
		if err != nil {
			t.Fatal(err)
		}

		req.Header.Set("Anthropic-Version", anthropicVersion)
		response, err := listener.Client().Do(req)
		if err != nil {
			t.Fatal(err)
		}

		scanner := bufio.NewScanner(response.Body)
		var first, failed bool
		for scanner.Scan() {
			first = first || strings.Contains(scanner.Text(), `"text":"first"`)
			failed = scanner.Text() == "event: error"
			if first && (!malformed || failed) {
				break
			}
		}

		if !malformed {
			response.Body.Close()
		}

		select {
		case <-closed:
		case <-ctx.Done():
			t.Error("worker did not observe stream cancellation")
		}

		response.Body.Close()
		if !first || malformed != failed {
			t.Fatalf("missing first fragment or native error, malformed=%v", malformed)
		}
	}
}

func TestMessagesListenerSDK(t *testing.T) {
	dir := os.Getenv("LLMGW_ANTHROPIC_SDK_DIR")
	if dir == "" {
		t.Skip("set LLMGW_ANTHROPIC_SDK_DIR to a directory with @anthropic-ai/sdk installed")
	}

	upstream := httptest.NewServer(http.HandlerFunc(func(out http.ResponseWriter, req *http.Request) {
		if req.Header.Get("X-Api-Key") != "" || req.Header.Get("Authorization") != "" {
			t.Error("client key forwarded")
		}

		switch req.URL.Path {
		case "/classifier/chat/completions":
			io.WriteString(out, `{"choices":[{"message":{"content":"{\"workload\":\"simple\"}"}}]}`)
		case "/v1/messages/count_tokens":
			io.WriteString(out, `{"input_tokens":7}`)
		case "/v1/messages":
			var body struct {
				Stream   bool
				Messages []nativeMessage
			}
			if err := json.NewDecoder(req.Body).Decode(&body); err != nil {
				t.Error(err)
				return
			}

			if !body.Stream {
				if len(body.Messages) > 1 {
					if len(body.Messages) != 3 || len(body.Messages[1].Content) != 2 || body.Messages[1].Content[0].Signature != "opaque" ||
						len(body.Messages[2].Content) != 1 || body.Messages[2].Content[0].ToolID != "call_1" {
						t.Error("native tool continuation lost private state or tool correlation")
					}

					io.WriteString(out, `{"id":"msg_pause","stop_reason":"pause_turn","content":[{"type":"text","text":"paused"}]}`)
					return
				}

				io.WriteString(out, `{"id":"msg_json","stop_reason":"stop_sequence","stop_sequence":"END","content":[{"type":"text","text":"answer"}],"usage":{"input_tokens":7,"output_tokens":2}}`)
				return
			}

			out.Header().Set("Content-Type", "text/event-stream")
			io.WriteString(out, `data: {"type":"message_start","message":{"id":"msg_fixture","model":"fixture","usage":{"input_tokens":7,"output_tokens":1,"cache_read_input_tokens":40,"cache_creation_input_tokens":15,"cache_creation":{"ephemeral_5m_input_tokens":10,"ephemeral_1h_input_tokens":5}}}}

data: {"type":"content_block_start","index":0,"content_block":{"type":"thinking","thinking":"private","signature":"opaque"}}

data: {"type":"content_block_stop","index":0}

data: {"type":"content_block_start","index":1,"content_block":{"type":"tool_use","name":"lookup","id":"call_1","input":{}}}

data: {"type":"content_block_delta","index":1,"delta":{"type":"input_json_delta","partial_json":"{\"key\":"}}

data: {"type":"content_block_delta","index":1,"delta":{"type":"input_json_delta","partial_json":"42}"}}

data: {"type":"content_block_stop","index":1}

data: {"type":"message_delta","delta":{"stop_reason":"tool_use"},"usage":{"output_tokens":9}}

data: {"type":"message_stop"}

`)
		default:
			t.Errorf("unexpected provider request: %s", req.URL.Path)
		}
	}))
	defer upstream.Close()
	config := workloadOnlyConfig()
	config.AnthropicListener = true
	config.Model("classifier").BaseURL = upstream.URL + "/classifier"
	config.Model(DefaultName).Target = Target{Model: "fixture", BaseURL: upstream.URL, Protocol: AnthropicMessages}
	keys := testVault(t, &config)
	token, err := keys.IssueFor("fixture", "sdk", 0, false)
	if err != nil {
		t.Fatal(err)
	}

	handler, err := NewWithOptions(config, Options{Keys: keys})
	if err != nil {
		t.Fatal(err)
	}

	defer handler.Close()
	listener := httptest.NewServer(handler)
	defer listener.Close()
	const script = `
const assert = require('node:assert/strict');
const { Anthropic } = require('@anthropic-ai/sdk');
const client = new Anthropic({baseURL: process.argv[1], apiKey: process.env.TEST_LISTENER_KEY, maxRetries: 0});
(async () => {
  assert.equal((await client.models.list()).data[0].id, 'llmgw');
  assert.equal((await client.models.retrieve('llmgw')).type, 'model');
  const request = {model:'llmgw', messages:[{role:'user',content:'test'}]};
	const denied = new Anthropic({baseURL: process.argv[1], apiKey:'invalid', maxRetries:0});
	await assert.rejects(denied.messages.create({...request,max_tokens:50}), error =>
		error.status === 401 && error.type === 'authentication_error' && !!error.requestID);
  assert.equal((await client.messages.countTokens(request)).input_tokens, 7);
	const reply = await client.messages.create({...request, max_tokens: 50, stop_sequences:['END']});
  assert.equal(reply.content[0].text, 'answer');
	assert.equal(reply.stop_reason, 'stop_sequence');
	assert.equal(reply.stop_sequence, 'END');
	const tools = [{name:'lookup',input_schema:{type:'object'}}];
	const stream = client.messages.stream({...request, max_tokens: 50, tools});
  const final = await stream.finalMessage();
  assert.equal(final.stop_reason, 'tool_use');
  assert.equal(final.content[0].input.key, 42);
	assert.equal(final.usage.input_tokens, 7);
	assert.equal(final.usage.cache_read_input_tokens, 40);
	assert.equal(final.usage.cache_creation_input_tokens, 15);
	assert.equal(final.usage.cache_creation.ephemeral_5m_input_tokens, 10);
	assert.equal(final.usage.cache_creation.ephemeral_1h_input_tokens, 5);
  assert.equal(final.usage.output_tokens, 9);
  assert.equal(final.content.length, 1);
  assert.doesNotMatch(JSON.stringify(final), /private|opaque/);
  const continuation = await client.messages.create({...request, max_tokens: 50, tools, messages:[...request.messages,
    {role:'assistant',content:final.content}, {role:'user',content:[{type:'tool_result',tool_use_id:final.content[0].id,content:'ok'}]}]});
  assert.equal(continuation.stop_reason, 'pause_turn');
})().catch(error => { console.error(error.name, error.status, error.message); process.exitCode = 1; });`
	ctx, cancel := context.WithTimeout(t.Context(), 20*time.Second)
	defer cancel()
	command := exec.CommandContext(ctx, "node", "-e", script, listener.URL)
	command.Dir = dir
	command.Env = []string{"SystemRoot=" + os.Getenv("SystemRoot"), "TEST_LISTENER_KEY=" + string(token)}
	if output, err := command.CombinedOutput(); err != nil {
		t.Fatalf("SDK check failed: %v\n%s",
			err,
			strings.ReplaceAll(string(output), string(token), "[redacted]"))
	}
}

func TestPublicModelDetail(t *testing.T) {
	handler, err := New(workloadOnlyConfig())
	if err != nil {
		t.Fatal(err)
	}

	defer handler.Close()
	for model, want := range map[string]int{ModelID: http.StatusOK, DefaultName: http.StatusNotFound, "classifier": http.StatusNotFound} {
		out := httptest.NewRecorder()
		handler.ServeHTTP(out, httptest.NewRequest(http.MethodGet, "/v1/models/"+model, nil))
		if out.Code != want || want == http.StatusOK && !strings.Contains(out.Body.String(), `"object":"model"`) {
			t.Errorf("unexpected model response for %s: %d",
				model,
				out.Code)
		}
	}
}

func TestMessagesListenerAuth(t *testing.T) {
	config := workloadOnlyConfig()
	config.AnthropicListener = true
	config.AnthropicAliases = []string{"claude-local"}
	keys := testVault(t, &config)
	token, err := keys.IssueFor("fixture", "sdk", 0, false)
	if err != nil {
		t.Fatal(err)
	}

	handler, err := NewWithOptions(config, Options{Keys: keys})
	if err != nil {
		t.Fatal(err)
	}

	defer handler.Close()
	for _, test := range []struct {
		path, version string
		key, bearer   bool
		status        int
		marker        string
	}{
		{"models", "", false, true, 200, `"object":"list"`},
		{"models/llmgw", "", false, true, 200, `"object":"model"`},
		{"models/claude-local", "", false, true, 404, "unknown model"},
		{"models/llmgw", "", true, false, 401, "valid API key required"},
		{"models", "", true, false, 401, "valid API key required"},
		{"models", anthropicVersion, true, false, 200, `"last_id":"claude-local"`},
		{"models/claude-local", anthropicVersion, false, true, 200, `"type":"model"`},
		{"models/missing", anthropicVersion, true, false, 404, "not_found_error"},
		{"models", anthropicVersion, true, true, 400, "invalid_request_error"},
		{"models", anthropicVersion, false, false, 401, "authentication_error"},
		{"models", "invalid", true, false, 400, "invalid_request_error"},
	} {
		req := httptest.NewRequest(http.MethodGet, "/v1/"+test.path, nil)
		if test.version != "" {
			req.Header.Set("Anthropic-Version", test.version)
		}

		if test.key {
			req.Header.Set("X-Api-Key", string(token))
		}

		if test.bearer {
			req.Header.Set("Authorization", "Bearer "+string(token))
		}

		out := httptest.NewRecorder()
		handler.ServeHTTP(out, req)
		if out.Code != test.status || !strings.Contains(out.Body.String(), test.marker) || strings.Contains(out.Body.String(), string(token)) ||
			test.version != "" && out.Header().Get("Request-Id") == "" {
			t.Fatalf("%s: HTTP %d, expected %d and %s", test.path, out.Code, test.status, test.marker)
		}
	}
}

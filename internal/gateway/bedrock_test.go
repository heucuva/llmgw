package gateway

import (
	"bytes"
	"encoding/json"
	"io"
	"net/http"
	"strings"
	"testing"

	"github.com/aws/aws-sdk-go-v2/aws/protocol/eventstream"
)

func bedrockWorker() Endpoint {
	return Endpoint{
		Name: "bedrock", Remote: true, Capacity: 1, DisableChatTools: true, APIs: []string{ChatAPI, ResponsesAPI},
		Target: Target{
			Protocol: BedrockConverse, Model: "us.anthropic.claude-3-5-sonnet-20240620-v1:0",
			KeyEnv: "AWS_BEARER_TOKEN_BEDROCK", BaseURL: "https://bedrock-runtime.us-east-1.amazonaws.com",
		},
	}
}

func TestBedrockConverse(t *testing.T) {
	worker := bedrockWorker()
	worker.MaxOutputTokens = 32
	for api, input := range map[string]string{
		ChatAPI:      `{"messages":[{"role":"system","content":"guide"},{"role":"user","content":"test"}],"max_completion_tokens":64,"top_p":0.5}`,
		ResponsesAPI: `{"instructions":"guide","input":[{"role":"user","content":[{"type":"input_text","text":"test"}]}],"max_output_tokens":64,"top_p":0.5,"store":false}`,
	} {
		generation := bedrockGeneration{worker: worker}
		path, data, err := generation.payload(api, []byte(input))
		const expected = `{"inferenceConfig":{"maxTokens":32,"topP":0.5},"messages":[{"content":[{"text":"test"}],"role":"user"}],"system":[{"text":"guide"}]}`
		if err != nil || path != "model/"+worker.Model+"/converse" || string(data) != expected {
			t.Fatalf("unexpected Converse request: %s %s %v", path, data, err)
		}

		const result = `{"output":{"message":{"role":"assistant","content":[{"text":"OK"}]}},"stopReason":"end_turn","usage":{"inputTokens":2,"cacheReadInputTokens":4,"cacheWriteInputTokens":1,"outputTokens":3,"totalTokens":10}}`
		response := func(status int, body string) (*http.Response, error) {
			return generation.response(api, &http.Response{StatusCode: status, Header: http.Header{"Content-Type": {"application/json"}}, Body: io.NopCloser(strings.NewReader(body))})
		}
		out, err := response(200, result)
		if err != nil {
			t.Fatal(err)
		}

		var translated struct{ Usage tokenUsage }
		if json.NewDecoder(out.Body).Decode(&translated) != nil || translated.Usage.PromptTokens+translated.Usage.InputTokens != 7 ||
			translated.Usage.CompletionTokens+translated.Usage.OutputTokens != 3 {
			t.Fatal("incorrect translated usage")
		}

		for _, invalid := range []string{strings.Replace(result, `"text"`, `"toolUse"`, 1), strings.Replace(result, "end_turn", "tool_use", 1), strings.Replace(result, ":10", ":11", 1)} {
			if _, err := response(200, invalid); err == nil {
				t.Fatal("accepted invalid Bedrock output")
			}
		}

		failure, err := response(429, `{"message":"private detail"}`)
		if err != nil || failure.StatusCode != 429 {
			t.Fatal("lost provider status")
		}

		failureData, _ := io.ReadAll(failure.Body)
		if strings.Contains(string(failureData), "private") || !strings.Contains(string(failureData), "rate_limit_error") {
			t.Fatal("expected redacted provider error")
		}
	}
}

func TestBedrockInput(t *testing.T) {
	generation := bedrockGeneration{worker: bedrockWorker()}
	for api, fields := range map[string][]string{
		ChatAPI:      {`"tools":[]`, `"max_tokens":1,"max_completion_tokens":2`, `"temperature":1.5`, `"reasoning_effort":"high"`, `"stream_options":{"other":true}`},
		ResponsesAPI: {`"previous_response_id":"remote"`, `"conversation":"remote"`, `"store":true`, `"input":[{"type":"item_reference","id":"item"}]`},
	} {
		input := `"input":"test"`
		if api == ChatAPI {
			input = `"messages":[{"role":"user","content":"test"}]`
		}

		for _, field := range append(fields, `"modelId":"other"`, `"additionalModelRequestFields":{}`, `"guardrailConfig":{}`) {
			if _, _, err := generation.payload(api, []byte(`{`+input+`,`+field+`}`)); err != errHostedChatInput {
				t.Fatalf("expected local rejection of %s: %v", field, err)
			}
		}
	}

	generation.worker.APIs = []string{ResponsesAPI}
	generation.worker.DisableChatTools = false
	if _, _, err := generation.payload(ChatAPI, []byte(`{"messages":[{"role":"user","content":"test"}]}`)); err == nil {
		t.Fatal("Responses-only Bedrock registration accepted Chat")
	}

	if _, _, err := generation.payload(ResponsesAPI, []byte(`{"input":"test"}`)); err != nil {
		t.Fatal(err)
	}
}

func TestBedrockStream(t *testing.T) {
	var frames bytes.Buffer
	encode := func(kind, payload string) {
		t.Helper()
		frame := eventstream.Message{Payload: []byte(payload)}
		frame.Headers.Set(":message-type", eventstream.StringValue("event"))
		frame.Headers.Set(":event-type", eventstream.StringValue(kind))
		if err := eventstream.NewEncoder().Encode(&frames, frame); err != nil {
			t.Fatal(err)
		}
	}
	encode("messageStart", `{"role":"assistant"}`)
	encode("contentBlockDelta", `{"contentBlockIndex":0,"delta":{"text":"O"}}`)
	partial := frames.String()
	encode("contentBlockDelta", `{"contentBlockIndex":0,"delta":{"text":"K"}}`)
	encode("contentBlockStop", `{"contentBlockIndex":0}`)
	encode("messageStop", `{"stopReason":"end_turn"}`)
	stopped := frames.String()
	encode("metadata", `{"usage":{"inputTokens":7,"outputTokens":3,"totalTokens":10}}`)
	complete := frames.String()
	frames.Reset()
	encode("contentBlockDelta", `{"contentBlockIndex":0,"delta":{"reasoningContent":{"text":"private"}}}`)
	unsupported := partial + frames.String()
	frames.Reset()
	encode("messageStop", `{"stopReason":"end_turn"}`)
	unordered := partial + frames.String()
	corrupt := []byte(complete)
	corrupt[len(corrupt)-1] ^= 1
	oversized := "\xff\xff\xff\xff" + complete
	for _, api := range []string{ChatAPI, ResponsesAPI} {
		read := func(data string) string {
			t.Helper()
			generation := bedrockGeneration{worker: bedrockWorker(), streaming: true}
			out, err := generation.response(api, &http.Response{
				StatusCode: 200, Body: io.NopCloser(strings.NewReader(data)),
				Header: http.Header{"Content-Type": {"application/vnd.amazon.eventstream"}},
			})
			if err != nil || out.Header.Get("Content-Type") != "text/event-stream" {
				t.Fatal("missing translated event stream")
			}

			defer out.Body.Close()
			body, err := io.ReadAll(out.Body)
			if err != nil {
				t.Fatal(err)
			}

			return string(body)
		}
		text := read(complete)
		if !strings.Contains(text, `"total_tokens":10`) || !strings.Contains(text, `"O"`) || !strings.Contains(text, `"K"`) ||
			strings.Contains(text, "[DONE]") != (api == ChatAPI) || strings.Contains(text, "response.completed") != (api == ResponsesAPI) {
			t.Fatalf("unexpected translated stream: %s", text)
		}

		for _, invalid := range []string{partial, stopped, unsupported, unordered, complete[:len(complete)-1], complete + partial, string(corrupt), oversized} {
			text := read(invalid)
			if !strings.Contains(text, "upstream_error") || strings.Contains(text, "private") || strings.Contains(text, "[DONE]") || strings.Contains(text, "response.completed") {
				t.Fatalf("unexpected invalid stream result: %s", text)
			}
		}
	}
}

func TestBedrockTargets(t *testing.T) {
	worker := bedrockWorker()
	for model, geography := range map[string]string{
		worker.Model: "US", "amazon.nova-lite-v1:0": "", "anthropic.claude-3-haiku-20240307-v1:0": "",
		"eu.amazon.nova-pro-v1:0": "EU", "apac.anthropic.claude-sonnet-4-6": "APAC",
	} {
		worker.Model = model
		if err := worker.validate("8080"); err != nil || worker.BedrockGeography() != geography {
			t.Fatalf("unexpected Bedrock target %q: %v", model, err)
		}
	}

	for _, model := range []string{"global.anthropic.claude-sonnet-4-6", "us.eu.amazon.nova-pro-v1:0", "arn:aws:bedrock:example",
		"amazon.nova-pro/other", "other.model", "us.anthropic.claude-3?x=1", "amazon.nova-pro%2fother", "amazon.nova-"} {
		invalid := worker
		invalid.Model = model
		if err := invalid.validate("8080"); err == nil {
			t.Errorf("accepted invalid Bedrock ID %q", model)
		}
	}

	for _, base := range []string{"us-east-1", BedrockURL("unlisted"), BedrockURL("us-gov-east-1"), worker.BaseURL + ".example.org",
		worker.BaseURL + "/v1", "http://bedrock-runtime.us-east-1.amazonaws.com", "https://bedrock.us-east-1.amazonaws.com"} {
		invalid := worker
		invalid.BaseURL = base
		if err := invalid.validate("8080"); err == nil {
			t.Errorf("accepted invalid Bedrock base %q", base)
		}
	}
}

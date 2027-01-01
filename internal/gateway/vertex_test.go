package gateway

import (
	"net/http"
	"strings"
	"testing"

	"github.com/heucuva/llmgw/internal/openai"
)

func TestVertexPayload(t *testing.T) {
	worker := Endpoint{Target: Target{
		Protocol: VertexGenerateContent, BaseURL: VertexURL("test-project", "global"),
		KeyEnv: "GOOGLE_OAUTH_ACCESS_TOKEN", Model: "gemini-2.5-flash",
	}}
	worker.Remote, worker.DisableChatTools = true, true
	worker.APIs = []string{ChatAPI, ResponsesAPI}
	worker.Capacity, worker.MaxOutputTokens = 1, 16
	header := make(http.Header)
	worker.providerHeaders(header, "fixture-token")
	if len(header) != 1 || header.Get("Authorization") != "Bearer fixture-token" {
		t.Fatal("expected only the Vertex bearer header")
	}

	const chat = `"messages":[{"role":"system","content":"lead"},{"role":"user","content":"hello"}]`
	const responses = `"instructions":"lead","input":"hello","store":false`
	const expected = `{"contents":[{"role":"user","parts":[{"text":"hello"}]}],"generationConfig":{"maxOutputTokens":16},"systemInstruction":{"parts":[{"text":"lead"}]}}`
	for api, input := range map[string]string{ChatAPI: chat + `,"max_completion_tokens":32`, ResponsesAPI: responses + `,"max_output_tokens":32`} {
		generation := geminiGeneration{worker: &worker}
		path, payload, err := generation.payload(api, []byte(`{"model":"different","stream":true,`+input+`}`))
		if err != nil || path != "models/gemini-2.5-flash:streamGenerateContent?alt=sse" || string(payload) != expected {
			t.Fatalf("%s: %s %s %v", api, path, payload, err)
		}
	}

	generation := geminiGeneration{worker: &worker}
	for _, input := range []string{
		`{"input":"hello","store":true}`, `{"input":"hello","previous_response_id":"cloud"}`,
		`{"input":"hello","cachedContent":"cloud"}`, `{"input":"hello","tools":[]}`,
		`{"input":[{"role":"user","content":[{"type":"input_image","image_url":"image"}]}]}`,
		`{"input":"hello","project":"other"}`, `{"input":"hello","reasoning":{"effort":"high"}}`,
	} {
		if _, _, err := generation.payload(ResponsesAPI, []byte(input)); err == nil {
			t.Errorf("accepted %s", input)
		}
	}

	worker.APIs, worker.DisableChatTools = []string{ResponsesAPI}, false
	for _, api := range []string{ChatAPI, openai.CountAPI} {
		if _, _, err := generation.payload(api, []byte(`{`+chat+`}`)); err == nil {
			t.Errorf("accepted %s", api)
		}
	}
}

func TestVertexTargets(t *testing.T) {
	const regional = "https://us-central1-aiplatform.googleapis.com/v1/projects/test-project/locations/us-central1/publishers/google"
	const global = "https://aiplatform.googleapis.com/v1/projects/test-project/locations/global/publishers/google"
	worker := Endpoint{Target: Target{Protocol: VertexGenerateContent, KeyEnv: "GOOGLE_OAUTH_ACCESS_TOKEN", Model: "gemini-2.5-flash"}}
	worker.Remote, worker.DisableChatTools = true, true
	worker.APIs = []string{ChatAPI, ResponsesAPI}
	for location, base := range map[string]string{"us-central1": regional, "global": global} {
		worker.BaseURL = VertexURL("test-project", location)
		if worker.BaseURL != base || worker.VertexLocation() != location || !worker.HostedChat() || worker.validateHostedChat() != nil {
			t.Fatalf("invalid Vertex location %q: %s", location, worker.BaseURL)
		}
	}

	for _, base := range []string{
		"", regional + "/", regional + "?key=x", strings.Replace(regional, "https:", "http:", 1),
		strings.Replace(regional, "us-central1", "us-east1", 1), strings.Replace(regional, "test-project", "1bad", 1),
		strings.ReplaceAll(regional, "us-central1", "unknown"), strings.Replace(regional, "googleapis.com", "googleapis.com.example", 1),
		strings.Replace(global, "//", "//global-", 1), strings.Replace(global, "global", "us-east1", 1),
		strings.TrimSuffix(global, "google") + "other", strings.Replace(global, "test-project", "test%2Fproject", 1),
	} {
		worker.BaseURL = base
		if worker.validateHostedChat() == nil {
			t.Errorf("accepted Vertex base %q", base)
		}
	}

	worker.BaseURL = regional
	for _, model := range []string{"", "claude-3", "models/gemini-2", "gemini-2:countTokens", "gemini-x/..", "gemini-x?alt=sse"} {
		worker.Model = model
		if worker.validateHostedChat() == nil {
			t.Errorf("accepted Vertex model %q", model)
		}
	}
}

package gateway

import (
	"encoding/json"
	"slices"
	"testing"
)

func TestOpenRouterPin(t *testing.T) {
	worker := Endpoint{
		Name: "pinned", Remote: true, Capacity: 1, APIs: []string{ChatAPI}, DisableChatTools: true,
		Target: Target{
			BaseURL: OpenRouterURL, KeyEnv: "OPENROUTER_API_KEY", Protocol: OpenRouterChat,
			Model: "meta-llama/llama-3.3-70b-instruct", OpenRouterProvider: "deepinfra/turbo",
		},
	}
	if err := worker.validate("8080"); err != nil {
		t.Fatal(err)
	}

	const messages = `"messages":[{"role":"user","content":"fixture"}]`
	request := []byte(`{"model":"other/model","stream":true,` + messages + `}`)
	payload, err := worker.hostedChatPayload(ChatAPI, request)
	var body struct {
		Model    string
		Stream   bool
		Provider struct {
			Only           []string
			AllowFallbacks *bool `json:"allow_fallbacks"`
			Order          json.RawMessage
		}
	}
	if err != nil || json.Unmarshal(payload, &body) != nil || body.Model != worker.Model || !body.Stream ||
		!slices.Equal(body.Provider.Only, []string{worker.OpenRouterProvider}) || body.Provider.Order != nil ||
		body.Provider.AllowFallbacks == nil || *body.Provider.AllowFallbacks {
		t.Fatalf("unexpected provider selection: %s %v", payload, err)
	}

	for _, field := range []string{"provider", "Provider", "models", "route", "preset", "plugins", "transforms", "tools", "service_tier", "extra_body"} {
		if _, err := worker.hostedChatPayload(ChatAPI, []byte(`{`+messages+`,"`+field+`":{}}`)); err == nil {
			t.Errorf("accepted caller field %q", field)
		}
	}

	if _, err := worker.hostedChatPayload(ResponsesAPI, request); err == nil {
		t.Fatal("accepted Responses request")
	}

	const parts = `{"messages":[{"role":"user","content":[{"type":"text","text":"fixture"}]}],"store":false,"stream":true,"stream_options":{"include_usage":true}}`
	if _, err := worker.hostedChatPayload(ChatAPI, []byte(parts)); err != nil {
		t.Fatal(err)
	}

	for _, invalid := range []string{
		`{"messages":[]}`,
		`{"messages":[{"role":"tool","content":"fixture"}]}`,
		`{"messages":[{"role":"assistant","content":"fixture","tool_calls":[]}]}`,
		`{"messages":[{"role":"user","content":[{"type":"image_url","image_url":{"url":"https://example.invalid"}}]}]}`,
		`{"messages":[{"role":"user","content":[{"type":"text","text":"fixture","file":{}}]}]}`,
		`{` + messages + `,"stream_options":{"provider":{}}}`,
		`{` + messages + `,"store":true}`,
	} {
		if _, err := worker.hostedChatPayload(ChatAPI, []byte(invalid)); err != errOpenRouterInput {
			t.Errorf("expected input rejection for %s, got %v", invalid, err)
		}
	}

	for name, change := range map[string]func(*Endpoint){
		"missing pin":   func(model *Endpoint) { model.OpenRouterProvider = "" },
		"two providers": func(model *Endpoint) { model.OpenRouterProvider = "one,two" },
		"empty segment": func(model *Endpoint) { model.OpenRouterProvider = "one//two" },
		"auto":          func(model *Endpoint) { model.Model = "openrouter/auto" },
		"variant":       func(model *Endpoint) { model.Model += ":nitro" },
		"preset":        func(model *Endpoint) { model.Model = "@preset/other" },
		"missing key":   func(model *Endpoint) { model.KeyEnv = "" },
		"named account": func(model *Endpoint) { model.Account = "other" },
		"other URL":     func(model *Endpoint) { model.BaseURL = "https://other.invalid/v1" },
		"local":         func(model *Endpoint) { model.Remote = false },
		"vision":        func(model *Endpoint) { model.Vision = true },
		"tools":         func(model *Endpoint) { model.DisableChatTools = false },
		"responses":     func(model *Endpoint) { model.APIs = []string{ChatAPI, ResponsesAPI} },
		"no protocol":   func(model *Endpoint) { model.Protocol = "" },
	} {
		invalid := worker
		change(&invalid)
		if err := invalid.validate("8080"); err == nil {
			t.Errorf("accepted invalid pin: %s", name)
		}
	}

	var config Config
	model := Model{Target: worker.Target}
	first := config.plannerBinding(model)
	model.OpenRouterProvider = "another"
	if first == config.plannerBinding(model) {
		t.Fatal("planner binding ignored a provider change")
	}

	worker.Protocol, worker.OpenRouterProvider = "", ""
	if err := worker.validate("8080"); err != nil {
		t.Fatalf("ordinary custom registration no longer valid: %v", err)
	}
}

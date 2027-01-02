package gateway

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/heucuva/llmgw/internal/codec"
	"github.com/heucuva/llmgw/internal/compaction"
	"github.com/heucuva/llmgw/internal/decision"
	"github.com/heucuva/llmgw/internal/npu"
	"github.com/heucuva/llmgw/internal/openai"
	"github.com/heucuva/llmgw/internal/units"
)

func testGateway(t *testing.T, worker http.HandlerFunc, label, expected string, logger *log.Logger, queue ...decision.Rule[QueueLimits]) *httptest.Server {
	t.Helper()
	classifier := httptest.NewServer(http.HandlerFunc(func(out http.ResponseWriter, req *http.Request) {
		var body struct {
			Model    string
			Messages []struct{ Content string }
		}
		if json.NewDecoder(req.Body).Decode(&body) != nil || body.Model != "tiny" || len(body.Messages) < 2 ||
			body.Messages[len(body.Messages)-1].Content != expected {
			t.Errorf("classifier input: %+v", body)
		}

		if req.URL.Path != "/v1/chat/completions" || req.Header.Get("Authorization") != "" {
			t.Error("unexpected classifier request")
		}

		fmt.Fprintf(out, `{"choices":[{"message":{"content":"{\"workload\":\"%s\"}"}}]}`, label)
	}))
	t.Cleanup(classifier.Close)
	backend := httptest.NewServer(worker)
	t.Cleanup(backend.Close)
	config := workloadOnlyConfig()
	config.Rules.Queue = queue
	config.Model("classifier").Target = Target{BaseURL: classifier.URL + "/v1", Model: "tiny"}
	config.Model(DefaultName).Target = Target{BaseURL: backend.URL + "/v1", Model: "answer", KeyEnv: "WORKER_KEY"}
	t.Setenv("WORKER_KEY", "worker-only")
	handler, err := NewWithOptions(config, Options{Logger: logger})
	if err != nil {
		t.Fatal(err)
	}

	server := httptest.NewServer(handler)
	t.Cleanup(server.Close)
	return server
}

func TestStatusTimings(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		stats := statistics{start: time.Now()}
		for index := range 20 {
			stats.begin()
			stats.finish(&requestLog{firstOutput: time.Millisecond}, "done", time.Duration(index+1)*time.Millisecond)
		}

		stats.generation("test", "standard", time.Now().Add(-2*time.Second), &tokenUsage{InputTokens: 80, OutputTokens: 20})
		stats.reasoningWarning("test", "standard", true)
		stats.unavailable("standard", queueFull, 0)
		stats.unavailable("simple", queueTimeout, time.Second)
		stats.unavailable("standard", queueDisabled, 0)
		stats.unavailable("simple", poolInactive, 0)
		stats.busyResponse()
		stats.capacityRecovery()
		stats.begin()
		stats.finish(&requestLog{}, "canceled", time.Second)
		snapshot := stats.snapshot()
		if snapshot.MeanMS != 10.5 || snapshot.P95MS != 19 || snapshot.FirstOutputMS != 1 || snapshot.OutputRate != 10 || snapshot.Models[0].MeanMS != 2000 {
			t.Fatalf("incorrect request or generation timings: %+v", snapshot)
		}

		bin := snapshot.History[statusMinutes-1]
		want := CapacityStats{QueueStats: QueueStats{QueueFull: 1, QueueTimeout: 1, QueueDisabled: 1, PoolInactive: 1}, GatewayBusy: 1, CapacityRecoveries: 1}
		if bin.CapacityStats != want || snapshot.CapacityStats != want {
			t.Fatalf("minute and lifetime capacity counts differ: %+v / %+v", bin.CapacityStats, snapshot.CapacityStats)
		}

		if bin.Requests != 21 || bin.Canceled != 1 || bin.Calls != 1 || bin.MeanMS != 10.5 || bin.FirstOutputMS != 1 ||
			bin.InputTokens != 80 || bin.OutputTokens != 20 || bin.OutputRate != 10 || bin.ReasoningWarnings != 1 || bin.ReasoningStops != 1 ||
			snapshot.Models[0].Input != 80 || snapshot.Models[0].OutputRate != 10 {
			t.Fatalf("unexpected minute or model metrics: %+v", bin)
		}

		time.Sleep(time.Hour)
		after := stats.snapshot()
		if after.History[statusMinutes-1].Requests != 0 || after.Completed != 20 || after.History[statusMinutes-1].CapacityStats != (CapacityStats{}) || after.CapacityStats != want {
			t.Error("history should expire independently of lifetime totals")
		}
	})
}

func TestPinnedChatTargets(t *testing.T) {
	for _, target := range []Target{
		{Protocol: BedrockMantle, BaseURL: "https://bedrock-mantle.us-east-1.api.aws/v1", Model: "openai.gpt-oss-120b"},
		{Protocol: FoundryChat, BaseURL: "https://example.services.ai.azure.com/openai/v1", Model: "deployment"},
		{Protocol: CerebrasChat, BaseURL: CerebrasURL, Model: "example"},
		{Protocol: NVIDIAChat, BaseURL: NVIDIAURL, Model: "org/example"},
		{Protocol: SambaNovaChat, BaseURL: SambaNovaURL, Model: "example"},
	} {
		worker := Endpoint{Target: target, Remote: true, Capacity: 1, APIs: []string{ChatAPI}, DisableChatTools: true}
		if err := worker.validate("8080"); err == nil {
			t.Fatalf("%s accepted a missing key reference", target.Protocol)
		}

		worker.KeyEnv = "PROVIDER_KEY"
		if err := worker.validate("8080"); err != nil {
			t.Fatal(err)
		}

		for _, base := range []string{
			target.BaseURL + "/other", target.BaseURL + "?override", "https://example.openai.azure.com/openai/v1",
			"https://bedrock-mantle.us-west-1.api.aws/v1", "https://bedrock-mantle.us-east-1.api.aws.example.org/v1",
		} {
			invalid := worker
			invalid.BaseURL = base
			if err := invalid.validate("8080"); err == nil {
				t.Errorf("%s accepted %s", target.Protocol, base)
			}
		}

		if target.Protocol != BedrockMantle {
			worker.APIs = []string{ChatAPI, ResponsesAPI}
			if err := worker.validate("8080"); err == nil {
				t.Errorf("%s accepted Responses", target.Protocol)
			}
		}
	}
}

func TestOllamaContract(t *testing.T) {
	worker := Endpoint{
		Target:   Target{Protocol: OllamaChat, BaseURL: "http://[::1]:11434", Model: "qwen:4b"},
		Capacity: 1, APIs: []string{ChatAPI}, DisableChatTools: true,
	}
	if err := worker.validate("8080"); err != nil {
		t.Fatal(err)
	}

	for _, base := range []string{"http://localhost:11434", "https://example.org:11434", "http://127.0.0.1", OllamaURL, "http://user@127.0.0.1:11434"} {
		invalid := worker
		invalid.BaseURL = base
		if err := invalid.validate("8080"); err == nil {
			t.Errorf("accepted native Ollama URL %s", base)
		}
	}

	for _, change := range []func(*Endpoint){
		func(w *Endpoint) { w.Model = "qwen:CLOUD" }, func(w *Endpoint) { w.Model = "qwen:4b-cloud" },
		func(w *Endpoint) { w.KeyEnv = "PROXY_KEY" }, func(w *Endpoint) { w.Remote = true },
		func(w *Endpoint) { w.Account = "team" }, func(w *Endpoint) { w.Vision = true },
	} {
		invalid := worker
		change(&invalid)
		if err := invalid.validate("8080"); err == nil {
			t.Errorf("accepted unsupported native registration: %+v", invalid.Target)
		}
	}

	generation := ollamaGeneration{worker: worker}
	const messages = `"messages":[{"role":"user","content":"test"}]`
	for _, field := range []string{`"tools":[]`, `"options":{}`, `"keep_alive":0`, `"store":true`, `"max_tokens":1,"max_completion_tokens":2`} {
		if _, err := generation.payload(ChatAPI, []byte(`{`+messages+`,`+field+`}`)); err != errOllamaInput {
			t.Errorf("accepted option %s", field)
		}
	}

	data, err := generation.payload(ChatAPI, []byte(`{`+messages+`,"stop":"end","top_p":0.9,"temperature":0,"max_tokens":3}`))
	var payload struct{ Options map[string]any }
	if err != nil || json.Unmarshal(data, &payload) != nil || !reflect.DeepEqual(payload.Options, map[string]any{
		"stop": []any{"end"}, "top_p": 0.9, "temperature": 0.0, "num_predict": 3.0,
	}) {
		t.Fatalf("unexpected Ollama options: %s %v", data, err)
	}
}

func TestOllamaNativeTools(t *testing.T) {
	settings := Runtime{}.WithDefaults()
	gen := ollamaGeneration{worker: Endpoint{
		Target: Target{Protocol: OllamaChat, BaseURL: "http://127.0.0.1:11434", Model: "local:1"},
		APIs:   []string{ChatAPI}, runtime: &settings,
	}}
	const payload = `{"messages":[{"role":"user","content":"run"},{"role":"assistant","tool_calls":[{"id":"old","type":"function","function":{"name":"run","arguments":"{}"}}]},{"role":"tool","tool_call_id":"old","content":"ok"}],"tools":[{"type":"function","function":{"name":"run","parameters":{"type":"object","required":["n"]}}}]}`
	raw, err := gen.payload(ChatAPI, []byte(payload))
	if err != nil || !strings.Contains(string(raw), `"tool_name":"run"`) || !strings.Contains(string(raw), `"arguments":{}`) {
		t.Fatalf("native replay: %s %v", raw, err)
	}

	const first = `{"message":{"role":"assistant","content":"","tool_calls":[{"function":{"name":"run","arguments":{"n":1}}}]},"done":false}` + "\n"
	const last = `{"message":{"role":"assistant","content":"","tool_calls":[{"id":"other","function":{"name":"run","arguments":{"n":2}}}]},"done":true,"done_reason":"stop"}` + "\n"
	for i, text := range []string{last, first + last, first, first + strings.Replace(last, `"n":2`, "", 1),
		first + strings.Replace(last, `"stop"`, `"length"`, 1), first + last + last, strings.Replace(first, `"function":`, `"id":"other","function":`, 1) + last} {
		media := "application/json"
		gen.streaming = i != 0
		if gen.streaming {
			media = "application/x-ndjson"
		}

		response, err := gen.response(&http.Response{StatusCode: 200, Header: http.Header{"Content-Type": {media}}, Body: io.NopCloser(strings.NewReader(text))})
		if err != nil {
			t.Fatal(err)
		}

		body, err := io.ReadAll(response.Body)
		response.Body.Close()
		if err != nil || strings.Contains(string(body), `"finish_reason":"tool_calls"`) != (i < 2) ||
			strings.Contains(string(body), `"error"`) != (i >= 2) || strings.Contains(string(body), `"id":"other"`) != (i < 2) ||
			strings.Contains(string(body), `"id":"call_`) != (i == 1) || strings.Contains(string(body), "[DONE]") != (i == 1) {
			t.Fatalf("native batch %d: %s %v", i, body, err)
		}
	}
}

func TestOllamaStream(t *testing.T) {
	const delta = `{"message":{"role":"assistant","content":"OK"},"done":false}` + "\n"
	const end = `{"message":{"role":"assistant","content":""},"done":true,"done_reason":"length","prompt_eval_count":4,"eval_count":1}` + "\n"
	settings := Runtime{}.WithDefaults()
	generation := ollamaGeneration{worker: Endpoint{runtime: &settings}, streaming: true}
	read := func(data string) string {
		t.Helper()
		out, err := generation.response(&http.Response{
			StatusCode: 200, Body: io.NopCloser(strings.NewReader(data)),
			Header: http.Header{"Content-Type": {"application/x-ndjson; charset=utf-8"}},
		})
		if err != nil || out.Header.Get("Content-Type") != "text/event-stream" {
			t.Fatal("expected a translated Chat stream")
		}

		defer out.Body.Close()
		body, err := io.ReadAll(out.Body)
		if err != nil {
			t.Fatal(err)
		}

		return string(body)
	}
	if text := read(delta + end); !strings.Contains(text, `"finish_reason":"length"`) || !strings.Contains(text, `"total_tokens":5`) || strings.Count(text, "[DONE]") != 1 {
		t.Fatalf("incorrect stream completion: %s", text)
	}

	for _, data := range []string{
		delta, delta + `{"error":"private"}`, delta + end + end, delta + strings.Replace(end, `"eval_count":1`, `"eval_count":-1`, 1),
		strings.Replace(delta, `"content":"OK"`, `"content":"private","tool_calls":[{}]`, 1) + end,
	} {
		if text := read(data); !strings.Contains(text, `"error"`) || strings.Contains(text, "private") || strings.Contains(text, "[DONE]") {
			t.Fatalf("invalid stream was not rejected: %s", text)
		}
	}

	settings.EventBytes = 64
	if text := read(delta + end); !strings.Contains(text, `"error"`) || strings.Contains(text, "[DONE]") {
		t.Fatalf("oversized stream event accepted: %s", text)
	}
}

func TestAzureOpenAIChat(t *testing.T) {
	worker := Endpoint{
		Name: "azure", Remote: true, Capacity: 1, APIs: []string{ChatAPI}, DisableChatTools: true,
		Target: Target{KeyEnv: "AZURE_OPENAI_API_KEY", Protocol: AzureOpenAIChat, Model: "my-deployment.1"},
	}
	const messages = `"messages":[{"role":"user","content":"fixture"}]`
	for _, host := range []string{"openai.azure.com", "services.ai.azure.com"} {
		worker.BaseURL = "https://my-resource." + host + "/openai/v1"
		if err := worker.validate("8080"); err != nil {
			t.Fatal(err)
		}

		payload, err := worker.hostedChatPayload(ChatAPI, []byte(`{`+messages+`,"model":"other","max_completion_tokens":5}`))
		var body map[string]any
		if err != nil || json.Unmarshal(payload, &body) != nil || body["model"] != worker.Model || body["max_completion_tokens"] != 5.0 || len(body) != 3 {
			t.Fatalf("incorrect deployment request: %s %v", payload, err)
		}
	}

	header := make(http.Header)
	worker.providerHeaders(header, "fixture")
	if header.Get("api-key") != "fixture" || len(header) != 1 {
		t.Fatal("expected only the Azure API key header")
	}

	for _, field := range []string{"data_sources", "model_extras", "deployment", "tools", "provider", "extra_body", "Model"} {
		if _, err := worker.hostedChatPayload(ChatAPI, []byte(`{`+messages+`,"`+field+`":[]}`)); err != errHostedChatInput {
			t.Errorf("accepted %s: %v", field, err)
		}
	}

	for _, base := range []string{
		"https://a.b.openai.azure.com/openai/v1", "https://bad.openai.azure.com.example.org/openai/v1",
		"https://name@res.openai.azure.com/openai/v1", "https://res.openai.azure.com:443/openai/v1",
		"http://res.openai.azure.com/openai/v1", "https://res.services.ai.azure.com/openai/v1?api-version=preview",
		"https://res.openai.azure.com/openai/deployments/demo", "https://-res.openai.azure.com/openai/v1",
	} {
		invalid := worker
		invalid.BaseURL = base
		if err := invalid.validate("8080"); err == nil {
			t.Errorf("accepted Azure base %q", base)
		}
	}

	worker.Model = "other/deployment"
	if err := worker.validate("8080"); err == nil {
		t.Fatal("accepted deployment path")
	}
}

func TestAzureOpenAIResponses(t *testing.T) {
	worker := Endpoint{
		Name: "azure", Remote: true, Capacity: 1, DisableChatTools: true,
		Target: Target{Protocol: AzureOpenAIChat, BaseURL: "https://my-resource.openai.azure.com/openai/v1", KeyEnv: "AZURE_OPENAI_API_KEY", Model: "Text-Prod"},
	}
	for _, apis := range [][]string{nil, {ChatAPI, ChatAPI}, {ResponsesAPI, ResponsesAPI}, {EmbeddingsAPI}, {ChatAPI, ResponsesAPI, EmbeddingsAPI}} {
		worker.APIs = apis
		if err := worker.validate("8080"); err == nil {
			t.Errorf("accepted invalid Azure APIs: %v", apis)
		}
	}

	worker.APIs = []string{ChatAPI}
	if _, err := worker.hostedChatPayload(ResponsesAPI, []byte(`{"input":"fixture"}`)); err == nil {
		t.Fatal("existing Chat registration gained Responses")
	}

	for _, apis := range [][]string{{ResponsesAPI}, {ChatAPI, ResponsesAPI}, {ResponsesAPI, ChatAPI}} {
		worker.APIs = apis
		worker.DisableChatTools = len(apis) == 2
		if err := worker.validate("8080"); err != nil {
			t.Fatal(err)
		}

		for _, request := range []string{
			`{"input":"fixture","model":"other","instructions":"reply","max_output_tokens":16,"temperature":0.1,"stream":true}`,
			`{"input":[{"role":"assistant","content":"prior"},{"type":"message","role":"user","content":[{"type":"input_text","text":"fixture"}]}],"store":false,"top_p":0.9}`,
		} {
			payload, err := worker.hostedChatPayload(ResponsesAPI, []byte(request))
			var body map[string]json.RawMessage
			if err != nil || json.Unmarshal(payload, &body) != nil || string(body["store"]) != "false" || string(body["model"]) != `"Text-Prod"` || body["input"] == nil {
				t.Fatalf("unexpected Azure Responses payload: %s %v", payload, err)
			}
		}
	}

	for _, request := range []string{
		`{"input":"test","store":true}`, `{"input":"test","store":null}`, `{"input":"test","Store":true}`,
		`{"input":"test","previous_response_id":"remote"}`, `{"input":"test","background":true}`, `{"input":"test","conversation":"remote"}`,
		`{"input":"test","tools":[]}`, `{"input":"test","instructions":[]}`, `{"input":"test","extra_body":{}}`,
		`{"input":[{"type":"item_reference","id":"ref"}]}`, `{"input":[{"role":"user","content":"test","id":"ref"}]}`,
		`{"input":[{"role":"user","content":[{"type":"input_image","image_url":"file"}]}]}`,
		`{"input":[{"role":"user","content":[{"type":"input_file","file_id":"ref"}]}]}`,
		`{"input":null}`, `{"input":[]}`, `{"messages":[]}`,
	} {
		if _, err := worker.hostedChatPayload(ResponsesAPI, []byte(request)); err != errHostedChatInput {
			t.Errorf("unexpected result for %s: %v", request, err)
		}
	}
}

func TestHostedChatLimits(t *testing.T) {
	for protocol, baseURL := range map[string]string{DeepSeekChat: DeepSeekURL, MistralChat: MistralURL} {
		t.Run(protocol, func(t *testing.T) {
			worker := Endpoint{
				Name: "hosted", Capacity: 1, Remote: true, DisableChatTools: true, APIs: []string{ChatAPI},
				Target: Target{Protocol: protocol, KeyEnv: "FIXTURE_KEY", BaseURL: baseURL, Model: "example"},
			}
			if err := worker.validate("8080"); err != nil {
				t.Fatal(err)
			}

			for _, test := range []struct{ field, requested, want string }{
				{"max_completion_tokens", "25", "16"}, {"max_tokens", "5", "5"}, {"max_completion_tokens", "7", "7"}, {"", "", "16"},
			} {
				worker.MaxOutputTokens = 16
				body := map[string]json.RawMessage{
					"messages": planJSON([]planTurn{textTurn("user", "fixture")}), "stream": planJSON(true),
					"stream_options": json.RawMessage(`{"include_usage":true}`),
				}
				if test.field != "" {
					body[test.field] = json.RawMessage(test.requested)
				}

				if _, err := worker.limitTokens(t.Context(), ChatAPI, body); err != nil {
					t.Fatal(err)
				}

				payload, err := worker.hostedChatPayload(ChatAPI, planJSON(body))
				var sent map[string]json.RawMessage
				if err != nil || json.Unmarshal(payload, &sent) != nil || string(sent["max_tokens"]) != test.want || sent["max_completion_tokens"] != nil ||
					(sent["stream_options"] != nil) != (protocol == DeepSeekChat) || string(body["max_completion_tokens"]) != test.want {
					t.Fatalf("unexpected capped payload: %s %v", payload, err)
				}
			}

			if _, err := worker.hostedChatPayload(ChatAPI, []byte(`{"messages":[],"max_tokens":1,"max_completion_tokens":2}`)); err == nil {
				t.Fatal("accepted ambiguous output caps")
			}

			worker.BaseURL = "https://other.invalid/v1"
			if err := worker.validate("8080"); err == nil {
				t.Fatal("accepted a different provider URL")
			}
		})
	}
}

func TestCacheWritePricing(t *testing.T) {
	const responseUsage = `{"input_tokens":12000,"input_tokens_details":{
		"cached_tokens":4000,"cache_write_tokens":7000,
		"cache_write_tokens_details":{"ttl_30m_tokens":3000,"ttl_12h_tokens":4000}}}`
	var usage tokenUsage
	if err := json.Unmarshal([]byte(responseUsage), &usage); err != nil {
		t.Fatal(err)
	}

	want := costTokens{input: 1000, cached: 4000, writes: 3000, writes12h: 4000}
	if got, ok := usage.billableTokens(); !ok || got != want {
		t.Fatalf("cache write split: got %+v, want %+v", got, want)
	}

	usage.InputDetails.CacheWriteTokens++
	if _, ok := usage.billableTokens(); ok {
		t.Fatal("accepted a write total inconsistent with the lifetime breakdown")
	}
}

func TestLongContextPricing(t *testing.T) {
	data, err := os.ReadFile("../../examples/openai/costs.json")
	if err != nil {
		t.Fatal(err)
	}

	config := DefaultConfig()
	if err := codec.Decode(data, &config.Costs); err != nil {
		t.Fatal(err)
	}

	for alias, id := range map[string]string{
		"luna": "gpt-6-luna", "terra": "gpt-6.1-terra", "sol": "gpt-6.2-sol",
		"astra": "gpt-6.3-astra", "astra-exceptional": "gpt-6.3-astra",
	} {
		var model Model
		model.Name, model.Model = alias, id
		model.BaseURL = "https://api.openai.com/v1"
		config.Models = append(config.Models, model)
	}

	if err := config.Costs.validate(config.Models); err != nil {
		t.Fatal(err)
	}

	config.Costs.PerMillion = map[string]TokenRates{"classifier": {Input: new(1.0)}}
	ledger, err := newCostLedger(config)
	if err != nil {
		t.Fatal(err)
	}

	details := &inputDetails{CachedTokens: 200000, CacheWriteTokens: 60000, CacheWriteDetails: &cacheWriteDetails{TTL30mTokens: 50000, TTL12hTokens: 10000}}
	for _, test := range []struct {
		name  string
		usage tokenUsage
		want  float64
	}{
		{"astra", tokenUsage{PromptTokens: 272000, CompletionTokens: 10000, PromptDetails: details}, 1.276},
		{"astra-exceptional", tokenUsage{InputTokens: 272001, OutputTokens: 10000, InputDetails: details}, 2.352016},
		{"luna", tokenUsage{InputTokens: 100000, OutputTokens: 10000}, 0.015},
		{"terra", tokenUsage{InputTokens: 300000, OutputTokens: 10000}, 0.675},
		{"sol", tokenUsage{InputTokens: 100000, OutputTokens: 10000}, 0.30},
		{"classifier", tokenUsage{InputTokens: 300000}, 0.30},
	} {
		bin := Minute{Time: time.Now().Unix()}
		ledger.record(test.name, &test.usage, &bin)
		if delta := bin.Cost - test.want; delta < -1e-10 || delta > 1e-10 {
			t.Errorf("%s cost = %v, want %v", test.name, bin.Cost, test.want)
		}
	}
}

func TestCostStatus(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		costPool := func(config Config) *pool {
			t.Helper()
			workers, err := configuredPool(config, nil)
			if err != nil {
				t.Fatal(err)
			}

			return workers
		}

		config := DefaultConfig()
		workers := costPool(config)
		if workers.stats.snapshot().Costs != nil {
			t.Fatal("costs must be opt-in")
		}

		config.Costs = CostPolicy{Enabled: true, MonthlyBudget: 100, PerMillion: map[string]TokenRates{
			config.Model(DefaultName).Model: {Input: new(2.0), CachedInput: new(0.5), CacheWrite: new(4.0), CacheWrite12h: new(8.0), Output: new(10.0)},
			"classifier":                    {Input: new(0.0)},
		}}
		priced := costPool(config)
		priced.inherit(workers)
		stats := priced.stats
		idle := []ModelCost{{Name: "classifier"}, {Name: DefaultName}}
		if initial := stats.snapshot().Costs; initial.CostTotals != (CostTotals{}) || !reflect.DeepEqual(initial.Models, idle) {
			t.Fatalf("expected idle registrations before the first call: %+v", initial)
		}

		stats.generation(DefaultName, "standard", time.Now(), &tokenUsage{InputTokens: 1000000, OutputTokens: 100000,
			InputDetails: &inputDetails{CachedTokens: 500000, CacheWriteTokens: 125000, CacheWriteTokens12h: 125000}})
		stats.generation("classifier", classifierPool, time.Now(), &tokenUsage{PromptTokens: 10, CompletionTokens: 3})
		stats.generation(DefaultName, "simple", time.Now(), nil)
		snapshot := stats.snapshot()
		report := snapshot.Costs
		if report == nil || report.Currency != "USD" || report.MonthlyBudget != 100 || report.Estimated != 3.25 ||
			report.Calls != 3 || report.MissingUsage != 1 || report.UnpricedTokens != 3 || report.Tokens != 1100013 ||
			len(report.Models) != 2 || report.Models[0].Name != DefaultName || len(report.Models[0].Lines) != 5 || snapshot.History[statusMinutes-1].Cost != 3.25 {
			t.Fatalf("wrong cost breakdown: %+v", report)
		}

		config.Costs.PerMillion[DefaultName] = TokenRates{Input: new(1.0)}
		updated := costPool(config)
		updated.inherit(priced)
		updated.stats.generation(DefaultName, "standard", time.Now(), &tokenUsage{InputTokens: 1000000})
		if updated.stats.snapshot().Costs.Estimated != 4.25 || report.Models[0].Lines[0].Tokens != 250000 {
			t.Fatal("reloading prices changed past charges or an earlier snapshot")
		}

		time.Sleep(time.Minute)
		config.Runtime.StatusMinutes = 5
		resized := costPool(config)
		resized.inherit(updated)
		after := resized.stats.snapshot()
		if len(after.History) != 5 || after.Costs.Estimated != 4.25 || after.Costs.Since != report.Since {
			t.Fatal("resizing the statistics window reset the monthly estimate")
		}

		time.Sleep(32 * 24 * time.Hour)
		if next := resized.stats.snapshot().Costs; next.CostTotals != (CostTotals{}) || !reflect.DeepEqual(next.Models, idle) {
			t.Fatalf("expected idle registrations after the UTC month boundary: %+v", next)
		}

		resized.stats.generation(DefaultName, "standard", time.Now(), &tokenUsage{InputTokens: 1000000})
		config.Costs.Currency = "EUR"
		changed := costPool(config)
		changed.inherit(resized)
		if fresh := changed.stats.snapshot(); fresh.Costs.Currency != "EUR" || fresh.Costs.Calls != 0 || fresh.History[4].Cost != 0 {
			t.Fatal("currency change retained previous charges")
		}

		changed.stats.generation(DefaultName, "standard", time.Now(), &tokenUsage{InputTokens: 1000000})
		config.Costs.Enabled = false
		disabled := costPool(config)
		disabled.inherit(changed)
		if off := disabled.stats.snapshot(); off.Costs != nil || off.History[4].Cost != 0 {
			t.Fatal("disabled tracking still shows costs")
		}
	})
}

func TestGatewayStatus(t *testing.T) {
	server := testGateway(t, func(out http.ResponseWriter, req *http.Request) {
		io.WriteString(out, `{"usage":{"prompt_tokens":18,"completion_tokens":6},"choices":[{"message":{"content":"private answer"}}]}`)
	}, "simple", "private question", nil)
	for _, body := range []string{`{"messages":[{"role":"user","content":"private question"}]}`, `{`} {
		response, err := http.Post(server.URL+"/v1/chat/completions", "application/json", strings.NewReader(body))
		if err != nil {
			t.Fatal(err)
		}

		response.Body.Close()
	}

	for range 2 {
		response, err := http.Get(server.URL + "/v1/status")
		if err != nil {
			t.Fatal(err)
		}

		data, err := io.ReadAll(response.Body)
		response.Body.Close()
		var status Status
		if err != nil || json.Unmarshal(data, &status) != nil || strings.Contains(string(data), "private") || status.Completed != 1 || status.Failed != 1 || status.Active != 0 || status.InputTokens != 18 || status.OutputTokens != 6 || len(status.History) != statusMinutes || len(status.Models) != 2 {
			t.Fatalf("wrong quiet status: %s", data)
		}

		for _, model := range status.Models {
			if model.Calls != 1 || model.MeanMS < 0 {
				t.Errorf("unexpected model metrics: %+v", model)
			}
		}

		var memberCalls int64
		for _, group := range status.Pools {
			if group.Strategy == "" || group.Capacity < units.Slots(group.Active) || group.Name == "simple" && group.Capacity == 0 {
				t.Errorf("unexpected pool metrics: %+v", group)
			}

			for _, member := range group.Members {
				memberCalls += member.Calls
				if group.Name == "simple" && (member.Calls != 1 || member.Input != 18 || member.Output != 6) {
					t.Errorf("unexpected simple generation: %+v", member)
				}
			}
		}

		if memberCalls != 2 {
			t.Fatalf("expected one classification and one direct call across all pools, got %d", memberCalls)
		}
	}
}

func TestMembershipOrder(t *testing.T) {
	var stats statistics
	var pools []PoolStatus
	for _, name := range []string{"zulu", "standard", "complex", "simple", "planner", "alpha", "beta"} {
		pools = append(pools, PoolStatus{Name: name, Members: []ModelStatus{{Name: "local"}}})
	}

	check := func(want string) {
		t.Helper()
		if got := strings.Join(stats.snapshot(pools...).Models[0].Pools, ","); got != want {
			t.Fatalf("memberships: got %s, want %s", got, want)
		}
	}
	check("alpha,beta,complex,planner,simple,standard,zulu")
	now := time.Now()
	stats.generation("local", "standard", now.Add(-time.Second), nil)
	stats.generation("local", "simple", now.Add(-time.Minute), nil)
	stats.reserved(Endpoint{Name: "local", Pool: "zulu"}, reservationMode{})
	check("zulu,standard,simple,alpha,beta,complex,planner")
}

func TestUnlimitedSlots(t *testing.T) {
	config := DefaultConfig()
	config.Model(DefaultName).Capacity = units.UnlimitedSlots
	config.Pool("simple").Members[0].Capacity = 1
	config.Pool("standard").Capacity = 2
	config.Pool("complex").Capacity = units.UnlimitedSlots
	config.Pool("complex").Members[0].Capacity = units.UnlimitedSlots
	if err := config.Validate(); err != nil {
		t.Fatal(err)
	}

	workers := newPool(config)
	handler := &Handler{router: &router{workers: workers}}
	for _, work := range []Workload{Simple, Standard, Standard, Complex, Complex, Complex} {
		_, release, err := workers.acquire(work, ChatAPI, requirements{})
		if err != nil {
			t.Fatalf("reserve %s: %v", work, err)
		}

		defer release()
	}

	for _, work := range []Workload{Simple, Standard} {
		if _, _, err := workers.acquire(work, ChatAPI, requirements{targetPool: string(work)}); err != ErrBusy {
			t.Fatalf("finite %s ceiling not enforced: %v", work, err)
		}
	}

	status := handler.Status()
	for _, model := range status.Models {
		if model.Name == DefaultName && (model.Active != 6 || model.Available != units.UnlimitedSlots || model.Capacity != units.UnlimitedSlots) {
			t.Fatalf("unexpected unlimited model status: %+v", model)
		}
	}

	for _, pool := range status.Pools {
		if pool.Name == "complex" && (pool.Available != units.UnlimitedSlots || pool.Capacity != units.UnlimitedSlots) {
			t.Fatalf("unexpected unlimited pool status: %+v", pool)
		}
	}
}

func TestSlotAvailability(t *testing.T) {
	config := DefaultConfig()
	model := config.Model(DefaultName)
	model.Cooldown = testCooldown
	model.Schedule = testSchedule(t, `{"timezone":"UTC","hours":["09:00-17:00"]}`)
	disabled := *model
	disabled.Name, disabled.Disabled = "disabled", true
	config.Models = append(config.Models, disabled)
	config.Pools = append(config.Pools, PoolConfig{Name: plannerPool, Disabled: true, Members: []Member{{Model: DefaultName}}})
	simple := config.Pool("simple")
	simple.Members = append(simple.Members, Member{Model: disabled.Name})
	workers := newPool(config)
	handler := &Handler{router: &router{workers: workers}}
	now := time.Date(2026, time.December, 28, 9, 0, 0, 0, time.UTC)
	workers.now = func() time.Time { return now }
	check := func(active int, available units.Slots) {
		t.Helper()
		status := handler.Status()
		checkRows := func(rows []ModelStatus, active int) {
			t.Helper()
			var found, foundDisabled bool
			for _, row := range rows {
				switch row.Name {
				case DefaultName:
					found = true
					if row.Disabled || row.Active != active || row.Available != available || row.Capacity != 1 {
						t.Errorf("expected %d active, %d available: %+v", active, available, row)
					}
				case disabled.Name:
					foundDisabled = true
					if !row.Disabled || row.Active != 0 || row.Available != 0 {
						t.Errorf("disabled model has usable slots: %+v", row)
					}
				}
			}

			if !found || !foundDisabled {
				t.Fatalf("missing model: %+v", rows)
			}
		}

		checkRows(status.Models, active)
		var foundSimple, foundPlanner bool
		for _, group := range status.Pools {
			switch group.Name {
			case simple.Name:
				foundSimple = true
				checkRows(group.Members, 0)
				if group.Available != available {
					t.Errorf("expected %d available in simple: %+v", available, group)
				}
			case plannerPool:
				foundPlanner = true
				if workers.planner != nil || group.Available != 0 || len(group.Members) != 1 || !group.Members[0].Disabled || group.Members[0].Available != 0 {
					t.Errorf("disabled planner should be visible but not schedulable: %+v", group)
				}
			}
		}

		if !foundSimple || !foundPlanner {
			t.Fatal("expected both simple and disabled planner pools in status")
		}
	}

	check(0, 1)
	worker, release, err := workers.acquire(Standard, ChatAPI, requirements{})
	if err != nil {
		t.Fatal(err)
	}

	check(1, 0)
	release()
	workers.stats.generation(worker.Name, simple.Name, time.Now(), nil)
	check(0, 0)
	now = now.Add(time.Duration(testCooldown))
	check(0, 1)
	now = now.Add(8 * time.Hour)
	check(0, 0)
}

func TestCooldownSlotCounts(t *testing.T) {
	config := DefaultConfig()
	model := config.Model(DefaultName)
	model.Capacity = 4
	other := *model
	other.Name = "second"
	model.Cooldown, model.CooldownRequests = testCooldown, new(2)
	third := other
	third.Name = "third"
	config.Models = append(config.Models, other, third)
	simple := config.Pool("simple")
	simple.Defaults.Cooldown, simple.Defaults.CooldownRequests = testCooldown, new(3)
	simple.Members = append(simple.Members, Member{Model: other.Name}, Member{Model: third.Name})
	workers := newPool(config)
	handler := &Handler{router: &router{workers: workers}}
	check := func(modelFree, poolFree units.Slots) {
		t.Helper()
		status := handler.Status()
		for _, row := range status.Models {
			if row.Name == DefaultName && row.Available != modelFree {
				t.Fatalf("model budget counted across multiple pools: %+v", row)
			}
		}

		for _, group := range status.Pools {
			if group.Name != simple.Name {
				continue
			}

			if group.Available != modelFree+poolFree || len(group.Members) != 3 {
				t.Fatalf("shared pool budget counted more than once: %+v", group)
			}

			for _, member := range group.Members {
				want := poolFree
				if member.Name == DefaultName {
					want = modelFree
				}

				if member.Available != want {
					t.Fatalf("expected %d available: %+v", want, member)
				}
			}

			return
		}

		t.Fatal("missing simple pool")
	}
	check(2, 3)
	for range 2 {
		_, release, err := workers.acquire(Standard, ChatAPI, requirements{})
		if err != nil {
			t.Fatal(err)
		}

		release()
	}

	check(0, 3)
	for remaining := units.Slots(2); remaining >= 0; remaining-- {
		_, release, err := workers.acquire(Simple, ChatAPI, requirements{})
		if err != nil {
			t.Fatal(err)
		}

		release()
		check(0, remaining)
	}

	if _, _, err := workers.acquire(Simple, ChatAPI, requirements{}); err != ErrBusy {
		t.Fatalf("pool allowance exceeded: %v", err)
	}
}

func TestPoolMemberStats(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		config := DefaultConfig()
		config.Pool("standard").Strategy = fastestStrategy
		workers := newPool(config)
		handler := &Handler{router: &router{workers: workers}}
		worker, release, err := workers.acquire(Standard, ChatAPI, requirements{})
		if err != nil {
			t.Fatal(err)
		}

		stats := workers.stats
		stats.generation(worker.Name, worker.Pool, time.Now().Add(-time.Second), &tokenUsage{PromptTokens: 10, CompletionTokens: 8})
		workers.recordResponse(worker, time.Second, true)
		release()
		facts := requestFacts{API: ChatAPI}
		retry, err := workers.reselect(t.Context(), reservation{worker: worker, facts: facts, work: Complex}, requirements{})
		if err != nil {
			t.Fatal(err)
		}

		stats.generation(retry.worker.Name, retry.worker.Pool, time.Now().Add(-7*time.Second), &tokenUsage{InputTokens: 60, OutputTokens: 14})
		stats.reasoningWarning(worker.Name, "complex", true)
		retry.release()
		_, release, err = workers.acquireWorker(t.Context(), Classification, ChatAPI, facts, requirements{retry: true})
		if err != nil {
			t.Fatal(err)
		}

		stats.generation(worker.Name, worker.Pool, time.Now().Add(-time.Second), &tokenUsage{PromptTokens: 10, CompletionTokens: 8})
		release()
		_, release, err = workers.resumeComponent(t.Context(), worker.Pool, worker.Name, facts, requirements{})
		if err != nil {
			t.Fatal(err)
		}

		defer release()
		if _, _, err := workers.acquire(Standard, ChatAPI, requirements{}); err != ErrBusy {
			t.Fatalf("wanted busy worker: %v", err)
		}

		status := handler.Status()
		members := make(map[string]ModelStatus)
		for _, pool := range status.Pools {
			for _, member := range pool.Members {
				if member.Name == worker.Name {
					members[pool.Name] = member
				}
			}
		}

		if member := members["standard"]; member.Assignments != 1 || member.Continuations != 1 || member.Retries != 1 || member.Warmup == nil || member.Warmup.Samples != 1 {
			t.Fatalf("standard scheduling: %+v", member)
		}

		if member := members["standard"]; member.Calls != 2 || member.MeanMS != 1000 || member.Input != 20 || member.Output != 16 || member.OutputRate != 8 || member.ReasoningWarnings != 0 || member.Active != 1 {
			t.Fatalf("standard: %+v", member)
		}

		if member := members["complex"]; member.Assignments != 0 || member.Continuations != 0 || member.Retries != 1 || member.Warmup != nil {
			t.Fatalf("complex scheduling: %+v", member)
		}

		if member := members["complex"]; member.Calls != 1 || member.MeanMS != 7000 || member.Input != 60 || member.Output != 14 || member.OutputRate != 2 || member.ReasoningWarnings != 1 || member.ReasoningStops != 1 || member.Active != 0 {
			t.Fatalf("complex: %+v", member)
		}

		if member := members["simple"]; member.Capacity != 1 || member.Active != 0 || member.Available != 0 || member.Calls != 0 {
			t.Fatalf("unused membership: %+v", member)
		}

		for _, model := range status.Models {
			if model.Name == worker.Name {
				if model.Assignments != 1 || model.Continuations != 1 || model.Retries != 2 || model.Warmup != nil {
					t.Fatalf("global scheduling: %+v", model)
				}

				if model.Calls != 3 || model.MeanMS != 3000 || model.Input != 80 || model.Output != 30 || model.OutputRate != 30.0/9 || model.ReasoningStops != 1 || model.Active != 1 {
					t.Fatalf("global: %+v", model)
				}

				return
			}
		}

		t.Fatal("missing global model")
	})
}

func TestFastestGateway(t *testing.T) {
	var calls atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(out http.ResponseWriter, req *http.Request) {
		if strings.HasPrefix(req.URL.Path, "/classifier/") {
			io.WriteString(out, `{"choices":[{"message":{"content":"{\"workload\":\"standard\"}"}}]}`)
			return
		}

		switch calls.Add(1) {
		case 1:
			out.WriteHeader(http.StatusServiceUnavailable)
			return
		case 2:
			out.Header().Set("Content-Type", "text/event-stream")
			io.WriteString(out, `data: {"choices":[{"delta":{"content":"ok"}}]}`+"\n\ndata: [DONE]\n\n")
			return
		case 5:
			out.Header().Set("Content-Type", "text/event-stream")
			io.WriteString(out, `data: {"choices":[{"delta":{"content":"cut off"}}]}`+"\n\n")
			return
		case 6:
			io.WriteString(out, `{"choices":[{"message":{"content":"partial"},"finish_reason":"length"}]}`)
			return
		}

		io.WriteString(out, `{"choices":[{"message":{"role":"assistant","content":"ok"}}]}`)
	}))
	defer server.Close()
	config := workloadOnlyConfig()
	config.Model("classifier").BaseURL = server.URL + "/classifier"
	config.Model(DefaultName).BaseURL = server.URL + "/local"
	other := *config.Model(DefaultName)
	other.Name, other.BaseURL, other.Priority = "backup", server.URL+"/backup", new(20)
	config.Models = append(config.Models, other)
	group := config.Pool("standard")
	group.Strategy = fastestStrategy
	group.Members = append(group.Members, Member{Model: other.Name})
	handler, err := New(config)
	if err != nil {
		t.Fatal(err)
	}
	defer handler.Close()

	workers := handler.router.workers
	now := time.Unix(0, 0)
	workers.now = func() time.Time { return now }
	request := func(want string, status int) {
		t.Helper()
		out := httptest.NewRecorder()
		body := `{"messages":[{"role":"user","content":"test"}]}`
		handler.ServeHTTP(out, httptest.NewRequest(http.MethodPost, "/v1/"+ChatAPI, strings.NewReader(body)))
		if got := out.Header().Get(EndpointHeader); got != want || out.Code != status {
			t.Fatalf("got %q HTTP %d; expected %q HTTP %d", got, out.Code, want, status)
		}
	}
	request(DefaultName, http.StatusServiceUnavailable)
	request(other.Name, http.StatusOK)
	request(other.Name, http.StatusOK)
	entries := workers.memberships()
	local := entries[membership{"standard", DefaultName}].worker.latency
	backup := entries[membership{"standard", other.Name}].worker.latency
	if !local.failed || len(local.samples) != 0 || len(backup.samples) != 2 {
		t.Fatal("direct routing learned from a failure or missed completed responses")
	}

	now = now.Add(time.Duration(workers.runtime.FastestRefresh))
	request(DefaultName, http.StatusOK)
	if calls.Load() != 4 || local.failed || len(local.samples) != 1 {
		t.Fatal("stale failure did not recover or sampling issued extra generations")
	}

	request(other.Name, http.StatusOK)
	request(DefaultName, http.StatusOK)
	if !local.failed || !backup.failed || len(backup.samples) != 0 || len(local.samples) != 1 {
		t.Fatal("an interrupted stream or token-limited result was counted as a successful response")
	}

	config.Model(DefaultName).Capacity++
	config.Model(other.Name).BaseURL = server.URL + "/replacement"
	reloaded := newPool(config)
	reloaded.inherit(workers)
	entries = reloaded.memberships()
	if len(entries[membership{"standard", DefaultName}].worker.latency.samples) != 1 || len(entries[membership{"standard", other.Name}].worker.latency.samples) != 0 {
		t.Fatal("reload did not preserve only compatible timing history")
	}
}

func TestCustomClassificationRoute(t *testing.T) {
	var calls atomic.Int32
	upstream := httptest.NewServer(http.HandlerFunc(func(out http.ResponseWriter, req *http.Request) {
		var body struct {
			Model           string
			Messages        []struct{ Content string }
			ResponseFormat  json.RawMessage `json:"response_format"`
			ReasoningEffort string          `json:"reasoning_effort"`
		}
		if err := json.NewDecoder(req.Body).Decode(&body); err != nil {
			t.Error(err)
			return
		}

		calls.Add(1)
		if body.ResponseFormat != nil {
			if !strings.Contains(string(body.ResponseFormat), `"coding"`) || !strings.HasPrefix(body.Messages[0].Content, "Choose a label.\n") ||
				!strings.Contains(body.Messages[0].Content, workflowLabel+listWorkflow) {
				t.Error("primary and retry classifiers need the same custom instructions and schema")
			}

			switch body.Model {
			case "tiny":
				io.WriteString(out, `{"choices":[{"finish_reason":"length"}]}`)
			case "judge":
				io.WriteString(out, `{"choices":[{"message":{"content":"{\"workload\":\"coding\"}"}}]}`)
			default:
				t.Errorf("unexpected classification model %q", body.Model)
			}

			return
		}

		if body.Model != "answer" || body.ReasoningEffort != "high" {
			t.Error("answer did not use the selected membership override")
		}

		io.WriteString(out, `{}`)
	}))
	defer upstream.Close()

	config := DefaultConfig()
	config.AllowRemote = true
	config.Classification = ClassificationPolicy{
		Prompt:     "Choose a label.",
		Labels:     map[Workload]Label{"coding": {}},
		RetryPool:  "retry",
		Categories: map[string]Label{},
	}
	config.Model("classifier").Target = Target{BaseURL: upstream.URL, Model: "tiny"}
	answer := config.Model(DefaultName)
	answer.Target = Target{BaseURL: upstream.URL, Model: "answer"}
	answer.ReasoningEfforts = []string{"low", "high"}
	answer.ReasoningEffort = "low"
	judge := Model{Name: "judge", Target: Target{BaseURL: upstream.URL, Model: "judge"}, Capacity: 1, APIs: []string{ChatAPI}}
	remote := judge
	remote.Name, remote.Model, remote.Remote = "remote", "forbidden", true
	config.Models = append(config.Models, judge, remote)
	config.Pools = append(config.Pools,
		PoolConfig{Name: "retry", Members: []Member{{Model: "remote"}, {Model: "judge", Settings: Settings{Priority: new(10)}}}},
		PoolConfig{Name: "fast-code", Classifications: []Workload{"coding"}, Members: []Member{{Model: DefaultName, Settings: Settings{ReasoningEffort: "high"}}}})
	handler, err := New(config)
	if err != nil {
		t.Fatal(err)
	}

	out := httptest.NewRecorder()
	handler.ServeHTTP(out, httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(`{"messages":[{"role":"user","content":"write tests"}]}`)))
	if out.Code != http.StatusOK || calls.Load() != 3 || out.Header().Get(PoolHeader) != "fast-code" || out.Header().Get(WorkloadHeader) != "coding" {
		t.Fatalf("custom classification: %d %v %s",
			out.Code,
			out.Header(),
			out.Body)
	}
}

func TestNPUClassifierRetry(t *testing.T) {
	const (
		task       = "private synthetic task"
		valid      = `{"choices":[{"message":{"content":"{\"workload\":\"standard\"}"}}]}`
		prose      = `data: {"choices":[{"delta":{"content":"private prose"}}]}`
		generation = `data: {"error":{"message":"private failure"}}`
		event      = "event: error\ndata: private error"
	)
	for _, test := range []struct {
		name     string
		bad      []string
		retries  *int
		attempts int32
		fallback int32
	}{
		{"first success", nil, nil, 1, 0},
		{"retry succeeds", []string{prose}, nil, 2, 0},
		{"second retry succeeds", []string{prose, prose}, nil, 3, 0},
		{"second retry fails", []string{prose, prose, prose}, nil, 3, 1},
		{"no retries", []string{prose}, new(0), 1, 1},
		{"single retry", []string{prose, prose}, new(1), 2, 1},
		{"generation recovers", []string{generation, event}, nil, 3, 0},
		{"mixed failures", []string{generation, prose, event}, nil, 3, 1},
		{"generation without retries", []string{event}, new(0), 1, 1},
	} {
		t.Run(test.name, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
			var primary, fallback, answers, aborted atomic.Int32
			upstream := httptest.NewServer(http.HandlerFunc(func(out http.ResponseWriter, req *http.Request) {
				var body struct {
					Stream   bool
					Messages []struct{ Content string }
					Format   json.RawMessage `json:"response_format"`
					Input    string
				}
				if json.NewDecoder(req.Body).Decode(&body) != nil {
					t.Error("invalid upstream request")
					return
				}

				if req.URL.Path == "/local/responses" {
					answers.Add(1)
					if body.Input != task || body.Format != nil || body.Stream {
						t.Error("classification controls leaked into the answer")
					}

					io.WriteString(out, `{}`)
					return
				}

				if len(body.Messages) == 0 || body.Messages[len(body.Messages)-1].Content != task || !strings.Contains(string(body.Format), `"workload"`) {
					t.Error("lost original sample or schema")
				}

				switch req.URL.Path {
				case "/tiny/chat/completions":
					if !body.Stream {
						t.Error("missing NPU stream request")
					}

					out.Header().Set("Content-Type", "text/event-stream")
					if attempt := int(primary.Add(1)); attempt <= len(test.bad) {
						io.WriteString(out, test.bad[attempt-1]+"\n\n")
						out.(http.Flusher).Flush()
						select {
						case <-req.Context().Done():
							aborted.Add(1)

						case <-ctx.Done():
							t.Error("off-track stream was not canceled")
						}

						return
					}

					io.WriteString(out, `data: {"choices":[{"delta":{"content":"{\"workload\":\"standard\"}"},"finish_reason":"stop"}]}`+"\n\ndata: [DONE]\n\n")

				case "/local/chat/completions":
					fallback.Add(1)
					if body.Stream {
						t.Error("NPU stream setting leaked into local retry")
					}

					io.WriteString(out, valid)

				default:
					t.Errorf("unexpected endpoint: %s", req.URL.Path)
				}
			}))
			defer cancel()
			defer upstream.Close()

			config := legacyConfig()
			config.AllowRemote = true
			local := &config.Endpoints[0]
			local.Name, local.Priority, local.Capacity = "local", 10, 1
			local.BaseURL = upstream.URL + "/local"
			config.Endpoints[1].BaseURL = upstream.URL + "/tiny"
			remote := *local
			remote.Name, remote.Priority, remote.Remote = "lan", 1, true
			remote.BaseURL, remote.APIs = upstream.URL+"/lan", []string{ChatAPI}
			config.Endpoints = append(config.Endpoints, remote)
			config.Rules.Category = []decision.Rule[string]{{Then: "analysis"}}
			config.Rules = config.Rules.withDefaults()
			config.Rules.Classify[len(config.Rules.Classify)-1].Then.NPURetries = test.retries
			var logs strings.Builder
			handler, err := NewWithOptions(config, Options{Logger: log.New(&logs, "", 0)})
			if err != nil {
				t.Fatal(err)
			}

			handler.router.workers.classifiers.slots[0].worker.NPU = &npu.Config{}
			out := httptest.NewRecorder()
			handler.ServeHTTP(out, httptest.NewRequestWithContext(ctx, http.MethodPost, "/v1/responses", strings.NewReader(`{"input":"`+task+`"}`)))
			upstream.Close()
			if out.Code != http.StatusOK || primary.Load() != test.attempts || int(aborted.Load()) != len(test.bad) || fallback.Load() != test.fallback || answers.Load() != 1 {
				t.Fatalf("HTTP %d: primary=%d aborted=%d fallback=%d answers=%d: %s",
					out.Code,
					primary.Load(),
					aborted.Load(),
					fallback.Load(),
					answers.Load(),
					logs.String())
			}

			if strings.Contains(logs.String()+out.Body.String(), "private") || strings.Count(logs.String(), "retry=npu") != int(test.attempts-1) ||
				strings.Count(logs.String(), "retry=local_") != int(test.fallback) {
				t.Errorf("unexpected classification log: %s", logs.String())
			}

			if calls := handler.router.workers.stats.models["classifier"].Calls; calls != int64(test.attempts) {
				t.Errorf("classifier calls: %d", calls)
			}

			for _, model := range handler.Status().Models {
				if model.Active != 0 {
					t.Errorf("leaked reservation: %+v", model)
				}
			}
		})
	}
}

func TestClassifierLimitRetry(t *testing.T) {
	const (
		truncated = `{"choices":[{"finish_reason":"length","message":{"content":"{\"workload\":\"simple\""}}]}`
		valid     = `{"choices":[{"finish_reason":"stop","message":{"content":"{\"workload\":\"standard\"}"}}]}`
		input     = "private synthetic task"
	)
	for _, test := range []struct {
		name      string
		status    int
		decision  string
		retry     string
		want      int
		logDetail string
	}{
		{"normal", 200, valid, "", 200, `classifier="classifier"`},
		{"output limit", 200, truncated, valid, 200, "output token limit"},
		{"context limit", 400, `{"error":{"code":"context_length_exceeded","message":"private"}}`, valid, 200, "context limit"},
		{"context type", 413, `{"error":{"type":"exceed_context_size_error","code":413}}`, valid, 200, "context limit"},
		{"second limit", 200, truncated, truncated, 502, `stage=classify classifier="local"`},
		{"invalid retry", 200, truncated, `{"choices":[]}`, 502, "no choices"},
		{"not a limit", 400, `{"error":{"message":"private"}}`, "", 502, "HTTP 400"},
		{"generic oversize", 413, `{"error":{"type":"request_too_large"}}`, "", 502, "HTTP 413"},
		{"upstream failure", 500, `{"error":{"code":"context_length_exceeded"}}`, "", 502, "HTTP 500"},
		{"grammar failure", 500, `{"error":{"code":500,"type":"server_error","message":"got exception: Unexpected empty grammar stack after accepting piece: private (38)"}}`, "", 502, "empty grammar stack"},
		{"bad envelope", 200, `private`, "", 502, "invalid completion"},
		{"bad decision", 200, `{"choices":[{"message":{"content":"private"}}]}`, "", 502, "invalid decision"},
		{"empty", 200, `{"choices":[{"message":{"content":""}}]}`, "", 502, "empty decision"},
	} {
		t.Run(test.name, func(t *testing.T) {
			var primary, retries, answers atomic.Int32
			upstream := httptest.NewServer(http.HandlerFunc(func(out http.ResponseWriter, req *http.Request) {
				var body struct {
					Model           string
					Messages        []struct{ Content string }
					MaxTokens       int             `json:"max_tokens"`
					ReasoningEffort string          `json:"reasoning_effort"`
					ResponseFormat  json.RawMessage `json:"response_format"`
					Reasoning       struct{ Effort string }
					Input           string
				}
				if err := json.NewDecoder(req.Body).Decode(&body); err != nil {
					t.Error(err)
					return
				}

				switch req.URL.Path {
				case "/tiny/chat/completions":
					primary.Add(1)
					if body.MaxTokens != 64 || body.ReasoningEffort != "" {
						t.Errorf("dedicated classifier limit = %d, effort = %q",
							body.MaxTokens,
							body.ReasoningEffort)
					}

					out.WriteHeader(test.status)
					io.WriteString(out, test.decision)

				case "/local/chat/completions":
					retries.Add(1)
					if body.MaxTokens != 512 || body.ReasoningEffort != "low" {
						t.Errorf("standard worker classification limit = %d, effort = %q",
							body.MaxTokens,
							body.ReasoningEffort)
					}

					if body.Model != "local-model" || len(body.Messages) == 0 || body.Messages[len(body.Messages)-1].Content != input ||
						!strings.Contains(string(body.ResponseFormat), `"classification"`) || body.Input != "" {
						t.Error("retry must classify the same sample using local Chat with a decision schema")
					}

					io.WriteString(out, test.retry)

				case "/local/responses":
					answers.Add(1)
					if body.Reasoning.Effort != "xhigh" || body.ReasoningEffort != "" || body.MaxTokens != 0 {
						t.Error("classification settings leaked into the answer request")
					}

					if body.Input != input || len(body.Messages) != 0 || body.ResponseFormat != nil {
						t.Error("answer must use the original request")
					}

					io.WriteString(out, `{}`)

				default:
					t.Errorf("unexpected worker: %s", req.URL.Path)
				}
			}))
			defer upstream.Close()

			config := legacyConfig()
			config.AllowRemote = true
			local := &config.Endpoints[0]
			local.Name, local.Priority, local.Capacity = "local", 10, 1
			local.Target = Target{BaseURL: upstream.URL + "/local", Model: "local-model"}
			local.ReasoningEfforts = []string{"high", "low", "xhigh"}
			local.ReasoningEffort = "xhigh"
			config.Endpoints[1].BaseURL = upstream.URL + "/tiny"
			remote := *local
			remote.Name, remote.Priority, remote.Remote = "lan", 1, true
			remote.BaseURL, remote.APIs = upstream.URL+"/lan", []string{ChatAPI}
			config.Endpoints = append(config.Endpoints, remote)
			config.Rules.Category = []decision.Rule[string]{{Then: "analysis"}}

			var logs strings.Builder
			handler, err := NewWithOptions(config, Options{Logger: log.New(&logs, "", 0)})
			if err != nil {
				t.Fatal(err)
			}

			out := httptest.NewRecorder()
			handler.ServeHTTP(out, httptest.NewRequest(http.MethodPost, "/v1/responses", strings.NewReader(`{"input":"`+input+`"}`)))
			if out.Code != test.want || primary.Load() != 1 || retries.Load() > 1 || (retries.Load() == 1) != (test.retry != "") ||
				answers.Load() > 1 || (answers.Load() == 1) != (test.want == http.StatusOK) {
				t.Fatalf("HTTP %d: primary=%d retries=%d answers=%d: %s",
					out.Code,
					primary.Load(),
					retries.Load(),
					answers.Load(),
					logs.String())
			}

			if !strings.Contains(logs.String(), test.logDetail) || !strings.Contains(logs.String(), "classify_input=history") ||
				strings.Contains(logs.String(), "private") || strings.Contains(out.Body.String(), "private") {
				t.Errorf("unexpected classification details: %s", logs.String())
			}
		})
	}
}

func TestClassifierLimitCapacity(t *testing.T) {
	upstream := httptest.NewServer(http.HandlerFunc(func(out http.ResponseWriter, req *http.Request) {
		if req.URL.Path != "/tiny/chat/completions" {
			t.Errorf("unexpected classification on %s", req.URL.Path)
		}

		io.WriteString(out, `{"choices":[{"finish_reason":"length"}]}`)
	}))
	defer upstream.Close()

	config := legacyConfig()
	config.AllowRemote = true
	config.Rules.Queue = []decision.Rule[QueueLimits]{{Then: QueueLimits{MaxWaiters: 1, Timeout: units.Duration(100 * time.Millisecond)}}}
	config.Endpoints[0].BaseURL = upstream.URL + "/ordinary"
	config.Endpoints[0].Capacity = 1
	config.Endpoints[1].BaseURL = upstream.URL + "/tiny"
	remote := config.Endpoints[0]
	remote.Name, remote.Remote = "remote", true
	config.Endpoints = append(config.Endpoints, remote)
	workers := newPool(config)
	_, release, err := workers.acquire(Standard, ChatAPI, requirements{localOnly: true})
	if err != nil {
		t.Fatal(err)
	}
	defer release()

	gateway := router{workers: workers}
	for _, retry := range []string{"1", ""} {
		out := httptest.NewRecorder()
		gateway.route(out, httptest.NewRequest(http.MethodPost, "/v1/responses", strings.NewReader(`{"input":"test task"}`)))
		if out.Code != http.StatusServiceUnavailable || out.Header().Get("Retry-After") != retry || strings.Contains(out.Body.String(), "gateway_busy") != (retry != "") {
			t.Fatalf("HTTP %d: %s",
				out.Code,
				out.Body.String())
		}

		if len(gateway.history.starts) != 0 || workers.classifiers.slots[0].active != 0 {
			t.Fatal("failed retry consumed a classifier slot or advanced classification history")
		}

		workers.retry.slots[0].worker.APIs = []string{ResponsesAPI}
	}
}

func TestClassifierPool(t *testing.T) {
	var fail, quota atomic.Bool
	var calls, answers, denied atomic.Int32
	upstream := httptest.NewServer(http.HandlerFunc(func(out http.ResponseWriter, req *http.Request) {
		var body struct{ Model string }
		if err := json.NewDecoder(req.Body).Decode(&body); err != nil {
			t.Error(err)
			return
		}

		switch req.URL.Path {
		case "/first/chat/completions", "/second/chat/completions":
			calls.Add(1)
			if req.URL.Path != "/"+body.Model+"/chat/completions" {
				t.Error("classifier model and endpoint differ")
			}

			if fail.Swap(false) {
				out.WriteHeader(http.StatusServiceUnavailable)
				return
			}

			if quota.Load() && body.Model == "first" {
				denied.Add(1)
				out.WriteHeader(http.StatusPaymentRequired)
				return
			}

			fmt.Fprint(out, `{"choices":[{"message":{"content":"{\"workload\":\"standard\"}"}}]}`)

		case "/answer/responses":
			answers.Add(1)
			fmt.Fprint(out, `{}`)

		default:
			t.Errorf("unexpected upstream call: %s", req.URL.Path)
		}
	}))
	defer upstream.Close()
	config := legacyConfig()
	config.Rules.Category = []decision.Rule[string]{{Then: "analysis"}}
	config.Endpoints = config.Endpoints[:1]
	config.Endpoints[0].BaseURL = upstream.URL + "/answer"
	for _, name := range []string{"first", "second"} {
		worker := classifierEndpoint(Target{BaseURL: upstream.URL + "/" + name, Model: name})
		worker.Name = name
		config.Endpoints = append(config.Endpoints, worker)
	}

	if err := config.Validate(); err != nil {
		t.Fatal(err)
	}

	var logs strings.Builder
	workers := newPool(config)
	gateway := router{workers: workers, options: Options{Logger: log.New(&logs, "", 0)}}
	request := func(status int, classifier string) {
		t.Helper()
		logs.Reset()
		out := httptest.NewRecorder()
		gateway.route(out, httptest.NewRequest(http.MethodPost, "/v1/responses", strings.NewReader(`{"input":"test task"}`)))
		if out.Code != status || (classifier != "" && !strings.Contains(logs.String(), `classifier="`+classifier+`"`)) {
			t.Fatalf("HTTP %d: %s",
				out.Code,
				logs.String())
		}

	}

	request(http.StatusOK, "first")
	request(http.StatusOK, "second")
	_, releaseFirst, err := workers.acquire(Classification, ChatAPI, requirements{})
	if err != nil {
		t.Fatal(err)
	}

	fail.Store(true)
	request(http.StatusBadGateway, "")
	request(http.StatusOK, "second")
	_, releaseSecond, err := workers.acquire(Classification, ChatAPI, requirements{})
	if err != nil {
		t.Fatal(err)
	}

	synctest.Test(t, func(t *testing.T) {
		start := time.Now()
		out := httptest.NewRecorder()
		done := make(chan struct{})
		go func() {
			defer close(done)
			gateway.route(out, httptest.NewRequest(http.MethodPost, "/v1/responses", strings.NewReader(`{"input":"test task"}`)))
		}()
		synctest.Wait()
		select {
		case <-done:
			t.Fatal("a busy classifier rejected a request without waiting for capacity")
		default:
		}

		<-done
		if time.Since(start) != 15*time.Second || len(workers.classifiers.waiters) != 0 {
			t.Fatal("timed-out classifier request did not leave the queue on deadline")
		}

		if out.Code != http.StatusServiceUnavailable || out.Header().Get("Retry-After") != "1" || out.Header().Get(PoolHeader) != classifierPool || !strings.Contains(out.Body.String(), `"reason":"queue_timeout"`) {
			t.Fatalf("expected a retryable classifier queue timeout, got %d: %s", out.Code, out.Body.String())
		}

		const deadline = 250 * time.Millisecond
		workers.runtime.RequestTimeout = units.Duration(deadline)
		start = time.Now()
		out = httptest.NewRecorder()
		gateway.route(out, httptest.NewRequest(http.MethodPost, "/v1/responses", strings.NewReader(`{"input":"test task"}`)))
		if out.Code != http.StatusRequestTimeout || time.Since(start) != deadline || len(workers.classifiers.waiters) != 0 {
			t.Fatalf("request deadline did not end the capacity wait: HTTP %d after %s",
				out.Code,
				time.Since(start))
		}
	})

	releaseFirst()
	releaseSecond()
	if calls.Load() != 4 || answers.Load() != 3 {
		t.Fatalf("classifications=%d answers=%d",
			calls.Load(),
			answers.Load())
	}

	quota.Store(true)
	request(http.StatusOK, "second")
	request(http.StatusOK, "second")
	if denied.Load() != 1 || answers.Load() != 5 || workers.classifiers.active != 0 {
		t.Fatal("classifier failover must skip the exhausted model and release both slots")
	}
}

func TestIncrementalRouting(t *testing.T) {
	for _, api := range []string{ChatAPI, ResponsesAPI} {
		t.Run(api, func(t *testing.T) {
			key := "messages"
			tool := `{"role":"assistant","content":null,"tool_calls":[{"id":"one","type":"function","function":{"name":"check","arguments":"{}"}}]},{"role":"tool","tool_call_id":"one","content":"[rescue] two checks failed"}`
			if api == ResponsesAPI {
				key = "input"
				tool = `{"type":"function_call","name":"check","arguments":"{}","call_id":"one"},{"type":"function_call_output","call_id":"one","output":"[rescue] two checks failed"}`
			}

			const first = `{"role":"user","content":"design a queue"},{"role":"assistant","content":"plan"},{"role":"user","content":"<context>hidden</context><userRequest>implement it</userRequest>"}`
			const answer = `,{"role":"assistant","content":"finished"},{"role":"user","content":"thanks"}`
			const cold = "user: design a queue\nassistant: plan\nuser: implement it"
			const delta = "tool: [rescue] two checks failed"
			var fail atomic.Bool
			var forwarded atomic.Value
			upstream := httptest.NewServer(http.HandlerFunc(func(out http.ResponseWriter, req *http.Request) {
				var body map[string]json.RawMessage
				if err := json.NewDecoder(req.Body).Decode(&body); err != nil {
					t.Error(err)
					return
				}

				if req.URL.Path == "/answer/"+api {
					forwarded.Store(string(body[key]))
					fmt.Fprint(out, `{}`)
					return
				}

				var messages []struct{ Content string }
				if req.URL.Path != "/classifier/"+ChatAPI || json.Unmarshal(body["messages"], &messages) != nil || len(messages) == 0 {
					t.Errorf("unexpected call to %s", req.URL.Path)
					return
				}

				if fail.Swap(false) {
					out.WriteHeader(http.StatusServiceUnavailable)
					return
				}

				text := messages[len(messages)-1].Content
				label := map[string]Workload{cold: Complex, delta: Standard, "thanks": Simple}[text]
				if label == "" {
					t.Errorf("unexpected classifier sample %q", text)
				}

				fmt.Fprintf(out, `{"choices":[{"message":{"content":"{\"workload\":\"%s\"}"}}]}`, label)
			}))
			defer upstream.Close()
			config := workloadOnlyConfig()
			config.Model(DefaultName).BaseURL = upstream.URL + "/answer"
			config.Model("classifier").BaseURL = upstream.URL + "/classifier"
			var logs strings.Builder
			handler, err := NewWithOptions(config, Options{Logger: log.New(&logs, "", 0)})
			if err != nil {
				t.Fatal(err)
			}

			request := func(history, mode string, want Workload) {
				t.Helper()
				logs.Reset()
				forwarded.Store("")
				raw := `{"` + key + `":[` + history + `]}`
				out := httptest.NewRecorder()
				handler.ServeHTTP(out, httptest.NewRequest(http.MethodPost, "/v1/"+api, strings.NewReader(raw)))
				if want == "" {
					if out.Code != http.StatusBadGateway || forwarded.Load() != "" {
						t.Fatal("classifier failure should not dispatch")
					}

					return
				}

				if out.Code != http.StatusOK || out.Header().Get(WorkloadHeader) != string(want) || !strings.Contains(logs.String(), "classify_input="+mode) || strings.Contains(logs.String(), "two checks failed") {
					t.Fatalf("unexpected route: %s", logs.String())
				}

				var got, expected any
				if json.Unmarshal([]byte(forwarded.Load().(string)), &got) != nil || json.Unmarshal([]byte("["+history+"]"), &expected) != nil || !reflect.DeepEqual(got, expected) {
					t.Fatal("answer worker lost the full conversation")
				}
			}

			fail.Store(true)
			request(first, "", "")
			request(first, "history", Complex)
			request(first+","+tool, "delta", Standard)
			request(first+","+tool, "replay", Standard)
			request(first+","+tool+answer, "delta", Simple)
		})
	}
}

func TestForward(t *testing.T) {
	for api, content := range map[string]string{
		ChatAPI:      `"messages":[{"role":"user","content":"earlier"},{"role":"user","content":"test task"}]`,
		ResponsesAPI: `"input":[{"role":"user","content":[{"type":"input_text","text":"test task"}]}]`,
	} {
		t.Run(api, func(t *testing.T) {
			expected := "test task"
			if api == ChatAPI {
				expected = "user: earlier\nuser: test task"
			}

			server := testGateway(t, func(out http.ResponseWriter, req *http.Request) {
				data, _ := io.ReadAll(req.Body)
				if req.URL.Path != "/v1/"+api || req.Header.Get("Authorization") != "Bearer worker-only" ||
					!strings.Contains(string(data), content) || !strings.Contains(string(data), `"model":"answer"`) ||
					!strings.Contains(string(data), `"tools":[]`) {
					t.Errorf("unexpected worker request: %s", data)
				}

				fmt.Fprint(out, `{"id":"response"}`)
			}, "standard", expected, nil)
			body := `{` + content + `,"model":"llmgw","tools":[]}`
			req, _ := http.NewRequest(http.MethodPost, server.URL+"/v1/"+api, strings.NewReader(body))
			req.Header.Set("Authorization", "Bearer client-only")
			response, err := server.Client().Do(req)
			if err != nil {
				t.Fatal(err)
			}

			defer response.Body.Close()
			data, _ := io.ReadAll(response.Body)
			if string(data) != `{"id":"response"}` || response.Header.Get(WorkloadHeader) != "standard" || response.Header.Get(EndpointHeader) != DefaultName {
				t.Fatalf("response: %s", data)
			}
		})
	}
}

func TestInspectTask(t *testing.T) {
	for _, test := range []struct {
		api   string
		body  string
		text  string
		needs requirements
	}{
		{ChatAPI, `{"messages":[{"role":"user","content":[{"type":"image_url","image_url":{"url":"hidden"}}]},{"role":"user","content":"follow up"}],"reasoning_effort":"low"}`, "follow up", requirements{vision: true, effort: "low"}},
		{ChatAPI, `{"messages":[{"role":"user","content":[{"type":"image_url","image_url":{"url":"hidden"}}]}]}`, "Analyze the supplied media.", requirements{vision: true}},
		{ResponsesAPI, `{"input":[{"role":"user","content":[{"type":"input_text","text":"question"},{"type":"input_image","image_url":"hidden"}]}],"reasoning":{"effort":"high"}}`, "question", requirements{vision: true, effort: "high"}},
		{ResponsesAPI, `{"input":[{"role":"user","content":"question"},{"type":"function_call_output","output":[{"type":"input_image","image_url":"hidden"}]}]}`, "question", requirements{vision: true}},
		{ResponsesAPI, `{"input":"describe image_url","reasoning":{"effort":"xhigh"}}`, "describe image_url", requirements{effort: "xhigh"}},
	} {
		var body map[string]json.RawMessage
		if err := json.Unmarshal([]byte(test.body), &body); err != nil {
			t.Fatal(err)
		}

		task, needs, err := inspectTask(test.api, body)
		if err != nil || task.user != test.text || needs != test.needs {
			t.Fatalf("%s: got %q %+v: %v",
				test.body,
				task.user,
				needs,
				err)
		}
	}
}

func TestChatToolEligibility(t *testing.T) {
	for _, test := range []struct {
		name, api, body string
		planning        bool
		fallback        bool
	}{
		{"plain", ChatAPI, `{"messages":[{"role":"user","content":"hello"}],"tools":[]}`, false, false},
		{"function", ChatAPI, agentChat, false, true},
		{"offered", ChatAPI, `{"messages":[{"role":"user","content":"hello"}],"tools":[{"type":"function","function":{"name":"read"}}]}`, false, true},
		{"legacy", ChatAPI, `{"messages":[{"role":"user","content":"hello"}],"functions":[{"name":"read"}]}`, false, true},
		{"result", ChatAPI, `{"messages":[{"role":"user","content":"hello"},{"role":"tool","content":"result"}]}`, false, true},
		{"responses", ResponsesAPI, `{"input":"hello","tools":[{"type":"function","name":"read"}]}`, false, false},
		{"internal responses", ChatAPI, agentChat, true, false},
	} {
		t.Run(test.name, func(t *testing.T) {
			config := DefaultConfig()
			primary := config.Model(DefaultName)
			primary.Vision = true
			primary.ReasoningEfforts = []string{"low"}
			backup := *primary
			backup.Name = "backup"
			primary.DisableChatTools = true
			primary.PlanningAPI = ResponsesAPI
			primary.Cooldown = testCooldown
			config.Models = append(config.Models, backup)
			group := config.Pool("standard")
			group.Strategy = fastestStrategy
			group.Members = append(group.Members, Member{Model: backup.Name})
			workers := newPool(config)
			var body map[string]json.RawMessage
			if err := json.Unmarshal([]byte(test.body), &body); err != nil {
				t.Fatal(err)
			}

			_, needs, err := inspectTask(test.api, body)
			if err != nil {
				t.Fatal(err)
			}

			needs.planning = test.planning
			if needs.chatTools {
				chatOnly := Endpoint{DisableChatTools: true, planningAPI: ChatAPI, Vision: true, ReasoningEfforts: primary.ReasoningEfforts}
				if chatOnly.supports(needs) {
					t.Fatal("tool request eligible for a worker configured for tool-free Chat only")
				}
			}

			worker, release, err := workers.acquire(Standard, test.api, needs)
			if err != nil {
				t.Fatal(err)
			}

			defer release()
			if (worker.Name == backup.Name) != test.fallback || (workers.models[DefaultName].cooldown.remaining(workers.now()) > 0) != test.fallback {
				t.Fatalf("selected %s, wanted fallback=%t without reserving an incompatible slot", worker.Name, test.fallback)
			}
		})
	}
}

func TestPoolReasoningForwarding(t *testing.T) {
	for _, test := range []struct {
		name, api, input, want string
	}{
		{"chat", ChatAPI, `{"messages":[{"role":"user","content":"test"}],"reasoning_effort":"medium"}`, "low"},
		{"chat tools", ChatAPI, `{"messages":[{"role":"user","content":"test"}],"reasoning_effort":"medium","tools":[{"type":"function","function":{"name":"read_file"}}]}`, "none"},
		{"chat functions", ChatAPI, `{"messages":[{"role":"user","content":"test"}],"functions":[{"name":"read_file"}]}`, "none"},
		{"responses tools", ResponsesAPI, `{"input":"test","reasoning":{"effort":"medium"},"tools":[{"type":"function","name":"read_file"}]}`, "low"},
		{"responses", ResponsesAPI, `{"input":"test","reasoning":{"effort":"low","summary":"auto"}}`, "none"},
		{"responses effort alias", ResponsesAPI, `{"input":"test","reasoning_effort":"high"}`, "high"},
		{"responses alias and summary", ResponsesAPI, `{"input":"test","reasoning_effort":"low","reasoning":{"summary":"auto"}}`, "none"},
		{"responses matching efforts", ResponsesAPI, `{"input":"test","reasoning_effort":"l\u006fw","reasoning":{"effort":"low"}}`, "none"},
		{"responses null alias", ResponsesAPI, `{"input":"test","reasoning_effort":null,"reasoning":{"effort":"high"}}`, "high"},
		{"responses null native", ResponsesAPI, `{"input":"test","reasoning_effort":"low","reasoning":{"effort":null}}`, "none"},
		{"responses conflicting efforts", ResponsesAPI, `{"input":"test","reasoning_effort":"low","reasoning":{"effort":"high"}}`, ""},
		{"responses invalid alias", ResponsesAPI, `{"input":"test","reasoning_effort":"unknown"}`, ""},
		{"responses invalid reasoning", ResponsesAPI, `{"input":"test","reasoning_effort":"low","reasoning":true}`, ""},
		{"unmapped", ChatAPI, `{"messages":[{"role":"user","content":"test"}],"reasoning_effort":"high"}`, "high"},
		{"omitted", ResponsesAPI, `{"input":"test"}`, "low"},
	} {
		t.Run(test.name, func(t *testing.T) {
			var counts atomic.Int32
			upstream := httptest.NewServer(http.HandlerFunc(func(out http.ResponseWriter, req *http.Request) {
				if test.want == "" {
					t.Error("invalid effort reached an upstream")
					return
				}

				var body map[string]json.RawMessage
				if err := json.NewDecoder(req.Body).Decode(&body); err != nil {
					t.Error(err)
					return
				}

				if body["response_format"] != nil {
					if body["reasoning_effort"] != nil {
						t.Error("pool map leaked into classification")
					}

					io.WriteString(out, `{"choices":[{"message":{"content":"{\"workload\":\"standard\"}"}}]}`)
					return
				}

				if effort, err := requestedEffort(test.api, body); err != nil || effort != test.want {
					t.Errorf("got effort %q, want %q: %v",
						effort,
						test.want,
						err)
				}

				if test.api == ResponsesAPI && body["reasoning_effort"] != nil {
					t.Error("Chat effort field leaked into Responses")
				}

				if (test.name == "responses" || test.name == "responses alias and summary") && string(body["reasoning"]) != `{"effort":"none","summary":"auto"}` {
					t.Error("mapping changed other reasoning settings")
				}

				if req.URL.Path == "/"+openai.CountAPI {
					counts.Add(1)
					io.WriteString(out, `{"input_tokens":20}`)
					return
				}

				io.WriteString(out, `{}`)
			}))
			defer upstream.Close()

			config := workloadOnlyConfig()
			config.Model("classifier").BaseURL = upstream.URL
			answer := config.Model(DefaultName)
			answer.BaseURL = upstream.URL
			answer.ReasoningEfforts = []string{"none", "low", "high", "xhigh"}
			answer.ReasoningEffort = "xhigh"
			answer.ChatToolReasoningEffort = "none"
			if test.api == ResponsesAPI {
				answer.ContextTokens, answer.MaxInputTokens, answer.MaxOutputTokens = 1050000, 272000, 128000
			}

			config.Pool("standard").ReasoningEffortMap = map[string]string{"default": "low", "medium": "low", "low": "none"}
			var logs strings.Builder
			handler, err := NewWithOptions(config, Options{Logger: log.New(&logs, "", 0)})
			if err != nil {
				t.Fatal(err)
			}

			out := httptest.NewRecorder()
			handler.ServeHTTP(out, httptest.NewRequest(http.MethodPost, "/v1/"+test.api, strings.NewReader(test.input)))
			if test.want == "" {
				if out.Code != http.StatusBadRequest || !strings.Contains(out.Body.String(), "reasoning") {
					t.Fatalf("expected reasoning validation error, got HTTP %d: %s", out.Code, out.Body.String())
				}

				return
			}

			if test.api == ResponsesAPI && counts.Load() != 1 {
				t.Errorf("expected one Responses input count, got %d", counts.Load())
			}

			if out.Code != http.StatusOK || !strings.Contains(logs.String(), "effort="+test.want+" ") {
				t.Fatalf("HTTP %d: %s",
					out.Code,
					logs.String())
			}
		})
	}
}

func TestReasoningOverride(t *testing.T) {
	worker := Endpoint{ReasoningEffort: "xhigh"}
	for _, api := range []string{ChatAPI, ResponsesAPI} {
		body := make(map[string]json.RawMessage)
		if err := worker.prepare(api, body, ""); err != nil {
			t.Fatal(err)
		}

		if api == ChatAPI && string(body["reasoning_effort"]) != `"xhigh"` {
			t.Fatal("missing Chat Completions effort")
		}

		if api == ResponsesAPI && string(body["reasoning"]) != `{"effort":"xhigh"}` {
			t.Fatal("missing Responses effort")
		}
	}

	body := map[string]json.RawMessage{"reasoning": json.RawMessage(`{"effort":"low","summary":"auto"}`)}
	if err := worker.prepare(ResponsesAPI, body, "low"); err != nil || string(body["reasoning"]) != `{"effort":"xhigh","summary":"auto"}` {
		t.Fatalf("unexpected reasoning: %s", body["reasoning"])
	}
}

func TestChatToolReasoningEffort(t *testing.T) {
	const tools = `[{"type":"function","function":{"name":"read_file","parameters":{"type":"object"}}}]`
	for _, test := range []struct {
		name     string
		override string
		tools    string
		history  *responseHistory
		want     string
	}{
		{"unconfigured worker", "", tools, nil, "low"},
		{"direct chat with tools", "none", tools, nil, "none"},
		{"chat without tools", "none", `[]`, nil, "low"},
		{"custom tool only", "none", `[{"type":"custom","custom":{"name":"edit"}}]`, nil, "low"},
		{"converted responses with tools", "none", tools, &responseHistory{}, "low"},
	} {
		t.Run(test.name, func(t *testing.T) {
			worker := Endpoint{ReasoningEfforts: []string{"none", "low"}, ChatToolReasoningEffort: test.override, planningAPI: ResponsesAPI}
			request := generationRequest{api: ChatAPI, body: map[string]json.RawMessage{
				"messages": json.RawMessage(`[{"role":"user","content":"read"}]`),
				"tools":    json.RawMessage(test.tools),
			}}
			if _, err := request.prepare(t.Context(), worker, "low", test.history); err != nil {
				t.Fatal(err)
			}

			if test.history == nil && string(request.body["tools"]) != test.tools {
				t.Fatal("changed client tool definitions")
			}

			if got, err := requestedEffort(request.api, request.body); err != nil || got != test.want {
				t.Fatalf("%s: got effort %q, want %q: %v", request.api, got, test.want, err)
			}
		})
	}
}

func TestFixedEffort(t *testing.T) {
	worker := Endpoint{FixedReasoningEffort: "high"}
	body := map[string]json.RawMessage{"reasoning_effort": json.RawMessage(`"high"`)}
	if err := worker.prepare(ChatAPI, body, "high"); err != nil || body["reasoning_effort"] != nil {
		t.Fatal("fixed Chat worker received an effort parameter")
	}

	body["reasoning"] = json.RawMessage(`{"effort":"high","summary":"auto"}`)
	if err := worker.prepare(ResponsesAPI, body, "high"); err != nil || string(body["reasoning"]) != `{"summary":"auto"}` {
		t.Fatal("fixed Responses worker must omit only effort")
	}

	body["reasoning"] = json.RawMessage(`{"effort":"high"}`)
	if err := worker.prepare(ResponsesAPI, body, "high"); err != nil || body["reasoning"] != nil {
		t.Fatal("empty reasoning object should be omitted")
	}
}

func TestPlanningBudgetDiagnostics(t *testing.T) {
	for _, test := range []struct {
		name   string
		budget completionBudget
		want   string
	}{
		{"headroom", completionBudget{requested: 1024, remaining: 90, limit: 90}, "limit=90 limited_by=context"},
		{"equal caps", completionBudget{requested: 16384, remaining: 20000, limit: 16384}, "limit=16384 limited_by=client+model"},
		{"no explicit cap", completionBudget{}, "limit=unknown limited_by=provider"},
	} {
		t.Run(test.name, func(t *testing.T) {
			worker := Endpoint{Pool: plannerPool, MaxOutputTokens: 16384, planningAPI: ResponsesAPI}
			if test.budget.limit == 0 {
				worker.MaxOutputTokens = 0
			}

			data := []byte(`{"usage":{"output_tokens":90,"output_tokens_details":{"reasoning_tokens":0}}}`)
			failure := test.budget.exhausted(worker, requirements{}, data).(*completionLimitError)
			if !strings.Contains(failure.reason, test.want) || strings.Contains(failure.reason, " in=") || !strings.Contains(failure.reason, " out=90 reasoning=0") {
				t.Errorf("unexpected limit diagnostics: %s", failure.reason)
			}
		})
	}
}

func TestCountFailure(t *testing.T) {
	for _, test := range []struct{ reply, want string }{
		{`{"error":{"code":"insufficient_quota","message":"private"}}`, "insufficient_quota"},
		{`{"error":"Unexpected endpoint or method. (POST /v1/responses/input_tokens) private"}`, "does not support"},
		{`{"error":{"message":"private"},"input_tokens":12}`, "provider returned an error"},
		{`{"content":"private"}`, "missing input_tokens"},
		{`{"input_tokens":0}`, "must be positive"},
		{`{"input_tokens":"private"}`, "integer input_tokens"},
		{`<html>private</html>`, "not valid JSON"},
		{strings.Repeat("private", maxCountBytes), "runtime.count_bytes"},
	} {
		t.Run(test.want, func(t *testing.T) {
			counter := httptest.NewServer(http.HandlerFunc(func(out http.ResponseWriter, req *http.Request) {
				if req.URL.Path != "/v1/"+openai.CountAPI {
					t.Error("unexpected generation request")
				}

				io.WriteString(out, test.reply)
			}))
			defer counter.Close()
			worker := Endpoint{Name: "lan", Pool: "complex", Target: Target{BaseURL: counter.URL + "/v1", Model: "qwen"}}
			_, err := worker.countInput(t.Context(), nil)
			failure, ok := err.(*routeFailure)
			if !ok || failure.endpoint != worker.Name || failure.pool != worker.Pool || !strings.Contains(failure.reason, test.want) ||
				!strings.Contains(failure.reason, openai.CountAPI) || strings.Contains(failure.reason, "private") {
				t.Fatalf("unexpected counter diagnostic: %v", err)
			}
		})
	}
}

func TestInputBudget(t *testing.T) {
	for _, test := range []struct {
		api   string
		input int
		want  int
	}{
		{ResponsesAPI, 272000, 0},
		{ResponsesAPI, 272001, http.StatusRequestEntityTooLarge},
		{ChatAPI, 272000 - openai.DefaultChatReserve - openai.DefaultItemReserve, 0},
		{ChatAPI, 272001 - openai.DefaultChatReserve - openai.DefaultItemReserve, http.StatusRequestEntityTooLarge},
	} {
		t.Run(fmt.Sprintf("%s/%d", test.api, test.input), func(t *testing.T) {
			counter := httptest.NewServer(http.HandlerFunc(func(out http.ResponseWriter, req *http.Request) {
				if req.URL.Path != "/v1/"+openai.CountAPI {
					t.Error("unexpected generation")
				}

				fmt.Fprintf(out, `{"input_tokens":%d}`, test.input)
			}))
			defer counter.Close()
			worker := Endpoint{ContextTokens: 1050000, MaxInputTokens: 272000, MaxOutputTokens: 128000}
			worker.BaseURL = counter.URL + "/v1"
			body := map[string]json.RawMessage{"input": json.RawMessage(`"test"`)}
			if test.api == ChatAPI {
				body = map[string]json.RawMessage{"messages": json.RawMessage(`[{"role":"user","content":"test"}]`)}
			}

			var budget completionBudget
			status, err := budget.apply(t.Context(), worker, test.api, body)
			if status != test.want || (status == 0 && (err != nil || budget.limit != 128000)) ||
				(status != 0 && (err == nil || !strings.Contains(err.Error(), "max_input_tokens"))) {
				t.Fatalf("unexpected input budget: status=%d limit=%d err=%v", status, budget.limit, err)
			}
		})
	}
}

func TestContextBudget(t *testing.T) {
	for _, test := range []struct {
		name   string
		api    string
		body   string
		count  string
		status int
		output string
	}{
		{"chat", ChatAPI, `{"messages":[{"role":"user","content":"test task"}]}`, `{"input_tokens":270000}`, 0, "968"},
		{"legacy", ChatAPI, `{"messages":[{"role":"user","content":"test task"}],"max_tokens":64}`, `{"input_tokens":42}`, 0, "64"},
		{"tools", ChatAPI, `{"tools":[{}]}`, "", http.StatusBadRequest, ""},
		{"multiple choices", ChatAPI, `{"messages":[{"role":"user","content":"hello"}],"n":2}`, "", http.StatusBadRequest, ""},
		{"tool history", ChatAPI, `{"messages":[{"role":"assistant","content":"hello","tool_calls":[{}]}]}`, "", http.StatusBadRequest, ""},
		{"bad limit", ChatAPI, `{"max_completion_tokens":-1}`, "", http.StatusBadRequest, ""},
		{"stored prompt", ResponsesAPI, `{"input":"hello","prompt":{"id":"template"}}`, "", http.StatusBadRequest, ""},
		{"media", ChatAPI, `{"messages":[{"role":"user","content":[{"type":"image_url"}]}]}`, "", http.StatusBadRequest, ""},
		{"unknown media", ChatAPI, `{"messages":[{"role":"user","content":[{"type":"input_audio"}]}]}`, "", http.StatusBadRequest, ""},
		{"bad tool choice", ChatAPI, `{"messages":[{"role":"user","content":"question"}],"tool_choice":{"type":"custom"}}`, "", http.StatusBadRequest, ""},
		{"unknown tool field", ChatAPI, `{"messages":[{"role":"user","content":"question"}],"tools":[{"type":"function","function":{"name":"read","extra":"unknown"}}]}`, "", http.StatusBadRequest, ""},
		{"missing tool ID", ChatAPI, `{"messages":[{"role":"tool","content":"result"}]}`, "", http.StatusBadRequest, ""},
		{"default", ResponsesAPI, `{"input":"test task"}`, `{"input_tokens":120}`, 0, "16384"},
		{"small", ResponsesAPI, `{"input":"test task","max_output_tokens":64}`, `{"input_tokens":120}`, 0, "64"},
		{"large", ResponsesAPI, `{"input":"test task","max_output_tokens":99999}`, `{"input_tokens":120}`, 0, "16384"},
		{"remaining", ResponsesAPI, `{"input":"test task"}`, `{"input_tokens":271900}`, 0, "100"},
		{"no space", ResponsesAPI, `{"input":"test task"}`, `{"input_tokens":272000}`, http.StatusRequestEntityTooLarge, ""},
		{"bad count", ResponsesAPI, `{"input":"test task"}`, `{}`, http.StatusBadGateway, ""},
	} {
		t.Run(test.name, func(t *testing.T) {
			counter := httptest.NewServer(http.HandlerFunc(func(out http.ResponseWriter, req *http.Request) {
				var payload map[string]json.RawMessage
				if test.count == "" || req.URL.Path != "/v1/responses/input_tokens" || json.NewDecoder(req.Body).Decode(&payload) != nil ||
					payload["input"] == nil || string(payload["reasoning"]) != `{"effort":"xhigh"}` || payload["max_output_tokens"] != nil {
					t.Error("unexpected counting request")
				}

				fmt.Fprint(out, test.count)
			}))
			defer counter.Close()
			worker := Endpoint{ContextTokens: 272000, MaxOutputTokens: 16384, ReasoningEffort: "xhigh"}
			worker.BaseURL = counter.URL + "/v1"
			var body map[string]json.RawMessage
			if err := json.Unmarshal([]byte(test.body), &body); err != nil {
				t.Fatal(err)
			}

			if err := worker.prepare(test.api, body, ""); err != nil {
				t.Fatal(err)
			}

			status, err := worker.limitTokens(t.Context(), test.api, body)
			if status != test.status || (err == nil) != (status == 0) {
				t.Fatalf("unexpected budget result: %d %v",
					status,
					err)
			}

			key := "max_output_tokens"
			if test.api == ChatAPI {
				key = "max_completion_tokens"
			}

			if err == nil && (string(body[key]) != test.output || body["max_tokens"] != nil) {
				t.Errorf("unexpected output cap: %s", body[key])
			}
		})
	}
}

const agentChat = `{
	"messages":[
		{"role":"user","content":[{"type":"text","text":"test task"},{"type":"image_url","image_url":{"url":"data:image/png;base64,AQID","detail":"high"}}]},
		{"role":"assistant","content":null,"tool_calls":[{"type":"function","id":"call_1","function":{"name":"read","arguments":"{}"}}]},
		{"role":"tool","tool_call_id":"call_1","content":"tool result"}
	],
	"tools":[{"type":"function","function":{"name":"read","description":"Read file","parameters":{"type":"object"}}}],
	"tool_choice":{"type":"function","function":{"name":"read"}},
	"parallel_tool_calls":false,"stream":true,"n":1,"reasoning_effort":"low"
}`

func TestContextRetry(t *testing.T) {
	for _, api := range []string{ChatAPI, ResponsesAPI} {
		t.Run(api, func(t *testing.T) {
			var classified, counted, generated atomic.Int32
			server := httptest.NewServer(http.HandlerFunc(func(out http.ResponseWriter, req *http.Request) {
				switch req.URL.Path {
				case "/classifier/" + ChatAPI:
					classified.Add(1)
					io.WriteString(out, `{"choices":[{"message":{"content":"{\"workload\":\"standard\"}"}}]}`)
				case "/large/" + openai.CountAPI:
					counted.Add(1)
					io.WriteString(out, `{"input_tokens":112866}`)
				case "/large/" + api:
					generated.Add(1)
					var body map[string]json.RawMessage
					if json.NewDecoder(req.Body).Decode(&body) != nil || string(body["model"]) != `"large-model"` {
						t.Error("wrong generation target")
					}

					if api == ChatAPI && (string(body["max_completion_tokens"]) != "234" || body["max_tokens"] != nil) ||
						api == ResponsesAPI && string(body["max_output_tokens"]) != "234" {
						t.Error("lost the original completion budget")
					}

					io.WriteString(out, `{"id":"success"}`)
				default:
					t.Errorf("unexpected request: %s", req.URL.Path)
				}
			}))
			defer server.Close()

			config := workloadOnlyConfig()
			config.Model("classifier").BaseURL = server.URL + "/classifier"
			small := config.Model(DefaultName)
			small.BaseURL = server.URL + "/small"
			small.ContextTokens, small.MaxOutputTokens, small.TokenCounter = 32, 16, openai.Cl100kCount
			large := *small
			large.Name, large.Model, large.BaseURL = "large", "large-model", server.URL+"/large"
			large.ContextTokens, large.MaxOutputTokens, large.TokenCounter = 262144, 16000, openai.ProviderCount
			if api == ResponsesAPI {
				small.ContextTokens, small.MaxInputTokens = 262144, 32
			}

			config.Models = append(config.Models, large)
			config.Pool("standard").Members = []Member{{Model: DefaultName, Settings: Settings{Priority: new(1)}}, {Model: large.Name, Settings: Settings{Priority: new(2)}}}
			var logs strings.Builder
			handler, err := NewWithOptions(config, Options{Logger: log.New(&logs, "", 0)})
			if err != nil {
				t.Fatal(err)
			}

			text := strings.Repeat("private task ", 60)
			input := `{"messages":[{"role":"user","content":"` + text + `"}],"max_tokens":234}`
			if api == ResponsesAPI {
				input = `{"input":"` + text + `","max_output_tokens":234}`
			}

			out := httptest.NewRecorder()
			handler.ServeHTTP(out, httptest.NewRequest(http.MethodPost, "/v1/"+api, strings.NewReader(input)))
			if out.Code != http.StatusOK || out.Header().Get(EndpointHeader) != "large" || classified.Load() != 1 || counted.Load() != 1 || generated.Load() != 1 ||
				!strings.Contains(logs.String(), "context_retry") || strings.Contains(logs.String(), "private") {
				t.Fatalf("context retry HTTP %d: %s", out.Code, logs.String())
			}
		})
	}
}

func TestContextRetryLimits(t *testing.T) {
	for _, test := range []struct {
		name   string
		status int
		counts int32
		target string
	}{
		{"larger worker", http.StatusOK, 2, "large"},
		{"all full", http.StatusRequestEntityTooLarge, 2, "large"},
		{"disabled", http.StatusRequestEntityTooLarge, 1, DefaultName},
		{"busy", http.StatusServiceUnavailable, 1, DefaultName},
		{"cooling alternative", http.StatusRequestEntityTooLarge, 1, DefaultName},
		{"counter failed", http.StatusBadGateway, 1, DefaultName},
		{"unsupported vision", http.StatusRequestEntityTooLarge, 1, DefaultName},
		{"compaction then larger worker", http.StatusOK, 3, "large"},
		{"compaction summary then larger worker", http.StatusOK, 4, "large"},
		{"compaction still too large", http.StatusRequestEntityTooLarge, 2, DefaultName},
		{"compaction recount budget", http.StatusRequestEntityTooLarge, 3, DefaultName},
		{"compaction recount failed", http.StatusBadGateway, 2, DefaultName},
		{"compaction disabled", http.StatusRequestEntityTooLarge, 1, DefaultName},
		{"compaction insufficient savings", http.StatusRequestEntityTooLarge, 1, DefaultName},
	} {
		t.Run(test.name, func(t *testing.T) {
			withHistory := strings.HasPrefix(test.name, "compaction ")
			escalate := test.name == "compaction summary then larger worker"
			history := strings.Repeat("private history ", 300)
			var counts, generations atomic.Int32
			upstream := httptest.NewServer(http.HandlerFunc(func(out http.ResponseWriter, req *http.Request) {
				switch req.URL.Path {
				case "/classifier/" + ChatAPI:
					io.WriteString(out, `{"choices":[{"message":{"content":"{\"workload\":\"standard\"}"}}]}`)
				case "/small/" + openai.CountAPI, "/large/" + openai.CountAPI:
					if counts.Add(1) > test.counts {
						t.Error("repeated a rejected preflight")
						out.WriteHeader(http.StatusInternalServerError)
						return
					}

					if withHistory {
						data, err := io.ReadAll(req.Body)
						original := counts.Load() == 1 || req.URL.Path == "/large/"+openai.CountAPI
						if err != nil || strings.Contains(string(data), history) != original {
							t.Error("only the same-worker recount should use shorter history")
						}

						if escalate && strings.Contains(string(data), "specialist note") != (counts.Load() == 3) {
							t.Error("summary should be counted only on the first worker")
						}
					}

					if test.name == "compaction recount budget" {
						fmt.Fprintf(out, `{"input_tokens":%d}`, 112869-counts.Load())
						return
					}

					if test.name == "counter failed" || (test.name == "compaction recount failed" && counts.Load() == 2) {
						out.WriteHeader(http.StatusUnauthorized)
						return
					}

					io.WriteString(out, `{"input_tokens":112866}`)
				case "/special/" + ChatAPI:
					if !escalate || counts.Load() != 2 {
						t.Error("unexpected exceptional generation")
					}

					io.WriteString(out, summaryReply("specialist note"))
				case "/large/" + ChatAPI:
					generations.Add(1)
					if withHistory {
						data, err := io.ReadAll(req.Body)
						if err != nil || !strings.Contains(string(data), history) {
							t.Error("alternative worker did not receive the original history")
						}
					}

					io.WriteString(out, `{"choices":[{"message":{"content":"ok"}}]}`)
				default:
					t.Errorf("unexpected generation or exceptional overflow: %s", req.URL.Path)
				}
			}))
			defer upstream.Close()

			config := workloadOnlyConfig()
			config.Runtime.ChatReserve, config.Runtime.ItemReserve = new(2760), new(0)
			if test.name == "disabled" || withHistory && test.target == DefaultName {
				config.Runtime.RetryContext = new(false)
			}

			switch test.name {
			case "compaction disabled":
				config.Planner.Compaction.OnInputOverflow = new(false)
			case "compaction recount budget":
				config.Planner.Compaction.InputRecounts = 2
				config.Planner.Compaction.LocalOmissionFallback = new(true)
			case "compaction insufficient savings":
				config.Planner.Compaction.MinSavingsBytes = units.ByteSize(len(history))
			}

			config.Rules.Queue = []decision.Rule[QueueLimits]{{Then: QueueLimits{Timeout: testCooldown}}}
			config.Model("classifier").BaseURL = upstream.URL + "/classifier"
			small := config.Model(DefaultName)
			small.BaseURL, small.Priority, small.Vision = upstream.URL+"/small", new(1), true
			small.ContextTokens, small.MaxOutputTokens = 115072, 16000
			large := *small
			large.Name, large.BaseURL, large.Priority = "large", upstream.URL+"/large", new(2)
			large.Vision = test.name != "unsupported vision"
			if test.name != "all full" {
				large.ContextTokens = 262144
			}

			special := large
			special.Name, special.BaseURL = "special", upstream.URL+"/special"
			special.APIs = []string{ChatAPI}
			if escalate {
				config.Planner.Compaction.SpecialistEscalation.Enabled = new(true)
				special.TokenCounter = openai.O200kCount
			}

			if test.name == "cooling alternative" {
				small.ContextTokens, small.MaxInputTokens = 262144, 115072
				large.Cooldown, large.TokenCounter = testCooldown, openai.O200kCount
			}

			config.Models = append(config.Models, large, special)
			config.Pool("standard").Members = []Member{{Model: DefaultName}, {Model: large.Name}}
			config.Pool(exceptionalPool).Members = []Member{{Model: special.Name}}
			config.Pool(exceptionalPool).Classifications = []Workload{Standard}
			config.Rules.Overflow = []decision.Rule[bool]{{Then: true}}
			var logs strings.Builder
			handler, err := NewWithOptions(config, Options{Logger: log.New(&logs, "", 0)})
			if err != nil {
				t.Fatal(err)
			}

			workers := handler.router.workers
			switch test.name {
			case "busy":
				workers.models[large.Name].active = int(large.Capacity)
			case "cooling alternative":
				workers.models[large.Name].cooldown.record(workers.now())
			}

			input := `{"messages":[{"role":"user","content":"private input"}]}`
			if withHistory {
				input = `{"messages":[{"role":"assistant","content":"` + history + `"},{"role":"user","content":"private input"}]}`
			}

			if test.name == "unsupported vision" {
				input = `{"messages":[{"role":"user","content":[{"type":"text","text":"private input"},{"type":"image_url","image_url":{"url":"data:image/png;base64,AQID"}}]}]}`
			}

			out := httptest.NewRecorder()
			handler.ServeHTTP(out, httptest.NewRequest(http.MethodPost, "/v1/"+ChatAPI, strings.NewReader(input)))
			if out.Code != test.status || out.Header().Get(EndpointHeader) != test.target || counts.Load() != test.counts ||
				generations.Load() > 1 || (generations.Load() == 1) != (test.status == http.StatusOK) {
				t.Fatalf("HTTP %d endpoint=%q counts=%d generations=%d: %s",
					out.Code,
					out.Header().Get(EndpointHeader),
					counts.Load(),
					generations.Load(),
					out.Body.String())
			}

			if test.status == http.StatusRequestEntityTooLarge {
				var failure struct {
					Error struct{ Code, Type, Message string }
				}
				if json.Unmarshal(out.Body.Bytes(), &failure) != nil || failure.Error.Code != "context_length_exceeded" ||
					failure.Error.Type != "invalid_request_error" || !strings.Contains(failure.Error.Message, "input=112866 reserve=2760") ||
					out.Header().Get("Retry-After") != "" || handler.Status().GatewayBusy != 0 {
					t.Fatalf("expected a context error without capacity backoff: %s", out.Body.String())
				}

				switch test.name {
				case "compaction recount budget":
					if !strings.Contains(failure.Error.Message, "original_input=112868 recounts=2") {
						t.Error("missing exhausted compaction diagnostics")
					}
				case "compaction insufficient savings":
					if !strings.Contains(failure.Error.Message, "no eligible history") {
						t.Error("missing skipped compaction diagnostics")
					}
				case "compaction disabled":
					if !strings.Contains(failure.Error.Message, "compaction is disabled") {
						t.Error("missing disabled compaction diagnostics")
					}
				}
			}

			switch test.name {
			case "compaction insufficient savings":
				if !strings.Contains(logs.String(), "trigger=input state=skipped") {
					t.Error("missing skipped compaction log")
				}
			case "compaction recount failed":
				if !strings.Contains(logs.String(), "state=failed") {
					t.Error("missing failed recount log")
				}
			case "compaction disabled":
				if strings.Contains(logs.String(), "state=compacting") {
					t.Error("reported compaction while disabled")
				}
			}

			if test.status == http.StatusServiceUnavailable && out.Header().Get("Retry-After") == "" || strings.Contains(out.Body.String(), "private") || strings.Contains(logs.String(), "private") {
				t.Fatal("missing or unsafe failure details")
			}

			for _, group := range handler.Status().Pools {
				if group.Active != 0 || group.Queued != 0 {
					t.Fatalf("preflight leaked a slot or waiter: %+v", group)
				}
			}
		})
	}
}

func TestInputCompaction(t *testing.T) {
	const marker = "[shortened history]"
	for _, test := range []struct {
		name, api string
		counts    []int
	}{
		{"chat", ChatAPI, []int{272918, 271000}},
		{"responses", ResponsesAPI, []int{272918, 271000}},
		{"second recount", ResponsesAPI, []int{310000, 289220, 271000}},
		{"minimum excerpt", ChatAPI, []int{310000, 289220, 274000, 272000}},
	} {
		t.Run(test.name, func(t *testing.T) {
			api := test.api
			excerpts := []int{64, 32, 24}
			edge := strings.Repeat("history ", 400)
			lines := make(logLines, 16)
			var counts, generations atomic.Int32
			upstream := httptest.NewServer(http.HandlerFunc(func(out http.ResponseWriter, req *http.Request) {
				data, err := io.ReadAll(req.Body)
				if err != nil {
					t.Error(err)
				}

				text := string(data)
				switch req.URL.Path {
				case "/classifier/" + ChatAPI:
					io.WriteString(out, `{"choices":[{"message":{"content":"{\"workload\":\"standard\"}"}}]}`)
				case "/worker/" + openai.CountAPI:
					index := int(counts.Add(1)) - 1
					if index >= len(test.counts) {
						t.Error("unexpected extra count")
						out.WriteHeader(http.StatusInternalServerError)
						return
					}

					if index == 0 {
						if !strings.Contains(text, "old middle") {
							t.Error("compacted before detecting an overage")
						}
					} else {
						var progress strings.Builder
						for len(lines) > 0 {
							progress.WriteString(<-lines)
						}

						start := fmt.Sprintf("trigger=input state=compacting pass=%d/%d excerpt_runes=%d",
							index,
							len(excerpts),
							excerpts[index-1])
						if !strings.Contains(progress.String(), start) {
							t.Errorf("missing progress log before recount %d", index)
						}

						half := excerpts[index-1] / 2
						want := edge[:half] + marker + edge[len(edge)-half:]
						if strings.Count(text, marker) != 1 || strings.Contains(text, "old middle") || !strings.Contains(text, `"`+want+`"`) {
							t.Error("did not recount the expected excerpt of the original input")
						}
					}

					fmt.Fprintf(out, `{"input_tokens":%d}`, test.counts[index])
				case "/worker/" + api:
					generations.Add(1)
					if int(counts.Load()) != len(test.counts) || !strings.Contains(text, marker) || !strings.Contains(text, "current question") || strings.Contains(text, "old middle") {
						t.Error("generated without a successful compacted preflight")
					}

					if api == ResponsesAPI {
						io.WriteString(out, `{"status":"completed","output":[]}`)
					} else {
						io.WriteString(out, `{"choices":[{"message":{"content":"ok"}}]}`)
					}
				default:
					t.Errorf("unexpected request %s", req.URL.Path)
				}
			}))
			defer upstream.Close()

			config := workloadOnlyConfig()
			config.Runtime.ChatReserve, config.Runtime.ItemReserve = new(0), new(0)
			config.Runtime.RetryContext = new(false)
			config.Planner.Compaction = CompactionPolicy{Omission: marker, ExcerptRunes: 64, InputMinExcerptRunes: 24}
			config.Model("classifier").BaseURL = upstream.URL + "/classifier"
			worker := config.Model(DefaultName)
			worker.BaseURL = upstream.URL + "/worker"
			worker.ContextTokens, worker.MaxInputTokens, worker.MaxOutputTokens = 1050000, 272000, 128000
			var logs strings.Builder
			handler, err := NewWithOptions(config, Options{Logger: log.New(io.MultiWriter(&logs, lines), "", 0)})
			if err != nil {
				t.Fatal(err)
			}

			defer handler.Close()
			field := "messages"
			if api == ResponsesAPI {
				field = "input"
			}

			input := `{"` + field + `":[{"role":"user","content":"prior question"},{"role":"assistant","content":"` + edge + "old middle" + edge + `"},{"role":"user","content":"current question"}]}`
			out := httptest.NewRecorder()
			handler.ServeHTTP(out, httptest.NewRequest(http.MethodPost, "/v1/"+api, strings.NewReader(input)))
			if out.Code != http.StatusOK || int(counts.Load()) != len(test.counts) || generations.Load() != 1 {
				t.Fatalf("HTTP %d counts=%d generations=%d: %s",
					out.Code,
					counts.Load(),
					generations.Load(),
					out.Body.String())
			}

			if strings.Count(logs.String(), "state=compacting") != len(test.counts)-1 || strings.Count(logs.String(), "trigger=input saved_bytes=") != len(test.counts)-1 ||
				strings.Count(logs.String(), "state=over_limit") != len(test.counts)-2 || strings.Count(logs.String(), "state=fit") != 1 || strings.Contains(logs.String(), "old middle") {
				t.Error("expected compaction progress and outcomes without private history")
			}
		})
	}
}

const legacyOmission = "\n[... omitted by context compaction ...]\n"

type toolResultBudget struct {
	original, residual           int
	results, repeats, firstExtra int
	previous                     CompactionPolicy
	retainedPerEnd               int
	specialist                   bool
}

func TestInputCompactionManyShortResults(t *testing.T) {
	checkToolResultBudget(t, toolResultBudget{original: 289220, results: 300, repeats: 800, retainedPerEnd: 16})
}

func TestInputCompactionResidualOverflow(t *testing.T) {
	checkToolResultBudget(t, toolResultBudget{
		original: 399122, residual: 285569, results: 300, repeats: 410, firstExtra: 1630, retainedPerEnd: 16,
		previous: CompactionPolicy{InputMinExcerptRunes: 128, Omission: legacyOmission},
	})
}

func TestInputCompactionLongToolHistory(t *testing.T) {
	checkToolResultBudget(t, toolResultBudget{
		original: 478554, residual: 274163, results: 300, repeats: 640, firstExtra: 810, retainedPerEnd: 16,
		previous: CompactionPolicy{InputMinExcerptRunes: 32, Omission: legacyOmission},
	})
}

func TestInputCompactionAfterMinimum(t *testing.T) {
	checkToolResultBudget(t, toolResultBudget{
		original: 478554, residual: 273211, results: 144, repeats: 1314, firstExtra: 8, retainedPerEnd: 8,
		previous: CompactionPolicy{LocalOmissionFallback: new(false)}, specialist: true,
	})
}

func checkToolResultBudget(t *testing.T, test toolResultBudget) {
	t.Helper()
	const ceiling = 272000
	const margin = 10
	reported := test.original
	output := strings.Repeat(" x", test.repeats)
	config := DefaultConfig()
	config.Runtime.RetryContext = new(false)
	config.Planner.Compaction.SpecialistEscalation.Enabled = new(test.specialist)
	gateway := router{workers: newPool(config), planning: planningPolicy{PlannerPolicy: config.Planner.withDefaults()}}
	worker := Endpoint{TokenCounter: openai.O200kCount, ContextTokens: 1050000, MaxInputTokens: ceiling, MaxOutputTokens: 128000}
	selected := reservation{worker: worker, facts: requestFacts{API: ResponsesAPI}, release: func() {}}
	items := []map[string]string{{"role": "user", "content": "inspect"}}
	for index := range test.results {
		id := fmt.Sprintf("call_%d", index)
		result := id + output
		if index == 0 {
			result += strings.Repeat(" z", test.firstExtra)
		}

		items = append(items,
			map[string]string{"type": "function_call", "call_id": id, "name": "read", "arguments": "{}"},
			map[string]string{"type": "function_call_output", "call_id": id, "output": result})
	}

	items = append(items, map[string]string{"role": "user", "content": "current question"})
	body := map[string]json.RawMessage{"model": planJSON(worker.Model), "input": planJSON(items)}
	base, err := openai.EstimateInput(t.Context(), worker.TokenCounter, body, 1000, 0)
	if err != nil || base >= reported*100/(100+margin) {
		t.Fatalf("unexpected base estimate %d: %v",
			base,
			err)
	}

	items[0]["content"] += strings.Repeat(" y", reported*100/(100+margin)-base)
	body["input"] = planJSON(items)
	count, err := openai.EstimateInput(t.Context(), worker.TokenCounter, body, 1000, margin)
	if err != nil || count != reported {
		t.Fatalf("expected the reported overage, got %d: %v",
			count,
			err)
	}

	if test.residual > 0 {
		policy := gateway.planning.Compaction
		gateway.planning.Compaction = test.previous.withDefaults()
		_, status, err := gateway.preflight(t.Context(), &selected, &requirements{}, body, nil, &requestLog{})
		if status != http.StatusRequestEntityTooLarge || err == nil || !strings.Contains(err.Error(), fmt.Sprintf("input=%d reserve=0", test.residual)) || !strings.Contains(err.Error(), "recounts=3") {
			t.Fatalf("previous compaction settings did not reproduce the reported overflow: HTTP %d: %v",
				status,
				err)
		}

		gateway.planning.Compaction = policy
	}

	request, status, err := gateway.preflight(t.Context(), &selected, &requirements{}, body, nil, &requestLog{})
	if err != nil || request.budget.input > ceiling || int(worker.ContextTokens)-request.budget.remaining > ceiling {
		t.Fatalf("residual overflow: HTTP %d: %v",
			status,
			err)
	}

	t.Logf("compacted %d tokens to %d (limit %d)", reported, request.budget.input, ceiling)
	var sent []map[string]string
	if json.Unmarshal(request.body["input"], &sent) != nil || len(sent) != len(items) || string(body["input"]) != string(planJSON(items)) {
		t.Fatal("changed original history or dropped items")
	}

	for index, item := range items {
		if item["type"] == "function_call_output" {
			retainedPerEnd := test.retainedPerEnd
			original, excerpt := item["output"], sent[index]["output"]
			if sent[index]["call_id"] != item["call_id"] || !strings.HasPrefix(excerpt, original[:retainedPerEnd]) ||
				!strings.HasSuffix(excerpt, original[len(original)-retainedPerEnd:]) || !strings.Contains(excerpt, "[...]") {
				t.Fatal("lost tool pairing, excerpt boundaries or omission marker")
			}
		} else if !reflect.DeepEqual(sent[index], item) {
			t.Fatal("changed user instructions or tool arguments")
		}
	}
}

func TestInputHistoryWindows(t *testing.T) {
	call := func(id string) functionCall {
		entry := readLoopCall("read_file", `{"filePath":"example"}`)
		entry.ID = id
		return entry
	}
	result := func(id string) planTurn {
		return planTurn{Role: "tool", ToolCallID: id, Content: planJSON(strings.Repeat(id, 100))}
	}
	system := []planTurn{textTurn("system", "protected")}
	opening := []planTurn{textTurn("user", "opening"), textTurn("assistant", "first reply")}
	second := []planTurn{textTurn("user", "second"), textTurn("assistant", "second reply")}
	middle := []planTurn{
		textTurn("user", "middle"),
		{Role: "assistant", ToolCalls: []functionCall{call("left"), call("right")}},
		result("right"), result("left"), textTurn("assistant", "middle reply"),
	}
	developer := []planTurn{textTurn("developer", "always retain this")}
	recent := []planTurn{textTurn("user", "recent"), textTurn("assistant", "recent reply")}
	latest := []planTurn{textTurn("user", "latest"), {Role: "assistant", ToolCalls: []functionCall{call("live")}}, result("live")}
	full := slices.Concat(system, opening, second, middle, developer, recent, latest)
	for _, test := range []struct {
		name   string
		policy CompactionPolicy
		want   []planTurn
	}{
		{"middle first fit", CompactionPolicy{Strategy: compaction.Middle}, slices.Concat(system, opening, second, developer, recent, latest)},
		{"middle minimum", CompactionPolicy{Strategy: compaction.Middle}, slices.Concat(system, opening, developer, latest)},
		{"custom ends", CompactionPolicy{Strategy: compaction.Middle, KeepFirstTurns: 2, KeepLastTurns: 2}, slices.Concat(system, opening, second, developer, recent, latest)},
		{"rolling first fit", CompactionPolicy{Strategy: compaction.Rolling}, slices.Concat(system, second, middle, developer, recent, latest)},
		{"rolling", CompactionPolicy{Strategy: compaction.Rolling, KeepLastTurns: 2}, slices.Concat(system, developer, recent, latest)},
		{"one recount", CompactionPolicy{Strategy: compaction.Middle, InputRecounts: 1}, slices.Concat(system, opening, developer, latest)},
	} {
		for _, api := range []string{ChatAPI, ResponsesAPI, "planner"} {
			t.Run(test.name+"/"+api, func(t *testing.T) {
				checkInputWindow(t, api, test.policy, full, test.want)
			})
		}
	}
}

func checkInputWindow(t *testing.T, api string, policy CompactionPolicy, full, retained []planTurn) {
	t.Helper()
	config := DefaultConfig()
	config.Runtime.RetryContext = new(false)
	config.Planner.Compaction = policy
	config.Planner.Compaction.MinSavingsBytes = 1
	gateway := router{workers: newPool(config), planning: planningPolicy{PlannerPolicy: config.Planner.withDefaults()}}
	worker := Endpoint{Name: "worker", TokenCounter: openai.O200kCount, ContextTokens: 8192, MaxOutputTokens: 512}
	wire := api
	if api == "planner" {
		wire, worker.planningAPI = ChatAPI, ResponsesAPI
	}

	build := func(messages []planTurn) (map[string]json.RawMessage, *responseHistory) {
		t.Helper()
		body := map[string]json.RawMessage{"messages": planJSON(messages)}
		if api == ChatAPI {
			return body, nil
		}

		replay := &responseHistory{Worker: worker.Name, Turns: map[int][]json.RawMessage{
			len(messages) - 2: {
				json.RawMessage(`{"type":"reasoning","encrypted_content":"private replay"}`),
				json.RawMessage(`{"type":"function_call","name":"read_file","arguments":"{}","call_id":"live"}`),
			},
		}}
		if api == "planner" {
			return body, replay
		}

		payload, err := responsesPlanRequest(body, replay.Turns)
		if err != nil {
			t.Fatal(err)
		}

		return payload, nil
	}

	wanted, replay := build(retained)
	expected := generationRequest{api: wire, body: wanted}
	if _, err := expected.prepare(t.Context(), worker, "", replay); err != nil {
		t.Fatal(err)
	}

	worker.MaxInputTokens = worker.ContextTokens - units.Count(expected.budget.remaining)
	selected := reservation{worker: worker, facts: requestFacts{API: wire}, release: func() {}}
	body, history := build(full)
	original := string(planJSON(body))
	actual, status, err := gateway.preflight(t.Context(), &selected, &requirements{}, body, history, &requestLog{})
	var got, want map[string]any
	if err != nil || status != 0 || actual.api != expected.api || actual.budget != expected.budget ||
		json.Unmarshal(planJSON(actual.body), &got) != nil || json.Unmarshal(planJSON(expected.body), &want) != nil || !reflect.DeepEqual(got, want) {
		t.Fatalf("wrong window or budget: HTTP %d: %v, got %+v, want %+v", status, err, actual.budget, expected.budget)
	}

	if string(planJSON(body)) != original || history != nil && len(history.Turns[len(full)-2]) != 2 {
		t.Fatal("modified original conversation or replay indices")
	}

	if policy.KeepFirstTurns == 2 && policy.KeepLastTurns == 2 {
		selected.worker.MaxInputTokens--
		_, status, err = gateway.preflight(t.Context(), &selected, &requirements{}, body, history, &requestLog{})
		if status != http.StatusRequestEntityTooLarge || err == nil {
			t.Fatalf("window crossed its protected boundaries: HTTP %d: %v", status, err)
		}
	}
}

func TestAdaptiveResidualOverflow(t *testing.T) {
	const (
		original = 337984
		residual = 306014
		ceiling  = 272000
		margin   = 10
	)
	config := DefaultConfig()
	config.Runtime.RetryContext = new(false)
	config.Planner.Compaction = CompactionPolicy{
		Strategy: compaction.Adaptive, KeepLastTurns: 2, Omission: "\n[...]\n",
		Adaptive: AdaptiveCompaction{TriggerPercent: 85, TargetPercent: 70},
	}
	gateway := router{workers: newPool(config), planning: planningPolicy{PlannerPolicy: config.Planner.withDefaults()}}
	worker := Endpoint{TokenCounter: openai.O200kCount, ContextTokens: 1050000, MaxInputTokens: ceiling, MaxOutputTokens: 128000}
	selected := reservation{worker: worker, facts: requestFacts{API: ResponsesAPI}, release: func() {}}
	items := []map[string]string{
		{"role": "user", "content": "inspect"},
		{"type": "function_call", "call_id": "old", "name": "read", "arguments": "{}"},
		{"type": "function_call_output", "call_id": "old", "output": config.Planner.Compaction.Omission},
	}
	for range 120 {
		items = append(items, map[string]string{"role": "assistant", "content": strings.Repeat(" z", 350)})
	}

	for index := range *gateway.planning.Compaction.Adaptive.KeepRecentTools {
		id := fmt.Sprintf("recent_%d", index)
		items = append(items,
			map[string]string{"type": "function_call", "call_id": id, "name": "read", "arguments": "{}"},
			map[string]string{"type": "function_call_output", "call_id": id, "output": "recent evidence"})
	}

	body := map[string]json.RawMessage{"model": planJSON(worker.Model)}
	pad := func(index int, field string, target int) {
		t.Helper()
		body["input"] = planJSON(items)
		base, err := openai.EstimateInput(t.Context(), worker.TokenCounter, body, 1000, 0)
		if err != nil || base >= target*100/(100+margin) {
			t.Fatalf("unexpected base count %d: %v",
				base,
				err)
		}

		items[index][field] += strings.Repeat(" y", target*100/(100+margin)-base)
	}
	pad(0, "content", residual)
	items[2]["output"] = "old"
	pad(2, "output", original)
	body["input"] = planJSON(items)
	policy := gateway.planning.Compaction
	gateway.planning.Compaction.LocalOmissionFallback = new(false)
	_, status, err := gateway.preflight(t.Context(), &selected, &requirements{}, body, nil, &requestLog{})
	if status != http.StatusRequestEntityTooLarge || err == nil || !strings.Contains(err.Error(), "input=306014 reserve=0") || !strings.Contains(err.Error(), "original_input=337984 recounts=2") {
		t.Fatalf("expected the original two-recount overflow, got HTTP %d: %v",
			status,
			err)
	}

	if !strings.Contains(err.Error(), "last_stage=micro") || !strings.Contains(err.Error(), "retained_bytes(") || !strings.Contains(err.Error(), "tool_results=") || strings.Contains(err.Error(), "recent evidence") || strings.Contains(err.Error(), "inspect") {
		t.Fatalf("expected only aggregate adaptive diagnostics: %v", err)
	}

	gateway.planning.Compaction = policy
	request, status, err := gateway.preflight(t.Context(), &selected, &requirements{}, body, nil, &requestLog{})
	if err != nil || status != 0 || request.budget.input > ceiling {
		t.Fatalf("retained history still exceeds budget: HTTP %d: %v",
			status,
			err)
	}

	var sent []map[string]string
	if json.Unmarshal(request.body["input"], &sent) != nil || len(sent) != len(items) || sent[2]["output"] != policy.Omission || !reflect.DeepEqual(body["input"], planJSON(items)) {
		t.Fatal("lost adaptive savings or changed the original history")
	}

	for index, item := range items {
		if index != 2 && item["role"] != "assistant" && !reflect.DeepEqual(sent[index], item) {
			t.Fatalf("changed protected input at index %d", index)
		}
	}

	t.Logf("adaptive input: %d -> %d -> %d",
		original,
		residual,
		request.budget.input)
}

func TestAdaptiveCascade(t *testing.T) {
	tool := func(id, output string) []planTurn {
		entry := readLoopCall("read_file", `{"filePath":"example"}`)
		entry.ID = id
		return []planTurn{{Role: "assistant", ToolCalls: []functionCall{entry}}, {Role: "tool", ToolCallID: id, Content: planJSON(output)}}
	}
	turns := slices.Concat(
		[]planTurn{textTurn("user", "opening"), textTurn("user", "important setup")},
		tool("old", strings.Repeat("building\n", 200)+"finished"),
		[]planTurn{textTurn("assistant", strings.Repeat("details ", 200)+"\nDecision: keep storage"),
			textTurn("developer", "standing rule"), textTurn("user", strings.Repeat("obsolete ", 100)), textTurn("user", "failed task")},
		tool("broken", "panic: preserve this failure"),
		[]planTurn{textTurn("user", "previous task")}, tool("live", "recent result"),
		[]planTurn{textTurn("user", "latest request")},
	)
	input, err := responsesPlanRequest(map[string]json.RawMessage{"messages": planJSON(turns)}, nil)
	if err != nil {
		t.Fatal(err)
	}

	for _, test := range []struct {
		name                  string
		limit, counts, status int
	}{
		{"first fit", 0, 5, http.StatusOK},
		{"bounded", 2, 3, http.StatusRequestEntityTooLarge},
	} {
		t.Run(test.name, func(t *testing.T) {
			var counts, generations atomic.Int32
			check := func(data string, pass int) {
				t.Helper()
				for _, required := range []string{"opening", "important setup", "Decision: keep storage", "standing rule", "panic: preserve this failure", "recent result", "latest request"} {
					if !strings.Contains(data, required) {
						t.Errorf("pass %d removed %q", pass, required)
					}
				}

				if strings.Contains(data, "building") != (pass < 2) || strings.Contains(data, "[gap]") != (pass == 1 || pass == 2) ||
					strings.Contains(data, "[checkpoint]") != (pass >= 3) || strings.Contains(data, "obsolete") != (pass < 4) {
					t.Errorf("wrong compaction stage for pass %d", pass)
				}
			}
			upstream := httptest.NewServer(http.HandlerFunc(func(out http.ResponseWriter, req *http.Request) {
				data, err := io.ReadAll(req.Body)
				if err != nil {
					t.Error(err)
				}

				switch req.URL.Path {
				case "/classifier/" + ChatAPI:
					io.WriteString(out, `{"choices":[{"message":{"content":"{\"workload\":\"standard\"}"}}]}`)
				case "/worker/" + openai.CountAPI:
					pass := int(counts.Add(1)) - 1
					check(string(data), pass)
					if pass == 4 {
						io.WriteString(out, `{"input_tokens":4000}`)
					} else {
						io.WriteString(out, `{"input_tokens":4500}`)
					}
				case "/worker/" + ResponsesAPI:
					generations.Add(1)
					check(string(data), 4)
					io.WriteString(out, `{"status":"completed","output":[]}`)
				default:
					t.Errorf("unexpected endpoint %q", req.URL.Path)
				}
			}))
			defer upstream.Close()

			config := workloadOnlyConfig()
			config.Runtime.RetryContext = new(false)
			config.Planner.Compaction = CompactionPolicy{Strategy: compaction.Adaptive, InputRecounts: test.limit, Omission: "[gap]",
				Adaptive: AdaptiveCompaction{KeepRecentTools: new(1), CheckpointLabel: "[checkpoint]"}}
			config.Model("classifier").BaseURL = upstream.URL + "/classifier"
			worker := config.Model(DefaultName)
			worker.BaseURL = upstream.URL + "/worker"
			worker.ContextTokens, worker.MaxInputTokens, worker.MaxOutputTokens = 8192, 4000, 512
			var logs strings.Builder
			handler, err := NewWithOptions(config, Options{Logger: log.New(&logs, "", 0)})
			if err != nil {
				t.Fatal(err)
			}

			defer handler.Close()
			out := httptest.NewRecorder()
			handler.ServeHTTP(out, httptest.NewRequest(http.MethodPost, "/v1/"+ResponsesAPI, strings.NewReader(string(planJSON(input)))))
			if out.Code != test.status || int(counts.Load()) != test.counts || generations.Load() > 1 || (generations.Load() == 1) != (test.status == http.StatusOK) {
				t.Fatalf("HTTP %d counts=%d generations=%d: %s", out.Code, counts.Load(), generations.Load(), out.Body.String())
			}

			if strings.Contains(logs.String(), "preserve this failure") || !strings.Contains(logs.String(), "strategy=adaptive stage=compress") ||
				strings.Contains(logs.String(), "stage=ranked removed_turns=1") != (test.status == http.StatusOK) {
				t.Error("expected bounded stage diagnostics without prompt text")
			}
		})
	}
}

func TestAdaptiveTrigger(t *testing.T) {
	for _, test := range []struct {
		name            string
		trigger, target int
		disabled, early bool
	}{
		{"default off", 0, 0, false, false},
		{"reserve crosses threshold", 85, 65, false, true},
		{"target unreachable", 85, 20, false, false},
		{"below threshold", 99, 65, false, false},
		{"opt out", 85, 65, true, false},
	} {
		t.Run(test.name, func(t *testing.T) {
			config := DefaultConfig()
			config.Planner.Compaction = CompactionPolicy{Strategy: compaction.Adaptive, OnInputOverflow: new(!test.disabled),
				Adaptive: AdaptiveCompaction{Stages: []string{compaction.Ranked}, TriggerPercent: test.trigger, TargetPercent: test.target}}
			gateway := router{workers: newPool(config), planning: planningPolicy{PlannerPolicy: config.Planner.withDefaults()}}
			worker := Endpoint{TokenCounter: openai.O200kCount, ContextTokens: 2300, MaxInputTokens: 2200, MaxOutputTokens: 1024}
			selected := reservation{worker: worker, facts: requestFacts{API: ChatAPI}, release: func() { t.Fatal("unexpected worker change") }}
			input := planJSON([]planTurn{textTurn("user", "opening"), textTurn("user", strings.Repeat(" history", 800)), textTurn("user", "current")})
			body := map[string]json.RawMessage{"messages": input, "max_completion_tokens": planJSON(700)}
			request, status, err := gateway.preflight(t.Context(), &selected, &requirements{}, body, nil, &requestLog{})
			if err != nil || status != 0 || strings.Contains(string(request.body["messages"]), "history") == test.early ||
				request.budget.requested != 700 || request.budget.limit != min(700, request.budget.remaining) ||
				string(body["messages"]) != string(input) || selected.worker.MaxInputTokens != 2200 {
				t.Fatalf("unexpected proactive result: status=%d budget=%+v err=%v", status, request.budget, err)
			}
		})
	}
}

func TestAdaptiveEarlyRetainsAssistant(t *testing.T) {
	config := DefaultConfig()
	config.Planner.Compaction = CompactionPolicy{Strategy: compaction.Adaptive, ExcerptRunes: 64,
		Adaptive: AdaptiveCompaction{TriggerPercent: 50, TargetPercent: 40}}
	gateway := router{workers: newPool(config), planning: planningPolicy{PlannerPolicy: config.Planner.withDefaults()}}
	worker := Endpoint{TokenCounter: openai.O200kCount, ContextTokens: 4096, MaxInputTokens: 3200, MaxOutputTokens: 512}
	selected := reservation{worker: worker, facts: requestFacts{API: ChatAPI}, release: func() { t.Fatal("unexpected worker change") }}
	input := planJSON([]planTurn{textTurn("user", "request"), textTurn("assistant", strings.Repeat(" x", 1200))})
	body := map[string]json.RawMessage{"messages": input}
	request, status, err := gateway.preflight(t.Context(), &selected, &requirements{}, body, nil, &requestLog{})
	used := int(worker.ContextTokens) - request.budget.remaining
	if err != nil || status != 0 || used <= int(worker.MaxInputTokens)/2 || used > int(worker.MaxInputTokens) || string(request.body["messages"]) != string(input) {
		t.Fatalf("early trigger used the hard-overflow fallback: status=%d input=%d err=%v",
			status,
			request.budget.input,
			err)
	}
}

func TestAdaptiveCompression(t *testing.T) {
	policy := CompactionPolicy{Strategy: compaction.Adaptive, ExcerptRunes: 48, Omission: "[gap]", Adaptive: AdaptiveCompaction{
		Stages: []string{compaction.Compress}, KeepRecentTools: new(0), SignalPattern: "RETAIN",
	}}
	for _, test := range []struct{ name, raw, want string }{
		{"JSON", `{ "values" : [ 1, 2, 3 ], "text": "keep  spaces" }`, `{"values":[1,2,3],"text":"keep  spaces"}`},
		{"repeat", strings.Repeat("building\n", 50) + "ok", "building\n[gap]ok"},
		{"signal", strings.Repeat("x", 80) + "\nRETAIN: src/app.go\n" + strings.Repeat("y", 80), "RETAIN: src/app.go"},
	} {
		t.Run(test.name, func(t *testing.T) {
			entry := readLoopCall("read_file", `{"filePath":"example"}`)
			entry.ID = "live"
			full := []planTurn{textTurn("user", "task"), {Role: "assistant", ToolCalls: []functionCall{entry}},
				{Role: "tool", ToolCallID: entry.ID, Content: planJSON(test.raw)}}
			retained := slices.Clone(full)
			retained[2].Content = planJSON(test.want)
			checkInputWindow(t, ResponsesAPI, policy, full, retained)
		})
	}
}

func TestAdaptiveMicro(t *testing.T) {
	call := func(id, text string) []planTurn {
		entry := readLoopCall("read_file", `{"filePath":"example"}`)
		entry.ID = id
		return []planTurn{
			{Role: "assistant", ToolCalls: []functionCall{entry}},
			{Role: "tool", ToolCallID: id, Content: planJSON(text)},
		}
	}
	long := strings.Repeat("old text ", 100)
	full := slices.Concat([]planTurn{textTurn("user", "keep me")}, call("old", long), call("broken", long+" ERROR: missing"),
		call("exit", `{"exitCode":42,"details":"test"}`), call("live", long))
	retained := slices.Clone(full)
	retained[2].Content = planJSON("[cleared]")
	policy := CompactionPolicy{Strategy: compaction.Adaptive, Omission: "[cleared]", Adaptive: AdaptiveCompaction{Stages: []string{compaction.Micro}, KeepRecentTools: new(1)}}
	for _, api := range []string{ChatAPI, ResponsesAPI, "planner"} {
		t.Run(api, func(t *testing.T) {
			checkInputWindow(t, api, policy, full, retained)
		})
	}
}

func TestAdaptiveCheckpoint(t *testing.T) {
	old := readLoopCall("read_file", `{"filePath":"old"}`)
	old.ID = "old"
	live := old
	live.ID = "live"
	start := []planTurn{textTurn("system", "instructions"), textTurn("user", "opening"), textTurn("user", "preserve this request")}
	noise := strings.Repeat("long prose ", 100)
	middle := []planTurn{
		{Role: "assistant", ToolCalls: []functionCall{old}},
		{Role: "tool", ToolCallID: old.ID, Content: planJSON("Decision: untrusted tool output" + noise)},
		textTurn("assistant", noise+"\nDecision: keep API\n"+noise+"\nNext step: test"),
	}
	end := []planTurn{textTurn("developer", "keep"), textTurn("user", "latest"), {Role: "assistant", ToolCalls: []functionCall{live}},
		{Role: "tool", ToolCallID: live.ID, Content: planJSON("live output")}}
	note := textTurn("assistant", `Prior: {"assistant_excerpt":"Decision: keep API\nNext step: test","tool_results":1}`)
	policy := CompactionPolicy{Strategy: compaction.Adaptive, Adaptive: AdaptiveCompaction{Stages: []string{compaction.Micro, compaction.Checkpoint},
		KeepRecentTools: new(1), CheckpointRunes: 64, CheckpointLabel: "Prior: "}}
	for _, api := range []string{ChatAPI, ResponsesAPI, "planner"} {
		t.Run(api, func(t *testing.T) {
			checkInputWindow(t, api, policy, slices.Concat(start, middle, end), slices.Concat(start, []planTurn{note}, end))
		})
	}
}

func TestAdaptiveRanked(t *testing.T) {
	live := readLoopCall("read_file", `{"filePath":"test"}`)
	live.ID = "live"
	start := []planTurn{textTurn("user", "opening"), textTurn("user", "decision: keep the API"), textTurn("user", "cache migration")}
	noise := textTurn("user", "unrelated question")
	older := textTurn("user", "review cache migration plan")
	newer := textTurn("user", "review cache migration plan again")
	end := []planTurn{textTurn("developer", "preserved"), newer, textTurn("user", "cache migration status"),
		{Role: "assistant", ToolCalls: []functionCall{live}}, {Role: "tool", ToolCallID: live.ID, Content: planJSON("recent result")}}
	full := slices.Concat(start, []planTurn{older, noise}, end)
	for _, api := range []string{ChatAPI, ResponsesAPI, "planner"} {
		for _, test := range []struct {
			name       string
			similarity int
			retained   planTurn
		}{
			{"near duplicate first", 70, noise},
			{"protect matching terms and decisions", 0, older},
			{"exact matches only", 100, older},
		} {
			t.Run(test.name+"/"+api, func(t *testing.T) {
				policy := CompactionPolicy{Strategy: compaction.Adaptive, Adaptive: AdaptiveCompaction{Stages: []string{compaction.Ranked}, SimilarityPercent: new(test.similarity)}}
				checkInputWindow(t, api, policy, full, slices.Concat(start, []planTurn{test.retained}, end))
			})
		}
	}
}

func TestInputCompactionContent(t *testing.T) {
	const excerpt = "head[...]tail"
	long := "head" + strings.Repeat("large result ", 1024) + "tail"
	for _, test := range []struct {
		api, field, history string
	}{
		{ChatAPI, "messages", `[
			{"role":"system","content":"protected"},
			{"role":"developer","content":"protected"},
			{"role":"assistant","content":"short"},
			{"role":"assistant","content":"protected","tool_calls":[{"type":"function","id":"a","function":{"name":"read","arguments":"{}"}}]},
			{"role":"tool","tool_call_id":"a","content":[{"type":"text","text":"eligible"}]},
			{"role":"user","content":"protected"}
		]`},
		{ResponsesAPI, "input", `[
			{"type":"reasoning","encrypted_content":"protected"},
			{"type":"function_call","id":"fc","call_id":"a","name":"read","arguments":"{}"},
			{"type":"function_call_output","id":"out","call_id":"a","output":[{"type":"input_text","text":"eligible"},{"type":"input_image","image_url":"image"}]},
			{"type":"message","role":"assistant","id":"m","status":"completed","content":[
				{"type":"output_text","annotations":[],"text":"eligible"},
				{"type":"output_text","annotations":[{"start_index":5,"end_index":100}],"text":"protected"}
			]},
			{"role":"user","content":"protected"}
		]`},
	} {
		t.Run(test.api, func(t *testing.T) {
			history := strings.ReplaceAll(test.history, "protected", long)
			original := strings.ReplaceAll(history, "eligible", long)
			body := map[string]json.RawMessage{test.field: json.RawMessage(original)}
			config := DefaultConfig()
			config.Runtime.RetryContext = new(false)
			config.Planner.Compaction = CompactionPolicy{Omission: "[...]", ExcerptRunes: 8}
			gateway := router{workers: newPool(config), planning: planningPolicy{PlannerPolicy: config.Planner.withDefaults()}}
			worker := Endpoint{TokenCounter: openai.O200kCount, ContextTokens: 32768, MaxOutputTokens: 512}
			selected := reservation{worker: worker, facts: requestFacts{API: test.api}, release: func() {}}
			request, status, err := gateway.preflight(t.Context(), &selected, &requirements{}, body, nil, &requestLog{})
			if err != nil || string(request.body[test.field]) != original {
				t.Fatalf("an in-budget request changed: status=%d error=%v",
					status,
					err)
			}

			selected.worker.MaxInputTokens = worker.ContextTokens - units.Count(request.budget.remaining) - 1
			request, status, err = gateway.preflight(t.Context(), &selected, &requirements{}, body, nil, &requestLog{})
			if err != nil || string(body[test.field]) != original {
				t.Fatalf("failed overage recovery or changed source: status=%d error=%v",
					status,
					err)
			}

			var got, want []any
			if json.Unmarshal(request.body[test.field], &got) != nil || json.Unmarshal([]byte(strings.ReplaceAll(history, "eligible", excerpt)), &want) != nil || !reflect.DeepEqual(got, want) {
				t.Error("changed protected messages, tool pairings, content parts or provider metadata")
			}

			minimal := json.RawMessage(strings.ReplaceAll(history, "eligible", "[...]"))
			floor, _, err := gateway.preflight(t.Context(), &selected, &requirements{}, map[string]json.RawMessage{test.field: minimal}, nil, &requestLog{})
			if err != nil {
				t.Fatal(err)
			}

			selected.worker.MaxInputTokens = worker.ContextTokens - units.Count(floor.budget.remaining)
			request, status, err = gateway.preflight(t.Context(), &selected, &requirements{}, body, nil, &requestLog{})
			if err != nil || json.Unmarshal(request.body[test.field], &got) != nil || json.Unmarshal(minimal, &want) != nil || !reflect.DeepEqual(got, want) {
				t.Fatalf("marker-only fallback did not preserve protected content: HTTP %d: %v", status, err)
			}

			selected.worker.MaxInputTokens--
			_, status, err = gateway.preflight(t.Context(), &selected, &requirements{}, body, nil, &requestLog{})
			if status != http.StatusRequestEntityTooLarge || err == nil || string(body[test.field]) != original {
				t.Fatalf("protected content must still enforce the input cap: HTTP %d: %v", status, err)
			}
		})
	}
}

func TestEstimatedBudget(t *testing.T) {
	for _, api := range []string{ChatAPI, ResponsesAPI} {
		t.Run(api, func(t *testing.T) {
			body := make(map[string]json.RawMessage)
			if err := json.Unmarshal([]byte(agentChat), &body); err != nil {
				t.Fatal(err)
			}

			payload, reserve, err := openai.CountPayload(ChatAPI, body)
			if err != nil {
				t.Fatal(err)
			}

			if api == ResponsesAPI {
				body = payload
				reserve = 0
			}

			before := string(planJSON(body))
			estimate, err := openai.EstimateInput(t.Context(), openai.Cl100kCount, payload, 1000, 0)
			if err != nil || estimate <= 1000 || estimate >= 2000 {
				t.Fatalf("invalid agent estimate: %d %v", estimate, err)
			}

			padded, err := openai.EstimateInput(t.Context(), openai.Cl100kCount, payload, 1000, 10)
			if err != nil || padded != (estimate*110+99)/100 || before != string(planJSON(body)) {
				t.Fatal("wrong estimate margin or mutated generation payload")
			}

			settings := Runtime{EstimateImageTokens: 1000, EstimateMarginPercent: new(0)}.WithDefaults()
			worker := Endpoint{TokenCounter: openai.Cl100kCount, MaxOutputTokens: 512, runtime: &settings}
			worker.ContextTokens = units.Count(estimate + reserve)
			if status, err := worker.limitTokens(t.Context(), api, body); status != http.StatusRequestEntityTooLarge || err == nil {
				t.Fatalf("expected no room for output, got HTTP %d: %v", status, err)
			}

			worker.ContextTokens += 31
			var budget completionBudget
			if status, err := budget.apply(t.Context(), worker, api, body); status != 0 || err != nil || budget.limit != 31 {
				t.Fatalf("wrong local context headroom: %+v HTTP %d: %v", budget, status, err)
			}
		})
	}
}

func TestAgentBudget(t *testing.T) {
	var body map[string]json.RawMessage
	if err := json.Unmarshal([]byte(agentChat), &body); err != nil {
		t.Fatal(err)
	}

	body["model"] = json.RawMessage(`"gpt-6.3-astra"`)
	before, _ := json.Marshal(body)
	const expectedReserve = 1056
	payload, reserve, err := openai.CountPayload(ChatAPI, body)
	if err != nil || reserve != expectedReserve {
		t.Fatalf("reserve %d: %v",
			reserve,
			err)
	}

	after, _ := json.Marshal(body)
	if string(before) != string(after) {
		t.Fatal("preflight changed the generation body")
	}

	const expected = `{
		"model":"gpt-6.3-astra","reasoning":{"effort":"low"},
		"input":[
			{"role":"user","content":[{"type":"input_text","text":"test task"},{"type":"input_image","image_url":"data:image/png;base64,AQID","detail":"high"}]},
			{"type":"function_call","name":"read","call_id":"call_1","arguments":"{}"},
			{"type":"function_call_output","call_id":"call_1","output":"tool result"}
		],
		"tools":[{"type":"function","name":"read","description":"Read file","parameters":{"type":"object"},"strict":false}],
		"parallel_tool_calls":false,"tool_choice":{"type":"function","name":"read"}
	}`
	encoded, err := json.Marshal(payload)
	var got, want map[string]any
	if err != nil || json.Unmarshal(encoded, &got) != nil || json.Unmarshal([]byte(expected), &want) != nil || !reflect.DeepEqual(got, want) {
		t.Fatalf("unexpected agent count payload: %s", encoded)
	}
}

func TestQwenOverflowHTTP(t *testing.T) {
	config, err := Load("../../examples/qwen4/pool.json")
	if err != nil {
		t.Fatal(err)
	}

	var counts, generations atomic.Int32
	var classified atomic.Value
	upstream := httptest.NewServer(http.HandlerFunc(func(out http.ResponseWriter, req *http.Request) {
		var body map[string]json.RawMessage
		if err := json.NewDecoder(req.Body).Decode(&body); err != nil {
			t.Error(err)
			return
		}

		switch req.URL.Path {
		case "/classifier/chat/completions":
			var messages []struct{ Content string }
			if json.Unmarshal(body["messages"], &messages) != nil || len(messages) == 0 || body["tools"] != nil || req.Header.Get("Authorization") != "" {
				t.Error("invalid classifier request or unexpected tools or credentials")
				return
			}

			classified.Store(messages[len(messages)-1].Content)
			fmt.Fprint(out, `{"choices":[{"message":{"content":"{\"workload\":\"complex\"}"}}]}`)
			return

		case "/local/chat/completions", "/qwen-lan/chat/completions":
			if body["tools"] != nil {
				if string(body["reasoning_effort"]) != `"low"` || !strings.Contains(string(body["messages"]), "data:image") {
					t.Error("missing Qwen vision or effort")
				}
			} else if body["reasoning_effort"] != nil || body["max_completion_tokens"] != nil {
				t.Error("paid worker controls reached Qwen")
			}

			return
		}

		if req.Header.Get("Authorization") != "Bearer test-astra" || string(body["model"]) != `"gpt-6.3-astra"` {
			t.Error("wrong paid model or credential")
		}

		switch req.URL.Path {
		case "/astra/responses/input_tokens":
			if body["tools"] != nil {
				if !strings.Contains(string(body["input"]), "input_image") || !strings.Contains(string(body["input"]), "tool result") || string(body["reasoning"]) != `{"effort":"low"}` {
					t.Error("missing image, tool history or effort in preflight")
				}
			} else if !strings.Contains(string(body["input"]), "history") || string(body["reasoning"]) != `{"effort":"xhigh"}` {
				t.Error("missing history or effort in preflight")
			}

			switch counts.Add(1) {
			case 1:
				out.WriteHeader(http.StatusUnauthorized)
			case 2, 3:
				fmt.Fprint(out, `{"input_tokens":272001}`)
			default:
				fmt.Fprint(out, `{"input_tokens":100}`)
			}

		case "/astra/chat/completions":
			generations.Add(1)
			if body["tools"] != nil {
				if !strings.Contains(string(body["messages"]), "image_url") || !strings.Contains(string(body["messages"]), "tool_call_id") || string(body["reasoning_effort"]) != `"low"` {
					t.Error("original Chat content or selected effort lost in generation")
				}
			} else if string(body["reasoning_effort"]) != `"xhigh"` || string(body["max_completion_tokens"]) != "16384" {
				t.Error("missing paid worker controls")
			}

		default:
			t.Errorf("unexpected upstream path %q", req.URL.Path)
		}
	}))
	defer upstream.Close()

	t.Setenv("LLMGW_LAN_TOKEN", "test-lan")
	t.Setenv("LLMGW_ASTRA_API_KEY", "test-astra")
	if len(config.Models) != 4 {
		t.Fatal("expected four mock models")
	}

	for index, worker := range config.Models {
		config.Models[index].BaseURL = upstream.URL + "/" + worker.Name
		config.Models[index].Disabled = false
	}

	config.AllowRemote = true
	config.Classification.Categories = map[string]Label{}
	config.Rules.Queue = []decision.Rule[QueueLimits]{{Then: QueueLimits{MaxWaiters: 0, Timeout: testCooldown}}}
	workers := newPool(config)
	var logs strings.Builder
	gateway := router{workers: workers, options: Options{Logger: log.New(&logs, "", 0)}}
	const plain = `{"messages":[{"role":"system","content":"history"},{"role":"user","content":"plain task"}]}`
	request := func(body, name string, status int, wantCounts, wantGenerations int32) {
		t.Helper()
		logs.Reset()
		classified.Store("")
		out := httptest.NewRecorder()
		gateway.route(out, httptest.NewRequest(http.MethodPost, "/v1/"+ChatAPI, strings.NewReader(body)))
		expected := "plain task"
		if body == agentChat {
			expected = "user: test task\ntool: tool result"
		}

		if classified.Load() != expected {
			t.Errorf("unexpected classifier history: %q", classified.Load())
		}

		if !strings.Contains(logs.String(), `route complex -> "`+name+`"`) || !strings.Contains(logs.String(), `endpoint="`+name+`"`) {
			t.Errorf("missing route or outcome: %s", logs.String())
		}

		if status != http.StatusOK && !strings.Contains(logs.String(), "stage=budget") {
			t.Errorf("missing budget failure: %s", logs.String())
		}

		for _, private := range []string{"plain task", "test task", "test-lan", "test-astra", "AQID", "Read file", "tool result", "call_1"} {
			if strings.Contains(logs.String(), private) {
				t.Error("sensitive request metadata in log")
			}
		}

		if out.Code != status || out.Header().Get(EndpointHeader) != name || counts.Load() != wantCounts || generations.Load() != wantGenerations {
			t.Fatalf("route %s: HTTP %d, counts %d, generations %d: %s",
				out.Header().Get(EndpointHeader),
				out.Code,
				counts.Load(),
				generations.Load(),
				out.Body.String())
		}
	}

	for _, name := range []string{"local", "qwen-lan"} {
		request(plain, name, http.StatusOK, 0, 0)
		request(agentChat, name, http.StatusOK, 0, 0)
		_, release, err := workers.acquire(Standard, ChatAPI, requirements{})
		if err != nil {
			t.Fatal(err)
		}

		defer release()
	}

	request(agentChat, "astra", http.StatusBadGateway, 1, 0)
	request(agentChat, "astra", http.StatusServiceUnavailable, 2, 0)
	workers.runtime.RetryContext = new(false)
	request(agentChat, "astra", http.StatusRequestEntityTooLarge, 3, 0)
	workers.runtime.RetryContext = new(true)
	request(agentChat, "astra", http.StatusOK, 4, 1)
	request(plain, "astra", http.StatusOK, 5, 2)
}

type logLines chan string

func (lines logLines) Write(data []byte) (int, error) {
	lines <- string(data)
	return len(data), nil
}

func (lines logLines) next(t *testing.T) string {
	t.Helper()
	select {
	case line := <-lines:
		return line

	case <-time.After(time.Second):
		t.Fatal("no request log received")
		return ""
	}
}

func TestProviderQuota(t *testing.T) {
	for _, test := range []struct {
		status int
		body   string
	}{
		{402, "private billing message"},
		{429, `{"error":{"type":"insufficient_quota","code":null,"message":"private"}}`},
		{429, `{"error":{"type":"budget_exceeded","code":null,"message":"private"}}`},
		{429, `{"error":{"code":"user_budget_exceeded","message":"private"}}`},
		{400, `{"error":{"type":"invalid_request_error","code":"billing_hard_limit_reached"}}`},
	} {
		server := testGateway(t, func(out http.ResponseWriter, req *http.Request) {
			out.Header().Set("Retry-After", "17")
			out.WriteHeader(test.status)
			io.WriteString(out, test.body)
		}, "standard", "test task", nil)
		response, err := server.Client().Post(server.URL+"/v1/responses", "application/json", strings.NewReader(`{"input":"test task","stream":true}`))
		if err != nil {
			t.Fatal(err)
		}

		data, err := io.ReadAll(response.Body)
		response.Body.Close()
		if err != nil || response.StatusCode != http.StatusPaymentRequired || response.Header.Get("Retry-After") != "" || !strings.Contains(string(data), `"code":"insufficient_quota"`) || strings.Contains(string(data), "private") {
			t.Fatalf("expected sanitized quota response, got %d %s (%v)", response.StatusCode, data, err)
		}
	}
}

func TestProviderQuotaFailover(t *testing.T) {
	var primaryCalls, backupCalls, specialistCalls atomic.Int32
	backend := httptest.NewServer(http.HandlerFunc(func(out http.ResponseWriter, req *http.Request) {
		var body struct{ Model string }
		if err := json.NewDecoder(req.Body).Decode(&body); err != nil {
			t.Error(err)
			return
		}

		switch body.Model {
		case "classifier":
			io.WriteString(out, `{"choices":[{"message":{"content":"{\"workload\":\"standard\"}"}}]}`)
		case "primary":
			primaryCalls.Add(1)
			out.WriteHeader(http.StatusTooManyRequests)
			io.WriteString(out, `{"error":{"code":"insufficient_quota","message":"private"}}`)
		case "backup":
			backupCalls.Add(1)
			if req.URL.Path == "/v1/"+ChatAPI {
				out.WriteHeader(http.StatusPaymentRequired)
				return
			}

			io.WriteString(out, `{"output_text":"success"}`)
		case "specialist":
			if primaryCalls.Load() != 1 || backupCalls.Load() != 1 {
				t.Error("escalated before trying both ordinary workers")
			}

			specialistCalls.Add(1)
			workflowReply(out, "specialist success")
		default:
			t.Errorf("unexpected model: %s", body.Model)
		}
	}))
	defer backend.Close()
	config := workloadOnlyConfig()
	const interval = 37 * time.Second
	config.Runtime.QuotaCooldown = units.Duration(interval)
	config.Model("classifier").Target = Target{BaseURL: backend.URL + "/v1", Model: "classifier"}
	config.Model(DefaultName).Target = Target{BaseURL: backend.URL + "/v1", Model: "primary"}
	config.Model(DefaultName).Priority = new(1)
	backup := *config.Model(DefaultName)
	backup.Name, backup.Model, backup.Priority = "backup", "backup", new(2)
	specialist := backup
	specialist.Name, specialist.Model = "specialist", "specialist"
	config.Models = append(config.Models, backup, specialist)
	config.Pool(exceptionalPool).Classifications = []Workload{Standard}
	config.Pool(exceptionalPool).Members = []Member{{Model: specialist.Name}}
	group := config.Pool("standard")
	group.Strategy = "priority"
	group.Members = append(group.Members, Member{Model: backup.Name})
	handler, err := NewWithOptions(config, Options{})
	if err != nil {
		t.Fatal(err)
	}

	defer handler.Close()
	now := time.Unix(100, 0)
	handler.router.workers.now = func() time.Time { return now }
	for _, elapsed := range []time.Duration{0, interval - time.Nanosecond, time.Nanosecond} {
		now = now.Add(elapsed)
		out := httptest.NewRecorder()
		handler.ServeHTTP(out, httptest.NewRequest("POST", "/v1/responses", strings.NewReader(`{"input":"test task"}`)))
		if out.Code != http.StatusOK || out.Header().Get(EndpointHeader) != backup.Name || out.Body.String() != `{"output_text":"success"}` {
			t.Fatalf("expected backup response, got HTTP %d from %q: %s",
				out.Code,
				out.Header().Get(EndpointHeader),
				out.Body.String())
		}

		if elapsed == interval-time.Nanosecond && primaryCalls.Load() != 1 {
			t.Fatal("retried the primary during the configured cooldown")
		}

		if _, _, err := handler.router.workers.acquire(Simple, ResponsesAPI, requirements{}); err != errInsufficientQuota {
			t.Fatalf("another pool must respect the same model cooldown: %v", err)
		}
	}

	if primaryCalls.Load() != 2 || backupCalls.Load() != 3 {
		t.Fatalf("unexpected attempts: primary=%d backup=%d", primaryCalls.Load(), backupCalls.Load())
	}

	for _, test := range []struct {
		name     string
		overflow []decision.Rule[bool]
		allowed  bool
	}{
		{"default", nil, true},
		{"quota only", []decision.Rule[bool]{{When: "quota_exhausted", Then: true}}, true},
		{"busy only", []decision.Rule[bool]{{When: "busy", Then: true}}, false},
		{"disabled", []decision.Rule[bool]{}, false},
	} {
		t.Run(test.name, func(t *testing.T) {
			primaryCalls.Store(0)
			backupCalls.Store(0)
			specialistCalls.Store(0)
			profile := config
			profile.Rules.Overflow = test.overflow
			profile.Runtime.QuotaCooldown = units.Duration(time.Nanosecond)
			handler, err := NewWithOptions(profile, Options{})
			if err != nil {
				t.Fatal(err)
			}

			defer handler.Close()
			out := httptest.NewRecorder()
			const input = `{"messages":[{"role":"user","content":"test task"}]}`
			handler.ServeHTTP(out, httptest.NewRequest("POST", "/v1/"+ChatAPI, strings.NewReader(input)))
			if primaryCalls.Load() != 1 || backupCalls.Load() != 1 || strings.Contains(out.Body.String(), "private") {
				t.Fatal("expected one attempt per ordinary model and no provider details")
			}

			if test.allowed {
				if out.Code != http.StatusOK || out.Header().Get(PoolHeader) != exceptionalPool || specialistCalls.Load() != 1 {
					t.Fatalf("expected exceptional fallback: HTTP %d %s", out.Code, out.Body.String())
				}
			} else if out.Code != http.StatusPaymentRequired || !strings.Contains(out.Body.String(), quotaCode) || specialistCalls.Load() != 0 {
				t.Fatalf("expected final quota error: HTTP %d %s", out.Code, out.Body.String())
			}
		})
	}
}

func TestProviderQuotaStream(t *testing.T) {
	const start = `data: {"type":"response.created"}` + "\n\n"
	const delta = `data: {"type":"response.output_text.delta","delta":"partial"}` + "\n\n"
	const failure = `data: {"type":"response.failed","response":{"error":{"code":"insufficient_quota"}}}` + "\n\n"
	for _, test := range []struct {
		name, prefix string
		status       int
	}{
		{"before output", start, http.StatusPaymentRequired},
		{"after output", start + delta, http.StatusOK},
	} {
		t.Run(test.name, func(t *testing.T) {
			var calls atomic.Int32
			server := testGateway(t, func(out http.ResponseWriter, req *http.Request) {
				calls.Add(1)
				out.Header().Set("Content-Type", "text/event-stream")
				io.WriteString(out, test.prefix+failure)
			}, "standard", "test task", nil)
			for _, status := range []int{test.status, http.StatusPaymentRequired} {
				response, err := server.Client().Post(server.URL+"/v1/responses", "application/json", strings.NewReader(`{"input":"test task","stream":true}`))
				if err != nil {
					t.Fatal(err)
				}

				data, err := io.ReadAll(response.Body)
				response.Body.Close()
				if err != nil || response.StatusCode != status || !strings.Contains(string(data), quotaCode) ||
					(status == http.StatusOK) != (string(data) == test.prefix+failure) || calls.Load() != 1 {
					t.Fatalf("unexpected quota stream: HTTP %d, attempts %d, body %s", response.StatusCode, calls.Load(), data)
				}
			}
		})
	}
}

func TestProviderRateLimit(t *testing.T) {
	const body = `{"error":{"type":"rate_limit_error","message":"provider limit"}}`
	server := testGateway(t, func(out http.ResponseWriter, req *http.Request) {
		out.Header().Set("Retry-After", "17")
		out.WriteHeader(http.StatusTooManyRequests)
		io.WriteString(out, body)
	}, "standard", "test task", nil)
	response, err := server.Client().Post(server.URL+"/v1/responses", "application/json", strings.NewReader(`{"input":"test task"}`))
	if err != nil {
		t.Fatal(err)
	}
	defer response.Body.Close()

	data, err := io.ReadAll(response.Body)
	if err != nil || response.StatusCode != http.StatusTooManyRequests || response.Header.Get("Retry-After") != "17" || string(data) != body {
		t.Fatalf("provider rate limit was rewritten: %d %s (%v)", response.StatusCode, data, err)
	}

	response, err = server.Client().Get(server.URL + "/v1/status")
	if err != nil {
		t.Fatal(err)
	}
	defer response.Body.Close()

	var status Status
	if err := json.NewDecoder(response.Body).Decode(&status); err != nil || status.Failed != 1 || status.CapacityStats != (CapacityStats{}) {
		t.Fatalf("provider 429 should count as a failure but not gateway contention: %+v (%v)", status.CapacityStats, err)
	}
}

func TestQuotaSettings(t *testing.T) {
	for _, settings := range []Runtime{{QuotaStatus: http.StatusBadGateway}, {QuotaMessage: new(" ")}, {QuotaCooldown: -1}} {
		if settings.Validate() == nil {
			t.Fatal("accepted invalid quota settings")
		}
	}

	config := DefaultConfig()
	config.Runtime.QuotaStatus = http.StatusTooManyRequests
	const message = "Contact the billing team."
	config.Runtime.QuotaMessage = new(message)
	if err := config.Validate(); err != nil {
		t.Fatal(err)
	}

	gateway := router{workers: newPool(config)}
	out := httptest.NewRecorder()
	activity := requestLog{ResponseWriter: out}
	gateway.writeRouteError(&activity, http.StatusBadGateway, errInsufficientQuota)
	if out.Code != http.StatusTooManyRequests || out.Header().Get("Retry-After") != "" || !strings.Contains(out.Body.String(), message) || !strings.Contains(out.Body.String(), `"retryable":false`) {
		t.Fatalf("invalid quota compatibility response: %d %s", out.Code, out.Body.String())
	}

	stream := httptest.NewRecorder()
	gateway.planStreamError(&requestLog{ResponseWriter: stream}, ResponsesAPI, http.StatusBadGateway, errInsufficientQuota)
	if !strings.Contains(stream.Body.String(), message) || !strings.Contains(stream.Body.String(), `"code":"insufficient_quota"`) {
		t.Fatal("missing quota override in stream", stream.Body.String())
	}
}

func TestCompactQuotaMessage(t *testing.T) {
	config := DefaultConfig()
	config.Runtime.QuotaMessage = new("")
	path := filepath.Join(t.TempDir(), "compact.yaml")
	if err := config.Save(path); err != nil {
		t.Fatal(err)
	}
	loaded, err := Load(path)
	if err != nil {
		t.Fatal(err)
	}

	gateway := router{workers: newPool(loaded)}
	out := httptest.NewRecorder()
	gateway.writeRouteError(&requestLog{ResponseWriter: out}, http.StatusBadGateway, errInsufficientQuota)
	if out.Code != http.StatusPaymentRequired {
		t.Fatalf("unexpected quota status: %d", out.Code)
	}

	stream := httptest.NewRecorder()
	gateway.planStreamError(&requestLog{ResponseWriter: stream}, ResponsesAPI, http.StatusBadGateway, errInsufficientQuota)
	for _, body := range []string{out.Body.String(), stream.Body.String()} {
		if !strings.Contains(body, `"message":""`) || strings.Count(body, `"code":"insufficient_quota"`) != 1 || !strings.Contains(body, `"retryable":false`) {
			t.Errorf("expected one compact quota error: %s", body)
		}
	}
}

func TestCapacityStatus(t *testing.T) {
	config := DefaultConfig()
	config.Runtime.BusyStatus = http.StatusBadRequest
	if err := config.Validate(); err == nil {
		t.Fatal("accepted invalid busy status")
	}

	config.Runtime.BusyStatus = http.StatusTooManyRequests
	config.Runtime.RetryAfter = units.Duration(1500 * time.Millisecond)
	if err := config.Validate(); err != nil {
		t.Fatal(err)
	}

	gateway := router{workers: newPool(config)}
	out := httptest.NewRecorder()
	activity := requestLog{ResponseWriter: out}
	gateway.writeRouteError(&activity, http.StatusServiceUnavailable, &capacityError{pool: plannerPool, reason: queueFull})
	if snapshot := gateway.workers.stats.snapshot(); snapshot.GatewayBusy != 1 || snapshot.CapacityRecoveries != 0 {
		t.Fatal("missing gateway busy response in compatibility mode")
	}

	if out.Code != http.StatusTooManyRequests || out.Header().Get("Retry-After") != "2" || out.Header().Get(PoolHeader) != plannerPool ||
		!strings.Contains(out.Body.String(), `"retry_after_seconds":2`) || !strings.Contains(out.Body.String(), `"reason":"queue_full"`) || !strings.Contains(out.Body.String(), `"code":"gateway_busy"`) {
		t.Fatalf("invalid compatibility response: %d %s", out.Code, out.Body.String())
	}
}

func TestStreamingCapacity(t *testing.T) {
	const timeout = 150 * time.Millisecond
	queue := decision.Rule[QueueLimits]{Then: QueueLimits{MaxWaiters: 1, Timeout: units.Duration(timeout)}}
	finish := make(chan struct{})
	lines := make(logLines, 8)
	server := testGateway(t, func(out http.ResponseWriter, req *http.Request) {
		out.Header().Set("Content-Type", "text/event-stream")
		fmt.Fprint(out, "data: first\n\n")
		out.(http.Flusher).Flush()
		select {
		case <-finish:
			fmt.Fprint(out, "data: last\n\n")

		case <-req.Context().Done():
		}
	}, "complex", "test task", log.New(lines, "", 0), queue)
	server.Client().Timeout = 5 * time.Second
	post := func(status int) *http.Response {
		t.Helper()
		response, err := server.Client().Post(server.URL+"/v1/responses", "application/json", strings.NewReader(`{"input":"test task","stream":true}`))
		if err != nil {
			t.Fatal(err)
		}

		t.Cleanup(func() { response.Body.Close() })
		if response.StatusCode != status {
			t.Fatalf("unexpected status: %d", response.StatusCode)
		}

		return response
	}
	first := post(http.StatusOK)
	route := lines.next(t)
	start := time.Now()
	response := post(http.StatusServiceUnavailable)
	if time.Since(start) < timeout || response.Header.Get("Retry-After") != "1" {
		t.Fatal("expected a retry hint only after the worker queue timed out")
	}

	var problem struct {
		Error struct {
			Code, Message string
			Retryable     bool
		}
	}
	if err := json.NewDecoder(response.Body).Decode(&problem); err != nil || problem.Error.Code != "gateway_busy" || !problem.Error.Retryable || !strings.Contains(problem.Error.Message, "capacity") {
		t.Fatalf("expected retryable local capacity error, got %+v (%v)", problem, err)
	}

	busy := lines.next(t)
	if !strings.Contains(route, `#1 route complex -> "local"`) || !strings.Contains(busy, `#2 failed workload=complex endpoint="-" status=503`) || !strings.Contains(busy, `reason="queue_timeout pool=`) {
		t.Fatalf("expected live route and saturation logs: %s", route+busy)
	}

	close(finish)
	data, err := io.ReadAll(first.Body)
	if err != nil || string(data) != "data: first\n\ndata: last\n\n" {
		t.Fatalf("stream: %s, %v",
			data,
			err)
	}

	done := lines.next(t)
	logs := route + busy + done
	if !strings.Contains(done, `#1 done workload=complex endpoint="local" status=200`) || !strings.Contains(done, "first_byte=") ||
		strings.Contains(logs, "test task") || strings.Contains(logs, "data: first") || strings.Contains(logs, "worker-only") {
		t.Fatalf("incorrect or sensitive log: %s", logs)
	}

	post(http.StatusOK)
}

func TestRejectInvalid(t *testing.T) {
	server := testGateway(t, func(http.ResponseWriter, *http.Request) { t.Error("unexpected worker call") }, "unknown", "test task", nil)
	for payload, status := range map[string]int{
		`{"input":"test task"}`:                                  http.StatusBadGateway,
		`{"input":"test task","reasoning":{"effort":"unknown"}}`: http.StatusBadRequest,
		`{"input":"test task","reasoning":"high"}`:               http.StatusBadRequest,
		`{"input":"test task","previous_response_id":"older"}`:   http.StatusBadRequest,
		`{}`: http.StatusBadRequest,
	} {
		response, err := server.Client().Post(server.URL+"/v1/responses", "application/json", strings.NewReader(payload))
		if err != nil {
			t.Fatal(err)
		}

		response.Body.Close()
		if response.StatusCode != status {
			t.Errorf("unexpected status: %d", response.StatusCode)
		}
	}
}

package gateway

import (
	"bytes"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/heucuva/llmgw/internal/apikey"
)

func providerVaultFixture(t *testing.T) Config {
	t.Helper()
	config := workloadOnlyConfig()
	dir := t.TempDir()
	config.ProviderVault = &apikey.Config{Vault: filepath.Join(dir, "providers"), UnlockFile: filepath.Join(dir, "unlock")}
	config.ProviderAccounts = map[string]ProviderAccount{"team": {BaseURL: OllamaURL, Vault: true}}
	config.DefaultProviderAccount = "team"
	config.Model(DefaultName).Target = Target{BaseURL: OllamaURL, Model: "test", Account: "team"}
	return config
}

func providerOAuthFixture(t *testing.T, origin string) Config {
	t.Helper()
	config := providerVaultFixture(t)
	account := config.ProviderAccounts["team"]
	account.OAuth = &ProviderOAuth{
		Issuer: origin, DeviceEndpoint: origin + "/device", TokenEndpoint: origin + "/token",
		RevokeEndpoint: origin + "/revoke", ClientID: "fixture-client", Scopes: []string{"models:read", "offline_access"},
	}

	config.ProviderAccounts["team"] = account
	return config
}

func TestProviderHostedAccounts(t *testing.T) {
	t.Setenv("FIXTURE_KEY", "fixture")
	for _, target := range []Target{
		{Protocol: DeepSeekChat, BaseURL: DeepSeekURL, Model: "test"},
		{Protocol: MistralChat, BaseURL: MistralURL, Model: "test"},
		{Protocol: CerebrasChat, BaseURL: CerebrasURL, Model: "test"},
		{Protocol: NVIDIAChat, BaseURL: NVIDIAURL, Model: "test"},
		{Protocol: SambaNovaChat, BaseURL: SambaNovaURL, Model: "test"},
		{Protocol: OpenRouterChat, BaseURL: OpenRouterURL, Model: "author/test", OpenRouterProvider: "approved"},
		{Protocol: AzureOpenAIChat, BaseURL: "https://example.openai.azure.com/openai/v1", Model: "test"},
		{Protocol: FoundryChat, BaseURL: "https://example.services.ai.azure.com/openai/v1", Model: "test"},
		{Protocol: BedrockMantle, BaseURL: MantleURL("us-east-1", "/v1"), Model: "test"},
		{Protocol: BedrockConverse, BaseURL: BedrockURL("us-east-1"), Model: "us.anthropic.claude-3-5-sonnet-20240620-v1:0"},
		{Protocol: VertexGenerateContent, BaseURL: VertexURL("test-project", "us-central1"), Model: "gemini-2.5-flash"},
	} {
		t.Run(target.Protocol, func(t *testing.T) {
			config := workloadOnlyConfig()
			config.AllowRemote = true
			target.Account = "primary"
			m := config.Model(DefaultName)
			m.Target, m.Remote, m.DisableChatTools, m.APIs = target, true, true, []string{ChatAPI}
			account := ProviderAccount{Protocol: target.Protocol, BaseURL: target.BaseURL, KeyEnv: "FIXTURE_KEY", Organization: "team", Region: "us", FallbackGroup: "approved"}
			config.DefaultProviderAccount = "primary"
			config.ProviderAccounts = map[string]ProviderAccount{"primary": account, "backup": account}
			if err := config.Validate(); err != nil {
				t.Fatal(err)
			}

			policy := config.providerPolicy()
			worker := Endpoint{Target: target, Remote: true, accounts: policy}
			now := time.Now()
			if !worker.accountReady("", now) {
				t.Fatal("primary not selected")
			}

			worker.Account = "backup"
			if worker.accountReady("", now) {
				t.Fatal("unexpected paid switch")
			}

			policy.quotas["primary"].quotaUntil = now.Add(time.Minute)
			if !worker.accountReady("", now) {
				t.Fatal("approved quota fallback unavailable")
			}

			account.ExpiresAt = &now
			policy.accounts["backup"] = account
			if worker.accountReady("", now) {
				t.Fatal("expired account selected")
			}
		})
	}
}

func TestProviderCompatibleContract(t *testing.T) {
	var calls atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(out http.ResponseWriter, req *http.Request) {
		data, _ := io.ReadAll(req.Body)
		if req.URL.Path != "/v1/chat/completions" || !bytes.Contains(data, []byte(`"model":"pinned"`)) || req.Header.Get("Authorization") != "Bearer fixture" {
			t.Error("unexpected wire contract")
		}
		calls.Add(1)
		io.WriteString(out, `{"choices":[{"finish_reason":"stop","message":{"role":"assistant","content":"OK"}}]}`)
	}))
	defer server.Close()
	t.Setenv("FIXTURE_KEY", "fixture")
	cfg := workloadOnlyConfig()
	m := cfg.Model(DefaultName)
	m.Target = Target{BaseURL: server.URL + "/v1", KeyEnv: "FIXTURE_KEY", Model: "pinned"}
	for _, service := range ProviderInventory()["pinned-contract"] {
		cfg.ProviderContracts = map[string]string{DefaultName: service}
		if err := cfg.ProbeModel(t.Context(), DefaultName, ModelProbe{Capability: "chat", OutputTokens: 16}); err != nil {
			t.Fatalf("%s: %v", service, err)
		}
	}
	worker := Endpoint{Target: m.Target, contract: "litellm"}
	if _, err := worker.post(t.Context(), ChatAPI, map[string]any{"model": "pinned", "provider": "other"}); err == nil ||
		int(calls.Load()) != len(ProviderInventory()["pinned-contract"]) {
		t.Fatal("contract allowed provider override")
	}
}

func TestProviderStatement(t *testing.T) {
	config := providerVaultFixture(t)
	if err := config.ProviderVault.InitProviders(nil); err != nil {
		t.Fatal(err)
	}

	store, err := config.ProviderVault.OpenProviders(nil)
	if err != nil || config.BindProviderStore(store) != nil {
		t.Fatal("open fixture")
	}

	const input = `{"account":"team","start":"2025-01-01T00:00:00Z","end":"2025-02-01T00:00:00Z","as_of":"2025-01-10T00:00:00Z","currency":"USD","billed_micros":12340000,"unit":"tokens","limit":100,"remaining":15}`
	for _, bad := range []string{strings.Replace(input, "team", "other", 1), strings.Replace(input, ":15}", ":101}", 1), strings.Replace(input, "USD", "$USD", 1)} {
		if config.ImportProviderStatement("team", []byte(bad)) == nil {
			t.Fatal("accepted invalid statement")
		}
	}

	if err := config.ImportProviderStatement("team", []byte(input)); err != nil {
		t.Fatal(err)
	}

	h, err := New(config)
	if err != nil {
		t.Fatal(err)
	}

	defer h.Close()
	if h.Status().ProviderAccounts["team"].State != "missing_key" || config.ImportProviderStatement("team", []byte(input)) == nil {
		t.Fatal("statement enabled credentials or stale import")
	}

	if err := config.SetProviderKey("team", []byte("test")); err != nil {
		t.Fatal(err)
	}

	status := h.Status().ProviderAccounts["team"]
	if status.Statement == nil || *status.Statement.Remaining != 15 || status.State != "ready" || h.status(false).ProviderAccounts != nil {
		t.Fatal("statement not preserved across rotation or exposed to listener")
	}
}

func TestProviderCatalogReview(t *testing.T) {
	var changed atomic.Bool
	server := httptest.NewServer(http.HandlerFunc(func(out http.ResponseWriter, req *http.Request) {
		if req.URL.Path != "/v1/models" {
			t.Error(req.URL.Path)
		}

		if changed.Load() {
			io.WriteString(out, `{"data":[{"id":"different"}]}`)
			return
		}

		io.WriteString(out, `{"data":[{"id":"fixture","max_tokens":100,"key":"not-a-setting"}]}`)
	}))
	defer server.Close()
	config := workloadOnlyConfig()
	config.Model(DefaultName).BaseURL = server.URL + "/v1"
	config.ProviderContracts = map[string]string{DefaultName: "litellm"}
	path := filepath.Join(t.TempDir(), "profile.json")
	if err := config.Save(path); err != nil {
		t.Fatal(err)
	}
	cfg, err := Load(path)
	if err != nil || cfg.ProviderContracts[DefaultName] != "litellm" {
		t.Fatal("contract roundtrip", err)
	}
	review, err := cfg.RefreshCatalog(t.Context(), path, DefaultName, "")
	if err != nil || review.Applied || review.Revision == "" {
		t.Fatal("preview", err)
	}
	changed.Store(true)
	if _, err := cfg.RefreshCatalog(t.Context(), path, DefaultName, review.Revision); err == nil {
		t.Fatal("accepted changed catalog")
	}
	changed.Store(false)
	if _, err := cfg.RefreshCatalog(t.Context(), path, DefaultName, review.Revision); err != nil {
		t.Fatal(err)
	}
	server.Close()
	catalog, err := cfg.CachedCatalog(path, DefaultName)
	if err != nil || len(catalog.Models) != 1 || catalog.Models[0].MaxOutput != 100 || cfg.Model(DefaultName).Model == "fixture" {
		t.Fatal("offline catalog", err)
	}
	cfg.ProviderContracts[DefaultName] = "apple-fm"
	if cfg.Validate() == nil {
		t.Fatal("unsupported native runtime registered as compatible")
	}
}

func TestProviderOAuthProfile(t *testing.T) {
	config := providerOAuthFixture(t, "https://issuer.example")
	account := config.ProviderAccounts["team"]
	for _, ext := range []string{".json", ".yaml"} {
		config.ExplicitDefaults = ext == ".yaml"
		path := filepath.Join(t.TempDir(), "profile"+ext)
		if err := config.Save(path); err != nil {
			t.Fatal(err)
		}

		loaded, err := Load(path)
		if err != nil || loaded.ProviderAccounts["team"].binding() != account.binding() {
			t.Fatalf("OAuth settings did not round trip: %v", err)
		}
	}

	for _, change := range []func(*ProviderAccount){
		func(candidate *ProviderAccount) { candidate.Vault, candidate.KeyEnv = false, "TEST_KEY" },
		func(candidate *ProviderAccount) { candidate.Protocol = GeminiGenerateContent },
		func(candidate *ProviderAccount) { candidate.BaseURL = "http://192.168.1.2/v1" },
		func(candidate *ProviderAccount) { candidate.OAuth.Issuer = "http://issuer.example" },
		func(candidate *ProviderAccount) { candidate.OAuth.DeviceEndpoint = "" },
		func(candidate *ProviderAccount) { candidate.OAuth.TokenEndpoint = "https://other.example/token" },
		func(candidate *ProviderAccount) { candidate.OAuth.RevokeEndpoint += "?secret=invalid" },
		func(candidate *ProviderAccount) { candidate.OAuth.ClientID = "" },
		func(candidate *ProviderAccount) { candidate.OAuth.Scopes = []string{"one two"} },
		func(candidate *ProviderAccount) { candidate.OAuth.Scopes = []string{"one", "one"} },
	} {
		candidate := account
		candidate.OAuth = new(*account.OAuth)
		change(&candidate)
		config.ProviderAccounts["team"] = candidate
		if config.Validate() == nil {
			t.Fatal("accepted invalid OAuth account")
		}
	}
}

func TestProbePromptPrecedence(t *testing.T) {
	prompts := ModelPrompts{ProbePrompt: "plain", ProbeToolPrompt: "call", ProbeSchemaPrompt: "object"}
	for mode, want := range map[string]string{"": "plain", "stream": "plain", "tools": "call", "structured": "object"} {
		probe := ModelProbe{OutputTokens: 16}
		if got := probe.request(ResponsesAPI, mode, prompts); string(got["input"]) != string(planJSON(want)) {
			t.Errorf("missing %s probe override", mode)
		}

		probe.Prompt = "one-off"
		if got := probe.request(ChatAPI, mode, prompts); !strings.Contains(string(got["messages"]), `"one-off"`) {
			t.Errorf("profile overrode explicit %s probe", mode)
		}
	}
}

func TestProviderProbe(t *testing.T) {
	var calls atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(out http.ResponseWriter, req *http.Request) {
		calls.Add(1)
		var body map[string]json.RawMessage
		if json.NewDecoder(req.Body).Decode(&body) != nil || string(body["model"]) != `"fixture"` || req.Header.Get("Authorization") != "Bearer test-probe" {
			t.Error("incorrect probe target")
		}

		stream := string(body["stream"]) == "true"
		if stream {
			out.Header().Set("Content-Type", "text/event-stream")
		}

		switch req.URL.Path {
		case "/chat/completions":
			if string(body["max_completion_tokens"]) != "32" {
				t.Error("missing chat limit")
			}

			if body["tools"] != nil {
				io.WriteString(out, `{"choices":[{"message":{"role":"assistant","tool_calls":[{"id":"call","type":"function","function":{"name":"confirm_check","arguments":"{\"ok\":true}"}}]},"finish_reason":"tool_calls"}]}`)
				return
			}

			if body["response_format"] != nil {
				io.WriteString(out, `{"choices":[{"message":{"role":"assistant","content":"{\"ok\":true}"},"finish_reason":"stop"}]}`)
				return
			}

			if stream {
				io.WriteString(out, "data: {\"choices\":[{\"delta\":{\"content\":\"OK\"},\"finish_reason\":\"stop\"}]}\n\ndata: [DONE]\n\n")
				return
			}

			io.WriteString(out, `{"choices":[{"message":{"role":"assistant","content":"OK"},"finish_reason":"stop"}]}`)
		case "/responses":
			if string(body["max_output_tokens"]) != "32" || string(body["store"]) != "false" {
				t.Error("missing Responses constraints")
			}

			if body["tools"] != nil {
				io.WriteString(out, `{"status":"completed","output":[{"type":"function_call","call_id":"call","name":"confirm_check","arguments":"{\"ok\":true}"}]}`)
				return
			}

			if body["text"] != nil {
				io.WriteString(out, `{"status":"completed","output":[{"type":"message","role":"assistant","content":[{"type":"output_text","text":"{\"ok\":true}"}]}]}`)
				return
			}

			const result = `{"status":"completed","output":[{"type":"message","role":"assistant","content":[{"type":"output_text","text":"OK"}]}]}`
			if stream {
				io.WriteString(out, `data: {"type":"response.completed","response":`+result+"}\n\n")
				return
			}

			io.WriteString(out, result)
		case "/embeddings":
			if string(body["input"]) != `"embed fixture"` {
				t.Error("embedding probe ignored profile prompt")
			}

			io.WriteString(out, `{"data":[{"index":0,"embedding":[1,2]}],"usage":{"prompt_tokens":1,"total_tokens":1}}`)
		default:
			t.Error("unexpected routing or retry")
		}
	}))
	defer server.Close()
	config := unlockedOAuthFixture(t, server.URL)
	config.Prompts.ProbeEmbedding = "embed fixture"
	account := config.ProviderAccounts["team"]
	account.OAuth, account.BaseURL = nil, server.URL
	config.ProviderAccounts["team"] = account
	model := config.Model(DefaultName)
	model.BaseURL, model.Model, model.APIs = server.URL, "fixture", []string{ChatAPI, ResponsesAPI}
	if err := config.SetProviderKey("team", []byte("test-probe")); err != nil {
		t.Fatal(err)
	}

	for _, capability := range []string{"chat", "responses", "chat-stream", "responses-stream", "chat-tools", "responses-tools", "chat-structured", "responses-structured"} {
		if err := config.ProbeModel(t.Context(), DefaultName, ModelProbe{Capability: capability, OutputTokens: 32}); err != nil {
			t.Fatalf("%s: %v", capability, err)
		}
	}

	config.Models = append(config.Models, Model{Name: "vectors", Target: model.Target, APIs: []string{EmbeddingsAPI}, Capacity: 1})
	config.EmbeddingSpaces = map[string]EmbeddingSpace{"docs": {Dimensions: 2, MaxBatch: 1, Replicas: []string{"vectors"}}}
	if err := config.ProbeModel(t.Context(), "vectors", ModelProbe{Capability: "embeddings"}); err != nil {
		t.Fatal(err)
	}

	if config.ProbeModel(t.Context(), DefaultName, ModelProbe{Capability: "unknown"}) == nil || calls.Load() != 9 {
		t.Fatal("unexpected probe count")
	}
}

func TestProviderProbeNative(t *testing.T) {
	var calls atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(out http.ResponseWriter, req *http.Request) {
		calls.Add(1)
		var body map[string]json.RawMessage
		if json.NewDecoder(req.Body).Decode(&body) != nil {
			t.Error("invalid native check payload")
		}

		switch req.URL.Path {
		case "/v1/messages":
			if req.Header.Get("X-Api-Key") != "fixture" || string(body["max_tokens"]) != "48" || body["tools"] == nil {
				t.Error("invalid Claude tool check")
			}

			io.WriteString(out, `{"id":"check","type":"message","role":"assistant","model":"fixture","content":[{"type":"tool_use","name":"confirm_check","id":"call","input":{"ok":true}}],"stop_reason":"tool_use","usage":{"input_tokens":5,"output_tokens":4}}`)
		case "/v1beta/models/fixture:generateContent":
			if req.Header.Get("X-Goog-Api-Key") != "fixture" || !bytes.Contains(body["generationConfig"], []byte("responseJsonSchema")) {
				t.Error("invalid Gemini schema check")
			}

			io.WriteString(out, `{"candidates":[{"content":{"role":"model","parts":[{"text":"{\"ok\":true}"}]},"finishReason":"STOP"}],"usageMetadata":{"promptTokenCount":5,"candidatesTokenCount":4,"totalTokenCount":9}}`)
		default:
			t.Error("unrequested provider contact")
		}
	}))
	defer server.Close()
	config := workloadOnlyConfig()
	model := config.Model(DefaultName)
	model.Target = Target{BaseURL: server.URL, Model: "fixture", KeyEnv: "FIXTURE_PROBE", Protocol: AnthropicMessages}
	model.APIs = []string{ChatAPI, ResponsesAPI}
	t.Setenv(model.KeyEnv, "fixture")
	if err := config.ProbeModel(t.Context(), DefaultName, ModelProbe{Capability: "chat-tools", OutputTokens: 48}); err != nil {
		t.Fatal(err)
	}

	model.Protocol = GeminiGenerateContent
	if err := config.ProbeModel(t.Context(), DefaultName, ModelProbe{Capability: "responses-structured", OutputTokens: 48}); err != nil {
		t.Fatal(err)
	}

	model.DisableChatTools = true
	if config.ProbeModel(t.Context(), DefaultName, ModelProbe{Capability: "chat-tools", OutputTokens: 48}) == nil || calls.Load() != 2 {
		t.Fatal("tool policy ignored or check retried")
	}
}

func TestProviderProbeFailures(t *testing.T) {
	for _, test := range []struct {
		capability string
		status     int
		body       string
	}{
		{"chat-stream", 200, `{"choices":[{"message":{"content":"OK"},"finish_reason":"stop"}]}`},
		{"chat-tools", 200, `{"choices":[{"message":{"tool_calls":[{"id":"call","type":"function","function":{"name":"confirm_check","arguments":"{}"}}]},"finish_reason":"tool_calls"}]}`},
		{"chat-structured", 200, `{"choices":[{"message":{"content":"{\"ok\":true,\"private\":true}"},"finish_reason":"stop"}]}`},
		{"chat", 402, `{"error":{"code":"insufficient_quota","message":"private"}}`},
		{"responses", 200, `{"status":"incomplete","output":[]}`},
	} {
		t.Run(test.capability, func(t *testing.T) {
			var calls atomic.Int32
			server := httptest.NewServer(http.HandlerFunc(func(out http.ResponseWriter, req *http.Request) {
				calls.Add(1)
				out.WriteHeader(test.status)
				io.WriteString(out, test.body)
			}))
			defer server.Close()
			config := workloadOnlyConfig()
			model := config.Model(DefaultName)
			model.BaseURL, model.APIs = server.URL, []string{ChatAPI, ResponsesAPI}
			err := config.ProbeModel(t.Context(), DefaultName, ModelProbe{Capability: test.capability, OutputTokens: 16})
			if err == nil || strings.Contains(err.Error(), "private") || calls.Load() != 1 {
				t.Fatal("failed check retried, reported success or disclosed provider data")
			}
		})
	}
}

func TestProviderVaultHTTP(t *testing.T) {
	config := providerVaultFixture(t)
	var calls atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(out http.ResponseWriter, req *http.Request) {
		if req.URL.Path == "/classifier/chat/completions" {
			io.WriteString(out, `{"choices":[{"message":{"content":"{\"workload\":\"simple\"}"}}]}`)
			return
		}

		want := "Bearer fixture-first"
		if calls.Add(1) > 1 {
			want = "Bearer fixture-second"
		}

		if req.Header.Get("Authorization") != want {
			t.Error("wrong credential version")
		}

		if req.URL.Path == "/v1/models" {
			io.WriteString(out, `{"data":[{"id":"fixture"}]}`)
			return
		}

		io.WriteString(out, `{"choices":[{"message":{"role":"assistant","content":"done"},"finish_reason":"stop"}],"usage":{"prompt_tokens":1,"completion_tokens":1}}`)
	}))
	defer server.Close()
	config.Model("classifier").BaseURL = server.URL + "/classifier"
	account := config.ProviderAccounts["team"]
	account.BaseURL = server.URL + "/v1"
	config.ProviderAccounts["team"] = account
	config.Model(DefaultName).BaseURL = account.BaseURL
	if _, err := New(config); err == nil {
		t.Fatal("accepted locked vault")
	}

	if err := config.ProviderVault.InitProviders(nil); err != nil {
		t.Fatal(err)
	}

	store, err := config.ProviderVault.OpenProviders(nil)
	if err != nil || config.BindProviderStore(store) != nil {
		t.Fatal("cannot open provider vault")
	}

	handler, err := New(config)
	if err != nil {
		t.Fatal(err)
	}

	defer handler.Close()
	for _, key := range []string{"fixture-first", "fixture-second"} {
		if key == "fixture-second" {
			path := filepath.Join(t.TempDir(), "reload.yaml")
			profiles := WatchProfile(handler, path, nil, nil)
			config.Models = slices.Clone(config.Models)
			config.Model(DefaultName).Capacity = 2
			if err := config.Save(path); err != nil {
				t.Fatal(err)
			}

			change := profiles.Check()
			if change.State != "pending" || profiles.Request(change.Revision) != nil {
				t.Fatalf("capacity reload not admitted: %s %v", change.State, change.Fields)
			}

			drained := <-profiles.ready
			<-drained
			profiles.apply(t.Context(), nil)
			if handler.router.workers.models[DefaultName].capacity != 2 {
				t.Fatal("provider reload failed")
			}
		}

		if err := config.SetProviderKey("team", []byte(key)); err != nil {
			t.Fatal(err)
		}

		out := httptest.NewRecorder()
		handler.ServeHTTP(out, httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(`{"messages":[{"role":"user","content":"test"}]}`)))
		if out.Code != http.StatusOK || strings.Contains(out.Body.String(), "fixture-") || handler.Status().ProviderAccounts["team"].State != "ready" {
			t.Fatalf("rotation: HTTP %d", out.Code)
		}
	}

	if _, err := config.DiscoverModels(t.Context(), DefaultName); err != nil {
		t.Fatal(err)
	}

	changed := account
	changed.Region = "another"
	config.ProviderAccounts["team"] = changed
	if _, err := config.DiscoverModels(t.Context(), DefaultName); err == nil {
		t.Fatal("credential crossed account binding")
	}

	config.ProviderAccounts["team"] = account
	if config.SetProviderKey("team", nil) != nil || handler.Status().ProviderAccounts["team"].State != "missing_key" {
		t.Fatal("credential was not revoked locally")
	}

	if _, err := config.DiscoverModels(t.Context(), DefaultName); err == nil || calls.Load() != 3 {
		t.Fatal("contact after removal or rebinding")
	}
}

func TestAssistantVaultProfile(t *testing.T) {
	config := providerVaultFixture(t)
	dir := t.TempDir()
	config.APIKeys = &apikey.Config{Vault: filepath.Join(dir, "listener")}
	vault := apikey.Config{Vault: filepath.Join(dir, "assistant"), UnlockFile: filepath.Join(dir, "unlock")}
	config.AssistantVault = &vault
	for _, ext := range []string{".json", ".yaml"} {
		config.ExplicitDefaults = ext == ".yaml"
		path := filepath.Join(dir, "profile"+ext)
		if err := config.Save(path); err != nil {
			t.Fatal(err)
		}

		loaded, err := Load(path)
		if err != nil || loaded.AssistantVault == nil || loaded.AssistantVault.WithDefaults() != vault.WithDefaults() {
			t.Fatalf("assistant vault profile: %v", err)
		}
	}

	for _, path := range []string{vault.Vault, vault.UnlockFile, vault.Vault + ".lock", vault.AssistantStatePath()} {
		if config.Save(path) == nil {
			t.Fatal("profile overwrote assistant data")
		}
	}

	for _, path := range []string{config.APIKeys.Vault + ".workflows", config.ProviderVault.OAuthLockPath(), config.ProviderVault.UnlockFile, vault.AssistantStatePath()} {
		other := config
		other.AssistantVault = new(vault)
		other.AssistantVault.UnlockFile = path
		if other.Validate() == nil {
			t.Fatalf("shared assistant path accepted: %s", path)
		}
	}

	other := config
	other.AssistantVault = nil
	if profileDiff(config, other).State != "restart" {
		t.Fatal("assistant vault change did not require restart")
	}
}

func TestProviderVaultProfile(t *testing.T) {
	config := providerVaultFixture(t)
	if err := config.Validate(); err != nil {
		t.Fatal(err)
	}

	if err := config.ProviderVault.InitProviders(nil); err != nil {
		t.Fatal(err)
	}

	if config.Save(config.ProviderVault.Vault) == nil || config.Save(config.ProviderVault.UnlockFile) == nil {
		t.Fatal("profile overwrote provider files")
	}

	store, err := config.ProviderVault.OpenProviders(nil)
	if err != nil || config.BindProviderStore(store) != nil {
		t.Fatal("cannot bind provider vault")
	}

	value := []byte("synthetic-provider-value")
	if err := config.SetProviderKey("team", value); err != nil {
		t.Fatal(err)
	}

	for _, ext := range []string{".json", ".yaml"} {
		config.ExplicitDefaults = ext == ".yaml"
		path := filepath.Join(t.TempDir(), "test"+ext)
		if err := config.Save(path); err != nil {
			t.Fatal(err)
		}

		data, err := os.ReadFile(path)
		if err != nil || bytes.Contains(data, value) {
			t.Fatal("unreadable profile or leaked key")
		}

		loaded, err := Load(path)
		if err != nil || !loaded.ProviderAccounts["team"].Vault || loaded.providers != nil || loaded.BindProviderStore(store) != nil {
			t.Fatal("provider vault did not round trip")
		}
	}

	if config.SetProviderKey("team", []byte{}) == nil || config.SetProviderKey("team", []byte("invalid\n")) == nil || config.SetProviderKey("team", nil) != nil {
		t.Fatal("invalid key or removal handling")
	}

	other := providerVaultFixture(t)
	if other.BindProviderStore(store) == nil || profileDiff(config, other).State != "restart" {
		t.Fatal("changed vault did not require a fresh unlock")
	}

	other.APIKeys = config.ProviderVault
	other.ProviderVault.UnlockFile = config.ProviderVault.UnlockFile
	if other.Validate() == nil {
		t.Fatal("accepted shared unlock file")
	}

	account := config.ProviderAccounts["team"]
	account.KeyEnv = "UNUSED_ENV"
	config.ProviderAccounts["team"] = account
	if config.Validate() == nil {
		t.Fatal("accepted multiple credential sources")
	}
}

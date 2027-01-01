package gateway

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

func embeddingConfig() Config {
	config := legacyConfig().WithPools()
	for _, name := range []string{"primary", "backup", "other"} {
		config.Models = append(config.Models, Model{
			Name: name, Target: Target{BaseURL: OllamaURL, Model: name}, Capacity: 1, APIs: []string{EmbeddingsAPI},
		})
	}

	config.EmbeddingSpaces = map[string]EmbeddingSpace{
		"docs":    {Dimensions: 2, MaxBatch: 3, Replicas: []string{"primary", "backup"}},
		"archive": {Dimensions: 2, MaxBatch: 1, Replicas: []string{"other"}},
	}
	return config
}

func TestEmbeddingHTTP(t *testing.T) {
	var calls atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(out http.ResponseWriter, req *http.Request) {
		var body map[string]json.RawMessage
		if req.URL.Path != "/v1/embeddings" || json.NewDecoder(req.Body).Decode(&body) != nil || body["user"] != nil ||
			string(body["encoding_format"]) != `"float"` || string(body["input"]) != `["one","two"]` || req.Header.Get("Authorization") != "Bearer fixture-key" {
			t.Error("unexpected provider request")
		}

		switch calls.Add(1) {
		case 1:
			if string(body["model"]) != `"primary"` {
				t.Error("expected primary")
			}

			out.WriteHeader(http.StatusPaymentRequired)
		case 2:
			if string(body["model"]) != `"backup"` {
				t.Error("expected backup")
			}

			io.WriteString(out, `{"model":"private","data":[{"index":1,"embedding":[3,4]},{"index":0,"embedding":[1,2]}],"usage":{"prompt_tokens":3,"total_tokens":3}}`)
		default:
			t.Error("unexpected provider contact")
		}
	}))
	defer server.Close()
	config := embeddingConfig()
	config.ProviderAccounts = make(map[string]ProviderAccount)
	config.UserProviderAccounts = map[string]string{"alice": "primary"}
	config.Costs = CostPolicy{Enabled: true, UseCatalog: new(false), PerMillion: map[string]TokenRates{"backup": {Input: new(1.0)}}}
	t.Setenv("EMBEDDING_TEST_KEY", "fixture-key")
	for _, name := range []string{"primary", "backup"} {
		account := ProviderAccount{BaseURL: server.URL + "/v1", KeyEnv: "EMBEDDING_TEST_KEY", Owner: "alice", Organization: "team", Region: "west", FallbackGroup: "approved"}
		config.ProviderAccounts[name] = account
		config.Model(name).Target = Target{BaseURL: account.BaseURL, Account: name, Model: name}
	}

	config.Model("other").BaseURL = server.URL + "/v1"
	keys := testVault(t, &config)
	handler, err := NewWithOptions(config, Options{Keys: keys})
	if err != nil {
		t.Fatal(err)
	}

	defer handler.Close()
	tokens := make(map[string]string)
	for _, username := range []string{"alice", "bob"} {
		token, err := keys.IssueFor(username, "test", 0, false)
		if err != nil {
			t.Fatal(err)
		}

		tokens[username] = string(token)
	}

	request := func(username, path, body string, status int) string {
		t.Helper()
		method := http.MethodPost
		if body == "" {
			method = http.MethodGet
		}

		req := httptest.NewRequest(method, "/v1/"+path, strings.NewReader(body))
		if username != "" {
			req.Header.Set("Authorization", "Bearer "+tokens[username])
		}

		out := httptest.NewRecorder()
		handler.ServeHTTP(out, req)
		if out.Code != status {
			t.Fatalf("%s: HTTP %d instead of %d: %s", path, out.Code, status, out.Body.String())
		}

		return out.Body.String()
	}

	const batch = `{"model":"docs","user":"alice","input":["one","two"],"dimensions":2}`
	request("", EmbeddingsAPI, batch, 401)
	request("bob", EmbeddingsAPI, batch, 404)
	request("bob", "models/docs", "", 404)
	if strings.Contains(request("bob", "models", "", 200), `"docs"`) || !strings.Contains(request("alice", "models/docs", "", 200), `"dimensions":2`) {
		t.Error("incorrect model visibility")
	}

	request("alice", EmbeddingsAPI, `{"model":"docs","input":"test","dimensions":1}`, 400)
	request("alice", EmbeddingsAPI, `{"model":"docs","input":"test","encoding_format":"hex"}`, 400)
	request("alice", EmbeddingsAPI, `{"model":"docs","input":"test","stream":true}`, 400)
	request("alice", ResponsesAPI, `{"model":"docs","input":"test"}`, 400)
	result := request("alice", EmbeddingsAPI, batch, 200)
	if !strings.Contains(result, `"model":"docs"`) || !strings.Contains(result, `"index":0,"embedding":[1,2]`) || strings.Contains(result, "private") || calls.Load() != 2 {
		t.Fatalf("invalid response: %s", result)
	}

	status := handler.Status()
	if status.ProviderAccounts["primary"].QuotaUntil.IsZero() || status.Costs == nil || status.Costs.Accounts["backup"].Tokens != 3 {
		t.Error("missing quota or billing")
	}

	public := request("bob", "status", "", 200)
	if strings.Contains(public, "embeddings/docs") || strings.Contains(public, `"backup"`) {
		t.Error("embedding group or provider exposed by public status")
	}
}

func TestEmbeddingProviderFailures(t *testing.T) {
	for _, mode := range []string{"rate", "redirect", "dimensions", "oversized"} {
		t.Run(mode, func(t *testing.T) {
			var calls atomic.Int32
			server := httptest.NewServer(http.HandlerFunc(func(out http.ResponseWriter, req *http.Request) {
				calls.Add(1)
				switch mode {
				case "rate":
					out.WriteHeader(http.StatusTooManyRequests)
					io.WriteString(out, `{"error":{"code":"rate_limit_exceeded","message":"private"}}`)
				case "redirect":
					http.Redirect(out, req, "/other", http.StatusTemporaryRedirect)
				case "dimensions":
					io.WriteString(out, `{"data":[{"index":0,"embedding":[1]}],"usage":{"prompt_tokens":1,"total_tokens":1}}`)
				case "oversized":
					io.WriteString(out, strings.Repeat(" ", 4096)+`{"data":[{"index":0,"embedding":[1,2]}],"usage":{"prompt_tokens":1,"total_tokens":1}}`)
				}
			}))
			defer server.Close()
			config := embeddingConfig()
			config.Runtime.ReplyBytes = 4096
			for index := range config.Models {
				config.Models[index].BaseURL = server.URL + "/v1"
			}

			handler, err := New(config)
			if err != nil {
				t.Fatal(err)
			}

			defer handler.Close()
			out := httptest.NewRecorder()
			handler.ServeHTTP(out, httptest.NewRequest(http.MethodPost, "/v1/embeddings", strings.NewReader(`{"model":"docs","input":"one"}`)))
			if out.Code != http.StatusBadGateway || calls.Load() != 1 || strings.Contains(out.Body.String(), "private") || !handler.router.workers.models["primary"].quotaUntil.IsZero() {
				t.Fatalf("invalid provider response handling: %d, calls=%d", out.Code, calls.Load())
			}
		})
	}
}

func TestEmbeddingSDK(t *testing.T) {
	dir := os.Getenv("LLMGW_OPENAI_SDK_DIR")
	if dir == "" {
		t.Skip("set LLMGW_OPENAI_SDK_DIR to a directory with openai installed")
	}

	upstream := httptest.NewServer(http.HandlerFunc(func(out http.ResponseWriter, req *http.Request) {
		if req.URL.Path != "/v1/embeddings" || req.Header.Get("Authorization") != "" {
			t.Error("unexpected provider request")
		}

		io.WriteString(out, `{"data":[{"index":1,"embedding":[-3,4]},{"index":0,"embedding":[1,2]}],"usage":{"prompt_tokens":3,"total_tokens":3}}`)
	}))
	defer upstream.Close()
	config := embeddingConfig()
	for index := range config.Models {
		config.Models[index].BaseURL = upstream.URL + "/v1"
	}

	handler, err := New(config)
	if err != nil {
		t.Fatal(err)
	}

	defer handler.Close()
	listener := httptest.NewServer(handler)
	defer listener.Close()
	const script = `
const assert = require('node:assert/strict');
const { OpenAI } = require('openai');
const client = new OpenAI({baseURL: process.argv[1], apiKey:'fixture', maxRetries:0});
(async () => {
  assert.equal((await client.models.retrieve('docs')).dimensions, 2);
  const request = {model:'docs', input:['first', 'second']};
  const result = await client.embeddings.create(request);
  assert.equal(result.model, 'docs');
  assert.equal(result.usage.total_tokens, 3);
  assert.deepEqual(result.data.map(item => Array.from(item.embedding)), [[1,2],[-3,4]]);
  const floats = await client.embeddings.create({...request, encoding_format:'float', dimensions:2});
  assert.deepEqual(floats.data[1].embedding, [-3,4]);
  await assert.rejects(client.embeddings.create({...request, dimensions:3}), error => error.status === 400);
})().catch(error => { console.error(error.name, error.status, error.message); process.exitCode = 1; });`
	ctx, cancel := context.WithTimeout(t.Context(), 20*time.Second)
	defer cancel()
	command := exec.CommandContext(ctx, "node", "-e", script, listener.URL+"/v1")
	command.Dir = dir
	command.Env = []string{"SystemRoot=" + os.Getenv("SystemRoot")}
	if output, err := command.CombinedOutput(); err != nil {
		t.Fatalf("OpenAI SDK check failed: %v\n%s", err, output)
	}
}

func TestEmbeddingWire(t *testing.T) {
	space := EmbeddingSpace{Dimensions: 2, MaxBatch: 2}
	for raw, count := range map[string]int{
		`"a"`: 1, `["one","two"]`: 2, `[1,2,3]`: 1, `[[0],[2,3]]`: 2,
		`""`: 0, `null`: 0, `[]`: 0, `["a",""]`: 0, `["a",1]`: 0, `[[1],[]]`: 0,
		`[0,null]`: 0, `[[null]]`: 0, `[-1]`: 0, `[1.5]`: 0, `["a","b","c"]`: 0,
	} {
		request := embeddingRequest{Input: json.RawMessage(raw), Encoding: "float"}
		err := request.validate(space)
		if (err == nil) != (count > 0) || err == nil && request.count != count {
			t.Errorf("input %s: count=%d err=%v", raw, request.count, err)
		}
	}

	request := embeddingRequest{Model: "docs", count: 2, Encoding: "base64"}
	const fixture = `{"data":[{"index":1,"embedding":[3,4]},{"index":0,"embedding":[1,2]}],"usage":{"prompt_tokens":3,"total_tokens":3}}`
	reply, err := request.decode([]byte(fixture), space.Dimensions)
	if err != nil || string(planJSON(reply.Data[0].Embedding)) != `"AACAPwAAAEA="` || reply.Data[1].Index != 1 {
		t.Fatalf("base64 little-endian vector or order: %v", err)
	}

	for _, change := range [][2]string{
		{`"index":1`, `"index":0`}, {`"index":1`, `"index":2`}, {`"index":0,`, ``}, {`[1,2]`, `[1]`},
		{`[1,2]`, `[1,null]`}, {`[1,2]`, `[1,1e99]`}, {`"total_tokens":3`, `"total_tokens":4`},
	} {
		if _, err := request.decode([]byte(strings.Replace(fixture, change[0], change[1], 1)), space.Dimensions); err == nil {
			t.Errorf("invalid response accepted: %v", change)
		}
	}
}

func TestEmbeddingReservations(t *testing.T) {
	config := embeddingConfig()
	config.EmbeddingSpaces["copy"] = config.EmbeddingSpaces["docs"]
	workers := newPool(config)
	acquire := func(alias, want string) func() {
		worker, release, err := workers.acquireEmbedding(t.Context(), workers.embeddings[alias], requirements{})
		if err != nil || worker.Name != want {
			t.Fatalf("%s: got %s, want %s: %v", alias, worker.Name, want, err)
		}

		return release
	}

	primary := acquire("docs", "primary")
	acquire("copy", "backup")()
	primary()
	acquire("copy", "primary")()
	workers.coolQuota("primary")
	acquire("docs", "backup")()
	workers.coolQuota("backup")
	if _, _, err := workers.acquireEmbedding(t.Context(), workers.embeddings["copy"], requirements{}); err != errInsufficientQuota {
		t.Fatalf("left replica group after quota: %v", err)
	}

	acquire("archive", "other")()
}

func TestEmbeddingProfile(t *testing.T) {
	config := embeddingConfig()
	for _, extension := range []string{".yaml", ".json", ".explicit.yaml", ".explicit.json"} {
		config.ExplicitDefaults = strings.Contains(extension, "explicit")
		path := filepath.Join(t.TempDir(), "profile"+extension)
		if err := config.Save(path); err != nil {
			t.Fatal(err)
		}

		loaded, err := Load(path)
		if err != nil || !reflect.DeepEqual(loaded.EmbeddingSpaces, config.EmbeddingSpaces) {
			t.Fatalf("embedding profile: %v", err)
		}
	}

	for name, change := range map[string]func(Config){
		"reserved": func(config Config) { config.EmbeddingSpaces[ModelID] = config.EmbeddingSpaces["docs"] },
		"batch": func(config Config) {
			config.EmbeddingSpaces["docs"] = EmbeddingSpace{Dimensions: 2, Replicas: []string{"primary"}}
		},
		"dimensions": func(config Config) {
			config.EmbeddingSpaces["docs"] = EmbeddingSpace{MaxBatch: 2, Replicas: []string{"primary"}}
		},
		"duplicate":  func(config Config) { config.EmbeddingSpaces["docs"].Replicas[1] = "primary" },
		"unknown":    func(config Config) { config.EmbeddingSpaces["docs"].Replicas[0] = "missing" },
		"generation": func(config Config) { config.EmbeddingSpaces["docs"].Replicas[0] = DefaultName },
		"mixed":      func(config Config) { config.Model("primary").APIs = []string{EmbeddingsAPI, ChatAPI} },
		"native":     func(config Config) { config.Model("primary").Protocol = GeminiGenerateContent },
		"planner":    func(config Config) { config.Model("primary").PlanningAPI = ChatAPI },
		"pool":       func(config Config) { config.Pool(string(Simple)).Members = []Member{{Model: "primary"}} },
	} {
		invalid := embeddingConfig()
		change(invalid)
		if invalid.Validate() == nil {
			t.Errorf("accepted invalid %s configuration", name)
		}
	}
}

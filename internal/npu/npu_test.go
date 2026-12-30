package npu

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

func TestMain(tests *testing.M) {
	backend := os.Getenv("LLMGW_TEST_NATIVE_CHILD")
	if backend == "" {
		os.Exit(tests.Run())
	}

	if slices.Contains(os.Args, "--list-devices") {
		if backend == Intel && os.Getenv("GGML_OPENVINO_DEVICE") == "NPU" {
			fmt.Println("GGML_OPENVINO_DEVICE=NPU (selected)")
		}

		return
	}

	arg := func(name string) string {
		if index := slices.Index(os.Args, name); index > 0 && index+1 < len(os.Args) {
			return os.Args[index+1]
		}

		return ""
	}
	if arg("-p") != "" {
		fmt.Print(arg("-p"))
		return
	}

	key := os.Getenv("LLAMA_API_KEY")
	if arg("--host") != loopback || arg("--port") == "" || key == "" || (backend == XDNA2 && arg("--api-key") != key) {
		os.Exit(2)
	}

	server := http.Server{Addr: net.JoinHostPort(loopback, arg("--port")), Handler: http.HandlerFunc(func(out http.ResponseWriter, req *http.Request) {
		if req.Header.Get("Authorization") != "Bearer "+key {
			out.WriteHeader(http.StatusUnauthorized)
			return
		}

		switch req.URL.Path {
		case "/health":
			io.WriteString(out, `{"status":"ok"}`)
		case "/v1/models":
			io.WriteString(out, `{"data":[{"meta":{"n_ctx":512}}]}`)
		case chatPath:
			io.WriteString(out, `{"choices":[]}`)
		default:
			out.WriteHeader(http.StatusNotFound)
		}
	})}
	if server.ListenAndServe() != nil {
		os.Exit(3)
	}
}

func TestNativeProcesses(t *testing.T) {
	self, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}

	dir := t.TempDir()
	for _, name := range []string{"llama-cli.exe", "llama-server.exe", "artlite-cli.exe", "artlite-server.exe"} {
		if err := os.Link(self, filepath.Join(dir, name)); err != nil {
			t.Fatal(err)
		}
	}

	model := filepath.Join(dir, "tiny.gguf")
	if err := os.WriteFile(model, []byte("GGUF"), 0600); err != nil {
		t.Fatal(err)
	}

	for _, backend := range []string{XDNA2, Intel, Snapdragon} {
		t.Run(backend, func(t *testing.T) {
			t.Setenv("LLMGW_TEST_NATIVE_CHILD", backend)
			config := Config{Backend: backend, BinDir: dir}
			ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
			defer cancel()
			var out strings.Builder
			if err := config.Prompt(ctx, model, "hello world", 16, &out, io.Discard); err != nil || out.String() != "hello world" {
				t.Fatalf("prompt: %v", err)
			}

			service, err := config.Start(ctx, model, io.Discard)
			if err != nil {
				t.Fatal(err)
			}

			defer service.Close()
			response, err := service.Chat(ctx, []byte(`{}`))
			if err != nil {
				t.Fatal(err)
			}

			response.Body.Close()
			if response.StatusCode != http.StatusOK || service.meta.Context != 512 {
				t.Fatalf("unexpected backend result: HTTP %d", response.StatusCode)
			}
		})
	}

	t.Setenv("LLMGW_TEST_NATIVE_CHILD", "cpu")
	config := Config{Backend: Intel, BinDir: dir}
	if err := config.Prompt(t.Context(), model, "test", 1, io.Discard, io.Discard); err == nil || !strings.Contains(err.Error(), "not selected") {
		t.Fatal("Intel launcher accepted a CPU-only backend")
	}
}

func TestRecovery(t *testing.T) {
	const failure = `{"error":{"message":"Unexpected empty grammar stack after accepting piece: test"}}`
	const structured = `{"response_format":{"type":"json_schema"}}`
	for _, test := range []struct {
		name, body, failure, scores, replacement string
		restart, replay                          bool
	}{
		{"confirmed", structured, failure, "null", "-1", true, true},
		{"unhealthy replacement", structured, failure, "null", "null", true, false},
		{"healthy", structured, failure, "-1", "", false, false},
		{"missing", structured, failure, "", "", false, false},
		{"ordinary error", structured, `{}`, "null", "", false, false},
		{"no schema", `{}`, failure, "null", "", false, false},
	} {
		t.Run(test.name, func(t *testing.T) {
			var attempts, probes atomic.Int32
			mock := func(scores string) *worker {
				server := httptest.NewServer(http.HandlerFunc(func(out http.ResponseWriter, req *http.Request) {
					body, _ := io.ReadAll(req.Body)
					if string(body) == test.body {
						attempts.Add(1)
						out.WriteHeader(http.StatusInternalServerError)
						io.WriteString(out, test.failure)
						return
					}

					probes.Add(1)
					var payload map[string]json.RawMessage
					if json.Unmarshal(body, &payload) != nil || payload["response_format"] != nil || string(payload["cache_prompt"]) != "false" {
						t.Error("probe must be uncached and schema-free")
					}

					entry := `{"logprob":` + scores + `}`
					if scores == "" {
						entry = `{}`
					}

					io.WriteString(out, `{"choices":[{"logprobs":{"content":[{"top_logprobs":[`+strings.Repeat(entry+",", 4)+entry+`]}]}}]}`)
				}))
				t.Cleanup(server.Close)
				return &worker{url: server.URL, stop: server.Close}
			}
			original := mock(test.scores)
			service := Service{launch: launcher{backend: XDNA1}, current: original, gate: make(chan struct{}, 1), log: io.Discard}
			started := false
			service.start = func(context.Context) (*worker, error) {
				started = true
				return mock(test.replacement), nil
			}
			response, err := service.Chat(t.Context(), []byte(test.body))
			if err != nil {
				t.Fatal(err)
			}

			defer response.Body.Close()
			data, _ := io.ReadAll(response.Body)
			if started != test.restart || (service.current != original) != test.replay || string(data) != test.failure ||
				(attempts.Load() == 2) != test.replay || attempts.Load() > 2 || probes.Load() > 2 {
				t.Fatalf("started=%t attempts=%d probes=%d", started, attempts.Load(), probes.Load())
			}
		})
	}
}

func TestStreamGrammarRecovery(t *testing.T) {
	var probes, replacements atomic.Int32
	mock := func(score string) *worker {
		server := httptest.NewServer(http.HandlerFunc(func(out http.ResponseWriter, req *http.Request) {
			var body struct {
				Logprobs bool
				Top      int `json:"top_logprobs"`
			}
			if json.NewDecoder(req.Body).Decode(&body) != nil || !body.Logprobs || body.Top != scoreCount {
				t.Error("stream recovery must only probe, not replay the classification")
				return
			}

			probes.Add(1)
			entry := `{"logprob":` + score + `}`
			io.WriteString(out, `{"choices":[{"logprobs":{"content":[{"top_logprobs":[`+strings.Repeat(entry+",", scoreCount-1)+entry+`]}]}}]}`)
		}))
		t.Cleanup(server.Close)
		return &worker{url: server.URL, stop: server.Close}
	}
	original := mock("null")
	service := Service{
		launch: launcher{backend: XDNA1}, current: original, log: io.Discard, gate: make(chan struct{}, 1),
		start: func(context.Context) (*worker, error) {
			replacements.Add(1)
			return mock("-1"), nil
		},
	}
	service.launch.config.DisableRecovery = true
	service.RecoverStreamGrammar(t.Context())
	service.launch.config.DisableRecovery = false
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	service.RecoverStreamGrammar(ctx)
	if probes.Load() != 0 || replacements.Load() != 0 {
		t.Fatal("disabled or canceled stream recovery contacted the native worker")
	}

	service.RecoverStreamGrammar(t.Context())
	service.RecoverStreamGrammar(t.Context())
	if service.current == original || probes.Load() != 2 || replacements.Load() != 1 || len(service.gate) != 0 {
		t.Fatalf("stream recovery: probes=%d replacements=%d",
			probes.Load(),
			replacements.Load())
	}
}

func TestRecoveryLifecycle(t *testing.T) {
	const request = `{"response_format":{"type":"json_object"}}`
	const failure = `{"error":{"message":"Unexpected empty grammar stack after accepting piece: test"}}`
	var probes, calls atomic.Int32
	mock := func(score string) *worker {
		server := httptest.NewServer(http.HandlerFunc(func(out http.ResponseWriter, req *http.Request) {
			body, _ := io.ReadAll(req.Body)
			if string(body) != request {
				probes.Add(1)
				entry := `{"logprob":` + score + `}`
				io.WriteString(out, `{"choices":[{"logprobs":{"content":[{"top_logprobs":[`+strings.Repeat(entry+",", 4)+entry+`]}]}}]}`)
				return
			}

			if calls.Add(1) == 2 {
				io.WriteString(out, `{"choices":[]}`)
				return
			}

			out.WriteHeader(http.StatusInternalServerError)
			io.WriteString(out, failure)
		}))
		t.Cleanup(server.Close)
		child := &worker{url: server.URL, done: make(chan struct{})}
		child.stop = func() {
			server.Close()
			close(child.done)
		}
		return child
	}

	original := mock("null")
	service := Service{
		launch: launcher{backend: XDNA1}, current: original, log: io.Discard,
		gate: make(chan struct{}, 1), done: make(chan struct{}),
		start: func(context.Context) (*worker, error) { return mock("-1"), nil },
	}
	service.cancel = func() { service.current.stop() }
	go service.monitor(original)
	defer service.Close()
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	earliestRetry := time.Now().Add(time.Minute)
	for _, status := range []int{http.StatusOK, http.StatusInternalServerError} {
		response, err := service.Chat(ctx, []byte(request))
		if err != nil {
			t.Fatal(err)
		}

		response.Body.Close()
		if response.StatusCode != status || probes.Load() != 2 {
			t.Fatalf("HTTP %d with %d probes", response.StatusCode, probes.Load())
		}
	}

	if service.recoverAfter.Before(earliestRetry) {
		t.Fatal("replacement cooldown shorter than one minute")
	}

	select {
	case <-original.done:
	default:
		t.Fatal("superseded worker is still running")
	}

	select {
	case <-service.Done():
		t.Fatal("replacement ended the service")
	default:
	}

	service.gate <- struct{}{}
	cancel()
	_, err := service.Chat(ctx, []byte(request))
	<-service.gate
	if !errors.Is(err, context.Canceled) || calls.Load() != 3 {
		t.Fatalf("canceled request: %v, calls: %d", err, calls.Load())
	}
}

func TestHardware(t *testing.T) {
	dir := os.Getenv("LLMGW_TEST_XDNA1_BIN")
	if dir == "" {
		t.Skip("set LLMGW_TEST_XDNA1_BIN to run on a local Phoenix device")
	}

	config := Config{Backend: XDNA1, BinDir: dir}
	ctx, cancel := context.WithTimeout(t.Context(), time.Minute)
	defer cancel()
	service, err := config.Start(ctx, "qwen2.5:0.5b", io.Discard)
	if err != nil {
		t.Fatal(err)
	}

	defer service.Close()
	if service.meta.Context != 2048 || service.current.scores(ctx, service.Name()) != validScores {
		t.Fatal("unexpected XDNA1 context or score check failure")
	}
}

func TestLaunchers(t *testing.T) {
	dir := t.TempDir()
	model := filepath.Join(dir, "test model.gguf")
	for _, path := range []string{model, filepath.Join(dir, "ggml-phoenix.dll")} {
		if err := os.WriteFile(path, []byte("GGUF"), 0600); err != nil {
			t.Fatal(err)
		}
	}

	t.Setenv("PHOENIX_XDNA_PLACEMENT", "all")
	custom, err := newLauncher(Config{Backend: Intel, BinDir: dir, ContextTokens: 4096, Parallel: 3, Warmup: true}, model, true)
	if err != nil || !slices.Equal(custom.args, []string{"-c", "4096", "-m", model, "-np", "3"}) {
		t.Fatalf("unexpected custom launcher %v: %v", custom.args, err)
	}

	for _, test := range []struct{ backend, binary, flags, env string }{
		{XDNA1, "llama", "--no-warmup --device XDNA1 -ngl 0 --op-offload --fit off -c 2048 --no-repack", "PHOENIX_XDNA_PLACEMENT=all"},
		{XDNA2, "artlite", "", ""},
		{Intel, "llama", "--no-warmup -c 512", "GGML_OPENVINO_DEVICE=NPU"},
		{Snapdragon, "llama", "--no-warmup --device HTP0 -ngl all -c 2048", ""},
	} {
		for _, server := range []bool{false, true} {
			launch, err := newLauncher(Config{Backend: test.backend, BinDir: dir}, model, server)
			if err != nil {
				t.Fatal(err)
			}

			tool := "-cli.exe"
			args := append(strings.Fields(test.flags), "-m", model)
			if server {
				tool = "-server.exe"
				if test.backend != XDNA2 {
					args = append(args, "-np", "1")
				}
			}

			if !slices.Equal(launch.args, args) || launch.name != "test model:latest" || launch.executable != filepath.Join(dir, test.binary+tool) ||
				test.env != "" && !slices.Contains(launch.env, test.env) {
				t.Fatalf("unexpected %s command: %+v", test.backend, launch)
			}
		}
	}
}

func TestResolveModel(t *testing.T) {
	root := t.TempDir()
	t.Setenv("OLLAMA_MODELS", root)
	digest := strings.Repeat("a", 64)
	manifest := filepath.Join(root, "manifests", "registry.ollama.ai", "library", "qwen2.5", "0.5b")
	blob := filepath.Join(root, "blobs", "sha256-"+digest)
	write := func(path, data string) {
		t.Helper()
		if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
			t.Fatal(err)
		}

		if err := os.WriteFile(path, []byte(data), 0600); err != nil {
			t.Fatal(err)
		}
	}

	write(manifest, `{"layers":[{"mediaType":"other"},{"mediaType":"application/vnd.ollama.image.model","digest":"sha256:`+digest+`"}]}`)
	write(blob, "GGUFtest")
	for _, name := range []string{"qwen2.5:0.5b", blob} {
		if got, err := resolveModel(name); err != nil || got != blob {
			t.Fatalf("model path %q: %v", got, err)
		}
	}

	write(blob, "json")
	if _, err := resolveModel("qwen2.5:0.5b"); err == nil {
		t.Fatal("accepted a non-GGUF layer")
	}

	write(manifest, `{"layers":[{"mediaType":"application/vnd.ollama.image.model","digest":"../other"}]}`)
	if _, err := resolveModel("qwen2.5:0.5b"); err == nil {
		t.Fatal("accepted an invalid digest")
	}
}

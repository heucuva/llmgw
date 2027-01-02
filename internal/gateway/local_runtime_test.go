package gateway

import (
	"context"
	"crypto/sha256"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestLocalRuntimeLifecycle(t *testing.T) {
	dir, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}

	store := filepath.Join(dir, "models")
	if err := os.Mkdir(store, 0700); err != nil {
		t.Fatal(err)
	}
	binary := filepath.Join(dir, "fixture.exe")
	cmd := exec.CommandContext(t.Context(), "go", "build", "-o", binary, filepath.Join("testdata", "runtime_fixture.go"))
	cmd.Env = append(os.Environ(), "GOPROXY=off")
	if output, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("build fixture: %v %s", err, output)
	}

	t.Setenv("LLMGW_TEST_PARENT", "must-not-inherit")
	artifact := filepath.Join(dir, "test.gguf")
	if err := os.WriteFile(artifact, []byte("GGUF-test-model"), 0600); err != nil {
		t.Fatal(err)
	}

	digest := func(path string) string {
		data, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}

		return fmt.Sprintf("%x", sha256.Sum256(data))
	}
	listen := func() net.Listener {
		listener, err := net.Listen("tcp4", "127.0.0.1:0")
		if err != nil {
			t.Fatal(err)
		}

		t.Cleanup(func() { listener.Close() })
		return listener
	}
	first, second := listen(), listen()
	classifier := httptest.NewServer(http.HandlerFunc(func(out http.ResponseWriter, req *http.Request) {
		io.WriteString(out, `{"choices":[{"message":{"content":"{\"workload\":\"simple\"}"}}]}`)
	}))
	defer classifier.Close()
	config := workloadOnlyConfig()
	config.Model("classifier").BaseURL = classifier.URL
	model := config.Model(DefaultName)
	model.BaseURL, model.Model = "http://"+first.Addr().String()+"/v1", "local"
	model.APIs = []string{ChatAPI}
	secondModel := *model
	secondModel.Name, secondModel.Model, secondModel.Protocol = "native", "fixture:1", OllamaChat
	secondModel.BaseURL, secondModel.DisableChatTools = "http://"+second.Addr().String(), true
	config.Models = append(config.Models, secondModel)
	group := config.Pool("simple")
	group.Members = append(group.Members, Member{Model: "native"})
	config.LocalRuntimes = &LocalRuntimePolicy{Budget: 128, Servers: map[string]LocalServer{
		DefaultName: {Kind: "llama-server", Executable: binary, SHA256: digest(binary), Memory: 96, GGUF: artifact, GGUFSHA256: digest(artifact)},
		"native":    {Kind: "ollama", Executable: binary, SHA256: digest(binary), Memory: 100, Directory: store, Manifest: strings.Repeat("a", 64), AllowPull: true},
	}}
	path := filepath.Join(dir, "profile.yaml")
	if err := config.Save(path); err != nil {
		t.Fatal(err)
	}

	cfg, err := Load(path)
	if err != nil || cfg.LocalRuntimes == nil {
		t.Fatal("runtime profile lost", err)
	}

	h, err := New(cfg)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { h.Close() })
	action := func(name, op string, success bool) LocalRuntimeStatus {
		t.Helper()
		ctx, cancel := context.WithTimeout(t.Context(), 6*time.Second)
		defer cancel()
		result, err := h.ControlRuntime(ctx, name, op)
		if success != (err == nil) {
			t.Fatalf("%s %s: %v %+v", name, op, err, result)
		}

		return result
	}
	action(DefaultName, "start", false)
	first.Close()
	second.Close()
	if status := action(DefaultName, "start", true); !status.Loaded || status.Headroom != 32 || status.GGUFBytes != 15 {
		t.Fatal(status)
	}
	if status := action("native", "status", true); status.Fits {
		t.Fatal("oversubscription allowed")
	}
	action("native", "start", false)
	action(DefaultName, "stop", true)
	if err := os.WriteFile(artifact, []byte("GGUF-changed"), 0600); err != nil {
		t.Fatal(err)
	}
	action(DefaultName, "start", false)
	action("native", "start", true)
	action("native", "load", false)
	server := h.runtimes.servers["native"]
	server.AllowPull = false
	action("native", "pull", false)
	server.AllowPull = true
	server.Manifest = strings.Repeat("b", 64)
	action("native", "pull", false)
	action("native", "load", false)
	server.Manifest = strings.Repeat("a", 64)
	if result := action("native", "pull", true); !result.Verified || result.Loaded {
		t.Fatal(result)
	}
	action("native", "load", true)
	out := httptest.NewRecorder()
	h.ServeHTTP(out, httptest.NewRequest("POST", "/v1/"+ChatAPI, strings.NewReader(`{"messages":[{"role":"user","content":"test"}]}`)))
	if out.Code != 200 || !strings.Contains(out.Body.String(), "fixture-answer") {
		t.Fatalf("owned model: %d %s", out.Code, out.Body.String())
	}
	if action("native", "unload", true).Loaded {
		t.Fatal("model still loaded")
	}
	action("native", "stop", true)
	action("native", "start", true)
	h.runtimes.close()
	if h.runtimes.servers["native"].running() {
		t.Fatal("orphaned server")
	}
}

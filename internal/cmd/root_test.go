package cmd

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/heucuva/llmgw/internal/adminauth"
	"github.com/heucuva/llmgw/internal/apikey"
	"github.com/heucuva/llmgw/internal/codec"
	"github.com/heucuva/llmgw/internal/console"
	"github.com/heucuva/llmgw/internal/documents"
	"github.com/heucuva/llmgw/internal/gateway"
	"github.com/heucuva/llmgw/internal/npu"
	"github.com/heucuva/llmgw/internal/units"
)

func TestKeyDurationUnits(t *testing.T) {
	if duration, err := apikey.ParseLifetime("2 DAYS 1 hour"); err != nil || duration != 49*time.Hour {
		t.Fatalf("key duration: %v, %v", duration, err)
	}

	for _, invalid := range []string{"never", "0 days", "1.5d", "999 ms", "1 month"} {
		if _, err := apikey.ParseLifetime(invalid); err == nil {
			t.Errorf("accepted invalid key duration %q", invalid)
		}
	}
}

func TestWorkflowCommands(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "profile.json")
	config := gateway.DefaultConfig()
	config.Runtime.WorkflowDirectory, config.Runtime.WorkflowOutput = dir, "json"
	if err := config.Save(path); err != nil {
		t.Fatal(err)
	}

	invoke := func(args ...string) (string, error) {
		root := newRoot()
		var result strings.Builder
		root.SetOut(&result)
		root.SetArgs(append([]string{"-c", path}, args...))
		err := root.ExecuteContext(t.Context())
		return result.String(), err
	}
	if _, err := invoke("init", "--project"); err != nil {
		t.Fatal(err)
	}

	if _, err := invoke("validate", "ask"); err == nil {
		t.Fatal("trusted project by default")
	}

	text, err := invoke("run", "ask", "question=hello", "--dry-run", "--allow-project-workflows")
	if err != nil || !json.Valid([]byte(text)) || !strings.Contains(text, `"prompt":"hello"`) {
		t.Fatalf("dry run: %s %v", text, err)
	}

	if text, err := invoke("workflows", "--output", "quiet"); err != nil || text != "" {
		t.Fatalf("explicit workflow output did not override the profile: %q, %v", text, err)
	}

	if text, err := invoke("workflows"); err != nil || !strings.Contains(text, `"agent"`) || !strings.Contains(text, `"repository-review"`) {
		t.Fatal("missing inference or local workflow", text, err)
	}
	definition := filepath.Join(dir, "summary.yaml")
	if err := os.WriteFile(definition, []byte("steps: [{name: answer, type: direct}]\n"), 0600); err != nil {
		t.Fatal(err)
	}
	if _, err := invoke("workflows", "delete", "agent"); err == nil {
		t.Fatal("deleted workflow without confirmation")
	}
	for _, args := range [][]string{
		{"create", "summary", definition}, {"edit", "agent", definition}, {"disable", "agent"},
		{"enable", "agent"}, {"delete", "agent", "--yes"}, {"restore", "agent", "--yes"}, {"delete", "summary", "--yes"},
	} {
		if _, err := invoke(append([]string{"workflows"}, args...)...); err != nil {
			t.Fatal(args, err)
		}
	}
	if text, err := invoke("workflows", "show", "agent"); err != nil || !hasAgentStages(text) {
		t.Fatal("expected restored agent pipeline", err)
	}

	if _, err := invoke("runs", "list"); err == nil {
		t.Fatal("expected keyless history error")
	}
}

func hasAgentStages(text string) bool {
	data, err := codec.YAMLToJSON([]byte(text))
	var output struct {
		gateway.WorkflowDefinition
		Definition *gateway.WorkflowDefinition `json:"definition"`
	}
	if err != nil || json.Unmarshal(data, &output) != nil {
		return false
	}

	if output.Definition != nil {
		output.WorkflowDefinition = *output.Definition
	}

	return slices.EqualFunc(output.Steps, []string{"plan", "build", "execute", "synthesize"}, func(step gateway.WorkflowStep, kind string) bool {
		return step.Type == kind
	})
}

func TestLiveWorkflowCommands(t *testing.T) {
	t.Run("keyless", func(t *testing.T) { testLiveWorkflowCommands(t, false) })
	t.Run("keyed", func(t *testing.T) { testLiveWorkflowCommands(t, true) })
}

func testLiveWorkflowCommands(t *testing.T, keyed bool) {
	model := httptest.NewServer(http.HandlerFunc(func(out http.ResponseWriter, req *http.Request) {
		io.WriteString(out, `{"choices":[{"message":{"role":"assistant","content":"from mock"},"finish_reason":"stop"}]}`)
	}))
	defer model.Close()
	path := filepath.Join(t.TempDir(), "profile.yaml")
	config := gateway.DefaultConfig()
	config.Model(gateway.DefaultName).BaseURL = model.URL
	if err := json.Unmarshal([]byte(`{"answer":{
		"inputs":{"tier":{"type":"select","label":"Tier","default":"simple","options":[
			{"value":"simple","label":"Low"},{"value":"high","label":"High","pool":"complex"}]}},
		"steps":[{"name":"answer","type":"direct","pool_from":"tier"}]}}`), &config.Workflows); err != nil {
		t.Fatal(err)
	}
	var store *apikey.Store
	const listenerEnv = "LLMGW_TEST_WORKFLOW_LISTENER"
	if keyed {
		config.APIKeys = &apikey.Config{Vault: path + ".vault", UnlockFile: path + ".unlock"}
		if err := config.APIKeys.Init(nil); err != nil {
			t.Fatal(err)
		}

		var err error
		store, err = config.APIKeys.Open(nil)
		if err != nil {
			t.Fatal(err)
		}

		token, err := store.IssueFor("owner", "editor", time.Hour, false)
		if err != nil {
			t.Fatal(err)
		}
		t.Setenv(listenerEnv, string(token))
	}

	if err := config.Save(path); err != nil {
		t.Fatal(err)
	}

	config, err := gateway.Load(path)
	if err != nil {
		t.Fatal(err)
	}

	handler, err := gateway.NewWithOptions(config, gateway.Options{Keys: store})
	if err != nil {
		t.Fatal(err)
	}
	defer handler.Close()
	server := httptest.NewUnstartedServer(nil)
	host := server.Listener.Addr().String()
	_, port, err := net.SplitHostPort(host)
	if err != nil {
		t.Fatal(err)
	}

	web, key := console.New(host, path, handler, store, config.APIKeys, time.ParseDuration)
	server.Config.Handler = web
	server.Start()
	defer server.Close()
	const variable = "LLMGW_TEST_SESSION"
	invoke := func(args ...string) (string, error) {
		root := newRoot()
		var result strings.Builder
		root.SetIn(strings.NewReader(""))
		root.SetOut(&result)
		root.SetArgs(append([]string{"-c", path, "workflows", "--live", "--web-port", port, "--console-key-env", variable}, args...))
		err := root.ExecuteContext(t.Context())
		return result.String(), err
	}
	t.Setenv(variable, "not-an-admin")
	if _, err := invoke(); err == nil || !strings.Contains(err.Error(), "401") {
		t.Fatal("expected console authentication", err)
	}

	t.Setenv(variable, key)
	if !chatManagementCommand("workflows") || chatManagementCommand("run") {
		t.Fatal("incorrect interactive workflow commands")
	}

	if text, err := invoke("show", "agent", "--definition"); err != nil || !hasAgentStages(text) || strings.Contains(text, "permissions") {
		t.Fatal("expected editable definition", err)
	}

	args := []string{"run", "answer", "a", "question"}
	if keyed {
		if _, err := invoke(args...); err == nil || !strings.Contains(err.Error(), "api-key-env") {
			t.Fatal("missing listener key accepted", err)
		}
		if text, err := invoke(append(args, "--api-key-name", "owner/editor")...); err != nil || !strings.Contains(text, "from mock") {
			t.Fatal("named run failed", err)
		}

		args = append(args, "--api-key-env", listenerEnv)
	}

	if text, err := invoke(args...); err != nil || !strings.Contains(text, "from mock") {
		t.Fatal("live run failed", text, err)
	}

	if text, err := invoke(append(args, "--input", "tier=high", "--output", "json")...); err != nil || !strings.Contains(text, `"tier":"high"`) {
		t.Fatal("workflow selection was not recorded", text, err)
	}

	if _, err := invoke(append(args, "--input", "tier=planner")...); err == nil {
		t.Fatal("undeclared workflow choice accepted")
	}

	if text, err := invoke("history"); err != nil || !strings.Contains(text, "persistent") {
		t.Fatal("missing history response", err)
	}

	if _, err := invoke("disable", "agent"); err != nil {
		t.Fatal(err)
	}

	if text, err := invoke("list"); err != nil || !strings.Contains(text, "disabled") {
		t.Fatal("missing disabled workflow", err)
	}
}

func TestKeyCommands(t *testing.T) {
	dir := t.TempDir()
	config := gateway.DefaultConfig()
	config.APIKeys = &apikey.Config{Vault: filepath.Join(dir, "keys"), UnlockFile: filepath.Join(dir, "secret"), DefaultDuration: "11d"}
	config.ExplicitDefaults = true
	path := filepath.Join(dir, "profile.yaml")
	if err := config.Save(path); err != nil {
		t.Fatal(err)
	}

	run := func(args ...string) string {
		t.Helper()
		root := newRoot()
		var result strings.Builder
		root.SetOut(&result)
		root.SetArgs(append([]string{"--config", path, "keys"}, args...))
		if err := root.ExecuteContext(t.Context()); err != nil {
			t.Fatal(err)
		}

		return strings.TrimSpace(result.String())
	}
	run("init")
	if version := run("version"); !strings.Contains(version, "Vault v2 (current)") {
		t.Fatalf("wrong initialized version: %s", version)
	}

	if result := run("upgrade"); !strings.Contains(result, "no changes") {
		t.Fatalf("unexpected upgrade result: %s", result)
	}

	if _, err := apikey.ParseLifetime("never"); err == nil {
		t.Fatal("never should not be accepted as a duration")
	}

	first := run("create", "alice", "--duration", "90d")
	run("create", "bob", "--duration", "forever")
	run("rekey", "file")
	listing := run("list")
	columns := strings.Join(strings.Fields(listing), " ")
	if !strings.HasPrefix(first, "llmgw_") || strings.Contains(listing, "llmgw_") || !strings.Contains(listing, "90d") || !strings.Contains(columns, "forever never active") {
		t.Fatal("unexpected list output")
	}

	if run("rotate", "alice") == first || run("list") != listing {
		t.Fatal("rotation should change only the token")
	}

	run("delete", "alice")
	if strings.Contains(run("list"), "alice") {
		t.Fatal("deleted name is still listed")
	}

	run("assign", "bob", "--user", "bob", "--name", "vscode")
	client := run("create", "vscode", "--user", "alice", "--duration", "7d")
	run("create", "laptop", "--user", "alice")
	owned := run("list", "--user", "alice")
	if !strings.Contains(owned, "USERNAME") || strings.Count(owned, "alice") != 2 || strings.Contains(owned, "bob") ||
		!strings.Contains(owned, "7d") || !strings.Contains(owned, "11d") || !strings.Contains(owned, "laptop") || strings.Contains(owned, client) {
		t.Fatal("incorrect filtered admin key list")
	}

	if run("rotate", "vscode", "--user", "alice") == client || run("list", "--user", "alice") != owned {
		t.Fatal("namespaced CLI rotation changed metadata or retained the token")
	}

	run("delete", "vscode", "--user", "alice")
	if strings.Contains(run("list", "--user", "alice"), "vscode") || !strings.Contains(run("list", "--user", "bob"), "vscode") {
		t.Fatal("namespaced deletion affected the wrong user")
	}
}

func TestPreviousVaultCLI(t *testing.T) {
	previous := os.Getenv("LLMGW_TEST_V1_EXE")
	if previous == "" {
		t.Skip("set LLMGW_TEST_V1_EXE to a gateway using vault v1")
	}

	dir := t.TempDir()
	config := gateway.DefaultConfig()
	config.APIKeys = &apikey.Config{Vault: filepath.Join(dir, "keys"), UnlockFile: filepath.Join(dir, "unlock")}
	path := filepath.Join(dir, "profile.yaml")
	if err := config.Save(path); err != nil {
		t.Fatal(err)
	}

	old := func(args ...string) *exec.Cmd {
		return exec.CommandContext(t.Context(), previous, append([]string{"-c", path, "keys"}, args...)...)
	}
	if err := old("init").Run(); err != nil {
		t.Fatal(err)
	}

	if version, err := config.APIKeys.Version(); err != nil || version != 1 {
		t.Fatal("expected a v1 executable")
	}

	token, err := old("create", "example", "--duration", "never").Output()
	if err != nil {
		t.Fatal(err)
	}

	defer clear(token)
	root := newRoot()
	root.SetArgs([]string{"-c", path, "keys", "upgrade"})
	root.SetOut(io.Discard)
	if err := root.ExecuteContext(t.Context()); err != nil {
		t.Fatal(err)
	}

	if err := old("delete", "example").Run(); err == nil {
		t.Fatal("previous gateway deleted a v2 key")
	}

	store, err := config.APIKeys.Open(nil)
	if err != nil {
		t.Fatal(err)
	}

	if entry, err := store.Authenticate(strings.TrimSpace(string(token))); err != nil || entry.Name != "example" {
		t.Fatal("original token did not survive the upgrade")
	}
}

func TestOllamaNoPrune(t *testing.T) {
	t.Setenv("OLLAMA_NOPRUNE", "0")
	cmd := ollamaCommand(t.Context(), gateway.Runtime{}, "serve")
	if !slices.Contains(cmd.Environ(), "OLLAMA_NOPRUNE=1") {
		t.Fatal("Ollama child must override inherited OLLAMA_NOPRUNE=0")
	}

	if os.Getenv("OLLAMA_NOPRUNE") != "0" {
		t.Fatal("Ollama command changed the parent environment")
	}
}

func TestOllamaProbeCancellation(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	server := httptest.NewServer(http.HandlerFunc(func(_ http.ResponseWriter, req *http.Request) {
		cancel()
		<-req.Context().Done()
	}))
	defer server.Close()

	config := gateway.DefaultConfig()
	config.Runtime.OllamaPort = uint16(server.Listener.Addr().(*net.TCPAddr).Port)
	config.Models[0].BaseURL = server.URL + "/v1"
	application := app{reuseOllamaOnly: true}
	if _, err := application.startOllama(ctx, config); !errors.Is(err, context.Canceled) {
		t.Fatalf("expected cancellation during readiness probe, got %v", err)
	}
}

func TestServeLifecycle(t *testing.T) {
	t.Run("--web", func(t *testing.T) {
		testServeLifecycle(t, "--web", t.TempDir(), true)
	})
	t.Run("--console-only", func(t *testing.T) {
		testServeLifecycle(t, "--console-only", "", false)
	})
	t.Run("override", func(t *testing.T) {
		testServeLifecycle(t, "--console-only", filepath.Join(t.TempDir(), "missing"), true, "--workflow-dir", t.TempDir())
	})
	t.Run("disable", func(t *testing.T) {
		testServeLifecycle(t, "--console-only", t.TempDir(), false, "--workflow-dir=")
	})
}

func testServeLifecycle(t *testing.T, mode, directory string, workflows bool, flags ...string) {
	dir := t.TempDir()
	config := gateway.DefaultConfig()
	config.Runtime.WorkflowDirectory = dir
	if directory != "" {
		config.Admin = &adminauth.Config{Mode: adminauth.Ephemeral, WorkflowDirectory: directory}
	}

	listener, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}

	config.Listen = listener.Addr().String()
	listener.Close()
	for index := range config.Models {
		config.Models[index].BaseURL = "http://127.0.0.1:1/v1"
	}

	config.APIKeys = &apikey.Config{Vault: filepath.Join(dir, "keys"), UnlockFile: filepath.Join(dir, "unlock")}
	if err := config.APIKeys.Init(nil); err != nil {
		t.Fatal(err)
	}

	config.PlannerCache = config.PlannerCache.WithDefaults()
	config.PlannerCache.Persistent, config.PlannerCache.Directory = new(true), dir
	config.Pools = append(config.Pools, gateway.PoolConfig{Name: "planner", Members: []gateway.Member{{Model: gateway.DefaultName}}})
	path := filepath.Join(dir, "profile.yaml")
	if err := config.Save(path); err != nil {
		t.Fatal(err)
	}

	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	root := newRoot()
	reader, writer := io.Pipe()
	defer reader.Close()
	root.SetIn(strings.NewReader(""))
	root.SetErr(writer)
	args := []string{"--config", path, "serve", mode, "--web-port", "0"}
	root.SetArgs(append(args, flags...))
	done := make(chan error, 1)
	go func() {
		done <- root.ExecuteContext(ctx)
		writer.Close()
	}()

	lines := bufio.NewScanner(reader)
	var host, key string
	sequence := []string{"restart", "stop", "start", "exit"}
	if mode == "--console-only" {
		sequence = append([]string{"start"}, sequence...)
	}

	var actions int
	for lines.Scan() {
		line := lines.Text()
		switch {
		case strings.HasPrefix(line, "Console: "):
			host = strings.TrimPrefix(line, "Console: ")
		case strings.HasPrefix(line, "Temporary console key: "):
			if key != "" {
				t.Fatal("console unexpectedly restarted")
			}

			key = strings.TrimPrefix(line, "Temporary console key: ")
		case strings.HasPrefix(line, "Gateway unavailable:"):
			t.Fatal(line)
		case strings.HasPrefix(line, "Serving "), strings.HasPrefix(line, "Gateway stopped."):
			if key == "" || host == "" || actions >= len(sequence) {
				t.Fatal("unexpected console lifecycle")
			}

			action := sequence[actions]
			if action == "exit" {
				actions++
				cancel()
				continue
			}
			if action == "start" {
				probe, err := net.Listen("tcp", config.Listen)
				if err != nil {
					t.Fatal("stopped gateway held its port:", err)
				}

				probe.Close()
			}

			if action == "restart" {
				status, err := http.NewRequestWithContext(ctx, http.MethodGet, host+"api/status", nil)
				if err != nil {
					t.Fatal(err)
				}

				status.Header.Set("Authorization", "Bearer "+key)
				response, err := http.DefaultClient.Do(status)
				if err != nil {
					t.Fatal(err)
				}

				var state struct {
					Workflows bool `json:"workflows"`
				}
				err = json.NewDecoder(response.Body).Decode(&state)
				response.Body.Close()
				if err != nil || response.StatusCode != http.StatusOK || state.Workflows != workflows {
					t.Fatalf("console status: %d, workflows=%t, %v",
						response.StatusCode,
						state.Workflows,
						err)
				}

				if err := os.Rename(path, path+".offline"); err != nil {
					t.Fatal(err)
				}

				check, err := http.NewRequestWithContext(ctx, http.MethodPost, host+"api/restart", nil)
				if err != nil {
					t.Fatal(err)
				}

				check.Header.Set("Authorization", "Bearer "+key)
				rejected, err := http.DefaultClient.Do(check)
				if err != nil {
					t.Fatal(err)
				}

				rejected.Body.Close()
				if rejected.StatusCode != http.StatusConflict {
					t.Fatal("accepted a restart without a readable profile")
				}

				if mode == "--web" {
					changed := config
					changed.Runtime.WorkflowTeam = "another-team"
					if err := changed.Save(path); err != nil {
						t.Fatal(err)
					}

					rejected, err = http.DefaultClient.Do(check)
					if err != nil {
						t.Fatal(err)
					}

					rejected.Body.Close()
					if rejected.StatusCode != http.StatusConflict {
						t.Fatal("accepted an inference-only restart with a changed console team")
					}
				}

				if err := os.Rename(path+".offline", path); err != nil {
					t.Fatal(err)
				}
			}

			req, err := http.NewRequestWithContext(ctx, http.MethodPost, host+"api/"+action, nil)
			if err != nil {
				t.Fatal(err)
			}

			req.Header.Set("Authorization", "Bearer "+key)
			response, err := http.DefaultClient.Do(req)
			if err != nil {
				t.Fatal(err)
			}

			response.Body.Close()
			if response.StatusCode != http.StatusAccepted {
				t.Fatalf("%s: %d", action, response.StatusCode)
			}

			actions++
		}
	}

	if err := <-done; err != nil || actions != len(sequence) {
		t.Fatalf("serve lifecycle after %d actions: %v", actions, err)
	}
}

func TestMemoryListenerClose(t *testing.T) {
	listener := newMemoryListener(t.Context())
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if _, err := listener.dial(ctx, "tcp", "unused"); !errors.Is(err, context.Canceled) {
		t.Fatalf("canceled dial: %v", err)
	}

	accepted := make(chan error, 1)
	go func() {
		_, err := listener.Accept()
		accepted <- err
	}()
	listener.Close()
	if err := <-accepted; !errors.Is(err, net.ErrClosed) {
		t.Fatalf("accept after close: %v", err)
	}

	if _, err := listener.dial(t.Context(), "tcp", "unused"); !errors.Is(err, net.ErrClosed) {
		t.Fatalf("dial after close: %v", err)
	}
}

func TestCLIInMemory(t *testing.T) {
	listener, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}

	address := listener.Addr().String()
	listener.Close()
	received := make(chan struct{})
	worker := httptest.NewServer(http.HandlerFunc(func(out http.ResponseWriter, req *http.Request) {
		if strings.HasPrefix(req.URL.Path, "/classify/") {
			io.WriteString(out, `{"choices":[{"message":{"content":"{\"workload\":\"simple\"}"}}]}`)
			return
		}

		probe, err := net.Listen("tcp4", address)
		if err != nil {
			t.Errorf("CLI occupied the gateway port during inference: %v", err)
		} else {
			probe.Close()
		}

		out.Header().Set("Content-Type", "text/event-stream")
		io.WriteString(out, `data: {"choices":[{"delta":{"content":"local"}}]}`+"\n\n")
		if err := http.NewResponseController(out).Flush(); err != nil {
			t.Error(err)
		}

		select {
		case <-received:
		case <-time.After(5 * time.Second):
			t.Error("first chunk did not reach the CLI before stream completion")
		}

		io.WriteString(out, "data: [DONE]\n\n")
	}))
	defer worker.Close()

	config := gateway.DefaultConfig()
	config.Listen = address
	config.Classification.Categories = map[string]gateway.Label{}
	config.Model("classifier").BaseURL = worker.URL + "/classify"
	config.Model(gateway.DefaultName).BaseURL = worker.URL + "/answer"
	path := filepath.Join(t.TempDir(), "profile.json")
	if err := config.Save(path); err != nil {
		t.Fatal(err)
	}

	reader, writer := io.Pipe()
	defer reader.Close()
	root := newRoot()
	root.SetArgs([]string{"--config", path, "cli", "hello"})
	root.SetOut(writer)
	go func() { writer.CloseWithError(root.ExecuteContext(t.Context())) }()
	chunk := make([]byte, len("local"))
	if _, err := io.ReadFull(reader, chunk); err != nil {
		t.Fatal(err)
	}

	close(received)
	rest, err := io.ReadAll(reader)
	if err != nil {
		t.Fatal(err)
	}

	if result := string(chunk) + string(rest); result != "local\n" {
		t.Errorf("unexpected local reply: %q", result)
	}
}

func TestAuthenticatedCLI(t *testing.T) {
	dir := t.TempDir()
	config := gateway.DefaultConfig()
	config.APIKeys = &apikey.Config{Vault: filepath.Join(dir, "keys"), UnlockFile: filepath.Join(dir, "unlock")}
	if err := config.APIKeys.Init(nil); err != nil {
		t.Fatal(err)
	}

	store, err := config.APIKeys.Open(nil)
	if err != nil {
		t.Fatal(err)
	}

	token, err := store.Issue("cli", 0, false)
	if err != nil {
		t.Fatal(err)
	}

	clientFile := filepath.Join(dir, "client")
	if err := os.WriteFile(clientFile, token, 0600); err != nil {
		t.Fatal(err)
	}

	worker := httptest.NewServer(http.HandlerFunc(func(out http.ResponseWriter, req *http.Request) {
		if req.Header.Get("Authorization") != "" {
			t.Error("listener token reached upstream")
		}

		if strings.HasPrefix(req.URL.Path, "/classify/") {
			io.WriteString(out, `{"choices":[{"message":{"content":"{\"workload\":\"simple\"}"}}]}`)
			return
		}

		out.Header().Set("Content-Type", "text/event-stream")
		io.WriteString(out, `data: {"choices":[{"delta":{"content":"ok"}}]}`+"\n\ndata: [DONE]\n\n")
	}))
	defer worker.Close()
	listener, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}

	config.Listen = listener.Addr().String()
	listener.Close()
	config.Classification.Categories = map[string]gateway.Label{}
	config.Model("classifier").BaseURL = worker.URL + "/classify"
	config.Model(gateway.DefaultName).BaseURL = worker.URL + "/answer"
	path := filepath.Join(dir, "profile.json")
	if err := config.Save(path); err != nil {
		t.Fatal(err)
	}

	chat := func() (string, error) {
		root := newRoot()
		root.SetArgs([]string{"--config", path, "cli", "--api-key-file", clientFile, "hello"})
		var result strings.Builder
		root.SetOut(&result)
		err := root.ExecuteContext(t.Context())
		return result.String(), err
	}
	if answer, err := chat(); err != nil || answer != "ok\n" {
		t.Fatalf("in-memory authentication failed: %v", err)
	}

	const tokenEnv = "LLMGW_TEST_STATUS_TOKEN"
	t.Setenv(tokenEnv, string(token))
	checkAttached := func() {
		ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
		server := newRoot()
		server.SetArgs([]string{"--config", path, "serve", "--quiet"})
		reader, writer := io.Pipe()
		server.SetErr(writer)
		done := make(chan error, 1)
		go func() {
			done <- server.ExecuteContext(ctx)
			writer.Close()
		}()
		defer func() {
			cancel()
			reader.Close()
			if err := <-done; err != nil {
				t.Error(err)
			}
		}()
		if line, err := bufio.NewReader(reader).ReadString('\n'); err != nil || !strings.HasPrefix(line, "Serving ") {
			t.Fatal("service did not start")
		}

		status := newRoot()
		status.SetArgs([]string{"status", "--watch", "0s", "-c", path, "--api-key-env", tokenEnv, "--json"})
		var snapshot strings.Builder
		status.SetOut(&snapshot)
		status.SetErr(&snapshot)
		if err := status.ExecuteContext(ctx); err != nil || !strings.Contains(snapshot.String(), `"completed"`) || strings.Contains(snapshot.String(), string(token)) {
			t.Fatalf("environment-authenticated status failed: %v", err)
		}

		if answer, err := chat(); err != nil || answer != "ok\n" {
			t.Fatalf("client did not attach: %v", err)
		}

		if err := store.Delete("cli"); err != nil {
			t.Fatal(err)
		}

		if _, err := chat(); err == nil || !strings.Contains(err.Error(), "cannot attach") {
			t.Fatalf("expected rejection by running gateway: %v", err)
		}
	}
	checkAttached()

	if _, err := chat(); err == nil || !strings.Contains(err.Error(), "401 Unauthorized") {
		t.Fatalf("expected in-memory rejection of revoked key: %v", err)
	}
}

func TestNPUHardware(t *testing.T) {
	dir := os.Getenv("LLMGW_TEST_XDNA1_BIN")
	if dir == "" {
		t.Skip("set LLMGW_TEST_XDNA1_BIN to exercise managed and standalone XDNA1")
	}

	listen := func() net.Listener {
		listener, err := net.Listen("tcp4", "127.0.0.1:0")
		if err != nil {
			t.Fatal(err)
		}

		return listener
	}
	ctx, cancel := context.WithTimeout(t.Context(), time.Minute)
	defer cancel()
	worker := httptest.NewServer(http.HandlerFunc(func(out http.ResponseWriter, req *http.Request) {
		out.Header().Set("Content-Type", "text/event-stream")
		io.WriteString(out, `data: {"choices":[{"delta":{"content":"local answer"},"finish_reason":"stop"}]}`+"\n\ndata: [DONE]\n\n")
	}))
	defer worker.Close()
	config := gateway.DefaultConfig()
	listener := listen()
	config.Listen = listener.Addr().String()
	listener.Close()
	config.Model(gateway.DefaultName).BaseURL = worker.URL
	path := filepath.Join(t.TempDir(), "test.yaml")
	if err := config.Save(path); err != nil {
		t.Fatal(err)
	}

	before, _ := os.ReadFile(path)
	root := newRoot()
	var result strings.Builder
	root.SetOut(&result)
	root.SetErr(io.Discard)
	root.SetArgs([]string{"--config", path, "cli", "--classifier-npu", "xdna1", "--npu-bin", dir, "What does CPU stand for?"})
	if err := root.ExecuteContext(ctx); err != nil {
		t.Fatal(err)
	}

	after, err := os.ReadFile(path)
	if err != nil || string(before) != string(after) || !strings.Contains(result.String(), "local answer") {
		t.Fatal("managed classification failed or changed the source profile")
	}

	t.Run("attach", func(t *testing.T) {
		classifier := config.Model("classifier")
		classifier.BaseURL = ""
		classifier.NPU = &npu.Config{Backend: npu.XDNA1, BinDir: dir}
		managedPath := filepath.Join(t.TempDir(), "managed.yaml")
		if err := config.Save(managedPath); err != nil {
			t.Fatal(err)
		}

		serverCtx, stop := context.WithCancel(ctx)
		status, log := io.Pipe()
		server := newRoot()
		server.SetArgs([]string{"--config", managedPath, "serve", "--quiet"})
		server.SetErr(log)
		finished := make(chan error, 1)
		go func() {
			finished <- server.ExecuteContext(serverCtx)
			log.Close()
		}()
		defer func() {
			stop()
			status.Close()
			if err := <-finished; err != nil {
				t.Error(err)
			}
		}()

		lines := bufio.NewScanner(status)
		var ready, dispatched bool
		for lines.Scan() {
			if strings.Contains(lines.Text(), "NPU dispatch verified") {
				dispatched = true
			}

			if strings.HasPrefix(lines.Text(), "Serving ") {
				ready = true
				break
			}
		}

		if err := lines.Err(); err != nil {
			t.Fatalf("read managed worker startup: %v", err)
		}

		if !ready || !dispatched {
			t.Fatal("managed server did not start a verified worker")
		}

		go io.Copy(io.Discard, status)
		var output, diagnostics strings.Builder
		client := newRoot()
		client.SetArgs([]string{"--config", managedPath, "cli", "What does CPU stand for?"})
		client.SetOut(&output)
		client.SetErr(&diagnostics)
		if err := client.ExecuteContext(ctx); err != nil {
			t.Fatal(err)
		}

		if !strings.Contains(output.String(), "local answer") || strings.Contains(diagnostics.String(), "NPU dispatch") {
			t.Fatal("CLI did not reuse the running managed classifier")
		}
	})

	listener = listen()
	defer listener.Close()
	cmd := npuCommand()
	cmd.SetContext(ctx)
	cmd.SetErr(io.Discard)
	done := make(chan error, 1)
	go func() {
		done <- serveNPU(cmd, listener, npu.Config{Backend: npu.XDNA1, BinDir: dir}, "qwen2.5:0.5b", 16, gateway.Runtime{}.WithDefaults())
	}()
	body := `{"model":"qwen2.5:0.5b","prompt":"Calculate 4 + 5. Reply only with digits.","stream":false,"options":{"temperature":0}}`
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, "http://"+listener.Addr().String()+"/api/generate", strings.NewReader(body))
	if err != nil {
		t.Fatal(err)
	}

	response, err := chatClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}

	defer response.Body.Close()
	var answer struct {
		Done     bool
		Response string
	}
	if json.NewDecoder(response.Body).Decode(&answer) != nil || !answer.Done || strings.TrimSpace(answer.Response) != "9" {
		t.Errorf("standalone NPU generation failed: HTTP %d", response.StatusCode)
	}

	cancel()
	if err := <-done; err != nil {
		t.Fatal(err)
	}
}

func TestNPUCommand(t *testing.T) {
	for _, test := range []struct{ args, want string }{
		{"xdna1 tiny:latest", "prompt or --serve"},
		{"xdna1 tiny:latest -n 2Ki", "prompt or --serve"},
		{"xdna1 tiny:latest -n 2KB", "--tokens"},
		{"xdna2 tiny:latest --serve 0", "port"},
		{"intel tiny:latest --serve=65536", "port"},
		{"snapdragon tiny:latest hello --serve=11435", "cannot combine"},
		{"other tiny:latest hello", "backend"},
		{"xdna1 tiny:latest hello -n 0", "positive"},
	} {
		root := newRoot()
		root.SetArgs(append([]string{"npu"}, strings.Fields(test.args)...))
		if err := root.Execute(); err == nil || !strings.Contains(err.Error(), test.want) {
			t.Errorf("%s: expected %q, got %v", test.args, test.want, err)
		}
	}
}

func TestClassifierOverride(t *testing.T) {
	for _, name := range []string{"serve", "cli"} {
		cmd, _, err := newRoot().Find([]string{name})
		if err != nil {
			t.Fatal(err)
		}

		config := gateway.DefaultConfig()
		if err := cmd.ParseFlags([]string{"--classifier-npu", "xdna1"}); err != nil {
			t.Fatal(err)
		}

		if err := cmd.ValidateFlagGroups(); err != nil {
			t.Fatal(err)
		}

		if err := overrideClassifier(cmd, &config); err != nil {
			t.Fatal(err)
		}

		model := config.Model("classifier")
		if model.BaseURL != "" || model.NPU == nil || model.NPU.Backend != npu.XDNA1 || model.NPU.BinDir != "" {
			t.Fatal("invalid runtime-only override")
		}
	}

	cmd := new(app).serve()
	if err := cmd.ParseFlags([]string{"--npu-bin", t.TempDir()}); err != nil {
		t.Fatal(err)
	}

	config := gateway.DefaultConfig()
	if overrideClassifier(cmd, &config) == nil || config.Model("classifier").NPU != nil {
		t.Fatal("a bin directory alone must not select an NPU")
	}
}

func TestManagedClassifier(t *testing.T) {
	config := gateway.DefaultConfig()
	classifier := config.Model("classifier")
	classifier.BaseURL = ""
	classifier.NPU = &npu.Config{Backend: npu.XDNA1, BinDir: t.TempDir(), ContextTokens: 4096}
	for _, explicit := range []bool{false, true} {
		config.ExplicitDefaults = explicit
		for _, ext := range []string{".yaml", ".json"} {
			path := filepath.Join(t.TempDir(), "npu"+ext)
			if err := config.Save(path); err != nil {
				t.Fatal(err)
			}

			loaded, err := gateway.Load(path)
			want := classifier.NPU
			if explicit && ext == ".json" {
				want = new(classifier.NPU.WithDefaults())
			}

			if err != nil || !reflect.DeepEqual(loaded.Model("classifier").NPU, want) || !slices.Equal(ollamaModels(loaded), []string{"qwen2.5:3b"}) {
				t.Fatalf("lost NPU settings or attempted Ollama provisioning: %v", err)
			}
		}
	}

	if _, err := gateway.New(config); err == nil {
		t.Fatal("missing managed service was not rejected")
	}

	classifier.BaseURL = gateway.OllamaURL
	if config.Validate() == nil {
		t.Fatal("accepted both local NPU and HTTP URL")
	}

	classifier.BaseURL = ""
	classifier.Remote = true
	if config.Validate() == nil {
		t.Fatal("accepted a remote NPU classifier")
	}

	classifier.Remote = false
	classifier.KeyEnv = "UNUSED"
	if config.Validate() == nil {
		t.Fatal("accepted credentials for a private NPU")
	}

	classifier.KeyEnv = ""
	answer := config.Model(gateway.DefaultName)
	answer.BaseURL, answer.NPU = "", classifier.NPU
	if config.Validate() == nil {
		t.Fatal("accepted an NPU classifier in an answer pool")
	}
}

func TestManagedClassifierMembership(t *testing.T) {
	for _, name := range []string{"exceptional", "standard", "classification"} {
		config := gateway.DefaultConfig()
		model := *config.Model("classifier")
		model.Name, model.BaseURL = "managed", ""
		model.NPU = &npu.Config{Backend: npu.Intel}
		config.Models = append(config.Models, model)
		group := config.Pool(name)
		if name == "classification" {
			group.Members = append(group.Members, gateway.Member{Model: model.Name, Disabled: true})
			if _, err := gateway.New(config); err != nil {
				t.Fatalf("disabled classifier should not require a service: %v", err)
			}

			continue
		}

		group.Classifications = []gateway.Workload{}
		group.Members = []gateway.Member{{Model: model.Name}}
		if err := config.Validate(); err == nil || !strings.Contains(err.Error(), "require the classification pool") {
			t.Fatalf("missing NPU role check for %s: %v", name, err)
		}
	}
}

func TestSetupWeb(t *testing.T) {
	path := filepath.Join(t.TempDir(), "wizard.yaml")
	for _, existing := range []bool{false, true} {
		ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
		defer cancel()
		opened := make(chan string, 1)
		application := &app{openBrowser: func(address string) error {
			opened <- address
			return errors.New("no browser")
		}}
		var output strings.Builder
		root := application.root()
		root.SetOut(&output)
		root.SetErr(&output)
		root.SetArgs([]string{"-c", path, "setup", "--web"})
		done := make(chan error, 1)
		go func() { done <- root.ExecuteContext(ctx) }()

		var address string
		select {
		case address = <-opened:
		case err := <-done:
			t.Fatalf("setup exited before opening the browser: %v", err)
		case <-ctx.Done():
			t.Fatal(ctx.Err())
		}

		base, key, ok := strings.Cut(address, "#")
		if !ok || key == "" || !strings.HasPrefix(base, "http://127.0.0.1:") {
			t.Fatal("expected a private loopback URL")
		}

		var version string
		request := func(method, route, body, token string, status int) string {
			t.Helper()
			req, err := http.NewRequestWithContext(ctx, method, base+route, strings.NewReader(body))
			if err != nil {
				t.Fatal(err)
			}

			req.Header.Set("Authorization", "Bearer "+token)
			req.Header.Set("If-Match", version)
			response, err := http.DefaultClient.Do(req)
			if err != nil {
				t.Fatal(err)
			}

			defer response.Body.Close()
			data, err := io.ReadAll(response.Body)
			if err != nil || response.StatusCode != status {
				t.Fatalf("%s returned %d: %s (%v)", route, response.StatusCode, data, err)
			}

			version = response.Header.Get("ETag")
			return string(data)
		}
		page := request("GET", "", "", "", http.StatusOK)
		if !strings.Contains(page, "/wizard.js") || strings.Contains(page, "/app.js") {
			t.Fatal("expected only the setup interface")
		}

		theme := strings.Index(page, `src="/theme.js"`)
		if theme < 0 || theme > strings.Index(page, `href="/style.css"`) || !strings.Contains(page, `id="theme"`) {
			t.Fatal("setup must apply the theme before loading styles and offer the theme selector")
		}

		request("GET", "theme.js", "", "", http.StatusOK)
		request("GET", "vendor.js", "", "", http.StatusOK)
		request("GET", "api/profile", "", key, http.StatusNotFound)
		request("POST", "api/setup", "{}", "wrong", http.StatusUnauthorized)
		first := request("POST", "api/setup", "{}", key, http.StatusOK)
		if existing {
			if !strings.Contains(first, `"id":"action"`) {
				t.Fatal("missing existing profile choices")
			}

			request("POST", "api/setup", `{"cancel":true}`, key, http.StatusOK)
		} else {
			if !strings.Contains(first, `"id":"mode"`) {
				t.Fatal("missing quick/full selection")
			}

			const confirmed = `{"answers":[{"id":"mode","value":"quick"},{"id":"source","value":"keep"},{"id":"mapping","value":"speed"},{"id":"confirm","value":"yes"}`
			format := request("POST", "api/setup", confirmed+`]}`, key, http.StatusOK)
			if !strings.Contains(format, `"id":"format"`) || !strings.Contains(format, `"default":"yaml"`) {
				t.Fatal("expected a YAML-first format choice before saving")
			}

			request("POST", "api/setup", confirmed+`,{"id":"format","value":"yaml"}]}`, key, http.StatusOK)
		}

		if err := <-done; err != nil {
			t.Fatal(err)
		}

		if !strings.Contains(output.String(), address) || existing != strings.Contains(output.String(), "Setup canceled") {
			t.Fatal("missing fallback URL or incorrect setup outcome")
		}

		config, err := gateway.Load(path)
		if err != nil || config.Pool("standard").Strategy != "fastest" {
			t.Fatalf("expected the saved mapping: %v", err)
		}
	}
}

func TestSetupProfileFormat(t *testing.T) {
	dir := t.TempDir()
	yamlPath := filepath.Join(dir, "config.yaml")
	jsonPath := filepath.Join(dir, "config.json")
	run := func(want, input string) (string, error) {
		t.Helper()
		path, err := defaultProfile(dir)
		if err != nil || path != want {
			t.Fatalf("expected to discover %s, got %s: %v", want, path, err)
		}

		var out strings.Builder
		root := newRoot()
		root.SetIn(strings.NewReader(input))
		root.SetOut(&out)
		root.SetArgs([]string{"-c", path, "setup"})
		err = root.Execute()
		return out.String(), err
	}
	const confirmed = "quick\nkeep\ncost\nyes\n"
	if text, err := run(yamlPath, confirmed); err != nil || !strings.Contains(text, "canceled") {
		t.Fatalf("EOF at the format choice must cancel: %s (%v)", text, err)
	}

	if files, err := os.ReadDir(dir); err != nil || len(files) != 0 {
		t.Fatal("saved before the format choice")
	}

	if text, err := run(yamlPath, confirmed+"json\n"); err != nil || !strings.Contains(text, "Configuration: "+jsonPath) {
		t.Fatalf("expected JSON output: %s (%v)", text, err)
	}

	if text, err := run(jsonPath, "edit\nquick\nkeep\nkeep\nyes\n\n"); err != nil || !strings.Contains(text, "[existing]") {
		t.Fatalf("edit should default to existing format: %s (%v)", text, err)
	}

	original, err := os.ReadFile(jsonPath)
	if err != nil || !json.Valid(original) {
		t.Fatalf("expected the original JSON profile: %v", err)
	}

	if text, err := run(jsonPath, "repair\nyes\nyaml\n"); err != nil || !strings.Contains(text, "Configuration: "+yamlPath) {
		t.Fatalf("expected migration to YAML: %s (%v)", text, err)
	}

	data, err := os.ReadFile(yamlPath)
	if err != nil || json.Valid(data) || !strings.Contains(string(data), "listen:") {
		t.Fatalf("expected YAML output: %v", err)
	}

	if _, err := os.Stat(jsonPath); !os.IsNotExist(err) {
		t.Fatal("old JSON file still active after migration")
	}

	if err := os.WriteFile(jsonPath, original, 0600); err != nil {
		t.Fatal(err)
	}

	if _, err := run(yamlPath, "repair\nyes\njson\n"); !errors.Is(err, os.ErrExist) {
		t.Fatalf("expected destination collision: %v", err)
	}

	for path, want := range map[string][]byte{yamlPath: data, jsonPath: original} {
		if got, err := os.ReadFile(path); err != nil || !slices.Equal(got, want) {
			t.Fatalf("collision changed %s: %v", path, err)
		}
	}
}

func TestGuidedSetup(t *testing.T) {
	path := filepath.Join(t.TempDir(), "config.yaml")
	run := func(input string) string {
		t.Helper()
		var out strings.Builder
		root := newRoot()
		root.SetIn(strings.NewReader(input))
		root.SetOut(&out)
		root.SetArgs([]string{"-c", path, "setup"})
		if err := root.Execute(); err != nil {
			t.Fatal(err)
		}

		return out.String()
	}
	text := run("quick\nkeep\ncost\n")
	if !strings.Contains(text, "standard -> local (qwen2.5:3b)") || !strings.Contains(text, "Save configuration?") {
		t.Fatal("expected a readable pool assignment and confirmation in the terminal review")
	}

	if !strings.Contains(text, "canceled") {
		t.Fatal("EOF must not confirm a write")
	}

	if text := run("quick\nopenai\n\n\n\n\n/cancel\n"); !strings.Contains(text, "openai: https://api.openai.com/v1") {
		t.Fatal("expected the remote model and endpoint before routing approval")
	}

	if _, err := os.Stat(path); !os.IsNotExist(err) {
		t.Fatal("setup wrote a partial profile")
	}

	if text := run("1\nkeep\n3\nyes\n\n"); !strings.Contains(text, "[quick-new]") {
		t.Fatal("missing quick setup flow")
	}

	var out strings.Builder
	chat := &conversation{status: &out}
	root := newRoot()
	if err := root.PersistentFlags().Set("config", path); err != nil {
		t.Fatal(err)
	}

	for _, step := range []struct {
		command string
		shown   bool
	}{{"", false}, {"/workflows unhide setup", true}, {"/workflows hide setup", false}} {
		if step.command != "" {
			if err := chat.runCommand(root, step.command); err != nil {
				t.Fatal(err)
			}
		}

		out.Reset()
		if err := chat.runCommand(root, "/workflows list"); err != nil {
			t.Fatal(err)
		}

		if strings.Contains(out.String(), `"setup"`) != step.shown {
			t.Fatalf("unexpected setup visibility after %q", step.command)
		}
	}

	root.SetIn(strings.NewReader("repair\nyes\n\n"))
	if err := chat.runCommand(root, "/setup"); err != nil || !strings.Contains(out.String(), "[repair]") {
		t.Fatalf("interactive setup: %v", err)
	}

	config, err := gateway.Load(path)
	if err != nil {
		t.Fatal(err)
	}

	config.APIKeys = &apikey.Config{Vault: path + ".vault", UnlockFile: path + ".unlock"}
	if err := config.Save(path); err != nil {
		t.Fatal(err)
	}

	const repair = "repair\nyes\n\n"
	if text := run(repair); strings.Count(text, "llmgw_") != 1 || !strings.Contains(text, "Listener key setup (shown once): llmgw_") {
		t.Fatal("guided setup must print the newly issued listener key once")
	}

	if strings.Contains(run(repair), "llmgw_") {
		t.Fatal("guided setup must not issue another key when an active key exists")
	}
}

func TestSetupMultilinePools(t *testing.T) {
	const pools = `---
pools:
  - name: classification
    members: [{model: classifier}]
  - name: standard
    capacity: 2
    members:
      - model: local
...
yes

`
	path := filepath.Join(t.TempDir(), "profile.yaml")
	root := newRoot()
	root.SetArgs([]string{"setup", "-c", path})
	root.SetOut(io.Discard)
	root.SetIn(strings.NewReader("full\nkeep\n" + strings.Repeat("\n", 11) + "cost\n" + pools))
	if err := root.Execute(); err != nil {
		t.Fatal(err)
	}

	config, err := gateway.Load(path)
	if err != nil || config.Pool("standard").Capacity != 2 {
		t.Fatalf("expected multiline pool settings to survive confirmation and save: %v", err)
	}
}

func TestSetupPlanner(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "profile.yaml")
	config := gateway.DefaultConfig()
	config.ExplicitDefaults = true
	config.Planner.Compaction.SpecialistEscalation = gateway.SpecialistEscalation{
		Enabled: new(true), Pools: []string{"standard", "exceptional"}, MaxEditsPerRound: 2,
		DeniedSourcePools: []string{"simple"}, AllowedDestinationPools: []string{},
	}
	config.APIKeys = &apikey.Config{Vault: filepath.Join(dir, "vault"), UnlockFile: filepath.Join(dir, "unlock")}
	if err := config.Save(path); err != nil {
		t.Fatal(err)
	}

	root := newRoot()
	root.SetArgs([]string{"-c", path, "setup", "--pool", `{"name":"planner","members":[{"model":"local"}]}`,
		"--planner", `{"mode":"adaptive","workflows":{"standard":"parallel"},"role_routes":{"research":"simple"},"compaction":{"specialist_escalation":{"max_edits":5}}}`,
		"--planner-cache", `{"quota_bytes":"1 mib","lru_percent":75,"idle_ttl":"10 minutes","snapshots_per_plan":"full"}`})
	root.SetOut(io.Discard)
	if err := root.ExecuteContext(t.Context()); err != nil {
		t.Fatal(err)
	}

	updated, err := gateway.Load(path)
	if err != nil {
		t.Fatal(err)
	}

	expected := documents.Config{
		QuotaBytes: 1 << 20, LRUPercent: 75, IdleTTL: units.Duration(10 * time.Minute),
		SnapshotsPerPlan: &documents.SnapshotRetention{Full: true},
	}
	if updated.Pool("planner") == nil || !reflect.DeepEqual(updated.PlannerCache, &expected) {
		t.Fatal("planner settings did not survive YAML conversion")
	}

	if updated.Planner.Mode != "adaptive" || updated.Planner.Workflows[gateway.Standard] != "parallel" || updated.Planner.RoleRoutes["research"] != gateway.Simple {
		t.Fatal("adaptive planner settings did not survive setup")
	}

	want := config.Planner.Compaction.SpecialistEscalation
	want.MaxEdits = 5
	if !reflect.DeepEqual(updated.Planner.Compaction.SpecialistEscalation, want) {
		t.Fatal("setup --planner changed the specialist pool order, restrictions or per-round limit")
	}

	updated.PlannerCache.LRUPercent = 101
	if updated.Validate() == nil {
		t.Fatal("invalid LRU target accepted")
	}
}

func TestSetupConvert(t *testing.T) {
	dir := t.TempDir()
	source := filepath.Join(dir, "source.json")
	target := filepath.Join(dir, "converted.yaml")
	run := func(input string, args ...string) error {
		root := newRoot()
		root.SetOut(io.Discard)
		root.SetArgs(append([]string{"setup", "--config", input}, args...))
		return root.Execute()
	}

	if err := run(source, "--output", target); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("missing source: %v", err)
	}

	if err := run(source, "--explicit-defaults", "--classifier-url", "http://127.0.0.1:11435/v1"); err != nil {
		t.Fatal(err)
	}

	if err := run(source, "--output", target); err != nil {
		t.Fatal(err)
	}

	if err := run(source, "--output", target, "--allow-remote"); !errors.Is(err, os.ErrExist) {
		t.Fatalf("existing output: %v", err)
	}

	data, err := os.ReadFile(target)
	if err != nil || !strings.Contains(string(data), "# classification:") {
		t.Fatalf("missing YAML defaults: %v", err)
	}

	converted := filepath.Join(dir, "restored.json")
	if err := run(target, "--output", converted); err != nil {
		t.Fatal(err)
	}

	original, err := gateway.Load(source)
	if err != nil {
		t.Fatal(err)
	}

	restored, err := gateway.Load(converted)
	if err != nil || original.AllowRemote || !reflect.DeepEqual(restored, original) {
		t.Fatalf("conversion changed the profile: %v", err)
	}
}

func TestAdminSetup(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "config.yaml")
	keyPath := filepath.Join(dir, "admin.key")
	settings, err := json.Marshal(map[string]any{
		"mode": "vault", "session_ttl": "9m", "web_port": 0,
		"console_settings_file": filepath.Join(dir, "console.json"), "remember_listener": false,
		"workflow_directory": dir, "workflow_approval_timeout": "8m",
		"vault": apikey.Config{Vault: filepath.Join(dir, "admin.vault"), UnlockFile: filepath.Join(dir, "admin.unlock")},
	})
	if err != nil {
		t.Fatal(err)
	}

	run := func(wantSuccess bool, args ...string) string {
		t.Helper()
		root := newRoot()
		var result strings.Builder
		root.SetIn(strings.NewReader(""))
		root.SetOut(&result)
		root.SetArgs(append([]string{"-c", path}, args...))
		if err := root.ExecuteContext(t.Context()); (err == nil) != wantSuccess {
			t.Fatalf("%s: %v", args[0], err)
		}

		return result.String()
	}
	result := run(true, "setup", "--admin", string(settings), "--explicit-defaults")
	line, _, _ := strings.Cut(result, "\n")
	key, ok := strings.CutPrefix(line, "Admin key (shown once): ")
	if !ok || key == "" {
		t.Fatal("expected the generated credential once")
	}

	data, err := os.ReadFile(path)
	if err != nil || strings.Contains(string(data), key) {
		t.Fatal("admin key should not be stored in the profile")
	}

	config, err := gateway.Load(path)
	if err != nil || config.Admin == nil || time.Duration(config.Admin.SessionTTL) != 9*time.Minute || *config.Admin.WebPort != 0 {
		t.Fatalf("admin settings did not round trip: %v", err)
	}

	if config.Admin.WorkflowDirectory != dir || time.Duration(config.Admin.WorkflowApprovalTimeout) != 8*time.Minute {
		t.Fatal("console workflow settings did not survive setup")
	}

	if config.Admin.ConsoleSettingsFile != filepath.Join(dir, "console.json") {
		t.Fatal("console settings path did not survive setup")
	}
	if config.Admin.RememberListener == nil || *config.Admin.RememberListener {
		t.Fatal("lost explicit preference opt-out")
	}
	if !strings.Contains(string(data), "allow_listener_selection: true") || !*config.Admin.WithDefaults().AllowListenerSelection {
		t.Fatal("missing listener selection default")
	}

	invalid := *config.Admin
	for _, file := range []string{"relative.json", filepath.Join(dir, "wrong.yaml"), invalid.Vault.Vault} {
		invalid.ConsoleSettingsFile = file
		if invalid.Validate(nil) == nil {
			t.Fatal("accepted invalid console settings path")
		}
	}

	invalid = *config.Admin
	invalid.WorkflowDirectory = "relative"
	if invalid.Validate(nil) == nil {
		t.Fatal("accepted a relative console workflow directory")
	}

	invalid = *config.Admin
	invalid.WorkflowApprovalTimeout = -1
	if invalid.Validate(nil) == nil {
		t.Fatal("accepted a negative approval timeout")
	}

	config.APIKeys = &apikey.Config{Vault: filepath.Join(dir, "client.vault"), UnlockFile: filepath.Join(dir, "client.unlock")}
	if err := config.Save(path); err != nil {
		t.Fatal(err)
	}

	if err := os.WriteFile(keyPath, []byte(key), 0600); err != nil {
		t.Fatal(err)
	}

	run(false, "setup", "--admin", `{"mode":"ephemeral"}`)
	run(false, "keys", "init")
	run(true, "keys", "init", "--admin-key-file", keyPath)
	run(true, "setup", "--admin-key-file", keyPath, "--rotate-admin-key")
	run(false, "keys", "list", "--admin-key-file", keyPath)
}

func TestSetup(t *testing.T) {
	path := filepath.Join(t.TempDir(), "config.json")
	run := func(args ...string) {
		t.Helper()
		root := newRoot()
		root.SetOut(io.Discard)
		root.SetArgs(append([]string{"setup", "--config", path}, args...))
		if err := root.Execute(); err != nil {
			t.Fatal(err)
		}
	}
	run("--listen", "127.0.0.1:9090", "--allow-remote", "--classifier-model", "local-tiny")
	const endpoint = `{"name":"external","base_url":"https://example.com/v1","model":"large","priority":30,"capacity":2,"remote":true,"workloads":["complex"],"apis":["responses"]}`
	run("--endpoint", endpoint)
	run("--endpoint", endpoint, "--allow-remote=false", "--worker-model", "local-worker")
	config, err := gateway.Load(path)
	if err != nil || config.AllowRemote || config.Listen != "127.0.0.1:9090" || len(config.Models) != 3 {
		t.Fatalf("update: %+v, %v",
			config,
			err)
	}

	if models := ollamaModels(config); !slices.Equal(models, []string{"local-worker", "local-tiny"}) {
		t.Fatalf("local model list: %v", models)
	}

	run("--remove", "external")
	config, err = gateway.Load(path)
	if err != nil || len(config.Models) != 2 {
		t.Fatal("remove failed")
	}

	const classifier = `{"name":"tiny-2","base_url":"http://127.0.0.1:11434/v1","model":"second-tiny","priority":10,"capacity":1,"workloads":["classification"],"apis":["chat/completions"]}`
	const policy = `{"cooldown":"15m","strategy":"round-robin","schedule":{"timezone":"UTC","days":["Mon","Fri"],"hours":["08:00-18:00"]}}`
	run("--endpoint", classifier, "--escalation", policy)
	config, err = gateway.Load(path)
	if err != nil || config.Pool("exceptional").Strategy != "round-robin" || !slices.Equal(ollamaModels(config), []string{"local-worker", "local-tiny", "second-tiny"}) {
		t.Fatalf("classifier pool or strategy missing: %+v", config)
	}

	const specialist = `{"name":"external","base_url":"https://example.com/v1","model":"large","capacity":1,"remote":true,"exceptional":true,"workloads":["complex"],"apis":["chat/completions"],"cooldown":"1h30m","schedule":{"days":["sat"],"hours":["21:00-03:00"]}}`
	run("--endpoint", specialist)
	run()
	config, err = gateway.Load(path)
	group := config.Pool("exceptional")
	if err != nil || group == nil || group.Defaults.Schedule == nil || time.Duration(group.Defaults.Cooldown) != 15*time.Minute || len(config.Models) != 4 {
		t.Fatalf("setup did not preserve the scheduled pool: %v", err)
	}

	worker := config.Models[3]
	if group.Members[0].Model != worker.Name || time.Duration(worker.Cooldown) != 90*time.Minute || worker.Schedule == nil {
		t.Fatalf("setup lost worker overrides: %+v", worker)
	}

	const model = `{"name":"coder","model":"code","base_url":"http://127.0.0.1:11434/v1","capacity":2,"apis":["chat/completions"]}`
	const pool = `{"name":"fast-code","classifications":["coding"],"members":[{"model":"coder","priority":0}]}`
	const labels = `{"retry_pool":"fast-code","labels":{"coding":{"description":"Write code"}}}`
	run("--model", model, "--pool", pool, "--classification", labels)
	run("--model", model)
	config, err = gateway.Load(path)
	if err != nil || config.Classification.RetryPool != "fast-code" || config.Pool("fast-code").Members[0].Model != "coder" ||
		!slices.Contains(ollamaModels(config), "code") {
		t.Fatalf("custom pool not preserved: %v", err)
	}

	run("--remove-pool", "fast-code", "--classification", `{}`)
	config, err = gateway.Load(path)
	if err != nil || config.Model("coder") == nil || config.Pool("fast-code") != nil || slices.Contains(ollamaModels(config), "code") {
		t.Fatalf("unassigned model should stay registered but not be pulled: %v", err)
	}

	const templates = `{"shared":{"base_url":"http://127.0.0.1:11434/v1","apis":["chat/completions"],"capacity":2,"vision":true}}`
	run("--model-templates", templates, "--model", `{"template":"shared","name":"local","model":"small","vision":false}`)
	run("--worker-model", "updated", "--explicit-defaults")
	run("--model-templates", strings.Replace(templates, `"capacity":2`, `"capacity":3`, 1))
	config, err = gateway.Load(path)
	if err != nil {
		t.Fatal(err)
	}

	if local := config.Model("local"); local.Capacity != 3 || local.Vision || local.Model != "updated" {
		t.Fatalf("template update lost model overrides: %+v", local)
	}
}

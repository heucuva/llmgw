package cmd

import (
	"bufio"
	"context"
	"encoding/json"
	"io"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/heucuva/llmgw/extension"
	"github.com/heucuva/llmgw/internal/gateway"
	"github.com/heucuva/llmgw/internal/units"
)

func TestACPBridge(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 20*time.Second)
	defer cancel()
	binary := filepath.Join(t.TempDir(), "acp.exe")
	if data, err := exec.CommandContext(ctx, "go", "build", "-o", binary, filepath.Join("..", "gateway", "testdata", "coding_fixture.go")).CombinedOutput(); err != nil {
		t.Fatalf("%v: %s", err, data)
	}
	data, err := os.ReadFile(binary)
	if err != nil {
		t.Fatal(err)
	}

	cfg, options, key := sessionClientFixture(t, "http://127.0.0.1:1")
	cfg.ListenerAccess.Users["alice"] = append(cfg.ListenerAccess.Users["alice"], "coding:read", "coding:run", "coding:approve")
	cfg.Sessions.QuotaBytes = 1 << 20
	cwd, home := t.TempDir(), t.TempDir()
	cfg.Sessions.Coding = &gateway.CodingPolicy{
		MaxSessions: 4, MaxConcurrent: 1, MaxBytes: 65536, Timeout: units.Duration(10 * time.Second), IdleTTL: units.Duration(time.Minute),
		Runtimes: map[string]gateway.CodingRuntime{
			"demo": {User: "alice", Adapter: "acp", Executable: binary, SHA256: extension.Digest(data), Args: []string{"acp", home, cwd},
				Home: home, Workspaces: map[string]string{"project": cwd}, Permissions: []string{"read"}},
		},
	}
	server := httptest.NewUnstartedServer(nil)
	defer server.Close()
	cfg.Listen = server.Listener.Addr().String()
	path := filepath.Join(t.TempDir(), "profile.yaml")
	if err := cfg.Save(path); err != nil {
		t.Fatal(err)
	}
	handler, err := gateway.NewWithOptions(cfg, options)
	if err != nil {
		t.Fatal(err)
	}
	defer handler.Close()
	server.Config.Handler = handler
	server.Start()

	t.Setenv("LLMGW_CODING_PRIVATE", key)
	root := newRoot()
	root.SetArgs([]string{"--config", path, "acp", "--runtime", "demo", "--workspace", "project", "--api-key-env", "LLMGW_CODING_PRIVATE"})
	stdin, client := io.Pipe()
	stdout, agent := io.Pipe()
	defer client.Close()
	defer stdout.Close()
	root.SetIn(stdin)
	root.SetOut(agent)
	root.SetErr(io.Discard)
	done := make(chan error, 1)
	go func() {
		done <- root.ExecuteContext(ctx)
		agent.Close()
		stdin.Close()
	}()
	defer context.AfterFunc(ctx, func() { stdout.Close(); client.Close() })()
	scanner := bufio.NewScanner(stdout)
	send := func(id any, method string, params any) {
		t.Helper()
		msg := map[string]any{"jsonrpc": "2.0", "method": method, "params": params}
		if id != nil {
			msg["id"] = id
		}
		if err := json.NewEncoder(client).Encode(msg); err != nil {
			t.Fatal(err)
		}
	}
	read := func(want string) string {
		t.Helper()
		if !scanner.Scan() {
			select {
			case err := <-done:
				t.Fatalf("ACP stopped: %v", err)
			default:
				t.Fatal("missing ACP output")
			}
		}
		line := scanner.Text()
		if !strings.Contains(line, want) || strings.Contains(line, key) || strings.Contains(line, "native-secret") || !json.Valid(scanner.Bytes()) {
			t.Fatalf("invalid ACP reply; expected %s", want)
		}
		return line
	}
	send(1, "initialize", map[string]int{"protocolVersion": 1})
	read("loadSession")
	send(2, "session/new", map[string]any{"cwd": home})
	read("error")
	send(3, "session/new", map[string]any{"cwd": cwd, "mcpServers": []any{}})
	var created struct{ Result struct{ SessionID string } }
	if json.Unmarshal([]byte(read("sessionId")), &created) != nil || created.Result.SessionID == "" {
		t.Fatal("session not created")
	}
	id := created.Result.SessionID
	prompt := func(text string) map[string]any {
		return map[string]any{"sessionId": id, "prompt": []any{map[string]string{"type": "text", "text": text}}}
	}
	send(4, "session/prompt", prompt("permission"))
	var ask struct{ ID string }
	if json.Unmarshal([]byte(read("session/request_permission")), &ask) != nil || ask.ID == "" {
		t.Fatal("missing approval question")
	}
	if err := json.NewEncoder(client).Encode(map[string]any{"jsonrpc": "2.0", "id": ask.ID,
		"result": map[string]any{"outcome": map[string]string{"outcome": "selected", "optionId": "once"}}}); err != nil {
		t.Fatal(err)
	}
	read("allowed")
	read("end_turn")
	send(5, "session/list", map[string]string{"cwd": cwd})
	read(id)
	send(6, "session/load", map[string]any{"cwd": cwd, "sessionId": id})
	read("user_message_chunk")
	read("allowed")
	read(`"id":6`)
	send(7, "session/prompt", prompt("wait"))
	read("waiting")
	send(nil, "session/cancel", map[string]string{"sessionId": id})
	read("cancelled")
	client.Close()
	if err := <-done; err != nil {
		t.Fatal(err)
	}
}

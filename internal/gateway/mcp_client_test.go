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
	"strings"
	"testing"
	"time"

	"github.com/heucuva/llmgw/extension"
	"github.com/heucuva/llmgw/internal/units"
	"github.com/modelcontextprotocol/go-sdk/mcp"
)

func buildExtensionFixture(t *testing.T) (string, string) {
	t.Helper()
	t.Setenv("LLMGW_TEST_PRIVATE", "not inherited")
	path := filepath.Join(t.TempDir(), "fixture.exe")
	if data, err := exec.CommandContext(t.Context(), "go", "build", "-o", path, `./testdata/extension_fixture.go`).CombinedOutput(); err != nil {
		t.Fatalf("%v: %s", err, data)
	}
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	return path, extension.Digest(data)
}

func testMCPPolicy(f *memoryFixture) *MCPPolicy {
	p := &MCPPolicy{TTL: units.Duration(time.Minute), Timeout: units.Duration(5 * time.Second), MaxGrants: 8, MaxBytes: 65536, ExportSessions: true, Connections: make(map[string]MCPConnection)}
	f.config.MCP = p
	for _, name := range []string{"alice", "bob"} {
		f.config.ListenerAccess.Users[name] = append(f.config.ListenerAccess.Users[name], scopeMCPRead, scopeMCPConnect, scopeMCPServe)
	}
	return p
}

func testLease(t *testing.T, f *memoryFixture, key string, s mcpSelection) string {
	t.Helper()
	data, _ := f.request(key, "POST", "/v1/mcp/review", string(planJSON(s)), "", 200)
	var preview struct{ Review string }
	if json.Unmarshal([]byte(data), &preview) != nil || preview.Review == "" {
		t.Fatal("missing review")
	}
	data, _ = f.request(key, "POST", "/v1/mcp/grant", string(planJSON(mcpInput{mcpSelection: s, Review: preview.Review})), "", 200)
	var result struct{ Grant string }
	if json.Unmarshal([]byte(data), &result) != nil || result.Grant == "" {
		t.Fatal("missing grant")
	}
	return result.Grant
}

func scopedRequest(t *testing.T, f *memoryFixture, key, id, method, params string) string {
	t.Helper()
	data := `{"id":1,"jsonrpc":"2.0","method":"` + method + `","params":` + params + `}`
	req, err := http.NewRequestWithContext(t.Context(), "POST", f.server.URL+"/mcp/scoped", strings.NewReader(data))
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("X-LLMGW-MCP-Grant", id)
	req.Header.Set("Authorization", "Bearer "+key)
	req.Header.Set("Accept", "application/json, text/event-stream")
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("MCP-Protocol-Version", "2025-11-25")
	res, err := f.server.Client().Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer res.Body.Close()
	body, err := io.ReadAll(res.Body)
	if err != nil || res.StatusCode != 200 {
		t.Fatalf("scoped MCP: %d: %s", res.StatusCode, body)
	}
	return string(body)
}

func testPeer(t *testing.T) *httptest.Server {
	t.Helper()
	server := mcp.NewServer(&mcp.Implementation{Name: "fixture", Version: "1"}, nil)
	server.AddTool(&mcp.Tool{Name: "echo", InputSchema: map[string]any{"type": "object"}}, func(ctx context.Context, req *mcp.CallToolRequest) (*mcp.CallToolResult, error) {
		if strings.Contains(string(req.Params.Arguments), "wait") {
			<-ctx.Done()
			return nil, ctx.Err()
		}
		return &mcp.CallToolResult{Content: []mcp.Content{&mcp.TextContent{Text: "http-result"}}}, nil
	})
	server.AddResource(&mcp.Resource{Name: "page", URI: "ui://fixture/page"}, func(context.Context, *mcp.ReadResourceRequest) (*mcp.ReadResourceResult, error) {
		return &mcp.ReadResourceResult{Contents: []*mcp.ResourceContents{{URI: "ui://fixture/page", MIMEType: "text/html;profile=mcp-app", Text: "<p>hello</p>"}}}, nil
	})
	server.AddPrompt(&mcp.Prompt{Name: "hint"}, func(context.Context, *mcp.GetPromptRequest) (*mcp.GetPromptResult, error) {
		return &mcp.GetPromptResult{Messages: []*mcp.PromptMessage{{Role: "user", Content: &mcp.TextContent{Text: "fixture-prompt"}}}}, nil
	})
	transport := mcp.NewStreamableHTTPHandler(func(*http.Request) *mcp.Server { return server }, &mcp.StreamableHTTPOptions{JSONResponse: true, PropagateRequestCancellation: true})
	httpServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer fixture-only" {
			t.Error("unexpected MCP credential")
			w.WriteHeader(401)
			return
		}
		transport.ServeHTTP(w, r)
	}))
	t.Setenv("LLMGW_TEST_PEER", "fixture-only")
	t.Cleanup(httpServer.Close)
	return httpServer
}

func TestMCPLeases(t *testing.T) {
	peer := testPeer(t)
	path, digest := buildExtensionFixture(t)
	f := newMemoryFixture(t)
	p := testMCPPolicy(f)
	names := []string{"echo"}
	uris := []string{"ui://fixture/page"}
	p.Connections["remote"] = MCPConnection{URL: peer.URL, BearerEnv: "LLMGW_TEST_PEER", Users: []string{"alice"}, Tools: names, Resources: uris, Prompts: []string{"hint"}, Relay: true, Apps: map[string]string{uris[0]: extension.Digest([]byte("<p>hello</p>"))}}
	p.Connections["local"] = MCPConnection{Executable: path, SHA256: digest, Args: []string{"mcp"}, Tools: names, Users: []string{"alice"}}
	phone := f.issue("alice", "phone", false)
	stop := f.start()
	request := func(key, action string, in mcpInput, status int) string {
		t.Helper()
		data, _ := f.request(key, "POST", "/v1/mcp/"+action, string(planJSON(in)), "", status)
		return data
	}
	s := mcpSelection{Connection: "remote", Tools: names, Resources: uris, Prompts: []string{"hint"}, Relay: true}
	request(f.bob, "review", mcpInput{mcpSelection: s}, 403)
	request(f.alice, "grant", mcpInput{mcpSelection: s}, 412)
	id := testLease(t, f, f.alice, s)
	local := testLease(t, f, f.alice, mcpSelection{Connection: "local", Tools: names})
	in := mcpInput{Grant: id, Name: "remote__echo", Arguments: json.RawMessage(`{}`)}
	request(phone, "call", in, 404)
	request(f.alice, "health", in, 200)
	for action, expected := range map[string]string{"discover": "remote__echo", "call": "http-result", "read": "hello", "prompt": "fixture-prompt"} {
		check := in
		if action == "read" {
			check.Name = uris[0]
		}
		if action == "prompt" {
			check.Name = "hint"
		}
		if !strings.Contains(request(f.alice, action, check, 200), expected) {
			t.Fatalf("missing %s", expected)
		}
	}
	if !strings.Contains(scopedRequest(t, f, f.alice, id, "tools/call", `{"name":"remote__echo","arguments":{}}`), "http-result") {
		t.Fatal("relay failed")
	}
	in.Grant = local
	request(f.alice, "call", in, 403)
	in.Name = "local__echo"
	if !strings.Contains(request(f.alice, "call", in, 200), "stdio") {
		t.Fatal("missing stdio reply")
	}
	in.Arguments = json.RawMessage(`{"exit":true}`)
	request(f.alice, "call", in, 502)
	h := f.server.Config.Handler.(*Handler)
	waitFor := func(id string) {
		t.Helper()
		for deadline := time.Now().Add(3 * time.Second); time.Now().Before(deadline); {
			h.mcp.mu.Lock()
			g := h.mcp.grants[id]
			h.mcp.mu.Unlock()
			if g == nil {
				return
			}
			time.Sleep(time.Millisecond)
		}
		t.Fatal("disconnected grant not removed")
	}
	waitFor(local)
	h.mcp.mu.Lock()
	g := h.mcp.grants[id]
	h.mcp.mu.Unlock()
	if _, err := g.app(t.Context(), p.Connections["remote"]); err == nil {
		t.Fatal("missing app selection accepted")
	}
	ctx, cancel := context.WithTimeout(t.Context(), 50*time.Millisecond)
	defer cancel()
	_, err := g.operate(ctx, "call", mcpInput{Name: "remote__echo", Arguments: json.RawMessage(`{"wait":true}`)})
	if err == nil || ctx.Err() == nil {
		t.Fatal("remote call did not cancel")
	}
	request(f.alice, "revoke", mcpInput{Grant: id}, 204)
	waitFor(id)
	stop()
	p.Timeout, p.TTL = units.Duration(100*time.Millisecond), units.Duration(150*time.Millisecond)
	f.start()
	base, _ := createConversation(t, f, `{}`)
	short := testLease(t, f, f.alice, mcpSelection{Sessions: []string{filepath.Base(base)}})
	time.Sleep(200 * time.Millisecond)
	request(f.alice, "revoke", mcpInput{Grant: short}, 404)
}

func TestMCPScopedSelection(t *testing.T) {
	f := newMemoryFixture(t)
	p := testMCPPolicy(f)
	cfg, _ := managedToolFixture(t)
	buildWASIFixture(t, cfg.ManagedTools)
	f.config.ManagedTools = cfg.ManagedTools
	echo := f.config.ManagedTools.Tools["echo"]
	echo.Users = []string{"alice"}
	f.config.ManagedTools.Tools["echo"] = echo
	f.config.ListenerAccess.Users["alice"] = append(f.config.ListenerAccess.Users["alice"], scopeToolsRead, scopeToolsInvoke)
	p.ExportTools = []string{"echo"}
	f.start()
	a, tag := createConversation(t, f, `{}`)
	b, _ := createConversation(t, f, `{}`)
	f.request(f.alice, "POST", a+"/turns", `{"id":"one","user":"selected"}`, tag, 200)
	s := mcpSelection{Sessions: []string{filepath.Base(a)}}
	f.request(f.bob, "POST", "/v1/mcp/review", string(planJSON(s)), "", 403)
	s.Tools = []string{"echo"}
	id := testLease(t, f, f.alice, s)
	list := scopedRequest(t, f, f.alice, id, "resources/list", `{}`)
	if !strings.Contains(list, filepath.Base(a)) || strings.Contains(list, filepath.Base(b)) {
		t.Fatal("unexpected export list")
	}
	got := scopedRequest(t, f, f.alice, id, "resources/read", `{"uri":"llmgw://sessions/`+filepath.Base(a)+`"}`)
	if !strings.Contains(got, "selected") || strings.Contains(got, "cursor") {
		t.Fatal("incorrect public transcript")
	}
	got = scopedRequest(t, f, f.alice, id, "tools/call", `{"name":"echo","arguments":{"args":{"text":"wasm-check"}}}`)
	if !strings.Contains(got, "wasm-check") {
		t.Fatalf("WASI call: %s", got)
	}
}

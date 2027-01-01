package gateway

import (
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/modelcontextprotocol/go-sdk/mcp"
	"golang.org/x/oauth2"
)

func TestMCPResources(t *testing.T) {
	config, options := managedToolFixture(t)
	config.Runtime.RequestBytes = 8192
	policy := config.ManagedTools
	policy.MCPResources = true
	buildWASIFixture(t, policy)
	users := config.ListenerAccess.Users
	for _, user := range []string{"alice", "other"} {
		users[user] = append(users[user], scopeMCPRead)
	}

	users["catalog"] = []string{scopeMCPRead}
	issue := func(user string, rotate bool) string {
		t.Helper()
		key, err := options.Keys.IssueFor(user, "mcp", 0, rotate)
		if err != nil {
			t.Fatal(err)
		}

		return string(key)
	}
	alice := issue("alice", false)
	other := issue("other", false)
	server := httptest.NewUnstartedServer(nil)
	defer server.Close()
	config.Listen = server.Listener.Addr().String()
	handler, err := NewWithOptions(config, options)
	if err != nil {
		t.Fatal(err)
	}

	defer handler.Close()
	server.Config.Handler = handler
	server.Start()
	endpoint := server.URL + "/mcp"
	const list = `{"jsonrpc":"2.0","id":1,"method":"resources/list","params":{}}`
	request := func(token, method, body string, status int, headers ...string) string {
		t.Helper()
		req, err := http.NewRequestWithContext(t.Context(), method, endpoint, strings.NewReader(body))
		if err != nil {
			t.Fatal(err)
		}

		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Accept", "application/json, text/event-stream")
		req.Header.Set("MCP-Protocol-Version", "2025-11-25")
		if token != "" {
			req.Header.Set("Authorization", "Bearer "+token)
		}

		for _, header := range headers {
			req.Header.Set(header, "untrusted")
		}

		response, err := server.Client().Do(req)
		if err != nil {
			t.Fatal(err)
		}

		defer response.Body.Close()
		data, err := io.ReadAll(response.Body)
		if err != nil || response.StatusCode != status || response.Header.Get("Cache-Control") != "no-store" ||
			response.Header.Get("Mcp-Session-Id") != "" || strings.Contains(response.Header.Get("Content-Type"), "event-stream") {
			t.Fatalf("%s: unexpected MCP reply %d (expected %d), cache %q, session %t, type %q: %s",
				method,
				response.StatusCode,
				status,
				response.Header.Get("Cache-Control"),
				response.Header.Get("Mcp-Session-Id") != "",
				response.Header.Get("Content-Type"),
				data)
		}

		for _, private := range []string{"echo.wasm", "alice", "reader", "can_invoke", policy.Tools["echo"].SHA256} {
			if strings.Contains(string(data), private) {
				t.Fatal("unexpected internal metadata in resource catalog")
			}
		}

		return string(data)
	}
	request("", "POST", list, 401)
	request(issue("reader", false), "POST", list, 403)
	request(issue("catalog", false), "POST", list, 403)
	request(alice, "GET", "", 405)
	request(alice, "DELETE", "", 405)
	request(alice, "POST", list+strings.Repeat(" ", int(config.Runtime.RequestBytes)), 413)
	for _, header := range []string{"Origin", "Sec-Fetch-Site", "Forwarded", "Mcp-Session-Id", "Last-Event-ID"} {
		request(alice, "POST", list, 403, header)
	}

	const uri = "llmgw://tools/echo"
	if !strings.Contains(request(alice, "POST", list, 200), uri) || strings.Contains(request(other, "POST", list, 200), "echo") {
		t.Fatal("incorrect per-user MCP discovery")
	}

	for _, method := range []string{"prompts/list", "resources/subscribe"} {
		body := `{"jsonrpc":"2.0","id":2,"method":"` + method + `","params":{"uri":"` + uri + `"}}`
		if reply := request(alice, "POST", body, 200); !strings.Contains(reply, `"error"`) || strings.Contains(reply, "Echo text") {
			t.Fatal("unavailable method did not fail", method)
		}
	}

	connect := func(token string) *mcp.ClientSession {
		t.Helper()
		client := mcp.NewClient(&mcp.Implementation{Name: "catalog-test", Version: "1"}, nil)
		httpClient := &http.Client{Transport: &oauth2.Transport{
			Base: server.Client().Transport, Source: oauth2.StaticTokenSource(&oauth2.Token{AccessToken: token}),
		}}
		session, err := client.Connect(t.Context(), &mcp.StreamableClientTransport{
			Endpoint: endpoint, HTTPClient: httpClient, DisableStandaloneSSE: true, MaxRetries: -1,
		}, nil)
		if err != nil {
			t.Fatal(err)
		}

		return session
	}
	client := connect(alice)
	defer client.Close()
	capabilities := client.InitializeResult().Capabilities
	if capabilities.Resources == nil || capabilities.Resources.Subscribe || capabilities.Resources.ListChanged ||
		capabilities.Tools != nil || capabilities.Logging != nil || capabilities.Prompts != nil {
		t.Fatal("server advertised more than read-only resources")
	}

	resources, err := client.ListResources(t.Context(), nil)
	if err != nil || resources.CacheScope != "private" || resources.TTLMs != 0 || len(resources.Resources) != 1 || resources.Resources[0].URI != uri {
		t.Fatal("official client catalog mismatch", err)
	}

	read := &mcp.ReadResourceParams{URI: uri}
	result, err := client.ReadResource(t.Context(), read)
	if err != nil || result.CacheScope != "private" || result.TTLMs != 0 || len(result.Contents) != 1 || result.Contents[0].Text != "Echo text" || result.Contents[0].MIMEType != "text/plain" {
		t.Fatal("official client did not receive the text description", err)
	}

	if _, err := client.ListTools(t.Context(), nil); err == nil {
		t.Fatal("tools/list was available")
	}

	if _, err := client.CallTool(t.Context(), &mcp.CallToolParams{Name: "echo", Arguments: map[string]string{"text": "test"}}); err == nil {
		t.Fatal("tools/call was available")
	}

	foreign := connect(other)
	defer foreign.Close()
	if _, err := foreign.ReadResource(t.Context(), read); err == nil {
		t.Fatal("unlisted user could read description by URI")
	}

	replacement := issue("alice", true)
	if _, err := client.ReadResource(t.Context(), read); err == nil {
		t.Fatal("client retained access after key rotation")
	}

	request(alice, "POST", list, 401)
	request(replacement, "POST", list, 200)
}

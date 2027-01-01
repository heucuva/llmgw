package gateway

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/heucuva/llmgw/internal/units"
)

func managedToolFixture(t *testing.T) (Config, Options) {
	t.Helper()
	config := DefaultConfig()
	keys := testVault(t, &config)
	config.ListenerAccess = &ListenerAccess{Users: map[string][]string{
		"alice": {scopeToolsRead, scopeToolsInvoke}, "reader": {scopeToolsRead}, "other": {scopeToolsRead, scopeToolsInvoke},
	}}
	config.ManagedTools = &ManagedToolPolicy{
		MaxConcurrent: 1, ModuleBytes: 4096, MemoryBytes: wasmPageBytes, InputBytes: 128, OutputBytes: 64, Timeout: units.Duration(time.Second),
		Tools: map[string]ManagedTool{"echo": {
			Module: filepath.Join(t.TempDir(), "echo.wasm"), SHA256: strings.Repeat("a", 64), Description: "Echo text", Users: []string{"alice", "reader"},
		}},
	}
	return config, Options{Keys: keys}
}

func buildWASIFixture(t *testing.T, policy *ManagedToolPolicy) {
	t.Helper()
	tool := policy.Tools["echo"]
	build := exec.CommandContext(t.Context(), "go", "build", "-o", tool.Module, "./testdata/wasi")
	build.Env = append(os.Environ(), "GOOS=wasip1", "GOARCH=wasm", "CGO_ENABLED=0")
	if output, err := build.CombinedOutput(); err != nil {
		t.Fatalf("build WASI fixture: %v: %s", err, output)
	}

	data, err := os.ReadFile(tool.Module)
	if err != nil {
		t.Fatal(err)
	}

	digest := sha256.Sum256(data)
	tool.SHA256 = hex.EncodeToString(digest[:])
	policy.Tools["echo"] = tool
	policy.MemoryBytes = 64 << 20
	policy.ModuleBytes = units.ByteSize(len(data))
	policy.Timeout = units.Duration(5 * time.Second)
}

func TestExtensionInspection(t *testing.T) {
	config, _ := managedToolFixture(t)
	policy := config.ManagedTools
	buildWASIFixture(t, policy)
	tool := policy.Tools["echo"]
	inspection := ExtensionInspection{
		Manifest: tool.Module + ".json", Module: tool.Module,
		ModuleBytes: int64(policy.ModuleBytes), MemoryBytes: int64(policy.MemoryBytes),
	}
	manifest := extensionManifest{
		APIVersion: "llmgw.extension.v1", Name: "echo", Revision: 1, Capability: "wasi-text-filter",
		Description: tool.Description, ModuleSHA256: tool.SHA256,
	}
	data, err := json.Marshal(manifest)
	if err != nil {
		t.Fatal(err)
	}

	write := func(text string) ExtensionInspection {
		t.Helper()
		if err := os.WriteFile(inspection.Manifest, []byte(text), 0600); err != nil {
			t.Fatal(err)
		}

		options := inspection
		options.ManifestBytes = int64(len(text))
		digest := sha256.Sum256([]byte(text))
		options.SHA256 = hex.EncodeToString(digest[:])
		return options
	}
	valid := write(string(data))
	preview, err := valid.Inspect(t.Context())
	if err != nil || preview.Manifest != manifest || preview.ManifestSHA256 != valid.SHA256 || len(preview.Tools) != 1 {
		t.Fatal("missing extension metadata", err)
	}

	registration := preview.Tools["echo"]
	if registration.Module != tool.Module || registration.SHA256 != tool.SHA256 || registration.Description != tool.Description || len(registration.Users) != 0 {
		t.Fatal("incorrect registration or implicit users")
	}

	for _, mutate := range []func(*ExtensionInspection){
		func(options *ExtensionInspection) { options.SHA256 = strings.Repeat("0", 64) },
		func(options *ExtensionInspection) { options.ManifestBytes-- },
		func(options *ExtensionInspection) { options.ModuleBytes-- },
		func(options *ExtensionInspection) { options.MemoryBytes-- },
		func(options *ExtensionInspection) { options.Module = "relative.wasm" },
		func(options *ExtensionInspection) { options.Manifest = "relative.json" },
	} {
		invalid := valid
		mutate(&invalid)
		if preview, err := invalid.Inspect(t.Context()); err == nil || preview != nil {
			t.Fatal("accepted invalid inspection settings")
		}
	}

	text := string(data)
	for _, invalid := range []string{
		strings.Replace(text, "llmgw.extension.v1", "llmgw.extension.v2", 1),
		strings.Replace(text, "wasi-text-filter", "host", 1),
		strings.Replace(text, `"revision":1`, `"revision":0`, 1),
		strings.Replace(text, `"name"`, `"Name"`, 1),
		strings.Replace(text, tool.SHA256, strings.Repeat("0", 64), 1),
		`{"name":"other",` + text[1:],
		`{"users":["alice"],` + text[1:],
		`{"module":"other.wasm",` + text[1:],
		text + `{}`,
	} {
		if preview, err := write(invalid).Inspect(t.Context()); err == nil || preview != nil {
			t.Fatal("accepted invalid extension", invalid)
		}
	}

	write("!")
	if _, err := valid.Inspect(t.Context()); err == nil || !strings.Contains(err.Error(), "checksum mismatch") {
		t.Fatal("parsed an unverified manifest", err)
	}

	write(text)
	if err := os.WriteFile(tool.Module, []byte("changed"), 0600); err != nil {
		t.Fatal(err)
	}

	if _, err := valid.Inspect(t.Context()); err == nil || !strings.Contains(err.Error(), "checksum mismatch") {
		t.Fatal("accepted a replaced module", err)
	}
}

func TestManagedWASI(t *testing.T) {
	config, _ := managedToolFixture(t)
	policy := config.ManagedTools
	if _, err := newManagedRuntime(t.Context(), *policy); err == nil {
		t.Fatal("accepted missing module")
	}

	buildWASIFixture(t, policy)
	policy.OutputBytes = 4
	tools, err := newManagedRuntime(t.Context(), *policy)
	if err != nil {
		t.Fatal(err)
	}

	policy.Tools["echo"].Users[0] = "other"
	if _, _, err := tools.invoke(t.Context(), "echo", "other", "ignored"); err != errToolMissing {
		t.Fatal("registration changed after startup")
	}

	if err := os.WriteFile(policy.Tools["echo"].Module, []byte("changed"), 0600); err != nil {
		t.Fatal(err)
	}

	if _, err := newManagedRuntime(t.Context(), *policy); err == nil || !strings.Contains(err.Error(), "checksum mismatch") {
		t.Fatal("accepted modified module")
	}

	for _, test := range []struct {
		input, want string
		truncated   bool
		failure     error
	}{
		{"abcd", "abcd", false, nil}, {"abc\u20ac", "abc", true, nil}, {"a", "a", false, nil},
		{"invalid", "", false, errToolFailed}, {"fail", "", false, errToolFailed},
	} {
		text, truncated, err := tools.invoke(t.Context(), "echo", "alice", test.input)
		if err != test.failure || text != test.want || truncated != test.truncated {
			t.Fatalf("input %q: %q truncated=%t err=%v",
				test.input,
				text,
				truncated,
				err)
		}
	}

	ctx, cancel := context.WithTimeout(t.Context(), 300*time.Millisecond)
	defer cancel()
	if _, _, err := tools.invoke(ctx, "echo", "alice", "wait"); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatal("did not stop on deadline", err)
	}

	if text, _, err := tools.invoke(t.Context(), "echo", "alice", "ok"); err != nil || text != "ok" {
		t.Fatal("guest state or capacity carried over after cancellation", err)
	}

	active, release, err := tools.reserve(t.Context(), new(toolOutput))
	if err != nil {
		t.Fatal(err)
	}

	if _, _, err := tools.invoke(t.Context(), "echo", "alice", "over capacity"); err != errToolBusy {
		release()
		t.Fatal("concurrency cap not enforced", err)
	}

	closed := make(chan error, 1)
	go func() { closed <- tools.close() }()
	<-active.Done()
	release()
	if err := <-closed; err != nil || !errors.Is(active.Err(), context.Canceled) {
		t.Fatal("shutdown failed to cancel active job", err)
	}

	if _, _, err := tools.invoke(t.Context(), "echo", "alice", "after shutdown"); err != errToolBusy {
		t.Fatal("closed runtime accepted work")
	}
}

func TestManagedToolHTTP(t *testing.T) {
	config, options := managedToolFixture(t)
	server := httptest.NewUnstartedServer(nil)
	defer server.Close()
	config.Listen = server.Listener.Addr().String()
	issue := func(user string) string {
		t.Helper()
		key, err := options.Keys.IssueFor(user, "client", 0, false)
		if err != nil {
			t.Fatal(err)
		}

		return string(key)
	}
	alice, reader, other := issue("alice"), issue("reader"), issue("other")
	disabled := config
	disabled.ManagedTools = nil
	ordinary, err := NewWithOptions(disabled, options)
	if err != nil {
		t.Fatal(err)
	}

	const invoke = "/tools/invoke"
	const input = `{"tool":"echo","args":{"text":"hello"}}`
	if response := assistantCall(ordinary, alice, "POST", invoke, input, ""); response.Code != 404 {
		t.Fatal("managed tools enabled by default")
	}

	ordinary.Close()
	if _, err := NewWithOptions(config, options); err == nil {
		t.Fatal("missing module did not prevent startup")
	}

	buildWASIFixture(t, config.ManagedTools)
	config.ManagedTools.OutputBytes = 4
	handler, err := NewWithOptions(config, options)
	if err != nil {
		t.Fatal(err)
	}

	defer handler.Close()
	server.Config.Handler = handler
	server.Start()
	request := func(key, path, body, forbiddenHeader string, status int) string {
		t.Helper()
		method := http.MethodGet
		if body != "" {
			method = http.MethodPost
		}

		req, err := http.NewRequestWithContext(t.Context(), method, server.URL+path, strings.NewReader(body))
		if err != nil {
			t.Fatal(err)
		}

		if key != "" {
			req.Header.Set("Authorization", "Bearer "+key)
		}

		if forbiddenHeader != "" {
			req.Header.Set(forbiddenHeader, "test")
		}

		response, err := server.Client().Do(req)
		if err != nil {
			t.Fatal(err)
		}

		defer response.Body.Close()
		data, err := io.ReadAll(response.Body)
		if err != nil || response.StatusCode != status || response.Header.Get("Cache-Control") != "no-store" {
			t.Fatalf("%s: HTTP %d, want %d, or unexpected cache behavior",
				path,
				response.StatusCode,
				status)
		}

		for _, private := range []string{"echo.wasm", "alice", "reader", "private diagnostic", config.ManagedTools.Tools["echo"].SHA256} {
			if strings.Contains(string(data), private) {
				t.Fatal("unexpected internal tool metadata")
			}
		}

		return string(data)
	}
	request("", invoke, input, "", 401)
	request(alice, "/mcp", `{}`, "", 404)
	for _, header := range []string{"Origin", "Sec-Fetch-Site", "X-Forwarded-For"} {
		request(alice, invoke, input, header, 403)
	}

	request(alice, invoke+"?extra=1", input, "", 403)
	request(reader, invoke, input, "", 403)
	request(other, invoke, input, "", 404)
	request(other, "/v1/tools/echo", "", "", 404)
	if strings.Contains(request(other, "/v1/tools", "", "", 200), "echo") {
		t.Fatal("unlisted user saw tool")
	}

	if !strings.Contains(request(reader, "/v1/tools/echo", "", "", 200), `"can_invoke":false`) ||
		!strings.Contains(request(alice, "/v1/tools/search", `{"query":"TEXT"}`, "", 200), `"input_schema"`) ||
		strings.Contains(request(alice, "/v1/tools/search", `{"query":"unknown"}`, "", 200), "echo") {
		t.Fatal("wrong search results or discovery permissions")
	}

	request(alice, invoke, `{"tool":"echo","args":{"text":"ok","path":"local"}}`, "", 400)
	request(alice, invoke, strings.Replace(input, "hello", strings.Repeat("a", 129), 1), "", 413)
	request(alice, invoke, strings.Replace(input, "hello", "fail", 1), "", 502)
	var result struct {
		Result    string
		Truncated bool
	}
	if json.Unmarshal([]byte(request(alice, invoke, input, "", 200)), &result) != nil || result.Result != "hell" || !result.Truncated {
		t.Fatal("missing bounded tool result")
	}
}

func TestManagedToolPolicy(t *testing.T) {
	config, _ := managedToolFixture(t)
	config.ListenerAccess.Users["alice"] = append(config.ListenerAccess.Users["alice"], scopeMCPRead)
	disabled := config
	resources := *config.ManagedTools
	resources.MCPResources = true
	config.ManagedTools = &resources
	if disabled.ManagedTools.MCPResources || profileDiff(disabled, config).State != "restart" {
		t.Fatal("MCP catalog must be opt-in and require restart")
	}

	for _, ext := range []string{".json", ".yaml"} {
		path := filepath.Join(t.TempDir(), "tools"+ext)
		config.ExplicitDefaults = ext == ".yaml"
		if err := config.Save(path); err != nil {
			t.Fatal(err)
		}

		loaded, err := Load(path)
		if err != nil || !reflect.DeepEqual(config.ManagedTools, loaded.ManagedTools) || !reflect.DeepEqual(config.ListenerAccess, loaded.ListenerAccess) {
			t.Fatal("tool registration did not round trip", err)
		}
	}

	for _, change := range []func(*ManagedToolPolicy){
		func(policy *ManagedToolPolicy) { policy.Timeout = 0 },
		func(policy *ManagedToolPolicy) { policy.MaxConcurrent = 0 },
		func(policy *ManagedToolPolicy) { policy.MemoryBytes++ },
		func(policy *ManagedToolPolicy) { policy.ModuleBytes = 0 },
		func(policy *ManagedToolPolicy) { policy.OutputBytes = 0 },
		func(policy *ManagedToolPolicy) { policy.InputBytes = 0 },
		func(policy *ManagedToolPolicy) { policy.Tools = nil },
	} {
		invalid := *config.ManagedTools
		change(&invalid)
		if invalid.validate(config.ListenerAccess) == nil {
			t.Fatal("accepted incomplete tool limits")
		}
	}

	for _, change := range []func(*ManagedTool){
		func(tool *ManagedTool) { tool.Module = "relative.wasm" },
		func(tool *ManagedTool) { tool.SHA256 = strings.Repeat("x", 64) },
		func(tool *ManagedTool) { tool.Users = []string{"unknown"} },
		func(tool *ManagedTool) { tool.Users = []string{"alice", "alice"} },
	} {
		invalid := *config.ManagedTools
		tool := invalid.Tools["echo"]
		change(&tool)
		invalid.Tools = map[string]ManagedTool{"echo": tool}
		if invalid.validate(config.ListenerAccess) == nil {
			t.Fatal("accepted invalid module or user")
		}
	}
}

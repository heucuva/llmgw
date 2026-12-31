package console

import (
	"bytes"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/heucuva/llmgw/internal/adminauth"
	"github.com/heucuva/llmgw/internal/apikey"
	"github.com/heucuva/llmgw/internal/gateway"
	"github.com/heucuva/llmgw/internal/workflow"
)

const testHost = "127.0.0.1:8081"

func TestInferenceWorkflows(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "profile.yaml")
	config := gateway.DefaultConfig()
	config.APIKeys = &apikey.Config{Vault: filepath.Join(dir, "keys"), UnlockFile: filepath.Join(dir, "unlock")}
	if err := config.APIKeys.Init(nil); err != nil {
		t.Fatal(err)
	}
	store, err := config.APIKeys.Open(nil)
	if err != nil {
		t.Fatal(err)
	}

	model := httptest.NewServer(http.HandlerFunc(func(out http.ResponseWriter, req *http.Request) {
		if req.Header.Get("Authorization") != "" || req.Header.Get(gateway.WorkflowHeader) != "" || req.Header.Get("X-LLMGW-Key") != "" || req.Header.Get("X-LLMGW-Key-Name") != "" {
			t.Error("admin controls reached upstream")
		}

		if strings.HasPrefix(req.URL.Path, "/classifier/") {
			io.WriteString(out, `{"choices":[{"message":{"content":"{\"category\":\"factual-qa\"}"}}]}`)
			return
		}

		io.WriteString(out, `{"choices":[{"message":{"role":"assistant","content":"private response"},"finish_reason":"stop"}]}`)
	}))
	defer model.Close()
	config.Model("classifier").BaseURL = model.URL + "/classifier"
	config.Model(gateway.DefaultName).BaseURL = model.URL
	if err := config.Save(path); err != nil {
		t.Fatal(err)
	}
	config, err = gateway.Load(path)
	if err != nil {
		t.Fatal(err)
	}
	handler, err := gateway.NewWithOptions(config, gateway.Options{Keys: store})
	if err != nil {
		t.Fatal(err)
	}
	defer handler.Close()
	console, key := New(testHost, path, handler, store, config.APIKeys, time.ParseDuration)
	applied := make(chan bool, 1)
	console.Profiles = gateway.WatchProfile(handler, path, nil, func(change gateway.ProfileChange) {
		if change.State == "applied" || change.State == "failed" {
			applied <- change.State == "applied"
		}
	})
	go console.Profiles.Run(t.Context(), nil)
	var listener, selection string
	request := func(method, suffix, body, auth, revision string, want int) *httptest.ResponseRecorder {
		t.Helper()
		req := httptest.NewRequest(method, "http://"+testHost+"/api/inference-workflows"+suffix, strings.NewReader(body))
		req.Header.Set("Authorization", "Bearer "+auth)
		req.Header.Set("If-Match", revision)
		if listener != "" {
			req.Header.Set("X-LLMGW-Key", listener)
		}

		if selection != "" {
			req.Header.Set("X-LLMGW-Key-Name", selection)
		}

		out := httptest.NewRecorder()
		console.ServeHTTP(out, req)
		if out.Code != want {
			t.Fatalf("%s %s: %d %s", method, suffix, out.Code, out.Body.String())
		}
		return out
	}
	request("GET", "", "", "not-an-admin", "", 401)
	initial := request("GET", "", "", key, "", 200)
	if !strings.Contains(initial.Body.String(), `"name":"agent"`) || strings.Contains(initial.Body.String(), config.APIKeys.Vault) {
		t.Fatal("expected only inference workflow settings")
	}

	var catalog gateway.WorkflowLibrary
	if json.Unmarshal(initial.Body.Bytes(), &catalog) != nil || len(catalog.DefaultSteps) != 4 || catalog.DefaultSteps[2].Type != "execute" {
		t.Fatal("expected the agent pipeline as the editable template")
	}

	version := initial.Header().Get("ETag")
	request("PUT", "", `{"action":"create","name":"bad","definition":{"steps":[{"name":"cmd","type":"shell"}]}}`, key, version, 422)
	change := `{"action":"edit","name":"agent","definition":{"steps":[{"name":"answer","type":"direct","workload":"simple"}]}}`
	updated := request("PUT", "", change, key, version, 200)
	select {
	case ok := <-applied:
		if !ok {
			t.Fatal("workflow reload failed")
		}
	case <-time.After(5 * time.Second):
		t.Fatal("workflow reload timed out", updated.Body.String())
	}
	request("PUT", "", change, key, version, 412)
	stale := httptest.NewRequest("POST", "http://"+testHost+"/api/chat", strings.NewReader(`{"messages":[{"role":"user","content":"stale"}]}`))
	stale.Header.Set("Authorization", "Bearer "+key)
	stale.Header.Set("If-Match", version)
	rejected := httptest.NewRecorder()
	console.ServeHTTP(rejected, stale)
	if rejected.Code != http.StatusConflict {
		t.Fatal("stale chat not rejected", rejected.Code)
	}

	version = updated.Header().Get("ETag")
	const prompt = `{"name":"agent","prompt":"private question"}`
	request("POST", "/run", prompt, key, version, 401)
	listener = "invalid"
	request("POST", "/run", prompt, key, version, 401)
	token, err := store.IssueFor("test", "editor", time.Hour, false)
	if err != nil {
		t.Fatal(err)
	}

	listener = string(token)
	result := request("POST", "/run", prompt, key, version, 200)
	var run gateway.WorkflowResult
	if json.Unmarshal(result.Body.Bytes(), &run) != nil || run.Output != "private response" || run.State != "completed" {
		t.Fatal(result.Body.String())
	}
	list := request("GET", "/runs", "", key, "", 200)
	if !strings.Contains(list.Body.String(), run.ID) || strings.Contains(list.Body.String(), "private question") {
		t.Fatal("unexpected history summary", list.Body.String())
	}
	restored := request("GET", "/runs/"+run.ID, "", key, "", 200)
	if restored.Body.String() != result.Body.String() {
		t.Fatal("saved result changed")
	}

	selection = "test/editor"
	request("POST", "/run", prompt, key, version, 401)
	listener = ""
	request("POST", "/run", prompt, "not-an-admin", version, 401)
	request("POST", "/run", prompt, key, version, 200)
	selection = "other/editor"
	request("POST", "/run", prompt, key, version, 401)
	if _, err := store.IssueFor("other", "editor", time.Hour, false); err != nil {
		t.Fatal(err)
	}

	request("POST", "/run", prompt, key, version, 200)
	if last := console.lastListener(); last.Username != "other" || last.Name != "editor" {
		t.Fatal("did not remember the correct listener namespace")
	}

	if _, err := store.IssueFor("expired", "editor", time.Nanosecond, false); err != nil {
		t.Fatal(err)
	}

	selection = "expired/editor"
	request("POST", "/run", prompt, key, version, 401)
	config, err = gateway.Load(path)
	if err != nil {
		t.Fatal(err)
	}

	for _, selectable := range []bool{true, false} {
		customPath := filepath.Join(t.TempDir(), "settings.json")
		config.Admin = &adminauth.Config{Mode: adminauth.Ephemeral, AllowListenerSelection: new(selectable), RememberListener: new(false), ConsoleSettingsFile: customPath}
		active, err := gateway.NewWithOptions(config, gateway.Options{Keys: store})
		if err != nil {
			t.Fatal(err)
		}
		defer active.Close()

		console, key = New(testHost, path, active, store, config.APIKeys, time.ParseDuration)
		selection, listener = "test/editor", ""
		preference := httptest.NewRequest("PUT", "http://"+testHost+"/api/keys/selection", nil)
		preference.Header.Set("Authorization", "Bearer "+key)
		preference.Header.Set("X-LLMGW-Key-Name", selection)
		denied := httptest.NewRecorder()
		console.ServeHTTP(denied, preference)
		if denied.Code != http.StatusForbidden {
			t.Fatal("preference save accepted with remembering disabled", denied.Code)
		}

		if selectable {
			request("POST", "/run", prompt, key, version, 200)
		} else {
			request("POST", "/run", prompt, key, version, 401)
		}

		selection, listener = "", string(token)
		request("POST", "/run", prompt, key, version, 200)
		if _, err := os.Stat(customPath); !os.IsNotExist(err) || console.lastListener().Name != "" {
			t.Fatal("remember_listener false did not disable preference storage")
		}
	}
}

func TestConsoleChatWorkflow(t *testing.T) {
	const conversation = `{"inputs":{"tier":"high"},"messages":[{"role":"user","content":"first"},{"role":"assistant","content":"previous"},{"role":"user","content":"follow up"}]}`
	model := httptest.NewServer(http.HandlerFunc(func(out http.ResponseWriter, req *http.Request) {
		var body struct {
			Inputs   json.RawMessage
			Messages []struct{ Role, Content string }
			Stream   bool
		}
		if err := json.NewDecoder(req.Body).Decode(&body); err != nil || !body.Stream || len(body.Messages) != 3 || body.Messages[1].Content != "previous" {
			t.Error("missing streamed conversation context", err)
		}

		if body.Inputs != nil || req.Header.Get(gateway.WorkflowHeader) != "" || req.Header.Get("Authorization") != "" {
			t.Error("console credentials or controls reached the worker")
		}

		out.Header().Set("Content-Type", "text/event-stream")
		io.WriteString(out, "data: {\"choices\":[{\"delta\":{\"content\":\"ok\"},\"finish_reason\":\"stop\"}]}\n\ndata: [DONE]\n\n")
	}))
	defer model.Close()
	config := gateway.DefaultConfig()
	config.Model(gateway.DefaultName).BaseURL = model.URL
	config.Model("classifier").BaseURL = model.URL
	config.Router.Default = "agent"
	for _, disabled := range []bool{false, true} {
		if disabled {
			config.Workflows = map[string]gateway.WorkflowDefinition{"chat": {Disabled: true}}
		}

		handler, err := gateway.New(config)
		if err != nil {
			t.Fatal(err)
		}
		defer handler.Close()
		web, key := New(testHost, filepath.Join(t.TempDir(), "test.yaml"), handler, nil, nil, time.ParseDuration)
		req := httptest.NewRequest("POST", "http://"+testHost+"/api/chat", strings.NewReader(conversation))
		req.Header.Set("Authorization", "Bearer "+key)
		req.Header.Set(gateway.WorkflowHeader, "agent")
		out := httptest.NewRecorder()
		web.ServeHTTP(out, req)
		if disabled {
			if out.Code != http.StatusBadRequest {
				t.Fatal("disabled chat silently fell back", out.Code)
			}
		} else if out.Code != http.StatusOK || out.Header().Get(gateway.WorkflowHeader) != "chat" || out.Header().Get(gateway.PoolHeader) != "complex" || !strings.Contains(out.Body.String(), "[DONE]") {
			t.Fatal("expected built-in Chat high tier", out.Code, out.Body.String())
		}

		public := httptest.NewRequest("POST", "/v1/"+gateway.ChatAPI, strings.NewReader(conversation))
		public.Header.Set(gateway.WorkflowHeader, "chat")
		reply := httptest.NewRecorder()
		handler.ServeHTTP(reply, public)
		if reply.Code != http.StatusBadRequest {
			t.Fatal("public listener bypassed workflow allowlist")
		}
	}
}

func TestWorkflowApproval(t *testing.T) {
	project, dir := t.TempDir(), t.TempDir()
	config := gateway.DefaultConfig()
	handler, err := gateway.NewWithOptions(config, gateway.Options{})
	if err != nil {
		t.Fatal(err)
	}

	defer handler.Close()
	console, key := New(testHost, filepath.Join(dir, "config.json"), handler, nil, nil, time.ParseDuration)
	post := func(path, body, auth string, code int) string {
		t.Helper()
		req := httptest.NewRequest("POST", "http://"+testHost+"/api/workflows/"+path, strings.NewReader(body))
		req.Header.Set("Authorization", "Bearer "+auth)
		out := httptest.NewRecorder()
		console.ServeHTTP(out, req)
		if out.Code != code {
			t.Fatalf("%s: %d %s", path, out.Code, out.Body.String())
		}

		return out.Body.String()
	}
	const input = `{"name":"demo"}`
	post("preview", input, key, 404)
	if err := console.EnableWorkflows(workflow.Options{Directory: project}, time.Minute); err != nil {
		t.Fatal(err)
	}

	post("preview", input, "inference", 401)
	post("preview", `{"name":"demo","run":"echo arbitrary"}`, key, 400)
	if err := os.Mkdir(filepath.Join(dir, "workflows"), 0700); err != nil {
		t.Fatal(err)
	}

	preview := func(value string) string {
		definition := `{"name":"demo","steps":[{"name":"write","type":"shell","run":"echo ` + value + ` >> marker"}]}`
		if err := os.WriteFile(filepath.Join(dir, "workflows", "demo.json"), []byte(definition), 0600); err != nil {
			t.Fatal(err)
		}

		var result struct{ Approval string }
		if err := json.Unmarshal([]byte(post("preview", input, key, 200)), &result); err != nil || result.Approval == "" {
			t.Fatal("no approval", err)
		}

		return `{"approval":"` + result.Approval + `"}`
	}
	stale := preview("first")
	if err := os.WriteFile(filepath.Join(dir, "workflows", "demo.json"), []byte(`{"name":"demo","steps":[{"name":"write","type":"shell","run":"echo changed >> marker"}]}`), 0600); err != nil {
		t.Fatal(err)
	}

	post("run", stale, key, 409)
	expired := preview("second")
	console.workflows.pending.expires = time.Now().Add(-time.Minute)
	post("run", expired, key, 409)
	valid := preview("third")
	if _, err := os.Stat(filepath.Join(project, "marker")); !os.IsNotExist(err) {
		t.Fatal("preview or rejected run created a marker")
	}

	if text := post("run", valid, key, 200); !strings.Contains(text, `"state":"completed"`) {
		t.Fatal(text)
	}

	post("run", valid, key, 409)
	if _, err := os.Stat(filepath.Join(project, "marker")); err != nil {
		t.Fatal(err)
	}
}

func TestConsole(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "test.yaml")
	config := gateway.DefaultConfig()
	config.APIKeys = &apikey.Config{Vault: filepath.Join(dir, "keys"), UnlockFile: filepath.Join(dir, "unlock"), DefaultDuration: "1h"}
	if err := config.APIKeys.Init(nil); err != nil {
		t.Fatal(err)
	}

	store, err := config.APIKeys.Open(nil)
	if err != nil {
		t.Fatal(err)
	}

	generating := make(chan struct{}, 1)
	resume := make(chan struct{})
	model := httptest.NewServer(http.HandlerFunc(func(out http.ResponseWriter, req *http.Request) {
		if req.Header.Get("Authorization") != "" || req.Header.Get("X-LLMGW-Key") != "" || req.Header.Get("X-LLMGW-Key-Name") != "" {
			t.Error("browser credentials reached a model")
		}

		if strings.HasPrefix(req.URL.Path, "/classifier/") {
			io.WriteString(out, `{"choices":[{"message":{"content":"{\"workload\":\"simple\"}"}}]}`)
			return
		}

		select {
		case generating <- struct{}{}:
			<-resume

		case <-resume:
		}

		out.Header().Set("Content-Type", "text/event-stream")
		io.WriteString(out, `data: {"choices":[{"delta":{"content":"sample answer"},"finish_reason":"stop"}]}

data: {"choices":[],"usage":{"prompt_tokens":1000,"prompt_tokens_details":{"cached_tokens":500},"completion_tokens":250}}

data: [DONE]

`)
	}))
	defer model.Close()
	config.Classification.Categories = map[string]gateway.Label{}
	config.Model("classifier").BaseURL = model.URL + "/classifier"
	config.Model(gateway.DefaultName).BaseURL = model.URL + "/worker"
	config.Costs = gateway.CostPolicy{Enabled: true, PerMillion: map[string]gateway.TokenRates{
		gateway.DefaultName: {Input: new(125.0), CachedInput: new(0.0), Output: new(250.0)},
	}}
	if err := config.Save(path); err != nil {
		t.Fatal(err)
	}

	handler, err := gateway.NewWithOptions(config, gateway.Options{Keys: store})
	if err != nil {
		t.Fatal(err)
	}
	defer handler.Close()
	console, key := New(testHost, path, handler, store, config.APIKeys, time.ParseDuration)
	console.Profiles = gateway.WatchProfile(handler, path, nil, nil)
	_, anotherKey := New(testHost, path, handler, store, config.APIKeys, time.ParseDuration)
	request := func(method, route, body, auth string, headers map[string]string, want int) *httptest.ResponseRecorder {
		t.Helper()
		req := httptest.NewRequest(method, "http://"+testHost+route, strings.NewReader(body))
		req.Header.Set("Authorization", "Bearer "+auth)
		for name, value := range headers {
			req.Header.Set(name, value)
		}

		out := httptest.NewRecorder()
		console.ServeHTTP(out, req)
		if out.Code != want || out.Header().Get("Cache-Control") != "no-store" || strings.Contains(out.Body.String(), key) {
			t.Fatalf("unexpected %s %s result: %d", method, route, out.Code)
		}

		return out
	}
	request("GET", "/api/status", "", "", nil, 401)
	request("GET", "/api/status", "", anotherKey, nil, 401)
	request("GET", "/api/cache", "", "", nil, 401)
	request("GET", "/api/cache/missing", "", anotherKey, nil, 401)
	request("GET", "/api/cache", "", key, nil, 200)
	request("GET", "/api/cache/missing", "", key, nil, 404)
	request("GET", "/api/profile", "", key, map[string]string{"Origin": "https://example.org"}, 403)
	status := request("GET", "/api/status", "", key, nil, 200).Body.String()
	if !strings.Contains(status, `"progress":[]`) {
		t.Fatal("expected an empty progress list on the idle console")
	}

	for _, field := range []string{"queue_full", "queue_timeout", "queue_disabled", "pool_inactive", "capacity_recoveries", "gateway_busy", "assignments", "continuations", "retries"} {
		if !strings.Contains(status, `"`+field+`":0`) {
			t.Errorf("missing console status metric %s", field)
		}
	}

	initial := request("GET", "/api/profile", "", key, nil, 200)
	version := map[string]string{"If-Match": initial.Header().Get("ETag")}
	request("PUT", "/api/profile", "listen: invalid", key, version, 422)
	updated := initial.Body.String() + "\n# keep this comment\n"
	request("PUT", "/api/profile", updated, key, version, 200)
	request("PUT", "/api/profile", initial.Body.String(), key, version, 412)
	backups, err := filepath.Glob(path + ".pre-web-*.bak")
	if err != nil || len(backups) != 1 {
		t.Fatal("expected a single backup")
	}

	before, err := os.ReadFile(backups[0])
	if err != nil || !bytes.Equal(before, initial.Body.Bytes()) || request("GET", "/api/profile", "", key, nil, 200).Body.String() != updated {
		t.Fatal("backup or edited profile did not round trip")
	}

	if !strings.Contains(request("GET", "/api/keys", "", key, nil, 200).Body.String(), `"default_duration":"1h"`) {
		t.Fatal("console did not receive the profile's key lifetime")
	}

	const create = `{"action":"create","username":"test","name":"editor"}`
	token := request("POST", "/api/keys", create, key, nil, 200).Body.String()
	request("GET", "/api/status", "", token, nil, 401)
	request("GET", "/api/keys", "", token, nil, 401)
	request("GET", "/api/cache", "", token, nil, 401)
	release := sync.OnceFunc(func() { close(resume) })
	defer release()
	const input = `{"stream":true,"messages":[{"role":"user","content":"private prompt"}]}`
	call := httptest.NewRequest(http.MethodPost, "/v1/"+gateway.ChatAPI, strings.NewReader(input))
	call.Header.Set("Authorization", "Bearer "+token)
	call.Header.Set(gateway.ProgressIDHeader, "39ae4d27-3430-4cc3-9393-b57e1804f905")
	done := make(chan int, 1)
	go func() {
		out := httptest.NewRecorder()
		handler.ServeHTTP(out, call)
		done <- out.Code
	}()
	select {
	case <-generating:
	case code := <-done:
		t.Fatalf("inference ended before the monitor check: HTTP %d", code)
	}

	live := request("GET", "/api/status", "", key, nil, 200).Body.Bytes()
	var snapshot struct {
		Progress []gateway.RequestProgress `json:"progress"`
		Costs    *gateway.CostReport       `json:"costs"`
	}
	if json.Unmarshal(live, &snapshot) != nil || len(snapshot.Progress) != 1 || snapshot.Progress[0].Stage != "generating" || snapshot.Progress[0].API != gateway.ChatAPI {
		t.Fatal("missing active inference in the admin console")
	}

	for _, private := range []string{token, "private prompt", "client_id", "username", "editor"} {
		if bytes.Contains(live, []byte(private)) {
			t.Fatal("unexpected client data in admin status")
		}
	}

	public := httptest.NewRequest(http.MethodGet, "/v1/status", nil)
	public.Header.Set("Authorization", "Bearer "+token)
	reply := httptest.NewRecorder()
	handler.ServeHTTP(reply, public)
	if reply.Code != http.StatusOK || strings.Contains(reply.Body.String(), `"progress"`) || strings.Contains(reply.Body.String(), snapshot.Progress[0].ID) {
		t.Fatal("listener status must remain aggregate only")
	}

	release()
	if code := <-done; code != http.StatusOK {
		t.Fatalf("stream failed: HTTP %d", code)
	}

	finished := request("GET", "/api/status", "", key, nil, 200).Body.Bytes()
	if json.Unmarshal(finished, &snapshot) != nil || snapshot.Progress == nil || len(snapshot.Progress) != 0 {
		t.Fatal("completed inference remained visible in admin status")
	}

	if snapshot.Costs == nil || snapshot.Costs.Estimated != 0.125 || snapshot.Costs.Tokens != 1250 ||
		snapshot.Costs.UnpricedTokens != 0 || bytes.Contains(finished, []byte("private prompt")) || bytes.Contains(finished, []byte(token)) {
		t.Fatal("expected only aggregate costs for streamed usage in admin status")
	}

	for _, action := range []Action{Start, Stop, Restart} {
		path := "/api/" + string(action)
		request("POST", path, "", "", nil, 401)
		request("POST", path, "", token, nil, 401)
		request("GET", path, "", key, nil, 405)
		request("POST", path, "", key, map[string]string{"Origin": "https://example.org"}, 403)
	}

	list := request("GET", "/api/keys", "", key, nil, 200).Body.String()
	if !strings.Contains(list, `"username":"test"`) || strings.Contains(list, token) || strings.Contains(list, `"id"`) {
		t.Error("expected key metadata only")
	}

	const chat = `{"messages":[{"role":"user","content":"test"}]}`
	request("POST", "/api/chat", chat, key, nil, 401)
	credentials := map[string]string{"X-LLMGW-Key": token}
	if result := request("POST", "/api/chat", chat, key, credentials, 200); result.Header().Get(gateway.WorkflowHeader) != "chat" || !strings.Contains(result.Body.String(), "sample answer") {
		t.Error("no streamed chat workflow response")
	}

	settingsPath := path + ".console.json"
	data, err := os.ReadFile(settingsPath)
	var settings map[string]json.RawMessage
	if err != nil || json.Unmarshal(data, &settings) != nil || len(settings) != 2 || string(settings["version"]) != "1" || bytes.Contains(data, []byte(token)) || bytes.Contains(data, []byte(key)) {
		t.Fatal("expected only versioned listener preferences", err)
	}

	const nextHost = "127.0.0.1:9091"
	fresh, session := New(nextHost, path, handler, store, config.APIKeys, time.ParseDuration)
	lookup := httptest.NewRequest("GET", "http://"+nextHost+"/api/keys", nil)
	lookup.Header.Set("Authorization", "Bearer "+session)
	catalog := httptest.NewRecorder()
	fresh.ServeHTTP(catalog, lookup.Clone(t.Context()))
	if catalog.Code != 200 || !strings.Contains(catalog.Body.String(), `"last_listener":{"username":"test","name":"editor"}`) {
		t.Fatal("a new session on another port did not recover the last listener")
	}

	const preference = "/api/keys/selection"
	selected := map[string]string{"X-LLMGW-Key-Name": "test/second"}
	request("PUT", preference, "", "", selected, 401)
	request("PUT", preference, "", key, credentials, 400)
	request("PUT", preference, "", key, selected, 401)
	request("POST", "/api/keys", strings.Replace(create, "editor", "second", 1), key, nil, 200)
	request("PUT", preference, "", key, selected, 204)
	fresh.Detach("stopped")
	fresh.Attach(config, handler, nil, store)
	catalog = httptest.NewRecorder()
	fresh.ServeHTTP(catalog, lookup.Clone(t.Context()))
	if catalog.Code != 200 || !strings.Contains(catalog.Body.String(), `"remember_listener":true`) || !strings.Contains(catalog.Body.String(), `"last_listener":{"username":"test","name":"second"}`) {
		t.Fatal("selection without a run did not survive a gateway restart")
	}
	request("POST", "/api/chat", chat, key, nil, 401)
	request("POST", "/api/keys", `{"action":"delete","username":"test","name":"second"}`, key, nil, 204)

	choice := map[string]string{"X-LLMGW-Key-Name": "test/editor"}
	publicChat := httptest.NewRequest("POST", "/v1/"+gateway.ChatAPI, strings.NewReader(chat))
	publicChat.Header.Set("X-LLMGW-Key-Name", "test/editor")
	denied := httptest.NewRecorder()
	handler.ServeHTTP(denied, publicChat)
	if denied.Code != http.StatusUnauthorized {
		t.Fatal("public listener accepted a key name")
	}

	request("POST", "/api/chat", chat, key, nil, 401)
	request("POST", "/api/keys", strings.Replace(create, "create", "rotate", 1), key, nil, 200)
	request("POST", "/api/chat", chat, key, credentials, 401)
	request("POST", "/api/chat", chat, key, choice, 200)
	const future = `{"version":2,"future":true}`
	if err := os.WriteFile(settingsPath, []byte(future), 0600); err != nil {
		t.Fatal(err)
	}

	request("PUT", preference, "", key, choice, 500)
	if result := request("POST", "/api/chat", chat, key, choice, 200); result.Header().Get("X-LLMGW-Settings") != "failed" {
		t.Fatal("missing preference warning for unsupported settings")
	}
	if data, err := os.ReadFile(settingsPath); err != nil || string(data) != future {
		t.Fatal("overwrote unsupported settings", err)
	}

	if err := os.Remove(settingsPath); err != nil {
		t.Fatal(err)
	}
	request("POST", "/api/chat", chat, key, choice, 200)
	request("POST", "/api/keys", strings.Replace(create, "create", "delete", 1), key, nil, 204)
	request("POST", "/api/chat", chat, key, choice, 401)
	if !strings.Contains(request("GET", "/api/keys", "", key, nil, 200).Body.String(), `"last_listener":null`) {
		t.Fatal("preselected a revoked key")
	}

	if entries, err := store.List(); err != nil || len(entries) != 0 {
		t.Fatal("deleted key still present")
	}

	version["If-Match"] = revision([]byte(updated))
	changed := updated + "\nplanner: {soft_rounds: 3}\n"
	saved := request("PUT", "/api/profile", changed, key, version, 200)
	if !strings.Contains(saved.Body.String(), `"state":"pending"`) || !strings.Contains(request("GET", "/api/status", "", key, nil, 200).Body.String(), `"profile_revision"`) {
		t.Fatal("web save did not flag a pending profile")
	}

	request("POST", "/api/reload", "", token, version, 401)
	request("POST", "/api/reload", "", key, version, 409)
	version["If-Match"] = saved.Header().Get("ETag")
	request("POST", "/api/reload", "", key, version, 202)
	request("POST", "/api/reload", "", key, version, 409)
	if handler.Status().Change.State != "draining" {
		t.Fatal("reload did not close inference admission")
	}

	request("POST", "/api/start", "", key, nil, 409)
	request("POST", "/api/restart", "", key, nil, 202)
	if action := <-console.Actions(); action != Restart {
		t.Fatalf("unexpected action %q", action)
	}

	request("POST", "/api/stop", "", key, nil, 409)
	console.Detach("stopping")
	if !strings.Contains(request("GET", "/api/status", "", key, nil, 200).Body.String(), `"server_state":"restarting"`) {
		t.Fatal("lost restart state during worker shutdown")
	}

	console.Detach("stopped")
	request("GET", "/api/cache", "", key, nil, 503)
	request("GET", "/api/cache/missing", "", key, nil, 503)
	if !strings.Contains(request("GET", "/api/status", "", key, nil, 200).Body.String(), `"server_state":"stopped"`) {
		t.Fatal("missing stopped state")
	}

	stopped := request("GET", "/api/profile", "", key, nil, 200)
	version["If-Match"] = stopped.Header().Get("ETag")
	edited := strings.Replace(stopped.Body.String(), config.Listen, "127.0.0.1:19090", 1)
	request("PUT", "/api/profile", edited, key, version, 200)
	if !strings.Contains(request("GET", "/api/status", "", key, nil, 200).Body.String(), `"listen":"127.0.0.1:19090"`) {
		t.Fatal("saved listener not shown while stopped")
	}

	request("POST", "/api/chat", chat, key, nil, 503)
	request("GET", "/api/keys", "", key, nil, 503)
	request("POST", "/api/start", "", key, nil, 202)
	request("POST", "/api/start", "", key, nil, 409)
	if action := <-console.Actions(); action != Start {
		t.Fatalf("unexpected action %q", action)
	}

	console.Attach(config, handler, nil, store)
	request("POST", "/api/stop", "", key, nil, 202)
	console.Detach("failed")
	request("POST", "/api/start", "", key, nil, 202)
	if action := <-console.Actions(); action != Start {
		t.Fatal("unexpected stale action after failure")
	}

	for _, auth := range []string{"", key} {
		req := httptest.NewRequest("GET", "/v1/status", nil)
		req.Header.Set("Authorization", "Bearer "+auth)
		out := httptest.NewRecorder()
		handler.ServeHTTP(out, req)
		if out.Code != http.StatusUnauthorized {
			t.Error("public status must require a listener key")
		}
	}
}

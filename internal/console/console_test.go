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

	"github.com/heucuva/llmgw/internal/apikey"
	"github.com/heucuva/llmgw/internal/gateway"
	"github.com/heucuva/llmgw/internal/workflow"
)

const testHost = "127.0.0.1:8081"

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
		if req.Header.Get("Authorization") != "" || req.Header.Get("X-LLMGW-Key") != "" {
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
	if result := request("POST", "/api/chat", chat, key, credentials, 200); !strings.Contains(result.Body.String(), "sample answer") {
		t.Error("no assistant response")
	}

	request("POST", "/api/keys", strings.Replace(create, "create", "rotate", 1), key, nil, 200)
	request("POST", "/api/chat", chat, key, credentials, 401)
	request("POST", "/api/keys", strings.Replace(create, "create", "delete", 1), key, nil, 204)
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

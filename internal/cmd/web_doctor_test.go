package cmd

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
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

	"github.com/heucuva/llmgw/internal/apikey"
	"github.com/heucuva/llmgw/internal/diagnostics"
	"github.com/heucuva/llmgw/internal/gateway"
	"github.com/heucuva/llmgw/internal/units"
)

type testDoctorBrowser struct {
	t        *testing.T
	ctx      context.Context
	cancel   context.CancelFunc
	base     string
	key      string
	revision string
	output   strings.Builder
	done     chan error
}

func openTestDoctor(t *testing.T, path string, flags ...string) *testDoctorBrowser {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 20*time.Second)
	t.Cleanup(cancel)
	web := &testDoctorBrowser{t: t, ctx: ctx, cancel: cancel, done: make(chan error, 1)}
	opened := make(chan string, 1)
	application := &app{openBrowser: func(address string) error {
		opened <- address
		return errors.New("synthetic browser unavailable")
	}}
	root := application.root()
	root.SetIn(strings.NewReader(""))
	root.SetErr(&web.output)
	root.SetOut(&web.output)
	root.SetArgs(append([]string{"--config", path, "doctor"}, flags...))
	go func() { web.done <- root.ExecuteContext(ctx) }()
	select {
	case address := <-opened:
		web.base, web.key, _ = strings.Cut(address, "#")
		if !strings.HasPrefix(web.base, "http://127.0.0.1:") || web.key == "" {
			t.Fatal("expected a private, loopback-only doctor URL")
		}

	case err := <-web.done:
		t.Fatal("doctor exited before browser launch", err)

	case <-ctx.Done():
		t.Fatal(ctx.Err())
	}

	return web
}

func (web *testDoctorBrowser) request(method, route, body, key, version string, want int) []byte {
	web.t.Helper()
	req, err := http.NewRequestWithContext(web.ctx, method, web.base+route, strings.NewReader(body))
	if err != nil {
		web.t.Fatal(err)
	}

	req.Header.Set("Authorization", "Bearer "+key)
	req.Header.Set("If-Match", version)
	req.Header.Set("Origin", strings.TrimSuffix(web.base, "/"))
	req.Header.Set("Content-Type", "application/json")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		web.t.Fatal(err)
	}

	defer resp.Body.Close()
	data, err := io.ReadAll(resp.Body)
	if err != nil || resp.StatusCode != want || resp.Header.Get("Cache-Control") != "no-store" {
		web.t.Fatalf("doctor %s: HTTP %d, want %d (%v)", route, resp.StatusCode, want, err)
	}

	if bytes.Contains(data, []byte(doctorCanary)) || bytes.Contains(data, []byte(web.key)) {
		web.t.Fatal("credential appeared in doctor response")
	}

	if want == http.StatusOK && method == http.MethodPost && route == "api/doctor" {
		web.revision = resp.Header.Get("ETag")
	}

	return data
}

func (web *testDoctorBrowser) step(action, value string) webDoctorView {
	web.t.Helper()
	body, err := json.Marshal(map[string]string{"action": action, "value": value})
	if err != nil {
		web.t.Fatal(err)
	}

	data := web.request("POST", "api/doctor", string(body), web.key, web.revision, http.StatusOK)
	var view webDoctorView
	if json.Unmarshal(data, &view) != nil || web.revision == "" || len(view.Checks) == 0 {
		web.t.Fatal("missing versioned findings")
	}

	return view
}

func (web *testDoctorBrowser) finish(failed bool) {
	web.t.Helper()
	web.request("POST", "api/doctor", `{"action":"end"}`, web.key, web.revision, http.StatusNoContent)
	select {
	case err := <-web.done:
		if (err != nil) != failed || !strings.Contains(web.output.String(), web.base+"#"+web.key) ||
			strings.Contains(web.output.String(), doctorCanary) {
			web.t.Fatal("unexpected doctor exit, missing manual link or credential in terminal output", err)
		}

	case <-web.ctx.Done():
		web.t.Fatal("End session did not stop the server")
	}
}

func TestDoctorWebReview(t *testing.T) {
	const variable = "LLMGW_DOCTOR_WEB_FIXTURE"
	t.Setenv(variable, "")
	cfg, path := doctorProfile(t)
	cfg.Runtime.Quiet = new(false)
	cfg.Models[0].KeyEnv = variable
	if err := cfg.Save(path); err != nil {
		t.Fatal(err)
	}

	web := openTestDoctor(t, path, "--web", "--offline")
	page := web.request("GET", "", "", "", "", http.StatusOK)
	if !bytes.Contains(page, []byte("/doctor.js")) || bytes.Contains(page, []byte(path)) {
		t.Fatal("unexpected public doctor shell")
	}

	web.request("GET", "api/profile", "", web.key, "", http.StatusNotFound)
	for _, asset := range []string{"conversation.js", "webchat.css", "doctor.js", "vendor.js"} {
		web.request("GET", asset, "", "", "", http.StatusOK)
	}
	web.request("GET", "webchat.js", "", "", "", http.StatusNotFound)
	web.request("POST", "api/doctor", `{"action":"state"}`, "wrong", "", http.StatusUnauthorized)
	web.request("POST", "api/doctor", `{"action":"state","value":"one\ntwo"}`, web.key, "", http.StatusBadRequest)
	view := web.step("state", "")
	if !view.Offline || view.Kind != "confirm" || !strings.Contains(view.Prompt, ".env") ||
		len(view.Cards) != 1 || view.Cards[0].Component != "choices" || view.WebChat != "" {
		t.Fatal("initial review did not offer provider credentials")
	}

	web.request("POST", "api/doctor/webchat", `{"action":"login","credential":"test"}`, web.key, web.revision, http.StatusForbidden)
	for _, action := range []string{"chat", "deep", "message"} {
		web.request("POST", "api/doctor", `{"action":"`+action+`"}`, web.key, web.revision, http.StatusConflict)
	}

	before := web.revision
	if view := web.step("yes", ""); view.Kind != "provider" || view.Prompt != variable {
		t.Fatal("expected a named provider credential prompt")
	}

	web.step("provider", doctorCanary)
	pending := web.revision
	if view := web.step("state", ""); web.revision != pending || !strings.Contains(view.Prompt, "Save 1") || len(view.History) == 0 {
		t.Fatal("reconnecting lost the pending approval")
	}

	web.request("POST", "api/doctor", `{"action":"yes"}`, web.key, before, http.StatusPreconditionFailed)
	env := filepath.Join(filepath.Dir(path), ".env")
	if _, err := os.Stat(env); !os.IsNotExist(err) {
		t.Fatal("saved provider key before confirmation")
	}

	web.step("yes", "")
	web.step("no", "")
	if data, err := os.ReadFile(env); err != nil || !bytes.Contains(data, []byte(doctorCanary)) {
		t.Fatal("confirmed provider key not saved")
	}

	if view := web.step("suggestions", ""); !strings.Contains(view.Prompt, "request logging") {
		t.Fatal("optional privacy review unavailable")
	}

	web.step("yes", "")
	view = web.step("no", "")
	if !view.Allowed || len(view.Log) == 0 {
		t.Fatal("missing repair activity")
	}

	current, err := gateway.Load(path)
	if err != nil || !*current.Runtime.WithDefaults().Quiet {
		t.Fatal("privacy approval did not apply", err)
	}

	web.finish(false)
}

func TestDoctorWebAccess(t *testing.T) {
	cfg, path := doctorProfile(t)
	cfg.APIKeys = &apikey.Config{Vault: path + ".keys", UnlockFile: path + ".unlock"}
	if err := cfg.APIKeys.Init(nil); err != nil {
		t.Fatal(err)
	}

	if err := cfg.Save(path); err != nil {
		t.Fatal(err)
	}

	web := openTestDoctor(t, path, "--web", "--offline")
	web.step("state", "")
	if web.step("yes", "").Kind != "mapping" || web.step("mapping", "alice").Kind != "mapping" {
		t.Fatal("expected validation of listener grants")
	}

	view := web.step("mapping", "Alice=chat; monitor=health:read")
	if !strings.Contains(view.Preview, "monitor=health:read") || !strings.Contains(view.Prompt, "unassigned keys lose access") {
		t.Fatal("incomplete permissions preview")
	}

	web.step("yes", "")
	keyPath := diagnostics.AdminKeyPath(path)
	if view = web.step("yes", ""); !strings.Contains(view.Preview, keyPath) {
		t.Fatal("missing administrator enrollment preview")
	}

	if _, err := os.Stat(keyPath); !os.IsNotExist(err) {
		t.Fatal("administrator enrolled before confirmation")
	}

	option := `--admin-key-file "` + keyPath + `"`
	if view = web.step("yes", ""); !strings.Contains(view.Prompt, "Inference limits") {
		t.Fatal("rechecking new listener grants did not guide the new inference warning")
	}

	if view.AdminKeyOption != option || web.step("check", "").AdminKeyOption != option {
		t.Fatal("the saved admin key option must stay visible after rechecking")
	}

	web.finish(false)
	if !strings.Contains(web.output.String(), option) {
		t.Fatal("missing admin key reminder in the terminal after closing doctor")
	}

	locked := openTestDoctor(t, path, "--web", "--offline")
	if view := locked.step("state", ""); view.Allowed || len(view.Checks) != 1 || view.Checks[0].Check != "Administration" ||
		!strings.Contains(view.Checks[0].Advice, option) {
		t.Fatal("private browser link must not substitute for administrator authorization")
	}

	locked.request("POST", "api/doctor", `{"action":"fix"}`, locked.key, locked.revision, http.StatusConflict)
	locked.finish(true)
	if !strings.Contains(locked.output.String(), option) {
		t.Fatal("missing admin key option when starting without proof")
	}

	reopened := openTestDoctor(t, path, "--web", "--offline", "--admin-key-file", keyPath)
	if view := reopened.step("state", ""); !view.Allowed || !strings.Contains(view.Prompt, "Inference limits") {
		t.Fatal("approved chat grant did not prompt for a missing limit")
	}

	reopened.step("no", "")
	view = reopened.step("access", "")
	if view.Kind != "mapping" || !slices.Contains(view.Choices, "*") || !slices.Contains(view.Choices, "role:monitor") ||
		!slices.Equal(view.Users["Alice"], []string{"chat"}) {
		t.Fatal("grant picker missing roles, superuser or existing users")
	}

	view = reopened.step("mapping", "Alice=*")
	if !strings.Contains(view.Preview, "all current and future") || !strings.Contains(view.Preview, "Previous: chat") {
		t.Fatal("missing live superuser warning or previous grants")
	}

	reopened.step("yes", "")
	view = reopened.step("access", "")
	if !slices.Equal(view.Users["Alice"], []string{"*"}) || !slices.Equal(view.Users["monitor"], []string{"health:read"}) {
		t.Fatal("editing a single listener changed unrelated grants")
	}

	reopened.step("mapping", "Alice=-")
	reopened.step("yes", "")
	current, err := gateway.Load(path)
	if err != nil || len(current.ListenerAccess.Users["Alice"]) != 0 || current.Admin == nil {
		t.Fatal("failed to revoke listener-only permissions", err)
	}

	reopened.finish(false)
}

func TestDoctorWebLimitsAndMissingRoute(t *testing.T) {
	const env = "LLMGW_DOCTOR_TEST_HEALTH"
	t.Setenv(env, doctorCanary)
	cfg, path := doctorProfile(t)
	cfg.APIKeys = &apikey.Config{Vault: path + ".keys", UnlockFile: path + ".unlock"}
	if err := cfg.APIKeys.Init(nil); err != nil {
		t.Fatal(err)
	}

	cfg.ListenerAccess = &gateway.ListenerAccess{Users: map[string][]string{"alice": {"role:chat"}}}
	var restarted atomic.Bool
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		if req.URL.Path != "/livez" && req.URL.Path != "/readyz" {
			t.Error("not a health probe")
		}

		if !restarted.Load() {
			if req.Header.Get("Authorization") != "Bearer "+doctorCanary {
				t.Error("unexpected initial credential")
			}

			if req.URL.Path == "/readyz" {
				w.WriteHeader(http.StatusNotFound)
			}
		}
	}))
	defer server.Close()
	cfg.Listen = server.Listener.Addr().String()
	if err := cfg.Save(path); err != nil {
		t.Fatal(err)
	}

	web := openTestDoctor(t, path, "--web", "--api-key-env", env)
	web.step("state", "")
	web.step("no", "") // Administrator.
	if view := web.step("yes", ""); view.Kind != "limits" || !strings.Contains(view.Preview, "alice") {
		t.Fatal("missing batch input")
	}

	if view := web.step("limits", "40/1m"); !strings.Contains(view.Preview, "40 requests") || !strings.Contains(view.Preview, "alice") {
		t.Fatal("missing batch preview")
	}

	if view := web.step("yes", ""); !strings.Contains(view.Prompt, "/readyz") || !strings.Contains(view.Prompt, "health-only") {
		t.Fatal("missing health recovery option", view.Prompt)
	}

	if view := web.step("yes", ""); !strings.Contains(view.Preview, "=health:read") {
		t.Fatal("health grant not reviewed")
	}

	if view := web.step("yes", ""); !strings.Contains(view.Prompt, "Restart") || !strings.Contains(view.Prompt, cfg.Listen) {
		t.Fatal("missing manual restart guidance")
	}

	current, err := gateway.Load(path)
	if err != nil || current.ListenerAccess.HealthUser() == "" || current.ListenerAccess.Limits["alice"].Requests != 40 {
		t.Fatal("sequential repairs failed", err)
	}

	restarted.Store(true)
	if view := web.step("yes", ""); view.Kind != "health" || view.Generate == "" {
		t.Fatal("expected a key for the new health user")
	}

	view := web.step("generate", "")
	wantFinding(t, doctorReport{Checks: view.Checks}, "Gateway /readyz", "pass", "200")
	wantFinding(t, doctorReport{Checks: view.Checks}, "Inference limits", "pass", "")
	web.finish(false)
}

func TestDoctorWebHealthRetry(t *testing.T) {
	cfg, path := doctorProfile(t)
	cfg.APIKeys = &apikey.Config{Vault: path + ".keys", UnlockFile: path + ".unlock"}
	if err := cfg.APIKeys.Init(nil); err != nil {
		t.Fatal(err)
	}

	cfg.ListenerAccess = &gateway.ListenerAccess{Users: map[string][]string{"probe": {"health:read"}}}
	var live, ready atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		switch req.URL.Path {
		case "/v1/models":
			w.WriteHeader(http.StatusUnauthorized)
		case "/livez":
			if req.Header.Get("Authorization") == "" {
				t.Error("missing temporary key")
			}

			if live.Add(1) <= 3 {
				http.Error(w, doctorCanary, http.StatusNotFound)
			}
		case "/readyz":
			if ready.Add(1) == 1 {
				w.WriteHeader(http.StatusNotFound)
			}
		default:
			t.Error("unexpected request", req.URL.Path)
		}
	}))
	defer server.Close()
	cfg.Listen = server.Listener.Addr().String()
	if err := cfg.Save(path); err != nil {
		t.Fatal(err)
	}

	web := openTestDoctor(t, path, "--web")
	web.step("state", "")
	web.step("no", "") // Administrator.
	web.step("yes", "")
	view := web.step("generate", "")
	if live.Load() != 1 || !view.RetryHealth || !strings.Contains(view.Prompt, "/livez") {
		t.Fatal("missing restart guidance after the generated key probe")
	}

	for i, endpoint := range []string{"/livez", "/livez", "/readyz"} {
		before := view
		view = web.step("yes", "")
		if live.Load() != int32(i+2) || view.Kind != "confirm" || !view.RetryHealth || !strings.Contains(view.Prompt, endpoint) ||
			!strings.Contains(view.Status, "404") || !strings.Contains(view.Status, endpoint) || view.Status == before.Status ||
			len(view.Log) != len(before.Log)+1 || view.Log[len(view.Log)-1] != view.Status {
			t.Fatalf("retry %d: %d liveness probes, status %q, next prompt %q",
				i+1,
				live.Load(),
				view.Status,
				view.Prompt)
		}
	}

	view = web.step("yes", "")
	if live.Load() != 5 || ready.Load() != 2 || view.Kind != "" || !strings.Contains(view.Status, "/livez") ||
		!strings.Contains(view.Status, "/readyz") || !strings.Contains(view.Status, "200") || !slices.Contains(view.Log, view.Status) {
		t.Fatal("no visible confirmation after the gateway recovered", view.Status)
	}

	web.finish(false)
}

func TestDoctorWebGeneratedHealthKey(t *testing.T) {
	cfg, path := doctorProfile(t)
	cfg.APIKeys = &apikey.Config{Vault: path + ".keys", UnlockFile: path + ".unlock"}
	if err := cfg.APIKeys.Init(nil); err != nil {
		t.Fatal(err)
	}

	keys, err := cfg.APIKeys.Open(nil)
	if err != nil {
		t.Fatal(err)
	}

	cfg.ListenerAccess = &gateway.ListenerAccess{Users: map[string][]string{"owner": {"*"}, "ops": {"role:monitor"}}}
	var probes atomic.Int32
	var reject atomic.Bool
	issued := make(chan string, 6)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		if req.URL.Path == "/v1/models" && req.Header.Get("Authorization") == "" {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}

		token := strings.TrimPrefix(req.Header.Get("Authorization"), "Bearer ")
		entry, err := keys.Authenticate(token)
		if err != nil || entry.ID == "" || !strings.HasPrefix(entry.Username, "doctor-health-") ||
			entry.Expires.Sub(entry.Created) != time.Minute || req.URL.Path != "/livez" && req.URL.Path != "/readyz" {
			t.Error("expected a temporary, dedicated health-only credential")
			w.WriteHeader(http.StatusForbidden)
			return
		}

		probes.Add(1)
		issued <- entry.ID
		if reject.Load() {
			w.WriteHeader(http.StatusForbidden)
		}
	}))
	defer server.Close()
	cfg.Listen = server.Listener.Addr().String()
	if err := cfg.Save(path); err != nil {
		t.Fatal(err)
	}

	web := openTestDoctor(t, path, "--web")
	web.step("state", "")
	web.request("POST", "api/doctor", `{"action":"generate"}`, web.key, web.revision, http.StatusConflict)
	web.step("no", "") // Administrator.
	web.step("no", "") // Inference limits.
	if view := web.step("yes", ""); view.Kind != "health" || !strings.Contains(view.Generate, "dedicated") {
		t.Fatal("missing dedicated health generation offer")
	}

	if view := web.step("generate", ""); !strings.Contains(view.Preview, "=health:read") || !strings.Contains(view.Preview, "Backup:") {
		t.Fatal("missing health-only setup review")
	}

	current, err := gateway.Load(path)
	if err != nil || len(current.ListenerAccess.Users) != 2 {
		t.Fatal("edited listener access before approval")
	}

	view := web.step("yes", "")
	current, err = gateway.Load(path)
	if err != nil || !strings.Contains(view.Status, "Restart") || probes.Load() != 0 || current.ListenerAccess.HealthUser() == "" ||
		!slices.Equal(current.ListenerAccess.Users["owner"], []string{"*"}) {
		t.Fatal("did not preserve grants or wait for gateway restart")
	}

	var last string
	for i := range 3 {
		reject.Store(i == 2)
		view = web.step("check", "")
		if reject.Load() {
			wantFinding(t, doctorReport{Checks: view.Checks}, "Gateway", "fail", "rejected")
		} else {
			wantFinding(t, doctorReport{Checks: view.Checks}, "Gateway /readyz", "pass", "200")
		}

		if len(issued) == 0 {
			t.Fatal("health probes did not authenticate")
		}

		id := <-issued
		if last == id || !reject.Load() && (len(issued) != 1 || <-issued != id) {
			t.Fatal("expected one distinct key per health check")
		}

		last = id
		if entries, err := keys.List(); err != nil || len(entries) != 0 {
			t.Fatal("temporary key remained after health check", err)
		}
	}

	web.step("check", "")
	if probes.Load() != 5 {
		t.Fatal("kept generating keys after rejection")
	}

	web.finish(false)
}

func TestDoctorWebChat(t *testing.T) {
	var turns atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		switch req.URL.Path {
		case "/v1/models":
			w.WriteHeader(http.StatusUnauthorized)
			return
		case "/livez", "/readyz":
			if req.Header.Get("Authorization") != "Bearer /exit-"+doctorCanary {
				w.WriteHeader(http.StatusForbidden)
			}

			return
		}

		turns.Add(1)
		body, err := io.ReadAll(req.Body)
		if err != nil || req.URL.Path != "/v1/chat/completions" || req.Header.Get("Authorization") != "Bearer "+doctorCanary ||
			!bytes.Contains(body, []byte("synthetic question")) || bytes.Contains(body, []byte(doctorCanary)) || bytes.Contains(body, []byte("profile.yaml")) {
			t.Error("unexpected chat request or diagnostic disclosure")
		}

		io.WriteString(w, "data: {\"choices\":[{\"delta\":{\"content\":\"synthetic answer\"}}]}\n\ndata: [DONE]\n\n")
	}))
	defer server.Close()
	var catalogs atomic.Int32
	provider := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		if req.Method != http.MethodGet || req.URL.Path != "/v1/models" || req.Header.Get("Authorization") != "" {
			t.Error("unexpected catalog request or listener key disclosure")
		}

		catalogs.Add(1)
		io.WriteString(w, `{"data":[{"id":"fixture"}]}`)
	}))
	defer provider.Close()
	cfg, path := doctorProfile(t)
	for i := range cfg.Models {
		cfg.Models[i].Target = gateway.Target{BaseURL: provider.URL + "/v1", Model: "fixture"}
	}

	cfg.Listen = server.Listener.Addr().String()
	cfg.APIKeys = &apikey.Config{Vault: path + ".keys", UnlockFile: path + ".unlock"}
	if err := cfg.APIKeys.Init(nil); err != nil {
		t.Fatal(err)
	}

	if err := cfg.Save(path); err != nil {
		t.Fatal(err)
	}

	web := openTestDoctor(t, path, "--web")
	pending := web.step("state", "")
	web.step("chat", "")
	if restored := web.step("cancel", ""); restored.Kind != "confirm" || restored.Prompt != pending.Prompt {
		t.Fatal("chat cancelled the active grant review")
	}

	web.step("no", "") // Listener grants.
	web.step("no", "") // Administrator.
	if web.step("yes", "").Kind != "health" {
		t.Fatal("no session-only health key prompt")
	}

	health := web.step("health", "/exit-"+doctorCanary)
	wantFinding(t, doctorReport{Checks: health.Checks}, "Gateway /readyz", "pass", "200")
	if catalogs.Load() != 0 {
		t.Fatal("unrequested provider discovery")
	}

	deep := web.step("deep", "")
	wantFinding(t, doctorReport{Checks: deep.Checks}, "Catalog "+cfg.Models[0].Name, "pass", "advertised")
	web.step("check", "")
	if catalogs.Load() != 1 {
		t.Fatal("deep check did not apply to exactly one run")
	}

	if view := web.step("chat", ""); view.Kind != "login" || turns.Load() != 0 {
		t.Fatal("chat did not wait for explicit login and message")
	}

	web.step("login", doctorCanary)
	web.request("POST", "api/doctor", `{"action":"message","value":"/fix"}`, web.key, web.revision, http.StatusConflict)
	view := web.step("message", "synthetic question\nmore context")
	if !strings.Contains(strings.Join(view.Dialog, ""), "synthetic answer") || turns.Load() != 1 {
		t.Fatal("chat result missing")
	}

	web.step("cancel", "")
	history := web.step("state", "").History
	if !slices.Contains(history, doctorMessage{Role: "assistant", Text: "synthetic answer"}) {
		t.Fatal("reconnecting lost the session chat reply")
	}
	web.request("POST", "api/doctor", `{"action":"message","value":"not chat"}`, web.key, web.revision, http.StatusConflict)
	web.finish(false)
}

func doctorChatProfile(t *testing.T) (gateway.Config, string, string) {
	t.Helper()
	worker := httptest.NewServer(http.HandlerFunc(func(out http.ResponseWriter, req *http.Request) {
		body, err := io.ReadAll(req.Body)
		if err != nil || bytes.Contains(body, []byte("profile.yaml")) || bytes.Contains(body, []byte("Administrator")) {
			t.Error("doctor content in saved chat")
		}

		if strings.HasPrefix(req.URL.Path, "/classify/") {
			io.WriteString(out, `{"choices":[{"message":{"content":"{\"workload\":\"simple\"}"}}]}`)
			return
		}

		answer := "<button data-action='yes'>Synthetic answer</button>"
		if bytes.Contains(body, []byte("OpenAI-compatible gateway")) {
			answer += " with product context"
		}
		if bytes.Contains(body, []byte("orchid-fixture")) {
			answer += " with owner context"
		}

		io.WriteString(out, `{"choices":[{"message":{"role":"assistant","content":"`+answer+`"},"finish_reason":"stop"}]}`)
	}))
	t.Cleanup(worker.Close)
	cfg, _, key := sessionClientFixture(t, worker.URL)
	primary, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer primary.Close()
	chat, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer chat.Close()
	cfg.Listen = primary.Addr().String()
	cfg.ListenerAccess.Users["alice"] = append(cfg.ListenerAccess.Users["alice"],
		"webchat:login", "memory:read", "memory:write", "memory:recall", "memory:attach")
	cfg.Sessions.Memory = &gateway.MemoryPolicy{
		MaxNotes: 4, MaxBytes: 2048,
		Recall: &gateway.MemoryRecallPolicy{MaxResults: 2, MaxBytes: 512, AllowAttach: true, AllowActive: true},
	}
	cfg.Sessions.WebChat = &gateway.WebChatPolicy{
		Listen: chat.Addr().String(), CodeTTL: units.Duration(time.Minute), GrantTTL: units.Duration(time.Hour), MaxCodes: 3, MaxGrants: 4,
	}
	path := filepath.Join(t.TempDir(), "profile.yaml")
	if err := cfg.Save(path); err != nil {
		t.Fatal(err)
	}

	return cfg, path, key
}

func doctorChatSignIn(t *testing.T, address, key string) string {
	t.Helper()
	post := func(path, body string) []byte {
		t.Helper()
		req, err := http.NewRequestWithContext(t.Context(), "POST", "http://"+address+"/v1/"+path, strings.NewReader(body))
		if err != nil {
			t.Fatal(err)
		}
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Authorization", "Bearer "+key)
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		data, err := io.ReadAll(resp.Body)
		if err != nil || resp.StatusCode/100 != 2 {
			t.Fatal(path, resp.Status, err)
		}

		return data
	}
	post("sessions", `{"title":"Fixture conversation"}`)
	post("memory/notes", `{"text":"llmgw orchid-fixture preference","recall":true}`)
	var receipt struct{ Code string }
	if json.Unmarshal(post("webchat/code", ""), &receipt) != nil || receipt.Code == "" {
		t.Fatal("missing sign-in code")
	}

	return receipt.Code
}

func TestDoctorWebSavedChat(t *testing.T) {
	for _, mode := range []string{"temporary", "standalone"} {
		t.Run(mode, func(t *testing.T) {
			cfg, path, key := doctorChatProfile(t)
			if mode == "standalone" {
				ctx, stop := context.WithCancel(t.Context())
				ready := make(chan struct{})
				app := &app{ready: func() { close(ready) }}
				root := app.root()
				root.SetArgs([]string{"--config", path, "serve", "--quiet"})
				root.SetErr(io.Discard)
				done := make(chan error, 1)
				go func() { done <- root.ExecuteContext(ctx) }()
				t.Cleanup(func() { stop(); <-done })
				select {
				case <-ready:
				case <-time.After(5 * time.Second):
					t.Fatal("WebChat not ready")
				}
			}

			web := openTestDoctor(t, path, "--web")
			view := web.step("state", "")
			if mode == "temporary" {
				web.step("temporary", "")
				view = web.step("yes", "")
				if !view.Temporary {
					t.Fatal("temporary gateway did not start", view.Status, view.Prompt)
				}
			}

			if view.WebChat != cfg.Listen {
				t.Fatal("missing sign-in instructions", view.Status)
			}
			code := doctorChatSignIn(t, cfg.Listen, key)
			call := func(action, credential string, fields map[string]any, status int) []byte {
				t.Helper()
				if fields == nil {
					fields = make(map[string]any)
				}
				fields["action"], fields["credential"] = action, credential
				body, err := json.Marshal(fields)
				if err != nil {
					t.Fatal(err)
				}
				return web.request("POST", "api/doctor/webchat", string(body), web.key, web.revision, status)
			}
			var login struct{ Grant string }
			if json.Unmarshal(call("login", code, nil, 200), &login) != nil || login.Grant == "" {
				t.Fatal("missing WebChat grant")
			}
			call("login", code, nil, 401)
			var list struct{ Data []struct{ ID string } }
			if json.Unmarshal(call("list", login.Grant, nil, 200), &list) != nil || len(list.Data) != 1 {
				t.Fatal("missing saved conversation")
			}
			fields := map[string]any{"session": list.Data[0].ID}
			var current struct{ Revision string }
			if json.Unmarshal(call("open", login.Grant, fields, 200), &current) != nil || current.Revision == "" {
				t.Fatal("missing conversation revision")
			}
			fields["revision"], fields["turn"], fields["text"] = current.Revision, "test-turn", "/fix"
			call("turn", login.Grant, fields, 400)
			fields["text"] = "tell me more about the llmgw."
			fields["useNotes"] = true
			if mode == "standalone" {
				call("turn", login.Grant, fields, 403)
				fields["useNotes"] = false
			}

			reply := call("turn", login.Grant, fields, 200)
			if !bytes.Contains(reply, []byte("Synthetic answer")) || view.CanRecall != (mode == "temporary") ||
				bytes.Contains(reply, []byte("with product context")) != view.CanRecall ||
				bytes.Contains(reply, []byte("with owner context")) != view.CanRecall {
				t.Fatal("incorrect saved WebChat context", mode, string(reply))
			}

			fields["useNotes"] = false
			reopened := call("open", login.Grant, fields, 200)
			if bytes.Contains(reopened, []byte("orchid-fixture")) || bytes.Contains(reopened, []byte("OpenAI-compatible gateway")) {
				t.Fatal("stored the enriched request as the saved user turn")
			}
			fields["turn"] = "stale-turn"
			call("turn", login.Grant, fields, 412)
			call("logout", login.Grant, nil, 204)
			call("list", login.Grant, nil, 401)
			after := web.step("state", "")
			if after.Prompt != view.Prompt || len(after.History) != len(view.History) {
				t.Fatal("saved chat leaked into doctor history or advanced a repair")
			}
			web.finish(false)
		})
	}
}

func doctorStoppedProfile(t *testing.T) (gateway.Config, string) {
	t.Helper()
	cfg, path := doctorProfile(t)
	listener, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}

	cfg.Listen = listener.Addr().String()
	listener.Close()
	cfg.APIKeys = &apikey.Config{Vault: path + ".keys", UnlockFile: path + ".unlock"}
	if err := cfg.APIKeys.Init(nil); err != nil {
		t.Fatal(err)
	}

	cfg.ListenerAccess = &gateway.ListenerAccess{Users: map[string][]string{"monitor": {"status:read"}}}
	if err := cfg.Save(path); err != nil {
		t.Fatal(err)
	}

	return cfg, path
}

type serveCodes chan string

func (codes serveCodes) Write(data []byte) (int, error) {
	if _, code, ok := strings.Cut(string(data), "code (private, one use): "); ok {
		codes <- strings.TrimSpace(code)
	}

	return len(data), nil
}

func TestDoctorWebServeControl(t *testing.T) {
	for _, mode := range []string{"--web=false", "--web", "--console-only"} {
		t.Run(mode, func(t *testing.T) {
			cfg, path := doctorStoppedProfile(t)
			ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
			defer cancel()
			codes := make(serveCodes, 4)
			cmd := newRoot()
			cmd.SetArgs([]string{"--config", path, "serve", mode, "--web-port", "0"})
			cmd.SetErr(codes)
			cmd.SetIn(strings.NewReader(""))
			done := make(chan error, 1)
			go func() { done <- cmd.ExecuteContext(ctx) }()
			var code string
			select {
			case code = <-codes:
			case err := <-done:
				t.Fatal("serve exited", err)
			case <-ctx.Done():
				t.Fatal(ctx.Err())
			}

			cfg.ListenerAccess.Users["probe"] = []string{"health:read"}
			if err := cfg.Save(path); err != nil {
				t.Fatal(err)
			}

			web := openTestDoctor(t, path, "--web")
			web.step("state", "")
			view := web.step("no", "")
			action := "restart"
			if mode == "--console-only" {
				action = "start"
			} else {
				web.step("yes", "")
				view = web.step("generate", "")
				wantFinding(t, doctorReport{Checks: view.Checks}, "Gateway", "warn", "/livez")
			}

			if view.Gateway != action || useServeCode(ctx, code, action, path+".other", cfg) == nil {
				t.Fatal("wrong action or accepted a mismatched profile", view.Gateway)
			}

			if view = web.step("serve", ""); view.Control != "serve" || web.step("yes", "").Kind != "code" {
				t.Fatal("missing confirmation or masked code prompt")
			}

			if view = web.step("code", "bad"); view.Gateway != action || !strings.Contains(view.Status, "failed") {
				t.Fatal("bad code did not return to manual recovery")
			}

			web.step("serve", "")
			web.step("yes", "")
			view = web.step("code", code)
			if mode == "--console-only" && view.Kind == "health" {
				view = web.step("generate", "")
			}

			if strings.Contains(view.Status+strings.Join(view.Log, ""), code) || view.Gateway != "" {
				t.Fatal("code leaked or action failed", view.Status)
			}

			wantFinding(t, doctorReport{Checks: view.Checks}, "Gateway /readyz", "pass", "200")
			web.finish(false)
			if useServeCode(ctx, code, action, path, cfg) == nil {
				t.Fatal("accepted a consumed code")
			}

			if err := waitForListener(ctx, cfg.Listen); err != nil {
				t.Fatal("doctor stopped a separately owned gateway")
			}

			cancel()
			if err := <-done; err != nil {
				t.Fatal(err)
			}
		})
	}
}

func TestDoctorWebTemporaryGateway(t *testing.T) {
	cfg, path := doctorStoppedProfile(t)
	worker := httptest.NewServer(http.HandlerFunc(func(out http.ResponseWriter, req *http.Request) {
		if req.Header.Get("Authorization") != "" {
			t.Error("sent listener credentials to the worker")
		}

		if strings.HasPrefix(req.URL.Path, "/classifier") {
			io.WriteString(out, `{"choices":[{"message":{"content":"{\"workload\":\"simple\"}"}}]}`)
			return
		}

		body, err := io.ReadAll(req.Body)
		if err != nil || !bytes.Contains(body, []byte("OpenAI-compatible gateway")) || !bytes.Contains(body, []byte("tell me more about the llmgw.")) {
			t.Error("session-only chat did not supply the product overview to the answer worker")
		}

		out.Header().Set("Content-Type", "text/event-stream")
		io.WriteString(out, `data: {"choices":[{"delta":{"content":"temporary answer"},"finish_reason":"stop"}]}`+"\n\ndata: [DONE]\n\n")
	}))
	defer worker.Close()
	cfg.Classification.Categories = map[string]gateway.Label{}
	cfg.Model("classifier").BaseURL = worker.URL + "/classifier"
	cfg.Model(gateway.DefaultName).BaseURL = worker.URL + "/answer"
	cfg.ListenerAccess.Users["probe"] = []string{"health:read"}
	cfg.ListenerAccess.Users["alice"] = []string{"role:chat"}
	if err := cfg.Save(path); err != nil {
		t.Fatal(err)
	}

	store, err := cfg.APIKeys.Open(nil)
	if err != nil {
		t.Fatal(err)
	}

	token, err := store.IssueFor("alice", "chat", time.Minute, false)
	if err != nil {
		t.Fatal(err)
	}

	web := openTestDoctor(t, path, "--web")
	if view := web.step("state", ""); !view.CanActivate || view.Alternate {
		t.Fatal("not offered the configured port at startup")
	}

	web.step("no", "")
	if view := web.step("no", ""); !view.CanActivate || view.Gateway != "start" {
		t.Fatal("missing temporary activation offer", view.Prompt)
	}

	if view := web.step("temporary", ""); view.Temporary || view.Control != "temporary" {
		t.Fatal("activation was not held for review")
	}

	other, err := net.Listen("tcp", cfg.Listen)
	if err != nil {
		t.Fatal("port already occupied before confirmation", err)
	}

	defer other.Close()
	if view := web.step("yes", ""); view.Temporary || !view.Alternate || !strings.Contains(view.Status, "port") {
		t.Fatal("attempted a different port or failed to report the conflict", view.Status)
	}

	if view := web.step("temporary", ""); view.Temporary || !strings.Contains(view.Prompt, "free 127.0.0.1 port") {
		t.Fatal("missing explicit alternate address review")
	}

	started := web.step("yes", "")
	if view := started; !view.Temporary || view.Kind != "health" || !strings.HasPrefix(view.SessionAddress, "127.0.0.1:") ||
		view.SessionAddress == cfg.Listen {
		t.Fatal("failed to start an authenticated temporary gateway", view.Status, view.Kind)
	}

	view := web.step("generate", "")
	wantFinding(t, doctorReport{Checks: view.Checks}, "Gateway /readyz", "pass", "200")
	if web.step("chat", "").Kind != "login" {
		t.Fatal("expected a separate chat key")
	}

	web.step("login", string(token))
	view = web.step("message", "tell me more about the llmgw.")
	if !strings.Contains(strings.Join(view.Dialog, ""), "temporary answer") {
		t.Fatal("no chat response through temporary gateway", view.Status)
	}

	web.finish(false)
	if current, err := gateway.Load(path); err != nil || current.Listen != cfg.Listen {
		t.Fatal("doctor rewrote the saved address")
	}

	released, err := net.Listen("tcp", started.SessionAddress)
	if err != nil {
		t.Fatal("temporary gateway remained after End session", err)
	}

	released.Close()
}

func TestDoctorWebUnverifiedGateway(t *testing.T) {
	cfg, path := doctorStoppedProfile(t)
	var hits atomic.Int32
	other := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		hits.Add(1)
		w.WriteHeader(http.StatusNotFound)
	}))
	defer other.Close()
	cfg.Listen = other.Listener.Addr().String()
	cfg.ListenerAccess.Users["monitor"] = []string{"health:read"}
	if err := cfg.Save(path); err != nil {
		t.Fatal(err)
	}

	web := openTestDoctor(t, path, "--web")
	view := web.step("state", "")
	if !view.CanActivate || !view.Alternate || !strings.Contains(view.Prompt, "administrator") {
		t.Fatal("missing upfront session offer for an unrelated listener")
	}

	web.step("temporary", "")
	if view = web.step("yes", ""); !view.Temporary || view.Kind != "health" {
		t.Fatal("did not start on the alternate address", view.Status)
	}

	web.step("generate", "")
	view = web.step("check", "")
	wantFinding(t, doctorReport{Checks: view.Checks}, "Gateway /readyz", "pass", "200")
	if hits.Load() != 1 {
		t.Fatal("doctor continued probing the unrelated server")
	}

	web.finish(false)
}

func TestDoctorWebLifetime(t *testing.T) {
	cfg, path := doctorProfile(t)
	if err := cfg.Save(path); err != nil {
		t.Fatal(err)
	}

	web := openTestDoctor(t, path, "--web", "--offline")
	web.step("state", "")
	web.step("check", "")
	web.cancel()
	select {
	case err := <-web.done:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("doctor did not stop on terminal cancellation")
	}

	for _, flag := range []string{"--json", "--interactive", "--output=quiet"} {
		root := newRoot()
		root.SetArgs([]string{"--config", path, "doctor", "--web", flag})
		root.SetOut(io.Discard)
		root.SetErr(io.Discard)
		if err := root.ExecuteContext(t.Context()); err == nil {
			t.Fatal("incompatible browser flag accepted", flag)
		}
	}
}

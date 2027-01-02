package console

import (
	"bytes"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"embed"
	"encoding/json"
	jsonv2 "encoding/json/v2"
	"errors"
	"io"
	"net/http"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/heucuva/llmgw/internal/adminauth"
	"github.com/heucuva/llmgw/internal/apikey"
	"github.com/heucuva/llmgw/internal/documents"
	"github.com/heucuva/llmgw/internal/gateway"
)

//go:embed assets
var files embed.FS

type Console struct {
	SetupOnly    bool
	Profiles     *gateway.Profiles
	CheckRestart func() error
	bindings     sync.RWMutex
	controlMu    sync.Mutex
	chats        sync.WaitGroup
	state        string
	listen       string
	timing       gateway.Runtime
	actions      chan Action
	host         string
	entryAlias   string
	digest       [sha256.Size]byte
	login        *adminauth.Login
	profile      string
	profileMu    sync.Mutex
	setupSaved   bool
	settingsMu   sync.Mutex
	selectable   bool
	settingsFile string
	gateway      *gateway.Handler
	keys         *apikey.Store
	keyConfig    *apikey.Config
	lifetime     func(string) (time.Duration, error)
	api          http.ServeMux
	workflows    *workflowControl
	wizard       *SetupWizard
	doctor       http.Handler
}

func New(host, path string, handler *gateway.Handler, store *apikey.Store, config *apikey.Config, lifetime func(string) (time.Duration, error)) (*Console, string) {
	return newConsole(host, path, handler, store, config, lifetime, nil)
}

func newConsole(host, path string, handler *gateway.Handler, store *apikey.Store, config *apikey.Config, lifetime func(string) (time.Duration, error), login *adminauth.Login) (*Console, string) {
	var key string
	if login == nil {
		key = "web_" + rand.Text()
	}

	console := &Console{
		host: host, profile: path, digest: sha256.Sum256([]byte(key)), gateway: handler, login: login,
		keys: store, keyConfig: config, lifetime: lifetime, actions: make(chan Action, 1),
		state: "running", timing: gateway.Runtime{}.WithDefaults(),
	}
	if port, ok := strings.CutPrefix(host, "localhost:"); ok {
		console.entryAlias = "127.0.0.1:" + port
	} else if port, ok := strings.CutPrefix(host, "127.0.0.1:"); ok {
		console.entryAlias = "localhost:" + port
	}

	if handler == nil {
		console.state = "stopped"
	} else {
		console.configureListener()
	}

	console.api.HandleFunc("GET /api/status", console.status)
	console.api.HandleFunc("GET /api/onboarding", console.onboarding)
	console.api.HandleFunc("POST /api/onboarding", console.onboarding)
	console.api.HandleFunc("GET /api/cache", console.cache)
	console.api.HandleFunc("GET /api/cache/{ref}", console.cache)
	console.api.HandleFunc("GET /api/profile", console.readProfile)
	console.api.HandleFunc("PUT /api/profile", console.saveProfile)
	console.api.HandleFunc("POST /api/setup", console.setup)
	console.api.HandleFunc("POST /api/reload", console.reload)
	console.api.HandleFunc("POST /api/start", console.control(Start))
	console.api.HandleFunc("POST /api/stop", console.control(Stop))
	console.api.HandleFunc("POST /api/restart", console.control(Restart))
	console.api.HandleFunc("GET /api/keys", console.listKeys)
	console.api.HandleFunc("POST /api/keys", console.changeKey)
	console.api.HandleFunc("PUT /api/keys/selection", console.selectListener)
	console.api.HandleFunc("POST /api/chat", console.chat)
	console.api.HandleFunc("GET /api/inference-workflows", console.inferenceLibrary)
	console.api.HandleFunc("PUT /api/inference-workflows", console.inferenceLibrary)
	console.api.HandleFunc("GET /api/inference-workflows/runs", console.inferenceRuns)
	console.api.HandleFunc("GET /api/inference-workflows/runs/{id}", console.inferenceRuns)
	console.api.HandleFunc("POST /api/runtimes/{name}/{action}", console.runtimeControl)
	console.api.HandleFunc("POST /api/extensions/{name}/{action}", console.extensionControl)
	return console, key
}

func NewManager(host, path string, config gateway.Config, lifetime func(string) (time.Duration, error), login *adminauth.Login) (*Console, string) {
	admin, key := newConsole(host, path, nil, nil, config.APIKeys, lifetime, login)
	admin.listen, admin.timing = config.Listen, config.Runtime.WithDefaults()
	admin.state = "starting"
	return admin, key
}

func CommandLogin(host string, login *adminauth.Login) http.Handler {
	return &Console{host: host, login: login}
}

type Action string

const (
	Start   Action = "start"
	Stop    Action = "stop"
	Restart Action = "restart"
)

func (console *Console) Actions() <-chan Action {
	return console.actions
}

func (console *Console) Attach(config gateway.Config, handler *gateway.Handler, profiles *gateway.Profiles, keys *apikey.Store) {
	console.bindings.Lock()
	defer console.bindings.Unlock()
	console.gateway, console.Profiles = handler, profiles
	console.keys, console.keyConfig = keys, config.APIKeys
	console.configureListener()
	console.listen, console.timing = config.Listen, config.Runtime.WithDefaults()
	console.state = "running"
}

func (console *Console) Detach(state string) {
	console.controlMu.Lock()
	if console.state == "running" {
		console.state = "stopping"
	}

	if control := console.workflows; control != nil {
		control.pending = nil
		if control.cancel != nil {
			control.cancel()
		}
	}

	console.controlMu.Unlock()
	console.chats.Wait()
	console.bindings.Lock()
	defer console.bindings.Unlock()
	console.gateway, console.Profiles, console.keys = nil, nil, nil
	if state != "stopping" || console.state != "restarting" {
		console.state = state
	}

	select {
	case <-console.actions:
	default:
	}
}

func (console *Console) runtime() gateway.Runtime {
	if console.gateway != nil {
		return console.gateway.Runtime()
	}

	console.controlMu.Lock()
	defer console.controlMu.Unlock()
	return console.timing
}

func (console *Console) control(action Action) http.HandlerFunc {
	return func(out http.ResponseWriter, req *http.Request) {
		if err := console.request(action); err != nil {
			http.Error(out, err.Error(), http.StatusConflict)
			return
		}

		out.WriteHeader(http.StatusAccepted)
	}
}

// RequestStart is for the local serve supervisor, not the inference listener.
func (console *Console) RequestStart(restart bool) error {
	console.bindings.RLock()
	defer console.bindings.RUnlock()
	if console.SetupOnly {
		return errors.New("finish setup and relaunch serve")
	}

	if restart {
		return console.request(Restart)
	}

	return console.request(Start)
}

func (console *Console) request(action Action) error {
	console.controlMu.Lock()
	defer console.controlMu.Unlock()
	allowed := console.state == "running" && action != Start || (console.state == "stopped" || console.state == "failed") && action == Start
	if !allowed {
		return errors.New("Gateway state changed; refresh before retrying")
	}

	if action != Stop && console.CheckRestart != nil {
		if err := console.CheckRestart(); err != nil {
			return err
		}
	}

	switch action {
	case Start:
		console.state = "starting"
	case Stop:
		console.state = "stopping"
	case Restart:
		console.state = "restarting"
	}

	console.actions <- action
	return nil
}

func (console *Console) ServeHTTP(out http.ResponseWriter, req *http.Request) {
	headers := out.Header()
	headers.Set("Cache-Control", "no-store")
	headers.Set("Content-Security-Policy", "default-src 'self'; object-src 'none'; frame-ancestors 'none'; base-uri 'none'; form-action 'none'")
	headers.Set("X-Content-Type-Options", "nosniff")
	headers.Set("Referrer-Policy", "no-referrer")
	headers.Set("Cross-Origin-Resource-Policy", "same-origin")
	origin := req.Header.Get("Origin")
	if req.Host == console.host && console.login != nil && console.login.Callback(req) {
		http.ServeFileFS(out, req, files, "assets/index.html")
		return
	}

	// Keep passkeys, login callbacks and API calls on a single browser origin.
	local := (origin == "" || origin == "http://"+req.Host) && req.Header.Get("Sec-Fetch-Site") != "cross-site"
	if local && console.entryAlias != "" && req.Host == console.entryAlias &&
		(req.Method == http.MethodGet || req.Method == http.MethodHead) &&
		(req.URL.Path == "/" || req.URL.Path == "/index.html") {
		http.Redirect(out, req, "http://"+console.host+"/", http.StatusTemporaryRedirect)
		return
	}

	if req.Host != console.host || !local {
		http.Error(out, "Use the local console address", http.StatusForbidden)
		return
	}

	if console.doctor != nil {
		console.serveDoctor(out, req)
		return
	}

	if console.wizard != nil {
		console.serveWizard(out, req)
		return
	}

	if strings.HasPrefix(req.URL.Path, "/auth/") {
		if console.login != nil {
			console.login.ServeHTTP(out, req)
		} else if req.URL.Path == "/auth/info" && req.Method == http.MethodGet {
			respond(out, map[string]string{"mode": adminauth.Ephemeral})
		} else {
			http.NotFound(out, req)
		}
		return
	}

	if req.Method == http.MethodGet && !strings.HasPrefix(req.URL.Path, "/api/") {
		path := req.URL.Path
		if path == "/" {
			path = "/index.html"
		}

		http.ServeFileFS(out, req, files, "assets"+path)
		return
	}

	key, ok := strings.CutPrefix(req.Header.Get("Authorization"), "Bearer ")
	if !ok || !console.authorized(key) {
		http.Error(out, "Invalid or expired console key", http.StatusUnauthorized)
		return
	}

	req.Header.Del("Authorization")
	// A first-run console has no saved administration policy. Its temporary
	// key must not grant access to a profile created while it was open.
	if console.SetupOnly && req.URL.Path != "/api/status" && req.URL.Path != "/api/setup" {
		http.Error(out, "Create the profile with /setup, then restart serve", http.StatusConflict)
		return
	}

	console.bindings.RLock()
	defer console.bindings.RUnlock()
	if req.URL.Path == "/api/workflows" || strings.HasPrefix(req.URL.Path, "/api/workflows/") {
		console.workflowHTTP(out, req, sha256.Sum256([]byte(key)))
		return
	}
	if req.Method == http.MethodPost && req.URL.Path == "/api/inference-workflows/run" {
		console.runInference(out, req, sha256.Sum256([]byte(key)))
		return
	}

	switch req.URL.Path {
	case "/api/chat", "/api/keys", "/api/keys/selection", "/api/reload", "/api/onboarding":
		console.controlMu.Lock()
		if console.state != "running" {
			console.controlMu.Unlock()
			http.Error(out, "Gateway is not running", http.StatusServiceUnavailable)
			return
		}

		if req.URL.Path == "/api/chat" || req.URL.Path == "/api/onboarding" {
			console.chats.Add(1)
			defer console.chats.Done()
		}

		console.controlMu.Unlock()
	}

	console.api.ServeHTTP(out, req)
}

func (console *Console) onboarding(out http.ResponseWriter, req *http.Request) {
	if console.gateway == nil {
		http.Error(out, "Gateway is not running", 503)
		return
	}
	if req.Method == http.MethodPost {
		var in struct {
			Model    string `json:"model"`
			Revision string `json:"revision"`
			Reviewed bool   `json:"reviewed"`
		}
		data, err := io.ReadAll(http.MaxBytesReader(out, req.Body, 4096))
		if err != nil || jsonv2.Unmarshal(data, &in, jsonv2.RejectUnknownMembers(true)) != nil || !in.Reviewed {
			http.Error(out, "Select and review a provider check first", 400)
			return
		}
		if err := console.gateway.VerifyProvider(req.Context(), in.Revision, in.Model); err != nil {
			http.Error(out, "Chat probe refused or failed. Refresh and check account, permissions and API support.", 409)
			return
		}
		respond(out, map[string]bool{"matched": true})
		return
	}
	respond(out, console.gateway.Onboarding())
}

func (console *Console) extensionControl(out http.ResponseWriter, req *http.Request) {
	console.controlMu.Lock()
	running := console.state == "running"
	console.controlMu.Unlock()
	if !running || console.gateway == nil {
		http.Error(out, "Gateway is not running", http.StatusServiceUnavailable)
		return
	}

	data, err := io.ReadAll(http.MaxBytesReader(out, req.Body, 4096))
	var input gateway.ExtensionControl
	if err != nil || req.URL.RawQuery != "" || jsonv2.Unmarshal(data, &input, jsonv2.RejectUnknownMembers(true)) != nil {
		http.Error(out, "Invalid extension control request", http.StatusBadRequest)
		return
	}

	result, err := console.gateway.ControlExtension(req.Context(), req.PathValue("name"), req.PathValue("action"), input)
	if err != nil {
		http.Error(out, "Extension operation refused or failed; check publisher, pin, review and health", http.StatusConflict)
		return
	}

	out.Header().Set("Content-Type", "application/json")
	json.NewEncoder(out).Encode(result)
}

func (console *Console) runtimeControl(out http.ResponseWriter, req *http.Request) {
	console.controlMu.Lock()
	running := console.state == "running"
	console.controlMu.Unlock()
	if !running || console.gateway == nil {
		http.Error(out, "Gateway is not running", http.StatusServiceUnavailable)
		return
	}

	if req.ContentLength != 0 || req.URL.RawQuery != "" {
		http.Error(out, "Runtime actions do not accept parameters", http.StatusBadRequest)
		return
	}

	status, err := console.gateway.ControlRuntime(req.Context(), req.PathValue("name"), req.PathValue("action"))
	if err != nil {
		http.Error(out, err.Error(), http.StatusConflict)
		return
	}

	respond(out, status)
}

func (console *Console) authorized(key string) bool {
	if console.login != nil {
		return console.login.Authorized(key)
	}

	digest := sha256.Sum256([]byte(key))
	return subtle.ConstantTimeCompare(console.digest[:], digest[:]) == 1
}

func respond(out http.ResponseWriter, data any) {
	out.Header().Set("Content-Type", "application/json")
	json.NewEncoder(out).Encode(data)
}

func (console *Console) cache(out http.ResponseWriter, req *http.Request) {
	console.controlMu.Lock()
	running := console.state == "running"
	console.controlMu.Unlock()
	if !running || console.gateway == nil {
		http.Error(out, "Gateway is not running", http.StatusServiceUnavailable)
		return
	}

	console.gateway.ServeAdminCache(out, req)
}

func (console *Console) status(out http.ResponseWriter, req *http.Request) {
	settings := console.runtime()
	status := gateway.Status{History: []gateway.Minute{}, Models: []gateway.ModelStatus{}, Pools: []gateway.PoolStatus{}}
	progress := []gateway.RequestProgress{}
	failures := []gateway.RequestFailure{}
	var cache documents.Usage
	if console.gateway != nil {
		status = console.gateway.Status()
		progress = console.gateway.AdminProgress()
		failures = console.gateway.AdminFailures()
		cache = console.gateway.CacheUsage()
	}

	console.controlMu.Lock()
	state, listen, keyed := console.state, console.listen, console.keyConfig != nil
	console.controlMu.Unlock()
	respond(out, struct {
		gateway.Status
		Progress     []gateway.RequestProgress `json:"progress"`
		Failures     []gateway.RequestFailure  `json:"recent_failures"`
		Cache        documents.Usage           `json:"cache"`
		State        string                    `json:"server_state"`
		SetupOnly    bool                      `json:"setup_only,omitempty"`
		Listen       string                    `json:"listen"`
		Revision     string                    `json:"profile_revision,omitempty"`
		Profile      string                    `json:"profile"`
		Keyed        bool                      `json:"keyed"`
		Workflows    bool                      `json:"workflows"`
		RefreshMS    int64                     `json:"refresh_ms"`
		TimeoutMS    int64                     `json:"timeout_ms"`
		ScrollMargin int                       `json:"scroll_margin"`
	}{
		Status: status, Failures: failures, Revision: status.Change.Revision, Profile: filepath.Base(console.profile), Keyed: keyed,
		State: state, SetupOnly: console.SetupOnly, Listen: listen, Cache: cache, Progress: progress,
		Workflows:    console.workflows != nil,
		RefreshMS:    time.Duration(settings.RefreshInterval).Milliseconds(),
		TimeoutMS:    time.Duration(settings.RefreshTimeout).Milliseconds(),
		ScrollMargin: settings.ScrollMargin,
	})
}

func (console *Console) chat(out http.ResponseWriter, req *http.Request) {
	if version := req.Header.Get("If-Match"); version != "" && console.Profiles != nil && !console.Profiles.Active(version) {
		http.Error(out, "Profile changed or reload pending; refresh workflows before chatting", http.StatusConflict)
		return
	}

	var input struct {
		Inputs   map[string]string `json:"inputs"`
		Messages []struct {
			Role    string `json:"role"`
			Content string `json:"content"`
		} `json:"messages"`
	}
	if json.NewDecoder(http.MaxBytesReader(out, req.Body, int64(console.gateway.Runtime().ConsoleBytes))).Decode(&input) != nil || len(input.Messages) == 0 {
		http.Error(out, "Invalid chat messages", http.StatusBadRequest)
		return
	}

	body, err := json.Marshal(map[string]any{"messages": input.Messages, "stream": true, "model": gateway.ModelID})
	if err != nil {
		http.Error(out, "Cannot encode chat", http.StatusBadRequest)
		return
	}

	chat, err := http.NewRequestWithContext(req.Context(), http.MethodPost, "/v1/"+gateway.ChatAPI, bytes.NewReader(body))
	if err != nil {
		http.Error(out, "Cannot start chat", http.StatusInternalServerError)
		return
	}

	entry, ok := console.listener(out, req)
	if !ok {
		return
	}

	chat.Header.Set("Content-Type", "application/json")
	ctx := gateway.WithConsoleListener(chat.Context(), entry)
	chat = chat.WithContext(gateway.WithWorkflowInputs(ctx, input.Inputs))
	controller := http.NewResponseController(out)
	if controller.SetWriteDeadline(time.Now().Add(time.Duration(console.gateway.Runtime().RequestTimeout))) == nil {
		defer controller.SetWriteDeadline(time.Time{})
	}

	console.gateway.ServeConsoleChat(out, chat)
}

func (console *Console) listKeys(out http.ResponseWriter, req *http.Request) {
	if console.keys == nil {
		http.Error(out, "This gateway has no API key vault", http.StatusNotFound)
		return
	}

	version, err := console.keyConfig.Version()
	if err != nil {
		http.Error(out, "Cannot read vault version", http.StatusServiceUnavailable)
		return
	}

	entries, err := console.keys.List()
	if err != nil {
		http.Error(out, "Cannot read vault", http.StatusServiceUnavailable)
		return
	}

	now := time.Now()
	last := console.lastListener()
	var selected *listenerName
	keys := make([]apikey.Metadata, 0, len(entries))
	for _, entry := range entries {
		keys = append(keys, entry.Metadata(now))
		if last.Name != "" && last.matches(entry) && !entry.Expired(now) {
			selected = &last
		}
	}

	respond(out, map[string]any{
		"selectable":        console.selectable,
		"remember_listener": console.settingsFile != "",
		"last_listener":     selected,
		"version":           version,
		"writable":          version == apikey.CurrentVersion,
		"keys":              keys,
		"default_duration":  console.keys.DefaultDuration(),
	})
}

func (console *Console) changeKey(out http.ResponseWriter, req *http.Request) {
	if console.keys == nil {
		http.Error(out, "This gateway has no API key vault", http.StatusNotFound)
		return
	}

	var input struct{ Action, Username, Name, Duration string }
	if json.NewDecoder(http.MaxBytesReader(out, req.Body, int64(console.gateway.Runtime().ConsoleKeyBytes))).Decode(&input) != nil {
		http.Error(out, "Invalid key request", http.StatusBadRequest)
		return
	}

	var err error
	var lifetime time.Duration
	switch input.Action {
	case "create":
		if input.Duration == "" {
			input.Duration = console.keys.DefaultDuration()
		}

		lifetime, err = console.lifetime(input.Duration)
	case "rotate":
	case "delete":
		err = console.keys.DeleteFor(input.Username, input.Name)
		if err == nil {
			out.WriteHeader(http.StatusNoContent)
			return
		}
	default:
		http.Error(out, "Unknown key action", http.StatusBadRequest)
		return
	}

	if err != nil {
		http.Error(out, err.Error(), http.StatusBadRequest)
		return
	}

	token, err := console.keys.IssueFor(input.Username, input.Name, lifetime, input.Action == "rotate")
	if err != nil {
		http.Error(out, err.Error(), http.StatusBadRequest)
		return
	}

	defer clear(token)
	out.Header().Set("Content-Type", "text/plain; charset=utf-8")
	out.Write(token)
}

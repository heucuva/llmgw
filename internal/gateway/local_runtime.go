package gateway

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/gofrs/flock"
	"github.com/heucuva/llmgw/internal/ownedserver"
	"github.com/heucuva/llmgw/internal/units"
)

type LocalRuntimePolicy struct {
	Budget  units.ByteSize         `json:"budget"`
	Servers map[string]LocalServer `json:"servers"`
}

type LocalServer struct {
	Kind       string         `json:"kind"`
	Executable string         `json:"executable"`
	SHA256     string         `json:"sha256"`
	Memory     units.ByteSize `json:"memory"`
	GGUF       string         `json:"gguf,omitempty"`
	GGUFSHA256 string         `json:"gguf_sha256,omitempty"`
	Directory  string         `json:"directory,omitempty"`
	Manifest   string         `json:"manifest,omitempty"`
	AllowPull  bool           `json:"allow_pull,omitempty"`
}

var runtimeDigest = regexp.MustCompile(`^[0-9a-f]{64}$`)

func (config Config) ownsServer(name string) bool {
	if config.Extensions != nil && name != "" {
		for _, rule := range config.Extensions.Slots {
			if rule.Model == name {
				return true
			}
		}
	}

	if config.LocalRuntimes == nil {
		return false
	}

	_, exists := config.LocalRuntimes.Servers[name]
	return exists
}

func (config Config) validateLocalRuntimes() error {
	policy := config.LocalRuntimes
	if policy == nil {
		return nil
	}

	if policy.Budget <= 0 || len(policy.Servers) == 0 {
		return errors.New("local_runtimes requires a host memory budget and registered servers")
	}

	dirs := make(map[string]bool)
	for name, settings := range policy.Servers {
		m := config.Model(name)
		if m == nil || m.Remote || m.Disabled || m.Account != "" || m.KeyEnv != "" || m.NPU != nil || m.TokenCounter != "" ||
			!slices.Equal(m.APIs, []string{ChatAPI}) || settings.Memory <= 0 || !filepath.IsAbs(settings.Executable) || !runtimeDigest.MatchString(settings.SHA256) {
			return fmt.Errorf("local_runtimes.%s requires a pinned executable, memory estimate and enabled credential-free local Chat registration", name)
		}

		base, err := url.Parse(m.BaseURL)
		if err != nil {
			return errors.New("invalid local runtime URL")
		}

		addr, err := netip.ParseAddrPort(base.Host)
		if err != nil || addr.Addr().String() != "127.0.0.1" || addr.Port() == 0 || addr.String() != base.Host ||
			addr.Port() == uint16(config.Runtime.WithDefaults().OllamaPort) || addr.String() == config.Listen {
			return errors.New("dedicated runtime requires a separate 127.0.0.1 port")
		}

		for _, other := range config.Models {
			if u, err := url.Parse(other.BaseURL); err == nil && other.Name != name && u.Host == base.Host {
				return errors.New("dedicated runtime address cannot be shared with other registrations")
			}
		}

		switch settings.Kind {
		case "llama-server":
			if m.Protocol != "" || m.BaseURL != "http://"+base.Host+"/v1" || !filepath.IsAbs(settings.GGUF) ||
				!runtimeDigest.MatchString(settings.GGUFSHA256) || settings.Directory != "" || settings.Manifest != "" || settings.AllowPull ||
				!ollamaModel.MatchString(m.Model) {
				return errors.New("llama-server requires a pinned GGUF, local model alias and /v1 Chat base URL")
			}
		case "ollama":
			dir := strings.ToLower(filepath.Clean(settings.Directory))
			if m.Protocol != OllamaChat || m.BaseURL != "http://"+base.Host || !strings.Contains(m.Model, ":") ||
				!filepath.IsAbs(settings.Directory) || dirs[dir] || !runtimeDigest.MatchString(settings.Manifest) || settings.GGUF != "" || settings.GGUFSHA256 != "" {
				return errors.New("ollama requires a dedicated directory, native registration, explicit tag and pinned manifest")
			}

			dirs[dir] = true
		default:
			return errors.New("expected llama-server or ollama")
		}
	}

	return nil
}

type runtimeFleet struct {
	mu      sync.Mutex
	ctx     context.Context
	cancel  context.CancelFunc
	budget  int64
	servers map[string]*ownedRuntime
}

type ownedRuntime struct {
	LocalServer
	model, address string
	ready          atomic.Pointer[http.Client]
	process        *http.Client
	done           chan struct{}
	stop           context.CancelFunc
}

type LocalRuntimeStatus struct {
	Name      string `json:"name"`
	Kind      string `json:"kind"`
	Running   bool   `json:"running"`
	Healthy   bool   `json:"healthy"`
	Verified  bool   `json:"verified"`
	Loaded    bool   `json:"loaded"`
	Fits      bool   `json:"fits"`
	Memory    int64  `json:"memory_bytes"`
	Headroom  int64  `json:"headroom_bytes"`
	GGUFBytes int64  `json:"gguf_bytes,omitempty"`
}

func (config Config) newRuntimeFleet() *runtimeFleet {
	if config.LocalRuntimes == nil {
		return nil
	}

	ctx, cancel := context.WithCancel(context.Background())
	fleet := &runtimeFleet{ctx: ctx, cancel: cancel, budget: int64(config.LocalRuntimes.Budget), servers: make(map[string]*ownedRuntime)}
	for name, spec := range config.LocalRuntimes.Servers {
		m := config.Model(name)
		base, _ := url.Parse(m.BaseURL)
		fleet.servers[name] = &ownedRuntime{LocalServer: spec, model: m.Model, address: base.Host}
	}

	return fleet
}

func (r *ownedRuntime) running() bool {
	if r.process == nil {
		return false
	}

	select {
	case <-r.done:
		return false
	default:
		return true
	}
}

func (r *ownedRuntime) shutdown() {
	r.ready.Store(nil)
	if r.stop != nil {
		r.stop()
		<-r.done
		r.stop, r.process = nil, nil
	}
}

func (fleet *runtimeFleet) close() {
	if fleet == nil {
		return
	}

	fleet.cancel()
	fleet.mu.Lock()
	defer fleet.mu.Unlock()
	for _, server := range fleet.servers {
		server.shutdown()
	}
}

func runtimePath(path string, directory bool) (int64, error) {
	if !filepath.IsAbs(path) || filepath.Clean(path) != path {
		return 0, errors.New("runtime paths must be absolute and clean")
	}

	for part := filepath.Clean(path); ; part = filepath.Dir(part) {
		info, err := os.Lstat(part)
		if err != nil {
			return 0, err
		}

		if info.Mode()&os.ModeSymlink != 0 {
			return 0, errors.New("linked runtime file")
		}

		if parent := filepath.Dir(part); parent == part {
			break
		}
	}

	info, err := os.Stat(path)
	if err != nil || directory && !info.IsDir() || !directory && !info.Mode().IsRegular() {
		return 0, errors.New("unexpected runtime file type")
	}

	return info.Size(), nil
}

func verifyRuntimeFile(ctx context.Context, path, digest string, gguf bool) error {
	if _, err := runtimePath(path, false); err != nil {
		return err
	}

	f, err := os.Open(path)
	if err != nil {
		return err
	}

	defer f.Close()
	hash := sha256.New()
	buffer := make([]byte, 256<<10)
	for ctx.Err() == nil {
		n, err := f.Read(buffer)
		if gguf && !bytes.HasPrefix(buffer[:n], []byte("GGUF")) {
			return errors.New("expected GGUF file header")
		}

		gguf = false
		hash.Write(buffer[:n])
		if err == io.EOF {
			if hex.EncodeToString(hash.Sum(nil)) != digest {
				return errors.New("runtime file does not match configured SHA-256")
			}

			return nil
		}

		if err != nil {
			return err
		}
	}

	return ctx.Err()
}

func (r *ownedRuntime) start(ctx, lifetime context.Context) error {
	if err := verifyRuntimeFile(ctx, r.Executable, r.SHA256, false); err != nil {
		return err
	}

	var cmd *exec.Cmd
	var lock *flock.Flock
	if r.Kind == "ollama" {
		if _, err := runtimePath(r.Directory, true); err != nil {
			return err
		}

		const marker = ".llmgw-runtime.lock"
		entries, err := os.ReadDir(r.Directory)
		if err != nil || len(entries) != 0 && !slices.ContainsFunc(entries, func(entry os.DirEntry) bool {
			return entry.Name() == marker && entry.Type().IsRegular()
		}) {
			return errors.New("Ollama requires an empty or explicitly dedicated local model directory")
		}

		lock = flock.New(filepath.Join(r.Directory, marker))
		if ok, err := lock.TryLock(); err != nil || !ok {
			lock.Close()
			return errors.New("dedicated Ollama directory unavailable")
		}

		cmd = exec.Command(r.Executable, "serve")
	} else {
		if err := verifyRuntimeFile(ctx, r.GGUF, r.GGUFSHA256, true); err != nil {
			return err
		}

		host, port, _ := net.SplitHostPort(r.address)
		cmd = exec.Command(r.Executable, "--host", host, "--port", port, "--model", r.GGUF, "--alias", r.model)
	}

	started := false
	defer func() {
		if !started && lock != nil {
			lock.Close()
		}
	}()
	listener, err := net.Listen("tcp4", r.address)
	if err != nil {
		return errors.New("dedicated port already in use or unavailable")
	}

	listener.Close()
	dir, err := os.MkdirTemp("", "llmgw-runtime-*")
	if err != nil {
		return err
	}

	cmd.Dir = dir
	cmd.Env = []string{"HOME=" + dir, "USERPROFILE=" + dir, "TMPDIR=" + dir, "TMP=" + dir, "TEMP=" + dir, "APPDATA=" + dir, "LOCALAPPDATA=" + dir}
	if root := os.Getenv("SystemRoot"); root != "" {
		cmd.Env = append(cmd.Env, "SystemRoot="+root)
	}

	if r.Kind == "ollama" {
		cmd.Env = append(cmd.Env, "OLLAMA_HOST="+r.address, "OLLAMA_MODELS="+r.Directory, "OLLAMA_NO_CLOUD=1", "OLLAMA_NOPRUNE=1", "OLLAMA_MAX_LOADED_MODELS=1")
	}

	owner, stop := context.WithCancel(lifetime)
	pid, wait, err := ownedserver.Start(owner, cmd)
	if err != nil {
		stop()
		os.RemoveAll(dir)
		return err
	}

	started = true
	r.done, r.stop = make(chan struct{}), stop
	r.process = ownedserver.Client(pid, r.address, r.done)
	go func() {
		wait()
		r.ready.Store(nil)
		if lock != nil {
			lock.Close()
		}

		os.RemoveAll(dir)
		close(r.done)
	}()
	for {
		if r.health(ctx) == nil {
			if r.Kind == "llama-server" {
				r.ready.Store(r.process)
			}

			return nil
		}

		select {
		case <-ctx.Done():
			r.shutdown()
			return ctx.Err()
		case <-r.done:
			return errors.New("dedicated process exited during startup")
		case <-time.After(100 * time.Millisecond):
		}
	}
}

func (r *ownedRuntime) call(ctx context.Context, client *http.Client, path string, input, output any) error {
	method := http.MethodGet
	var body io.Reader
	if input != nil {
		method, body = http.MethodPost, bytes.NewReader(planJSON(input))
	}

	req, err := http.NewRequestWithContext(ctx, method, "http://"+r.address+path, body)
	if err != nil {
		return err
	}

	req.Header.Set("Content-Type", "application/json")
	response, err := client.Do(req)
	if err != nil {
		return err
	}

	defer response.Body.Close()
	const limit = 1 << 20
	data, err := io.ReadAll(io.LimitReader(response.Body, limit+1))
	if err != nil || response.StatusCode != http.StatusOK || len(data) > limit || json.Unmarshal(data, output) != nil {
		return errors.New("invalid local runtime response")
	}

	return nil
}

func (r *ownedRuntime) health(ctx context.Context) error {
	var result struct{ Version, Status string }
	path := "/health"
	if r.Kind == "ollama" {
		path = "/api/version"
	}

	if err := r.call(ctx, r.process, path, nil, &result); err != nil {
		return err
	}

	if r.Kind == "ollama" && result.Version == "" || r.Kind != "ollama" && result.Status != "ok" {
		return errors.New("runtime is not healthy")
	}

	return nil
}

func (r *ownedRuntime) manifestMatches(ctx context.Context, client *http.Client, path string) (bool, error) {
	var reply struct {
		Models []struct{ Name, Digest string }
	}
	if err := r.call(ctx, client, path, nil, &reply); err != nil {
		return false, err
	}

	if reply.Models == nil {
		return false, errors.New("missing Ollama model list")
	}

	for _, model := range reply.Models {
		if model.Name == r.model {
			return strings.TrimPrefix(model.Digest, "sha256:") == r.Manifest, nil
		}
	}

	return false, nil
}

func (r *ownedRuntime) inferenceClient(ctx context.Context) (*http.Client, error) {
	client := r.ready.Load()
	if client == nil {
		return nil, errors.New("dedicated model not loaded")
	}

	if r.Kind == "ollama" {
		for _, path := range []string{"/api/tags", "/api/ps"} {
			if ok, err := r.manifestMatches(ctx, client, path); err != nil || !ok {
				return nil, errors.New("loaded Ollama model does not match registration")
			}
		}
	}

	return client, nil
}

func (r *ownedRuntime) manageOllama(ctx context.Context, action string) error {
	if r.Kind != "ollama" || !r.running() {
		return errors.New("expected a running dedicated Ollama server")
	}

	if action == "pull" {
		if !r.AllowPull || r.ready.Load() != nil {
			return errors.New("pull requires explicit download approval and an unloaded model")
		}

		var reply struct{ Status string }
		if err := r.call(ctx, r.process, "/api/pull", map[string]any{"model": r.model, "stream": false}, &reply); err != nil || reply.Status != "success" {
			return errors.New("Ollama pull failed")
		}
	}

	if ok, err := r.manifestMatches(ctx, r.process, "/api/tags"); err != nil || !ok {
		r.ready.Store(nil)
		return errors.New("expected pinned Ollama manifest")
	}

	if action == "pull" {
		return nil
	}

	r.ready.Store(nil)
	keep := -1
	if action == "unload" {
		keep = 0
	}

	var result struct{ Done bool }
	if err := r.call(ctx, r.process, "/api/generate", map[string]any{"model": r.model, "stream": false, "keep_alive": keep}, &result); err != nil || !result.Done {
		return errors.New("Ollama load or unload failed")
	}

	if loaded, err := r.manifestMatches(ctx, r.process, "/api/ps"); err != nil || loaded != (action == "load") {
		return errors.New("Ollama did not confirm the requested model state")
	}

	if action == "load" {
		r.ready.Store(r.process)
	}

	return nil
}

func (handler *Handler) ControlRuntime(ctx context.Context, name, action string) (LocalRuntimeStatus, error) {
	var status LocalRuntimeStatus
	fleet := handler.runtimes
	if fleet == nil || fleet.servers[name] == nil {
		return status, errors.New("unknown dedicated runtime")
	}

	if !fleet.mu.TryLock() {
		return status, errors.New("another runtime operation is active")
	}

	defer fleet.mu.Unlock()
	if err := fleet.ctx.Err(); err != nil {
		return status, err
	}

	ctx, cancel := context.WithTimeout(ctx, time.Duration(handler.Runtime().RequestTimeout))
	defer cancel()
	defer context.AfterFunc(fleet.ctx, cancel)()
	r := fleet.servers[name]
	status.Name, status.Kind, status.Memory = name, r.Kind, int64(r.Memory)
	status.Headroom = fleet.budget
	for _, other := range fleet.servers {
		if other != r && other.running() {
			status.Headroom -= int64(other.Memory)
		}
	}

	if r.GGUF != "" && action != "stop" {
		size, err := runtimePath(r.GGUF, false)
		if err != nil {
			return status, err
		}

		status.GGUFBytes = size
	}

	status.Fits = status.Headroom >= status.Memory && status.Memory >= status.GGUFBytes
	switch action {
	case "start":
		if !status.Fits || r.running() {
			return status, errors.New("runtime already active or exceeds the memory budget")
		}

		r.shutdown()
		if err := r.start(ctx, fleet.ctx); err != nil {
			return status, err
		}
	case "stop":
		r.shutdown()
	case "load", "unload", "pull":
		if err := r.manageOllama(ctx, action); err != nil {
			return status, err
		}
	case "status":
	default:
		return status, errors.New("unknown runtime operation")
	}

	status.Running = r.running()
	if status.Running {
		status.Headroom -= status.Memory
		status.Healthy = r.health(ctx) == nil
		status.Verified, status.Loaded = status.Healthy, status.Healthy
		if r.Kind == "ollama" && status.Healthy {
			var err error
			status.Verified, err = r.manifestMatches(ctx, r.process, "/api/tags")
			if err != nil {
				return status, err
			}

			status.Loaded, err = r.manifestMatches(ctx, r.process, "/api/ps")
			if err != nil {
				return status, err
			}
		}
	}

	return status, nil
}

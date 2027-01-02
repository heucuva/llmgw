package gateway

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"encoding/json"
	jsonv2 "encoding/json/v2"
	"errors"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/heucuva/llmgw/extension"
	"github.com/heucuva/llmgw/internal/apikey"
	"github.com/heucuva/llmgw/internal/units"
)

type ExtensionPolicy struct {
	Directory     string                   `json:"directory,omitempty"`
	Publishers    map[string][]byte        `json:"publishers"`
	Feeds         map[string]ExtensionFeed `json:"feeds"`
	Slots         map[string]ExtensionRule `json:"slots"`
	MaxConcurrent int                      `json:"max_concurrent"`
	PackageBytes  units.ByteSize           `json:"package_bytes"`
	MemoryBytes   units.ByteSize           `json:"memory_bytes"`
	InputBytes    units.ByteSize           `json:"input_bytes"`
	OutputBytes   units.ByteSize           `json:"output_bytes"`
	Timeout       units.Duration           `json:"timeout"`
}

type ExtensionFeed struct {
	Directory string `json:"directory,omitempty"`
	URL       string `json:"url,omitempty"`
	SHA256    string `json:"sha256,omitempty"`
}

type ExtensionRule struct {
	Publisher  string                     `json:"publisher"`
	Feed       string                     `json:"feed"`
	Capability string                     `json:"capability"`
	Users      []string                   `json:"users"`
	Events     []string                   `json:"events,omitempty"`
	Executable string                     `json:"executable,omitempty"`
	SHA256     string                     `json:"sha256,omitempty"`
	Args       []string                   `json:"args,omitempty"`
	Versions   map[string]ExtensionBinary `json:"versions,omitempty"`
	Model      string                     `json:"model,omitempty"`
}

type ExtensionBinary struct {
	Executable string   `json:"executable"`
	SHA256     string   `json:"sha256"`
	Args       []string `json:"args,omitempty"`
}

func (binary ExtensionBinary) valid() bool {
	if validatePinnedFile(binary.Executable, binary.SHA256) != nil || filepath.Clean(binary.Executable) != binary.Executable {
		return false
	}

	for _, arg := range binary.Args {
		if strings.IndexByte(arg, 0) >= 0 {
			return false
		}
	}

	return true
}

func (rule ExtensionRule) validateBinaries() error {
	fixed := rule.Executable != "" || rule.SHA256 != "" || rule.Args != nil
	if !extension.Native(rule.Capability) {
		if fixed || rule.Versions != nil {
			return errors.New("WASI extension cannot select a native executable")
		}

		return nil
	}

	if rule.Versions == nil {
		if !(ExtensionBinary{rule.Executable, rule.SHA256, rule.Args}).valid() {
			return errors.New("native extension requires a separately installed pinned executable")
		}

		return nil
	}

	if fixed || len(rule.Versions) == 0 {
		return errors.New("choose either a single executable pin or a nonempty versions mapping")
	}

	for key, binary := range rule.Versions {
		revision, err := strconv.ParseUint(key, 10, 64)
		if err != nil || revision == 0 || strconv.FormatUint(revision, 10) != key || !binary.valid() {
			return errors.New("expected a positive extension revision and a pinned local binary")
		}
	}

	return nil
}

// Resolve exclusively from operator settings, never from paths in a package.
func (rule ExtensionRule) binary(m extension.Manifest) (ExtensionBinary, error) {
	binary := ExtensionBinary{rule.Executable, rule.SHA256, rule.Args}
	if rule.Versions != nil {
		binary = rule.Versions[strconv.FormatUint(m.Revision, 10)]
	}

	if binary.Executable == "" || !strings.EqualFold(binary.SHA256, m.Digest) {
		return ExtensionBinary{}, errors.New("extension revision does not match an installed binary pin")
	}

	return binary, nil
}

func (c Config) validateExtensions() error {
	p := c.Extensions
	if p == nil {
		return nil
	}
	if c.APIKeys == nil || c.ListenerAccess == nil || len(p.Slots) == 0 || p.MaxConcurrent < 1 ||
		p.PackageBytes < 1 || p.PackageBytes > 64<<20 || p.InputBytes < 1 || p.InputBytes > maxRequestSize ||
		p.OutputBytes < 1 || p.OutputBytes > maxRequestSize || p.Timeout <= 0 || p.Timeout > units.Duration(5*time.Minute) ||
		validateWASIMemory(int64(p.MemoryBytes)) != nil {
		return errors.New("invalid extension policy, authentication or bounds")
	}

	if p.Directory != "" && ValidateLocalPath(p.Directory) != nil {
		return errors.New("expected an absolute extension installation directory")
	}

	for name, f := range p.Feeds {
		if !routeName.MatchString(name) {
			return errors.New("invalid extension feed name")
		}
		if f.URL != "" {
			u := oauthURL(f.URL, "")
			if u == nil || u.Scheme != "https" || !c.AllowRemote || !runtimeDigest.MatchString(f.SHA256) || f.Directory != "" {
				return errors.New("remote extension feeds require an exact HTTPS index and SHA-256")
			}
		} else if ValidateLocalPath(f.Directory) != nil || f.SHA256 != "" {
			return errors.New("expected a local extension feed directory")
		}
	}

	models := make(map[string]bool)
	for name, r := range p.Slots {
		m := extension.Manifest{API: extension.Version, Name: name, Publisher: r.Publisher, Capability: r.Capability, Description: "validation", Revision: 1, Digest: strings.Repeat("0", 64)}
		if _, ok := p.Feeds[r.Feed]; !ok || m.Validate() != nil || !routeName.MatchString(name) || len(p.Publishers[r.Publisher]) != ed25519.PublicKeySize || len(r.Users) == 0 {
			return errors.New("extension slots require trusted publishers, known feeds, explicit capabilities and users")
		}
		for _, user := range r.Users {
			if !apikey.ValidName(user) {
				return errors.New("invalid extension user")
			}
		}
		if err := r.validateBinaries(); err != nil {
			return err
		}

		if (r.Capability == extension.Hook) != (len(r.Events) > 0) {
			return errors.New("only explicit hooks require named events")
		}

		for i, event := range r.Events {
			if strings.TrimSpace(event) == "" || slices.Contains(r.Events[:i], event) {
				return errors.New("extension hook events must be nonempty and distinct")
			}
		}
		if r.Capability == extension.Provider || r.Capability == extension.Runtime {
			model := c.Model(r.Model)
			if model == nil || models[r.Model] || model.Protocol != "" || model.NPU != nil || model.BaseURL != "http://127.0.0.1:1" ||
				model.Account != "" || model.KeyEnv != "" || model.TokenCounter != "" || model.Remote || c.ProviderContracts[r.Model] != "" ||
				!slices.Equal(model.APIs, []string{ChatAPI}) || c.LocalRuntimes != nil && c.LocalRuntimes.Servers[r.Model].Kind != "" {
				return errors.New("extension models require a distinct Chat-only registration with the inert http://127.0.0.1:1 base")
			}
			models[r.Model] = true
		} else if r.Model != "" {
			return errors.New("only provider/runtime services can bind models")
		}
	}

	return nil
}

type extensionSlot struct {
	mu                sync.RWMutex
	policy            *ExtensionPolicy
	rule              ExtensionRule
	name              string
	current, previous *extension.Package
	engine            *managedRuntime
	enabled, closed   bool
	failed            atomic.Bool
	capacity          chan struct{}
}

func (c Config) extensionSlots() (map[string]*extensionSlot, error) {
	p := c.Extensions
	if p == nil {
		return nil, nil
	}
	if p.Directory != "" {
		if _, err := runtimePath(p.Directory, true); err != nil {
			return nil, err
		}
	}
	slots := make(map[string]*extensionSlot)
	limit := make(chan struct{}, p.MaxConcurrent)
	for name, r := range p.Slots {
		r.Users = slices.Clone(r.Users)
		r.Users = slices.DeleteFunc(r.Users, func(user string) bool {
			return !slices.Contains(c.ListenerAccess.effectiveScopes(user), scopeExtensions)
		})
		slots[name] = &extensionSlot{name: name, policy: p, rule: r, capacity: limit}
		if err := slots[name].restore(); err != nil {
			return nil, err
		}
	}
	return slots, nil
}

type installedExtensions struct {
	Current  *extension.Package `json:"current"`
	Previous *extension.Package `json:"previous,omitempty"`
}

func (s *extensionSlot) installation() string {
	return filepath.Join(s.policy.Directory, "slot-"+workDigest(s.name)+".json")
}

func (s *extensionSlot) verify(pkg *extension.Package) error {
	m := pkg.Manifest
	if m.Name != s.name || m.Publisher != s.rule.Publisher || m.Capability != s.rule.Capability {
		return errors.New("extension does not match the registered slot")
	}

	if err := pkg.Verify(s.policy.Publishers[m.Publisher]); err != nil {
		return err
	}

	if extension.Native(m.Capability) {
		_, err := s.rule.binary(m)
		return err
	}

	return nil
}

func (s *extensionSlot) restore() error {
	if s.policy.Directory == "" {
		return nil
	}
	path := s.installation()
	if _, err := os.Lstat(path); errors.Is(err, os.ErrNotExist) {
		return nil
	}
	data, err := ReadLocalFile(path, 2*int64(s.policy.PackageBytes)+1024)
	var saved installedExtensions
	if err != nil || jsonv2.Unmarshal(data, &saved, jsonv2.RejectUnknownMembers(true)) != nil || saved.Current == nil {
		return errors.New("invalid installed extension record")
	}
	for _, pkg := range []*extension.Package{saved.Current, saved.Previous} {
		if pkg == nil {
			continue
		}
		if err := s.verify(pkg); err != nil {
			return err
		}
	}
	s.current, s.previous = saved.Current, saved.Previous
	return nil
}

func (s *extensionSlot) persist(candidate *extension.Package) error {
	if s.policy.Directory == "" {
		return nil
	}
	file, err := os.CreateTemp(s.policy.Directory, ".extension-*")
	if err != nil {
		return err
	}
	defer os.Remove(file.Name())
	err = json.NewEncoder(file).Encode(installedExtensions{candidate, s.current})
	if err = errors.Join(err, file.Sync(), file.Close()); err != nil {
		return err
	}
	return os.Rename(file.Name(), s.installation())
}

func (s *extensionSlot) close() {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.enabled, s.closed = false, true
	if s.engine != nil {
		s.engine.close()
		s.engine = nil
	}
}

func (s *extensionSlot) available(user string) bool {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.enabled && slices.Contains(s.rule.Users, user)
}

func (s *extensionSlot) packages(ctx context.Context) ([]extension.Package, error) {
	f := s.policy.Feeds[s.rule.Feed]
	limit := int64(s.policy.PackageBytes)
	var packages []extension.Package
	if f.URL != "" {
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, f.URL, nil)
		if err != nil {
			return nil, err
		}
		client := http.Client{Transport: &http.Transport{DisableKeepAlives: true}, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
		response, err := client.Do(req)
		if err != nil {
			return nil, err
		}
		defer response.Body.Close()
		data, err := io.ReadAll(io.LimitReader(response.Body, limit+1))
		if err != nil || response.StatusCode != 200 || int64(len(data)) > limit || extension.Digest(data) != f.SHA256 ||
			jsonv2.Unmarshal(data, &packages, jsonv2.RejectUnknownMembers(true)) != nil {
			return nil, errors.New("invalid extension feed or index digest")
		}
	} else {
		if _, err := runtimePath(f.Directory, true); err != nil {
			return nil, err
		}
		files, err := os.ReadDir(f.Directory)
		if err != nil {
			return nil, err
		}
		for _, item := range files {
			if !strings.HasSuffix(item.Name(), ".llmgw") {
				continue
			}
			data, err := ReadLocalFile(filepath.Join(f.Directory, item.Name()), limit)
			var pkg extension.Package
			if err != nil || jsonv2.Unmarshal(data, &pkg, jsonv2.RejectUnknownMembers(true)) != nil {
				return nil, errors.New("invalid or oversized private feed")
			}
			limit -= int64(len(data))
			packages = append(packages, pkg)
		}
	}

	var matches []extension.Package
	seen := make(map[uint64]bool)
	for _, pkg := range packages {
		m := pkg.Manifest
		if m.Name != s.name {
			continue
		}

		// A feed may advertise releases outside this operator's rollout.
		if s.rule.Versions != nil {
			if _, pinned := s.rule.Versions[strconv.FormatUint(m.Revision, 10)]; !pinned {
				continue
			}
		}

		if seen[m.Revision] {
			return nil, errors.New("duplicate package revision")
		}

		if err := s.verify(&pkg); err != nil {
			return nil, err
		}
		seen[m.Revision] = true
		matches = append(matches, pkg)
	}
	return matches, nil
}

func (s *extensionSlot) prepare(ctx context.Context, pkg extension.Package) (*managedRuntime, error) {
	m := pkg.Manifest
	if extension.Native(m.Capability) {
		binary, err := s.rule.binary(m)
		if err != nil {
			return nil, err
		}

		return nil, verifyRuntimeFile(ctx, binary.Executable, m.Digest, false)
	}

	dir, err := os.MkdirTemp("", "llmgw-wasi-*")
	if err != nil {
		return nil, err
	}
	defer os.RemoveAll(dir)
	path := filepath.Join(dir, "module.wasm")
	if err := os.WriteFile(path, pkg.Module, 0600); err != nil {
		return nil, err
	}
	p := s.policy
	tool := ManagedTool{Description: m.Description, Module: path, SHA256: m.Digest, Users: s.rule.Users}
	return newManagedRuntime(ctx, ManagedToolPolicy{
		ModuleBytes: p.PackageBytes, InputBytes: p.InputBytes, OutputBytes: p.OutputBytes,
		Timeout: p.Timeout, MemoryBytes: p.MemoryBytes, MaxConcurrent: p.MaxConcurrent, Tools: map[string]ManagedTool{s.name: tool},
	})
}

func (s *extensionSlot) child(ctx context.Context, manifest extension.Manifest, op string, data json.RawMessage) (json.RawMessage, error) {
	binary, err := s.rule.binary(manifest)
	if err != nil {
		return nil, err
	}

	if err := verifyRuntimeFile(ctx, binary.Executable, manifest.Digest, false); err != nil {
		return nil, errToolFailed
	}

	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	cmd, err := isolatedCommand(ctx, binary.Executable, binary.Args)
	if err != nil {
		return nil, errToolFailed
	}
	defer os.RemoveAll(cmd.Dir)
	req := extension.Request{API: extension.Version, ID: rand.Text(), Operation: op, Input: data}
	line, err := json.Marshal(req)
	if err != nil {
		return nil, errWorkInput
	}
	cmd.Stdin = bytes.NewReader(append(line, '\n'))
	output := &toolOutput{limit: int(s.policy.OutputBytes)}
	cmd.Stdout = output
	if err := cmd.Run(); err != nil || output.truncated || ctx.Err() != nil {
		return nil, errToolFailed
	}

	reply := output.buffer.Bytes()
	var result extension.Reply
	if bytes.Count(reply, []byte{'\n'}) != 1 || !bytes.HasSuffix(reply, []byte{'\n'}) ||
		jsonv2.Unmarshal(reply, &result, jsonv2.RejectUnknownMembers(true)) != nil || result.API != req.API || result.ID != req.ID || len(result.Output) == 0 {
		return nil, errToolFailed
	}
	return result.Output, nil
}

func (s *extensionSlot) probe(ctx context.Context, manifest extension.Manifest, engine *managedRuntime) error {
	if len(s.rule.Users) == 0 {
		return errWorkDenied
	}

	if engine != nil {
		_, truncated, err := engine.invoke(ctx, s.name, s.rule.Users[0], "")
		if err != nil || truncated {
			return errToolFailed
		}
		return nil
	}
	output, err := s.child(ctx, manifest, "health", json.RawMessage("null"))
	if err != nil || string(output) != "true" {
		return errToolFailed
	}
	return nil
}

type ExtensionControl struct {
	Revision uint64 `json:"revision,omitempty"`
	Review   string `json:"review,omitempty"`
	Query    string `json:"query,omitempty"`
}

func (handler *Handler) ControlExtension(ctx context.Context, name, action string, in ExtensionControl) (any, error) {
	s := handler.policySnapshot().extensions[name]
	if s == nil {
		return nil, errToolMissing
	}
	ctx, cancel := context.WithTimeout(ctx, time.Duration(s.policy.Timeout))
	defer cancel()
	var candidate *extension.Package
	if action == "search" || action == "preview" || action == "install" || action == "upgrade" {
		packages, err := s.packages(ctx)
		if err != nil {
			return nil, err
		}
		var list []extension.Manifest
		for i, p := range packages {
			if strings.Contains(strings.ToLower(p.Manifest.Name+" "+p.Manifest.Description), strings.ToLower(in.Query)) {
				list = append(list, p.Manifest)
			}
			if p.Manifest.Revision == in.Revision {
				candidate = &packages[i]
			}
		}
		if action == "search" {
			return list, nil
		}
		if candidate == nil {
			return nil, errToolMissing
		}
	}

	// Writers wait for existing invocations; no new call can enter during a swap.
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed || ctx.Err() != nil {
		return nil, errToolFailed
	}
	state := func() map[string]any {
		status := map[string]any{"enabled": s.enabled, "failed": s.failed.Load()}
		if s.current != nil {
			status["installed"] = s.current.Manifest
		}
		if s.previous != nil {
			status["previous"] = s.previous.Manifest
		}
		return status
	}
	switch action {
	case "status":
		return state(), nil
	case "health":
		if !s.enabled {
			return nil, errToolMissing
		}
		err := s.probe(ctx, s.current.Manifest, s.engine)
		s.failed.Store(err != nil)
		return state(), err
	case "disable":
		s.enabled = false
		if s.engine != nil {
			s.engine.close()
			s.engine = nil
		}
		return state(), nil
	case "enable", "reload":
		candidate = s.current
	case "rollback":
		candidate = s.previous
	case "preview", "install", "upgrade":
		if s.current != nil && candidate.Manifest.Revision <= s.current.Manifest.Revision {
			return nil, errSessionChanged
		}
		limits := map[string]any{
			"memory_bytes": s.policy.MemoryBytes, "input_bytes": s.policy.InputBytes,
			"output_bytes": s.policy.OutputBytes, "timeout": s.policy.Timeout, "max_concurrent": s.policy.MaxConcurrent,
		}
		preview := map[string]any{
			"manifest": candidate.Manifest, "permissions": s.rule, "limits": limits, "current": state(),
			"publisher_key": s.policy.Publishers[s.rule.Publisher], "source": s.policy.Feeds[s.rule.Feed],
		}
		review := workDigest(preview)
		if action == "preview" {
			engine, err := s.prepare(ctx, *candidate)
			if err != nil {
				return nil, err
			}
			if engine != nil {
				if err := engine.close(); err != nil {
					return nil, err
				}
			}
			preview["review"] = review
			return preview, nil
		}
		if review != in.Review || (action == "install") != (s.current == nil) {
			return nil, errSessionChanged
		}
	default:
		return nil, errWorkInput
	}
	if candidate == nil {
		return nil, errToolMissing
	}
	engine, err := s.prepare(ctx, *candidate)
	if err != nil {
		return nil, err
	}
	active := s.enabled || action == "enable"
	if active {
		if err := s.probe(ctx, candidate.Manifest, engine); err != nil {
			if engine != nil {
				engine.close()
			}
			return nil, errors.New("candidate health check failed; prior extension retained")
		}
	} else if engine != nil {
		if err := engine.close(); err != nil {
			return nil, err
		}
		engine = nil
	}
	if candidate != s.current {
		if err := s.persist(candidate); err != nil {
			if engine != nil {
				engine.close()
			}
			return nil, err
		}
		s.previous, s.current = s.current, candidate
	}
	if s.engine != nil {
		s.engine.close()
	}
	s.engine, s.enabled = engine, active
	s.failed.Store(false)
	return state(), nil
}

func (s *extensionSlot) invoke(ctx context.Context, user, op string, input json.RawMessage) (json.RawMessage, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	if !s.enabled || !slices.Contains(s.rule.Users, user) {
		return nil, errToolMissing
	}
	if len(input) == 0 || len(input) > int(s.policy.InputBytes) {
		return nil, errWorkInput
	}
	select {
	case s.capacity <- struct{}{}:
		defer func() { <-s.capacity }()
	default:
		return nil, errToolBusy
	}
	ctx, cancel := context.WithTimeout(ctx, time.Duration(s.policy.Timeout))
	defer cancel()
	if s.engine == nil {
		result, err := s.child(ctx, s.current.Manifest, op, input)
		s.failed.Store(err != nil)
		return result, err
	}

	var text string
	if s.rule.Capability == extension.Hook {
		if !slices.Contains(s.rule.Events, op) {
			return nil, errWorkDenied
		}
		text = string(planJSON(map[string]any{"event": op, "input": input}))
	} else if jsonv2.Unmarshal(input, &text) != nil || string(input) == "null" {
		return nil, errWorkInput
	}
	result, truncated, err := s.engine.invoke(ctx, s.name, user, text)
	s.failed.Store(err != nil || truncated)
	if err != nil || truncated {
		return nil, errToolFailed
	}
	return json.Marshal(result)
}

func (s *extensionSlot) generate(ctx context.Context, api string, data []byte) (*http.Response, error) {
	entry, _ := ctx.Value(identityKey{}).(apikey.Entry)
	var body struct {
		Stream bool `json:"stream"`
	}
	if api != ChatAPI || json.Unmarshal(data, &body) != nil || body.Stream {
		return nil, errWorkInput
	}
	reply, err := s.invoke(ctx, entry.Username, "chat", data)
	if err != nil {
		return nil, err
	}
	if _, status := sessionChatAnswer(reply, 200); status != 200 {
		return nil, errToolFailed
	}
	return &http.Response{StatusCode: 200, Header: http.Header{"Content-Type": {"application/json"}}, Body: io.NopCloser(bytes.NewReader(reply)), ContentLength: int64(len(reply))}, nil
}

func (handler *Handler) serveExtension(out http.ResponseWriter, req *http.Request) {
	if !handler.beginRequest(out, req) {
		return
	}
	defer handler.finishRequest()
	cfg := handler.policySnapshot()
	entry, _ := req.Context().Value(identityKey{}).(apikey.Entry)
	if !directNativeRequest(req, cfg.Listen) {
		writeError(out, 403, "native extension access required")
		return
	}
	out.Header().Set("Content-Type", "application/json")
	out.Header().Set("Cache-Control", "no-store")
	if req.Method == http.MethodGet {
		items := make(map[string]extension.Manifest)
		for name, s := range cfg.extensions {
			s.mu.RLock()
			if s.enabled && slices.Contains(s.rule.Users, entry.Username) {
				items[name] = s.current.Manifest
			}
			s.mu.RUnlock()
		}
		json.NewEncoder(out).Encode(items)
		return
	}
	s := cfg.extensions[req.PathValue("name")]
	if s == nil || s.rule.Model != "" || !s.available(entry.Username) {
		writeError(out, 404, "extension unavailable")
		return
	}
	var input struct {
		Input json.RawMessage `json:"input"`
		Event string          `json:"event,omitempty"`
	}
	if !readNativeSession(out, req, &input, int64(handler.Runtime().RequestBytes)) {
		return
	}
	op := s.rule.Capability
	if op == extension.Hook {
		op = input.Event
	} else if input.Event != "" {
		writeError(out, 400, "unexpected event")
		return
	}
	output, err := s.invoke(req.Context(), entry.Username, op, input.Input)
	switch {
	case errors.Is(err, errWorkInput):
		writeError(out, 400, "invalid extension input")
	case errors.Is(err, errToolBusy):
		writeError(out, 429, "extension busy")
	case errors.Is(err, errWorkDenied):
		writeError(out, 403, "event not permitted")
	case err != nil:
		writeError(out, 502, "extension call failed")
	default:
		json.NewEncoder(out).Encode(map[string]any{"output": output})
	}
}

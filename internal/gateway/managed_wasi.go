package gateway

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strings"
	"sync"
	"testing/fstest"
	"time"
	"unicode/utf8"

	"github.com/tetratelabs/wazero"
	"github.com/tetratelabs/wazero/imports/wasi_snapshot_preview1"
)

var (
	errToolBusy    = errors.New("managed tool capacity reached")
	errToolFailed  = errors.New("managed tool failed")
	errToolMissing = errors.New("managed tool unavailable")
)

type managedRuntime struct {
	treeMu    sync.Mutex
	processes map[string]*managedProcess
	access    *ListenerAccess
	engine    wazero.Runtime
	modules   map[string]wazero.CompiledModule
	policy    ManagedToolPolicy
	mu        sync.Mutex
	active    map[*toolOutput]context.CancelFunc
	jobs      sync.WaitGroup
}

func newManagedRuntime(ctx context.Context, policy ManagedToolPolicy) (*managedRuntime, error) {
	settings := wazero.NewRuntimeConfigInterpreter().WithCloseOnContextDone(true).
		WithMemoryLimitPages(uint32(policy.MemoryBytes / wasmPageBytes)).WithDebugInfoEnabled(false)
	engine := wazero.NewRuntimeWithConfig(ctx, settings)
	if _, err := wasi_snapshot_preview1.Instantiate(ctx, engine); err != nil {
		engine.Close(ctx)
		return nil, errors.New("cannot initialize WASI")
	}

	imports := engine.Module(wasi_snapshot_preview1.ModuleName).ExportedFunctionDefinitions()
	policy.Tools = maps.Clone(policy.Tools)
	modules := make(map[string]wazero.CompiledModule, len(policy.Tools))
	for name, tool := range policy.Tools {
		tool.Users = slices.Clone(tool.Users)
		if tool.Command != nil {
			cmd := *tool.Command
			cmd.Args = slices.Clone(cmd.Args)
			cmd.Env = maps.Clone(cmd.Env)
			cmd.Mounts = slices.Clone(cmd.Mounts)
			tool.Command = &cmd
		}

		policy.Tools[name] = tool
		if tool.Kind != "" {
			continue
		}

		module, err := tool.compile(ctx, engine, int64(policy.ModuleBytes))
		if err != nil {
			engine.Close(ctx)
			return nil, fmt.Errorf("managed tool %q: %w", name, err)
		}

		for _, imported := range module.ImportedFunctions() {
			namespace, function, _ := imported.Import()
			host := imports[function]
			if namespace != wasi_snapshot_preview1.ModuleName || host == nil ||
				!slices.Equal(host.ParamTypes(), imported.ParamTypes()) || !slices.Equal(host.ResultTypes(), imported.ResultTypes()) {
				engine.Close(ctx)
				return nil, fmt.Errorf("managed tool %q: unsupported WASI import", name)
			}
		}

		modules[name] = module
	}

	return &managedRuntime{engine: engine, modules: modules, policy: policy, active: make(map[*toolOutput]context.CancelFunc), processes: make(map[string]*managedProcess)}, nil
}

type toolOutput struct {
	buffer    bytes.Buffer
	limit     int
	truncated bool
}

func (out *toolOutput) Write(data []byte) (int, error) {
	count := min(len(data), out.limit-out.buffer.Len())
	if count < len(data) {
		out.truncated = true
	}

	out.buffer.Write(data[:count])
	return len(data), nil
}

func (tools *managedRuntime) reserve(ctx context.Context, out *toolOutput) (context.Context, func(), error) {
	tools.mu.Lock()
	defer tools.mu.Unlock()
	if tools.active == nil || len(tools.active) >= tools.policy.MaxConcurrent {
		return nil, nil, errToolBusy
	}

	ctx, cancel := context.WithTimeout(ctx, time.Duration(tools.policy.Timeout))
	tools.jobs.Add(1)
	tools.active[out] = cancel
	return ctx, func() {
		cancel()
		tools.mu.Lock()
		delete(tools.active, out)
		tools.mu.Unlock()
		tools.jobs.Done()
	}, nil
}

func (tools *managedRuntime) invoke(ctx context.Context, name, username, text string) (string, bool, error) {
	return tools.command(ctx, name, username, text, nil)
}

func (tools *managedRuntime) command(ctx context.Context, name, username, text string, files map[string]string) (string, bool, error) {
	tool, ok := tools.policy.Tools[name]
	if !ok || tools.modules[name] == nil || !slices.Contains(tool.Users, username) || !tools.access.permitsTarget(username, actionTool, name) {
		return "", false, errToolMissing
	}

	if int64(len(text)) > int64(tools.policy.InputBytes) || !utf8.ValidString(text) {
		return "", false, errToolFailed
	}

	out := &toolOutput{limit: int(tools.policy.OutputBytes)}
	ctx, release, err := tools.reserve(ctx, out)
	if err != nil {
		return "", false, err
	}

	defer release()
	if ctx.Err() != nil {
		return "", false, ctx.Err()
	}

	settings := wazero.NewModuleConfig().WithName("").WithStdin(strings.NewReader(text)).WithStdout(out)
	if cmd := tool.Command; cmd != nil {
		settings = settings.WithArgs(append([]string{name}, cmd.Args...)...)
		for _, key := range slices.Sorted(maps.Keys(cmd.Env)) {
			settings = settings.WithEnv(key, cmd.Env[key])
		}

		if len(cmd.Mounts) > 0 {
			snapshot := make(fstest.MapFS)
			for _, alias := range cmd.Mounts {
				content, found := files[alias]
				if !found {
					return "", false, errToolMissing
				}

				snapshot[alias] = &fstest.MapFile{Data: []byte(content), Mode: 0400}
			}

			settings = settings.WithFS(snapshot)
		}
	}

	instance, err := tools.engine.InstantiateModule(ctx, tools.modules[name], settings)
	if instance != nil {
		instance.Close(context.Background())
	}

	if ctx.Err() != nil {
		return "", false, ctx.Err()
	}

	if err != nil {
		return "", false, errToolFailed
	}

	data := out.buffer.Bytes()
	if out.truncated {
		for index := len(data) - 1; index >= 0 && index >= len(data)-utf8.UTFMax; index-- {
			if utf8.RuneStart(data[index]) {
				if !utf8.FullRune(data[index:]) {
					data = data[:index]
				}

				break
			}
		}
	}

	if !utf8.Valid(data) {
		return "", false, errToolFailed
	}

	return string(data), out.truncated, nil
}

func (tools *managedRuntime) close() error {
	tools.mu.Lock()
	for _, job := range tools.processes {
		job.stop()
	}

	clear(tools.processes)
	for _, cancel := range tools.active {
		cancel()
	}

	tools.active = nil
	tools.mu.Unlock()
	tools.jobs.Wait()
	return tools.engine.Close(context.Background())
}

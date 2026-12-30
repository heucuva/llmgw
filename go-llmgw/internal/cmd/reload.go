package cmd

import (
	"bufio"
	"context"
	"fmt"
	"io"
	"os"
	"reflect"
	"strings"
	"sync"

	"github.com/heucuva/go-llmgw/internal/gateway"
	"github.com/heucuva/go-llmgw/internal/npu"
	"github.com/spf13/cobra"
	"golang.org/x/term"
)

func (session *serveSession) monitorProfile(cmd *cobra.Command, path string, handler *gateway.Handler) *gateway.Profiles {
	out := cmd.ErrOrStderr()
	input, ok := cmd.InOrStdin().(*os.File)
	interactive := ok && term.IsTerminal(int(input.Fd()))
	override := func(config *gateway.Config) error { return overrideClassifier(cmd, config) }
	profiles := gateway.WatchProfile(handler, path, override, func(change gateway.ProfileChange) {
		fmt.Fprintln(out, profileNotice(change))
		if interactive && (change.State == "pending" || change.State == "failed") {
			fmt.Fprintln(out, "Type reload and press Enter to finish active requests and apply this profile.")
		}
	})
	if interactive && session.reload == nil {
		session.reload = make(chan struct{})
		go func() {
			lines := bufio.NewScanner(input)
			for lines.Scan() {
				if strings.EqualFold(strings.TrimSpace(lines.Text()), "reload") {
					select {
					case session.reload <- struct{}{}:
					case <-cmd.Context().Done():
						return
					}
				}
			}
		}()
	}

	return profiles
}

func profileNotice(change gateway.ProfileChange) string {
	fields := strings.Join(change.Fields, ", ")
	switch change.State {
	case "invalid":
		return "Profile unreadable or invalid. Keeping the current configuration."
	case "pending":
		text := "Profile changes awaiting reload: " + fields
		if change.ClearCache {
			text += ". Reloading will clear saved planner work."
		}

		return text
	case "draining":
		return "Reloading profile after active requests finish. New inference is paused."
	case "failed":
		return "Profile reload failed. Keeping the current configuration."
	case "restart":
		return "Restart serve to apply profile changes: " + fields
	default:
		if fields != "" {
			return "Applied live: " + fields
		}

		return "Serving the current profile."
	}
}

type workerExit struct {
	name    string
	service *npu.Service
}

type managedWorkers struct {
	ctx         context.Context
	diagnostics io.Writer
	failed      chan workerExit
	startOllama func(context.Context, gateway.Config) (func(), error)
	stopOllama  func()
	mu          sync.Mutex
	services    map[string]*npu.Service
	config      gateway.Config
}

func (managed *managedWorkers) current(exit workerExit) bool {
	managed.mu.Lock()
	defer managed.mu.Unlock()
	return managed.services[exit.name] == exit.service
}

func (managed *managedWorkers) close() {
	if managed.stopOllama != nil {
		managed.stopOllama()
	}

	for _, service := range managed.services {
		service.Close()
	}
}

func (managed *managedWorkers) supervise(name string, service *npu.Service) {
	<-service.Done()
	select {
	case managed.failed <- workerExit{name, service}:
	case <-managed.ctx.Done():
	}
}

func (managed *managedWorkers) prepare(config gateway.Config) (map[string]*npu.Service, func(bool), error) {
	next := make(map[string]*npu.Service)
	previous := managed.services
	var stop func()
	keepOllama := false
	finish := func(commit bool) {
		if !commit {
			for name, service := range next {
				if service != previous[name] {
					service.Close()
				}
			}

			if stop != nil && !keepOllama {
				stop()
			}

			return
		}

		managed.mu.Lock()
		managed.services = next
		managed.config = config
		managed.mu.Unlock()
		for name, service := range next {
			if service != previous[name] {
				go managed.supervise(name, service)
			}
		}

		for name, service := range previous {
			if next[name] != service {
				service.Close()
			}
		}

		if managed.stopOllama != nil && !keepOllama {
			managed.stopOllama()
		}

		managed.stopOllama = stop
	}

	group := config.Pool("classification")
	for _, member := range group.Members {
		model := config.Model(member.Model)
		if group.Disabled || member.Disabled || model.Disabled || model.NPU == nil {
			continue
		}

		old := managed.config.Model(model.Name)
		if previous[model.Name] != nil && old.Model == model.Model && reflect.DeepEqual(old.NPU.WithDefaults(), model.NPU.WithDefaults()) {
			next[model.Name] = previous[model.Name]
			continue
		}

		service, err := model.NPU.Start(managed.ctx, model.Model, managed.diagnostics)
		if err != nil {
			finish(false)
			return nil, nil, fmt.Errorf("start classifier %q: %w", model.Name, err)
		}

		next[model.Name] = service
	}

	if managed.startOllama != nil && len(ollamaModels(config)) != 0 {
		keepOllama = managed.stopOllama != nil && ollamaHost(managed.config.Runtime) == ollamaHost(config.Runtime)
		stop = managed.stopOllama
		if !keepOllama {
			var err error
			stop, err = managed.startOllama(managed.ctx, config)
			if err != nil {
				finish(false)
				return nil, nil, err
			}
		}
	}

	return next, finish, nil
}

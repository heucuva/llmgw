package gateway

import (
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"os"
	"sync"
	"time"

	"github.com/heucuva/llmgw/internal/npu"
)

type Profiles struct {
	mu       sync.Mutex
	handler  *Handler
	path     string
	override func(*Config) error
	notify   func(ProfileChange)
	revision string
	next     Config
	ready    chan (<-chan struct{})
}

func WatchProfile(handler *Handler, path string, override func(*Config) error, notify func(ProfileChange)) *Profiles {
	return &Profiles{handler: handler, path: path, override: override, notify: notify, ready: make(chan (<-chan struct{}), 1)}
}

func (profiles *Profiles) read() ([]byte, string) {
	data, err := os.ReadFile(profiles.path)
	if err != nil {
		return nil, "missing"
	}

	return data, fmt.Sprintf(`"%x"`, sha256.Sum256(data))
}

func (profiles *Profiles) report(change ProfileChange) {
	if profiles.notify != nil {
		profiles.notify(change)
	}
}

func (profiles *Profiles) Check() ProfileChange {
	profiles.mu.Lock()
	defer profiles.mu.Unlock()
	return profiles.check()
}

func (profiles *Profiles) Active(revision string) bool {
	profiles.mu.Lock()
	defer profiles.mu.Unlock()

	return profiles.check().State == "" && profiles.revision == revision
}

func (profiles *Profiles) check() ProfileChange {
	handler := profiles.handler
	handler.mu.Lock()
	current := handler.change
	handler.mu.Unlock()
	if current.State == "draining" {
		return current
	}

	data, revision := profiles.read()
	if revision == profiles.revision {
		return current
	}

	profiles.revision = revision
	next, err := decodeConfig(profiles.path, data)
	if err == nil && profiles.override != nil {
		err = profiles.override(&next)
	}

	if err != nil {
		change := ProfileChange{State: "invalid"}
		handler.mu.Lock()
		handler.change = change
		handler.mu.Unlock()
		profiles.report(change)
		return change
	}

	profiles.next = next
	change := handler.stage(next, revision)
	if len(change.Fields) > 0 || current.State != "" {
		profiles.report(change)
	}

	return change
}

func (profiles *Profiles) Request(revision string) error {
	profiles.mu.Lock()
	defer profiles.mu.Unlock()
	change := profiles.check()
	if revision == "" || change.Revision != revision {
		return errors.New("profile changed; review the current settings before reloading")
	}

	drained := profiles.handler.beginDrain(revision)
	if drained == nil {
		return errors.New("no reloadable profile change is pending")
	}

	change.State = "draining"
	profiles.report(change)
	profiles.ready <- drained
	return nil
}

type PrepareWorkers func(Config) (map[string]*npu.Service, func(bool), error)

func (profiles *Profiles) Run(ctx context.Context, prepare PrepareWorkers) {
	for {
		profiles.Check()
		select {
		case <-ctx.Done():
			return
		case <-time.After(time.Duration(profiles.handler.Runtime().ProfileInterval)):
		case drained := <-profiles.ready:
			select {
			case <-ctx.Done():
				profiles.handler.endDrain(false)
				return
			case <-drained:
				profiles.apply(ctx, prepare)
			}
		}
	}
}

func (profiles *Profiles) apply(ctx context.Context, prepare PrepareWorkers) {
	profiles.mu.Lock()
	next, revision := profiles.next, profiles.revision
	profiles.mu.Unlock()
	success := false
	defer func() {
		profiles.mu.Lock()
		defer profiles.mu.Unlock()
		profiles.handler.endDrain(success)
		if success {
			profiles.report(ProfileChange{State: "applied"})
		} else {
			profiles.report(ProfileChange{State: "failed", Revision: revision})
		}
	}()

	if _, current := profiles.read(); current != revision || ctx.Err() != nil {
		return
	}

	services := profiles.handler.router.options.NPUs
	if prepare != nil {
		prepared, finish, err := prepare(next)
		if err != nil {
			return
		}

		defer func() { finish(success) }()
		services = prepared
	}

	if _, current := profiles.read(); current != revision || ctx.Err() != nil {
		return
	}

	success = profiles.handler.replace(next, services) == nil
}

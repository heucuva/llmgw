package gateway

import (
	"context"
	"crypto/rand"
	"encoding/json"
	"net/http"
	"time"

	"github.com/heucuva/llmgw/internal/apikey"
)

type managedProcess struct {
	key     string
	stop    context.CancelFunc
	done    chan struct{}
	State   string         `json:"state"`
	Expires time.Time      `json:"expires_at"`
	Output  *managedResult `json:"output,omitempty"`
}

func (tools *managedRuntime) processStatus(out http.ResponseWriter, entry apikey.Entry, id string, stop bool) {
	tools.mu.Lock()
	job := tools.processes[id]
	if job == nil || job.key != entry.ID || !time.Now().Before(job.Expires) {
		tools.mu.Unlock()
		managedError(out, errToolMissing)
		return
	}

	if stop {
		delete(tools.processes, id)
		tools.mu.Unlock()

		// The command needs tools.mu to release its slot before we acknowledge cancellation.
		job.stop()
		<-job.done
		out.WriteHeader(http.StatusNoContent)
		return
	}

	status := *job
	tools.mu.Unlock()
	out.Header().Set("Content-Type", "application/json")
	json.NewEncoder(out).Encode(status)
}

func (handler *Handler) startManagedProcess(entry apikey.Entry, call managedCall, files map[string]string) (managedResult, error) {
	tools := handler.tools
	policy := tools.policy.Processes
	tools.mu.Lock()
	defer tools.mu.Unlock()
	if tools.active == nil || len(tools.processes) >= policy.MaxHandles {
		return managedResult{}, errToolBusy
	}

	id := rand.Text()
	expires := time.Now().UTC().Add(time.Duration(policy.TTL))
	if !entry.Expires.IsZero() && entry.Expires.Before(expires) {
		expires = entry.Expires
	}

	ctx, stop := context.WithDeadline(context.Background(), expires)
	job := &managedProcess{key: entry.ID, State: "running", stop: stop, done: make(chan struct{}), Expires: expires}
	tools.processes[id] = job
	tools.jobs.Go(func() {
		defer stop()
		defer func() {
			tools.mu.Lock()
			delete(tools.processes, id)
			tools.mu.Unlock()
		}()

		go func() {
			defer close(job.done)
			text, truncated, err := tools.command(ctx, call.Tool, entry.Username, call.Args["text"], files)
			tools.mu.Lock()
			defer tools.mu.Unlock()
			if err != nil {
				job.State = "failed"
				return
			}

			job.State = "completed"
			job.Output = &managedResult{Result: text, Truncated: truncated}
		}()

		const checkInterval = time.Second
		tick := time.NewTicker(checkInterval)
		defer tick.Stop()
		for {
			select {
			case <-ctx.Done():
				<-job.done
				return
			case now := <-tick.C:
				keys, err := handler.router.options.Keys.List()
				if err != nil || !activeIdentity(keys, entry.Username, entry.ID, now) {
					stop()
				}
			}
		}
	})
	return managedResult{Process: id}, nil
}

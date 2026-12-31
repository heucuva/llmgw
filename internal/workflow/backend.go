package workflow

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"os/exec"
	"runtime"
	"strings"
	"time"

	"github.com/heucuva/llmgw/internal/gateway"
	"github.com/heucuva/llmgw/internal/pipeline"
)

type Call struct {
	Backend      string   `json:"backend"`
	Model        string   `json:"model,omitempty"`
	Output       string   `json:"output"`
	Error        string   `json:"error,omitempty"`
	DurationMS   int64    `json:"duration_ms"`
	InputTokens  *int     `json:"input_tokens,omitempty"`
	OutputTokens *int     `json:"output_tokens,omitempty"`
	Cost         *float64 `json:"cost"`
}

type boundedOutput struct {
	data  strings.Builder
	limit int
}

func (out *boundedOutput) Write(data []byte) (int, error) {
	if len(data) > out.limit-out.data.Len() {
		return 0, errors.New("command output exceeds configured limit")
	}

	return out.data.Write(data)
}

func (runner *Runner) command(ctx context.Context, name string, args []string, input string, limit int, extra []string) (string, error) {
	cmd := exec.CommandContext(ctx, name, args...)
	cmd.Dir = runner.Directory
	cmd.Env = append(cmd.Environ(), extra...)
	cmd.Stdin = strings.NewReader(input)
	cmd.WaitDelay = time.Duration(runner.Runtime.ProbeTimeout)
	stdout := boundedOutput{limit: limit}
	stderr := boundedOutput{limit: int(runner.Runtime.ErrorBytes)}
	cmd.Stdout, cmd.Stderr = &stdout, &stderr
	if err := cmd.Run(); err != nil {
		if ctx.Err() != nil {
			return stdout.data.String(), ctx.Err()
		}

		return stdout.data.String(), fmt.Errorf("%w: %s", err, strings.TrimSpace(stderr.data.String()))
	}

	return stdout.data.String(), nil
}

func (runner *Runner) shell(ctx context.Context, script string, environment []string) (string, error) {
	name, args := "/bin/sh", []string{"-c", script}
	if runtime.GOOS == "windows" {
		name = "powershell.exe"
		args = []string{"-NoProfile", "-NonInteractive", "-Command", "$ErrorActionPreference='Stop'\n" + script + "\nif (!$?) { exit 1 }"}
	}

	return runner.command(ctx, name, args, "", int(runner.Runtime.ReplyBytes), environment)
}

func (runner *Runner) invoke(ctx context.Context, id, prompt string) Call {
	const million = 1_000_000
	start := time.Now()
	backend := runner.backend(id)
	model := runner.Models[id]
	call := Call{Backend: id, Model: model.Model}
	ctx, cancel := context.WithTimeout(ctx, time.Duration(cmp.Or(backend.Timeout, runner.Runtime.RequestTimeout)))
	defer cancel()
	var reply gateway.WorkflowReply
	var err error
	if backend.Command != "" {
		reply.Text, err = runner.command(ctx, backend.Command, backend.Args, prompt, int(runner.Runtime.ReplyBytes), nil)
		if err == nil && strings.TrimSpace(reply.Text) == "" {
			err = errors.New("empty CLI response")
		}
	} else {
		reply, err = model.Query(ctx, prompt)
	}

	call.Output, call.DurationMS = reply.Text, time.Since(start).Milliseconds()
	if err != nil {
		call.Error = err.Error()
	}

	if reply.Usage {
		call.InputTokens, call.OutputTokens = &reply.Input, &reply.Output
		if backend.InputCost != nil && backend.OutputCost != nil {
			cost := (float64(reply.Input)**backend.InputCost + float64(reply.Output)**backend.OutputCost) / million
			call.Cost = &cost
		}
	}

	return call
}

func (runner *Runner) query(ctx context.Context, step Step, calls *[]Call) (string, error) {
	ids := runner.Roles[step.Role].Backends
	groups := make([][]Call, len(ids))
	invoke := func(ctx context.Context, index int) bool {
		id := ids[index]
		if status := runner.status(id); status.Problem != "" {
			groups[index] = []Call{{Backend: id, Model: status.Model, Error: status.Problem}}
			return false
		}

		for attempt := 0; ; attempt++ {
			call := runner.invoke(ctx, id, step.Prompt)
			groups[index] = append(groups[index], call)
			if call.Error == "" || ctx.Err() != nil || attempt >= runner.backend(id).MaxRetries {
				return call.Error == ""
			}
		}
	}

	if step.Execution == parallel {
		executor := pipeline.NewExecutor[bool](ctx, len(ids))
		defer executor.Close()
		for index, id := range ids {
			if backend := runner.backend(id); backend.Enabled == nil || *backend.Enabled {
				executor.Start(func(ctx context.Context) bool { return invoke(ctx, index) })
			}
		}
		for executor.Available() < len(ids) {
			executor.Next()
		}
	} else {
		for index, id := range ids {
			if step.Execution == first && runner.status(id).Problem != "" {
				continue
			}

			if invoke(ctx, index) || step.Execution == first || ctx.Err() != nil {
				break
			}
		}
	}

	var outputs []string
	var failures []error
	for _, attempts := range groups {
		if len(attempts) == 0 {
			continue
		}

		*calls = append(*calls, attempts...)
		last := attempts[len(attempts)-1]
		if last.Error != "" {
			failures = append(failures, fmt.Errorf("%s: %s", last.Backend, last.Error))
		} else if step.Execution == parallel {
			outputs = append(outputs, "["+last.Backend+"]\n"+last.Output)
		} else {
			return last.Output, nil
		}
	}

	if len(outputs)+len(failures) == 0 {
		return "", fmt.Errorf("no available backends for role %s", step.Role)
	}

	return strings.Join(outputs, "\n\n"), errors.Join(failures...)
}

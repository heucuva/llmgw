package workflow

import (
	"cmp"
	"context"
	"crypto/rand"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/heucuva/llmgw/internal/gateway"
)

type Result struct {
	Name       string   `json:"name"`
	Type       string   `json:"type"`
	Inputs     []string `json:"inputs,omitempty"`
	Calls      []Call   `json:"calls,omitempty"`
	Output     string   `json:"output"`
	Error      string   `json:"error,omitempty"`
	DurationMS int64    `json:"duration_ms"`
	Reused     bool     `json:"reused,omitempty"`
}

type Run struct {
	Request
	Inference  *gateway.WorkflowResult `json:"inference,omitempty"`
	ID         string                  `json:"id"`
	Parent     string                  `json:"parent,omitempty"`
	Directory  string                  `json:"directory"`
	Team       string                  `json:"team,omitempty"`
	Started    time.Time               `json:"started"`
	State      string                  `json:"state"`
	Steps      []Result                `json:"steps"`
	Persistent bool                    `json:"persistent"`
	Definition string                  `json:"definition"`
}

func (plan *Plan) execute(ctx context.Context, step Step, outputs map[string]string, result *Result) error {
	runner := plan.runner
	ctx, cancel := context.WithTimeout(ctx, time.Duration(cmp.Or(step.Timeout, runner.Runtime.RequestTimeout)))
	defer cancel()
	vars := variables{plan: plan, step: step, outputs: outputs}
	items, err := vars.iterations()
	if err != nil {
		return err
	}

	var combined strings.Builder
	for index, item := range items {
		if err := ctx.Err(); err != nil {
			return err
		}

		vars.item = item
		resolved := step
		if err := vars.render(&resolved); err != nil {
			return err
		}

		result.Inputs = append(result.Inputs, cmp.Or(resolved.Prompt, resolved.Run, resolved.Verify))
		var output string
		switch resolved.Type {
		case "query":
			output, err = runner.query(ctx, resolved, &result.Calls)
		case "store":
			output = resolved.Prompt
		case "shell", "apply":
			var environment []string
			vars.shellEnv = &environment
			command := step
			if err := vars.render(&command); err != nil {
				return err
			}

			vars.shellEnv = nil
			if resolved.Type == "apply" {
				output, err = plan.apply(resolved, outputs[resolved.Source], func() (string, error) {
					return runner.shell(ctx, command.Verify, environment)
				})
			} else if plan.Name == Review {
				output, err = runner.command(ctx, "git", plan.gitArgs, "", int(runner.DiffBytes), nil)
				if err == nil && output == "" {
					err = errors.New("no changes in review scope")
				}
			} else {
				output, err = runner.shell(ctx, command.Run, environment)
			}
		}

		if index != 0 {
			combined.WriteByte('\n')
		}

		if len(output) > int(runner.Runtime.ReplyBytes)-combined.Len() {
			return errors.New("workflow output exceeds runtime.reply_bytes")
		}

		combined.WriteString(output)
		result.Output = combined.String()
		if err != nil {
			return err
		}
	}

	return nil
}

func (plan *Plan) Execute(ctx context.Context, prior *Run, history *History) (*Run, error) {
	if prior != nil {
		if history == nil || prior.State == "completed" || prior.Definition != plan.signature() || prior.Directory != plan.Directory {
			return nil, errors.New("cannot resume completed or changed workflow, or resume without a vault")
		}

		release, err := history.acquire(prior.ID)
		if err != nil {
			return nil, err
		}

		defer release()
		current, err := history.Read(prior.ID)
		if err != nil || current.State != prior.State || len(current.Steps) != len(prior.Steps) {
			return nil, errors.New("run changed since preview")
		}

		prior = current
	}

	for _, step := range plan.definition {
		if step.Type == "store" && history == nil {
			return nil, errors.New("store requires an unlocked listener vault")
		}
	}

	run := &Run{Request: plan.Request, ID: rand.Text(), Directory: plan.Directory, Team: plan.Team,
		State: "running", Started: time.Now().UTC(), Persistent: history != nil, Definition: plan.signature()}
	if prior != nil {
		run.Parent = prior.ID
	}

	if history != nil {
		release, err := history.acquire(run.ID)
		if err != nil {
			return nil, err
		}

		defer release()
		if err := history.save(run); err != nil {
			return nil, err
		}
	}

	outputs := make(map[string]string)
	for index, step := range plan.definition {
		result := Result{Name: step.Name, Type: step.Type}
		var err error
		if prior != nil && index < len(prior.Steps) && prior.Steps[index].Error == "" && prior.Steps[index].Name == step.Name {
			result = prior.Steps[index]
			result.Reused = true
		} else {
			start := time.Now()
			err = plan.execute(ctx, step, outputs, &result)
			result.DurationMS = time.Since(start).Milliseconds()
		}

		if err != nil {
			result.Error, run.State = err.Error(), "failed"
		} else if index+1 == len(plan.definition) {
			run.State = "completed"
		}

		run.Steps = append(run.Steps, result)
		outputs[step.Name] = result.Output
		if history != nil {
			err = errors.Join(err, history.save(run))
		}

		if err != nil {
			return run, fmt.Errorf("step %s: %w", step.Name, err)
		}
	}

	return run, nil
}

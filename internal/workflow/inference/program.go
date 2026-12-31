package inference

import "context"

type Program[Label ~string] struct {
	Queries []Step[Label]
	Stages  []Step[Label]
}

func (program Program[Label]) Stage(kind string) *Step[Label] {
	for index := range program.Stages {
		if program.Stages[index].Type == kind {
			return &program.Stages[index]
		}
	}

	return nil
}

func (program Program[Label]) CoordinatorRoute(round, attempt int, recovering bool, fallback Label, pools map[string]string) (Label, string) {
	kind := Synthesize
	if round == 1 && attempt == 1 && !recovering {
		kind, fallback = Plan, ""
	}

	if stage := program.Stage(kind); stage != nil {
		if pool := stage.TargetPool(pools); pool != "" {
			return Label(pool), pool
		}

		if stage.Workload != "" {
			return stage.Workload, ""
		}
	}

	return fallback, ""
}

func (program Program[Label]) Run(ctx context.Context, tools Toolbox) error {
	planner := program.Stage(Plan)
	review := program.Stage(Review)
	for autonomous := 0; ; autonomous++ {
		if err := ctx.Err(); err != nil {
			return err
		}

		state := tools.State()
		tools.Round(state.Rounds + 1)
		if state.Workers {
			name := Query
			if state.Prepared || len(program.Queries) == 0 {
				name = program.Stage(Execute).Name
			}

			if err := tools.Progress(name, "workers"); err != nil {
				return err
			}
		}

		if handoff, err := execute(ctx, tools); err != nil {
			return err
		} else if handoff {
			return tools.Finish()
		}

		state = tools.State()
		if len(program.Queries) > 0 && !state.Prepared {
			var dependencies []string
			if planner != nil {
				dependencies = planner.DependsOn
			}

			if err := tools.Join(dependencies, planner == nil); err != nil {
				return err
			}
		}

		if planner == nil {
			return tools.Finish()
		}

		if !state.UntilDone && state.SoftRounds > 0 && autonomous >= state.SoftRounds {
			return tools.Checkpoint(false)
		}

		step, phase := planner, "coordinator"
		if state.Rounds > 0 {
			step = program.Stage(Synthesize)
		}

		if state.Reviewed {
			phase = "revision"
		}

		if err := tools.Progress(step.Name, phase); err != nil {
			return err
		}

		required := state.RequireAction && !state.Recovering && (state.Rounds == 0 || state.Adaptive && !state.Delegated)
		calls, err := program.propose(ctx, tools, step.Prompt, required, state)
		if err != nil {
			if _, conflict := CompletedID(err); conflict && ctx.Err() == nil {
				return tools.Checkpoint(true)
			}

			return err
		}

		if !calls && state.Blocked {
			return tools.Checkpoint(false)
		}

		tools.Accept()
		if calls {
			if err := tools.Dispatch(false); err != nil {
				return err
			}

			continue
		}

		if review == nil || state.Reviewed {
			return tools.Finish()
		}

		if err := tools.Progress(review.Name, Review); err != nil {
			return err
		}

		if err := tools.Review(); err != nil {
			return err
		}
	}
}

func (program Program[Label]) propose(ctx context.Context, tools Toolbox, prompt string, required bool, state State) (bool, error) {
	for retry := 0; ; retry++ {
		calls, err := tools.Generate(prompt, required)
		if err != nil || !calls {
			return false, err
		}

		if err := tools.Progress(program.Stage(Build).Name, ""); err != nil {
			return false, err
		}

		err = tools.Build()
		if err == nil {
			return true, nil
		}

		if !state.Adaptive || retry >= state.DelegationRetries || ctx.Err() != nil {
			return false, tools.Reject(err)
		}

		tools.Correct(err, retry+1)
	}
}

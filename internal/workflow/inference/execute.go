package inference

import "context"

func execute(ctx context.Context, tools Toolbox) (bool, error) {
	for {
		if err := ctx.Err(); err != nil {
			return false, err
		}

		if tools.Notify() {
			return true, nil
		}

		before := tools.State()
		if before.Queued {
			tools.Drain()
		} else if before.Workers {
			if err := tools.Execute(); err != nil {
				return false, err
			}
		}

		state := tools.State()
		if state.Pending {
			if tools.Deliver(before.Queued) {
				return true, nil
			}
		} else if state.MoreCalls {
			if err := tools.Dispatch(true); err != nil {
				return false, err
			}
		} else {
			return tools.Notify(), nil
		}
	}
}

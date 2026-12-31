package pipeline

import "context"

type Batch[Result any] struct {
	Ready    func() []int
	Prepare  func(int) (func(context.Context) Result, error)
	Progress func()
	Complete func(Result) error
}

func (batch Batch[Result]) Run(ctx context.Context, limit int) error {
	executor := NewExecutor[Result](ctx, limit)
	defer executor.Close()

	for {
		if err := ctx.Err(); err != nil {
			return err
		}

		ready := batch.Ready()
		for _, index := range ready[:min(len(ready), executor.Available())] {
			work, err := batch.Prepare(index)
			if err != nil {
				return err
			}

			executor.Start(work)
		}

		batch.Progress()
		result, ok := executor.Next()
		if !ok {
			return nil
		}

		if err := batch.Complete(result); err != nil {
			return err
		}

		batch.Progress()
	}
}

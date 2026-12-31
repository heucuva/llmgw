package pipeline

import "context"

type Executor[Result any] struct {
	ctx       context.Context
	cancel    context.CancelFunc
	finished  chan Result
	available int
	active    int
}

func NewExecutor[Result any](ctx context.Context, limit int) *Executor[Result] {
	ctx, cancel := context.WithCancel(ctx)
	return &Executor[Result]{ctx: ctx, cancel: cancel, finished: make(chan Result), available: limit}
}

func (executor *Executor[Result]) Available() int {
	return executor.available
}

func (executor *Executor[Result]) Start(work func(context.Context) Result) {
	if executor.available <= 0 {
		panic("pipeline: dispatch exceeds concurrency limit")
	}

	executor.active++
	executor.available--
	go func() {
		executor.finished <- work(executor.ctx)
	}()
}

func (executor *Executor[Result]) Next() (Result, bool) {
	if executor.active == 0 {
		var zero Result
		return zero, false
	}

	result := <-executor.finished
	executor.active--
	executor.available++
	return result, true
}

func (executor *Executor[Result]) Close() {
	executor.cancel()
	for executor.active > 0 {
		executor.Next()
	}
}

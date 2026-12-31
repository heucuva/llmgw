package inference

type Toolbox interface {
	Accept()
	Build() error
	Checkpoint(conflict bool) error
	Correct(reason error, retry int)
	Deliver(draining bool) bool
	Dispatch(continuation bool) error
	Drain()
	Execute() error
	Finish() error
	Generate(prompt string, required bool) (bool, error)
	Join(dependencies []string, final bool) error
	Notify() bool
	Progress(name, phase string) error
	Reject(reason error) error
	Review() error
	Round(number int)
	State() State
}

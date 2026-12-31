package inference

type Task struct {
	ID, Role, Parent, Criteria string
	Depends                    []string
	Done, Failed, Busy         bool
}

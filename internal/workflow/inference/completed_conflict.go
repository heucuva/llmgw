package inference

import "errors"

type completedConflict struct {
	id string
}

func (conflict *completedConflict) Error() string {
	return "duplicate adaptive task id; this task is already complete"
}

func CompletedID(err error) (string, bool) {
	var conflict *completedConflict
	if errors.As(err, &conflict) {
		return conflict.id, true
	}

	return "", false
}

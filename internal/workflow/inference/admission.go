package inference

import "fmt"

func CheckAdmission(admitted, outstanding, additional, maximum, concurrent, queued int) error {
	if maximum > 0 && admitted+additional > maximum {
		return fmt.Errorf("workflow task budget is %d", maximum)
	}

	if outstanding+additional-concurrent > queued {
		return fmt.Errorf("workflow permits %d concurrent and %d queued tasks",
			concurrent,
			queued)
	}

	return nil
}

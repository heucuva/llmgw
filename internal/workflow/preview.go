package workflow

type Preview struct {
	Step
	Targets []Status `json:"targets,omitempty"`
	Reused  bool     `json:"reused,omitempty"`
}

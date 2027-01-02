package workflow

type Role struct {
	Description string   `json:"description,omitempty"`
	Backends    []string `json:"backends"`
	Execution   string   `json:"execution,omitempty"`
}

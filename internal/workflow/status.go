package workflow

import (
	"github.com/heucuva/llmgw/internal/units"
)

type Status struct {
	Name       string         `json:"name"`
	Model      string         `json:"model,omitempty"`
	Command    string         `json:"command,omitempty"`
	Args       []string       `json:"args,omitempty"`
	Timeout    units.Duration `json:"timeout,omitempty"`
	MaxRetries int            `json:"max_retries,omitempty"`
	Remote     bool           `json:"remote,omitempty"`
	Problem    string         `json:"problem,omitempty"`
}

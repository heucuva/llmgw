package workflow

import (
	"github.com/heucuva/llmgw/internal/units"
)

type Backend struct {
	Command    string         `json:"command,omitempty"`
	Args       []string       `json:"args,omitempty"`
	Enabled    *bool          `json:"enabled,omitempty"`
	Timeout    units.Duration `json:"timeout,omitempty"`
	MaxRetries int            `json:"max_retries,omitempty"`
	InputCost  *float64       `json:"input_cost_per_million,omitempty"`
	OutputCost *float64       `json:"output_cost_per_million,omitempty"`
}

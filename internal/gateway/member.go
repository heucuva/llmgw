package gateway

import (
	"github.com/heucuva/llmgw/internal/units"
)

type Member struct {
	Model    string      `json:"model"`
	Capacity units.Slots `json:"capacity,omitempty"`
	Disabled bool        `json:"disabled,omitempty"`
	Settings
}

package gateway

import (
	"github.com/heucuva/llmgw/internal/units"
)

type PoolStatus struct {
	QueueStats
	Name      string        `json:"name"`
	Strategy  string        `json:"strategy"`
	Capacity  units.Slots   `json:"capacity"`
	Available units.Slots   `json:"available"`
	Active    int           `json:"active"`
	Queued    int           `json:"queued"`
	Members   []ModelStatus `json:"members"`
}

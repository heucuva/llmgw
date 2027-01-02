package gateway

import (
	"github.com/heucuva/llmgw/internal/units"
)

type ProcessPolicy struct {
	MaxHandles int            `json:"max_handles"`
	TTL        units.Duration `json:"ttl"`
}

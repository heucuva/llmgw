package gateway

import (
	"github.com/heucuva/llmgw/internal/units"
)

type WorktreePolicy struct {
	Projects map[string]TreeProject `json:"projects"`
	MaxTrees int                    `json:"max_trees"`
	MaxBytes units.ByteSize         `json:"max_bytes"`
}

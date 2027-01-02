package memory

import (
	"github.com/heucuva/llmgw/internal/units"
)

type KnowledgePolicy struct {
	MaxFacts     int                       `json:"max_facts"`
	MaxBytes     units.ByteSize            `json:"max_bytes"`
	MaxRevisions int                       `json:"max_revisions"`
	Groups       map[string]KnowledgeGroup `json:"groups,omitempty"`
}

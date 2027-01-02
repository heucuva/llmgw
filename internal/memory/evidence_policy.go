package memory

import (
	"github.com/heucuva/llmgw/internal/units"
)

type EvidencePolicy struct {
	MaxRevisions int            `json:"max_revisions"`
	MaxBytes     units.ByteSize `json:"max_bytes"`
}

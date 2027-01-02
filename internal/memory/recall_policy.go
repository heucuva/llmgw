package memory

import (
	"github.com/heucuva/llmgw/internal/units"
)

type RecallPolicy struct {
	MaxResults     int            `json:"max_results"`
	MaxBytes       units.ByteSize `json:"max_bytes"`
	AllowAttach    bool           `json:"allow_attach,omitempty"`
	AllowActive    bool           `json:"allow_active,omitempty"`
	EmbeddingSpace string         `json:"embedding_space,omitempty"`
	IndexBytes     units.ByteSize `json:"index_bytes,omitempty"`
}

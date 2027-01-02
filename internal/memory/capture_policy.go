package memory

import (
	"github.com/heucuva/llmgw/internal/units"
)

type CapturePolicy struct {
	KeepTurns int            `json:"keep_turns"`
	DraftTTL  units.Duration `json:"draft_ttl"`
}

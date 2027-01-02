package research

import (
	"github.com/heucuva/llmgw/internal/units"
)

type ReportPolicy struct {
	MaxJobs           int            `json:"max_jobs"`
	MaxSources        int            `json:"max_sources"`
	MaxFollow         int            `json:"max_follow"`
	MaxBytes          units.ByteSize `json:"max_bytes"`
	Timeout           units.Duration `json:"timeout"`
	Retention         units.Duration `json:"retention"`
	ModelTokens       int            `json:"model_tokens,omitempty"`
	MaxPlanningRounds int            `json:"max_planning_rounds,omitempty"`
}

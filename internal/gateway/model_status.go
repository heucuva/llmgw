package gateway

import (
	"time"

	"github.com/heucuva/llmgw/internal/units"
)

type ModelStatus struct {
	Protocol          string        `json:"protocol,omitempty"`
	Name              string        `json:"name"`
	Active            int           `json:"active"`
	Capacity          units.Slots   `json:"capacity"`
	Available         units.Slots   `json:"available"`
	Disabled          bool          `json:"disabled,omitempty"`
	Pools             []string      `json:"pools,omitempty"`
	Warmup            *WarmupStatus `json:"warmup,omitempty"`
	Assignments       int64         `json:"assignments"`
	Continuations     int64         `json:"continuations"`
	Retries           int64         `json:"retries"`
	Calls             int64         `json:"calls"`
	ReasoningWarnings int64         `json:"reasoning_warnings"`
	ReasoningStops    int64         `json:"reasoning_stops"`
	MeanMS            float64       `json:"mean_ms"`
	Input             int64         `json:"input_tokens"`
	Output            int64         `json:"output_tokens"`
	OutputRate        float64       `json:"output_rate"`
	outputTime        time.Duration
	lastUsed          time.Time
}

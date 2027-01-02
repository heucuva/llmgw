package gateway

import (
	"github.com/heucuva/llmgw/internal/units"
)

type HostedFlowPolicy struct {
	MaxRuns     int                   `json:"max_runs"`
	MaxSteps    int                   `json:"max_steps"`
	MaxBytes    units.ByteSize        `json:"max_bytes"`
	Definitions map[string]HostedFlow `json:"definitions"`
}

package gateway

import (
	"github.com/heucuva/llmgw/internal/units"
)

type QueueLimits struct {
	MaxWaiters     int            `json:"max_waiters"`
	Timeout        units.Duration `json:"timeout"`
	WaitInactive   bool           `json:"wait_inactive"`
	InitialBackoff units.Duration `json:"initial_backoff,omitempty"`
	MaxBackoff     units.Duration `json:"max_backoff,omitempty"`
	BackoffFactor  int            `json:"backoff_factor,omitempty"`
}

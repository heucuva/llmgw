package gateway

import (
	"cmp"

	"github.com/heucuva/llmgw/internal/units"
)

type WorkflowReadLimits struct {
	MaxIdentical   int            `json:"max_identical,omitempty"`
	MaxReads       int            `json:"max_reads,omitempty"`
	ReadTTL        units.Duration `json:"read_ttl,omitempty"`
	MaxCorrections *int           `json:"max_corrections,omitempty"`
	MaxSequential  *int           `json:"max_sequential,omitempty"`
	PageLines      int            `json:"page_lines,omitempty"`
}

func (limits WorkflowReadLimits) apply(policy ReadLoopPolicy) ReadLoopPolicy {
	policy.MaxIdentical = cmp.Or(limits.MaxIdentical, policy.MaxIdentical)
	policy.MaxReads = cmp.Or(limits.MaxReads, policy.MaxReads)
	policy.ReadTTL = cmp.Or(limits.ReadTTL, policy.ReadTTL)
	policy.MaxCorrections = cmp.Or(limits.MaxCorrections, policy.MaxCorrections)
	policy.MaxSequential = cmp.Or(limits.MaxSequential, policy.MaxSequential)
	policy.PageLines = cmp.Or(limits.PageLines, policy.PageLines)
	return policy
}

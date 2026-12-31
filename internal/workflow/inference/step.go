package inference

import (
	"errors"
	"fmt"
	"strings"
)

const (
	Direct     = "direct"
	Query      = "query"
	Plan       = "plan"
	Build      = "build"
	Execute    = "execute"
	Synthesize = "synthesize"
	Review     = "review"
	Planner    = "planner"
)

type Step[Label ~string] struct {
	Name          string            `json:"name"`
	Type          string            `json:"type"`
	DependsOn     []string          `json:"depends_on,omitempty"`
	Prompt        string            `json:"prompt,omitempty"`
	Role          string            `json:"role,omitempty"`
	Workload      Label             `json:"workload,omitempty"`
	Pool          string            `json:"pool,omitempty"`
	PoolFrom      string            `json:"pool_from,omitempty"`
	CategoryPools map[string]string `json:"category_pools,omitempty"`
}

func (step Step[Label]) CategoryPool(category string) string {
	if category == "" {
		return ""
	}

	if pool, found := step.CategoryPools[category]; found {
		return pool
	}

	return step.CategoryPools["*"]
}

func (step Step[Label]) TargetPool(pools map[string]string) string {
	if step.PoolFrom != "" {
		return pools[step.PoolFrom]
	}

	return step.Pool
}

func (step Step[Label]) Node() (string, []string) {
	return step.Name, step.DependsOn
}

func (step Step[Label]) Validate() error {
	if step.Prompt != "" && strings.TrimSpace(step.Prompt) == "" {
		return errors.New("blank prompt")
	}

	allowsWorkload := step.Type == Direct || step.Type == Query || step.Type == Synthesize || step.Type == Review
	if step.Role != "" && step.Type != Query || step.Workload != "" && !allowsWorkload {
		return errors.New("invalid role or workload for stage")
	}

	if step.Pool != "" && step.PoolFrom != "" {
		return errors.New("specify only one of pool or pool_from")
	}

	if len(step.CategoryPools) != 0 && (step.Type != Execute || step.Pool != "" || step.PoolFrom != "") {
		return errors.New("category_pools requires an execute step without pool or pool_from")
	}

	if (step.Pool != "" || step.PoolFrom != "") && (step.Workload != "" || !allowsWorkload && step.Type != Plan && step.Type != Execute) {
		return errors.New("invalid pool or conflicting workload for stage")
	}

	switch step.Type {
	case Direct:
		if step.Prompt != "" {
			return errors.New("direct forwarding does not take a prompt")
		}
	case Query:
		if step.Prompt == "" {
			return errors.New("query requires prompt")
		}
	case Planner, Plan, Build, Execute, Synthesize, Review:
	default:
		return fmt.Errorf("unsupported listener stage %q", step.Type)
	}

	return nil
}

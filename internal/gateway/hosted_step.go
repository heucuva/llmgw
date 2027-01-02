package gateway

import (
	"strings"

	"github.com/heucuva/llmgw/internal/units"
)

type HostedStep struct {
	Name      string            `json:"name"`
	Type      string            `json:"type"`
	DependsOn []string          `json:"depends_on,omitempty"`
	When      *stepCondition    `json:"when,omitempty"`
	ForEach   string            `json:"for_each,omitempty"`
	MaxItems  int               `json:"max_items,omitempty"`
	Tool      string            `json:"tool,omitempty"`
	Args      map[string]string `json:"args,omitempty"`
	Prompt    string            `json:"prompt,omitempty"`
	Outputs   map[string]string `json:"outputs,omitempty"`
	Reviewer  string            `json:"reviewer,omitempty"`
	Responder string            `json:"responder,omitempty"`
	TTL       units.Duration    `json:"ttl,omitempty"`
}

func (step HostedStep) Node() (string, []string) {
	return step.Name, step.DependsOn
}

func (step HostedStep) Validate() error {
	if step.Name == "input" || step.Name == "item" || (step.ForEach == "") != (step.MaxItems == 0) || step.MaxItems < 0 ||
		step.TTL < 0 || !validFlowSchema(step.Outputs) || step.Type != "question" && step.Responder != "" ||
		step.Type != "tool" && step.Tool != "" || step.Type == "tool" && (step.Prompt != "" || len(step.Outputs) > 0) {
		return errWorkInput
	}

	switch step.Type {
	case "question", "model":
		if strings.TrimSpace(step.Prompt) == "" || len(step.Outputs) == 0 || step.Type == "question" && step.Reviewer != "" {
			return errWorkInput
		}
	case "tool":
		if step.Tool == "" {
			return errWorkInput
		}
	default:
		return errWorkInput
	}

	return nil
}

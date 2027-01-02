package workflow

import (
	"regexp"

	"github.com/heucuva/llmgw/internal/pipeline"
)

const (
	first       = "first"
	parallel    = "parallel"
	fallback    = "fallback"
	defaultRole = "default"
	Review      = "repository-review"
)

var identifier = regexp.MustCompile(`^[A-Za-z0-9_][A-Za-z0-9_-]*$`)

type Definition struct {
	Name        string `json:"name"`
	Description string `json:"description,omitempty"`
	Steps       []Step `json:"steps"`
}

func validMode(mode string) bool {
	return mode == "" || mode == first || mode == parallel || mode == fallback
}

func (definition Definition) ordered() ([]Step, error) {
	return pipeline.Compile(definition.Name, definition.Steps)
}

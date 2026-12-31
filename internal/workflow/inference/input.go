package inference

import (
	"errors"
	"fmt"
	"strings"
)

type Input struct {
	Type    string   `json:"type"`
	Label   string   `json:"label"`
	Default string   `json:"default"`
	Options []Option `json:"options"`
}

func (input Input) Validate() error {
	if input.Type != "select" || strings.TrimSpace(input.Label) == "" {
		return errors.New("expected a select with a label")
	}

	seen := make(map[string]bool)
	for _, option := range input.Options {
		if strings.TrimSpace(option.Value) == "" || strings.TrimSpace(option.Label) == "" || seen[option.Value] {
			return fmt.Errorf("invalid or duplicate option %q", option.Value)
		}

		if option.Value == "auto" && option.Pool != "" {
			return errors.New("auto cannot specify a pool")
		}

		if option.Route != "" && (option.Route != ClassifierRoute || option.Pool != "") {
			return errors.New("expected route: classifier without a pool")
		}

		seen[option.Value] = true
	}

	if !seen[input.Default] {
		return errors.New("default must name an option")
	}

	return nil
}

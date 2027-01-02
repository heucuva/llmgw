package gateway

import (
	"errors"
	"fmt"
	"slices"
	"strings"
)

type RoutePreference struct {
	Workflow string   `json:"workflow,omitempty"`
	Prefer   []string `json:"prefer,omitempty"`
}

func (route RoutePreference) validate() error {
	if route.Workflow == "" && len(route.Prefer) == 0 {
		return errors.New("expected a workflow or preferred workers")
	}

	if route.Workflow != "" && !routeName.MatchString(route.Workflow) {
		return fmt.Errorf("invalid planner workflow %q", route.Workflow)
	}

	for index, name := range route.Prefer {
		if strings.TrimSpace(name) == "" || slices.Contains(route.Prefer[:index], name) {
			return fmt.Errorf("blank or duplicate preferred worker %q", name)
		}
	}

	return nil
}

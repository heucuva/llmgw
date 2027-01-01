package gateway

import (
	"errors"
	"fmt"
	"math"
	"slices"

	"github.com/heucuva/llmgw/internal/units"
)

type ResearchPolicy struct {
	MaxConcurrent int                       `json:"max_concurrent"`
	Timeout       units.Duration            `json:"timeout"`
	ResponseBytes units.ByteSize            `json:"response_bytes"`
	TextBytes     units.ByteSize            `json:"text_bytes"`
	Sources       map[string]ResearchSource `json:"sources"`
}

func (policy ResearchPolicy) validate(access *ListenerAccess) error {
	if access == nil || len(policy.Sources) == 0 {
		return errors.New("research requires listener_access and at least one source")
	}

	if policy.MaxConcurrent < 1 || policy.Timeout <= 0 {
		return errors.New("research requires positive max_concurrent and timeout")
	}

	if policy.ResponseBytes <= 0 || policy.ResponseBytes >= math.MaxInt || policy.TextBytes <= 0 || policy.TextBytes >= math.MaxInt {
		return errors.New("research requires positive, representable response_bytes and text_bytes")
	}

	for name, source := range policy.Sources {
		if !routeName.MatchString(name) || len(source.Users) == 0 || !source.validURL() {
			return errors.New("research.sources requires valid names, users and fixed HTTPS pages without credentials, query or fragment")
		}

		for index, username := range source.Users {
			if slices.Contains(source.Users[:index], username) || !slices.Contains(access.Users[username], scopeResearchRead) {
				return fmt.Errorf("research.sources.%s requires distinct listener users with research:read", name)
			}
		}
	}

	return nil
}

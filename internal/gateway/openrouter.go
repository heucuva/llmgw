package gateway

import (
	"errors"
	"regexp"
	"strings"
)

const (
	OpenRouterChat = "openrouter-chat"
	OpenRouterURL  = "https://openrouter.ai/api/v1"
)

var (
	errOpenRouterInput = errors.New("pinned OpenRouter Chat requires text messages without routing overrides or unsupported options")
	openRouterModel    = regexp.MustCompile(`^[a-zA-Z0-9][a-zA-Z0-9._-]*/[a-zA-Z0-9][a-zA-Z0-9._-]*$`)
	openRouterProvider = regexp.MustCompile(`^[a-z0-9][a-z0-9._-]*(/[a-z0-9][a-z0-9._-]*){0,3}$`)
)

func (worker Endpoint) validateOpenRouter() error {
	if !openRouterModel.MatchString(worker.Model) || strings.HasPrefix(strings.ToLower(worker.Model), "openrouter/") {
		return errors.New("OpenRouter requires a single author/model ID without routing variants")
	}

	if !openRouterProvider.MatchString(worker.OpenRouterProvider) {
		return errors.New("openrouter_provider must be a single provider slug")
	}

	return nil
}

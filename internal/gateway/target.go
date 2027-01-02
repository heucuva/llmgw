package gateway

import (
	"errors"
	"net"
	"net/url"
	"strings"

	"github.com/heucuva/llmgw/internal/npu"
)

type Target struct {
	Account            string            `json:"account,omitempty"`
	Anthropic          *AnthropicOptions `json:"anthropic,omitempty"`
	BaseURL            string            `json:"base_url,omitempty"`
	Protocol           string            `json:"protocol,omitempty"`
	OpenRouterProvider string            `json:"openrouter_provider,omitempty"`
	Model              string            `json:"model"`
	KeyEnv             string            `json:"key_env,omitempty"`
	NPU                *npu.Config       `json:"npu,omitempty"`
	managed            *npu.Service
}

func (target Target) validate(remote bool, listenPort string) error {
	if target.NPU != nil {
		if remote || target.BaseURL != "" || target.KeyEnv != "" || target.Account != "" || strings.TrimSpace(target.Model) == "" {
			return errors.New("managed NPU requires a local model without base_url or key_env")
		}

		return target.NPU.Validate()
	}

	base, err := url.Parse(target.BaseURL)
	if err != nil || base.Hostname() == "" || (base.Scheme != "http" && base.Scheme != "https") ||
		base.User != nil || base.RawQuery != "" || base.ForceQuery || base.Fragment != "" ||
		(base.Port() != "" && !validPort(base.Port())) {
		return errors.New("base_url must be an HTTP(S) base URL without credentials, query or fragment")
	}

	model := strings.ToLower(strings.TrimSpace(target.Model))
	if model == "" {
		return errors.New("model is required")
	}

	local := net.ParseIP(base.Hostname()).IsLoopback() || strings.EqualFold(base.Hostname(), "localhost")
	if !remote && (!local || strings.HasSuffix(model, ":cloud") || strings.HasSuffix(model, "-cloud")) {
		return errors.New("local targets require a loopback URL and a local model; mark external workers remote")
	}

	if local && base.Port() == listenPort {
		return errors.New("target must not point back to the gateway port")
	}

	if !local && base.Scheme != "https" && !net.ParseIP(base.Hostname()).IsPrivate() {
		return errors.New("public endpoints require HTTPS")
	}

	return nil
}

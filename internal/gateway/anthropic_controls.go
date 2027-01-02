package gateway

import (
	"encoding/json"
	"slices"
	"strings"
)

type requestCache struct {
	Type string `json:"type"`
	TTL  string `json:"ttl,omitempty"`
}

type messagesControls struct {
	betas                     []string
	thinking, effort, display string
	budget                    int
	top                       *requestCache
	cache                     bool
	tools, system, blocks     []*requestCache
}

func reviewedBetas(value string) bool {
	seen := make(map[string]bool)
	for item := range strings.SplitSeq(value, ",") {
		name := strings.TrimSpace(item)
		if seen[name] {
			return false
		}

		switch name {
		case "claude-code-20250219", "interleaved-thinking-2025-05-14", "effort-2025-11-24",
			"structured-outputs-2025-11-13", "prompt-caching-2024-07-31":
			seen[name] = true
		default:
			return false
		}
	}

	return true
}

func (input messagesInput) controls(betas string) (*messagesControls, error) {
	settings := &messagesControls{top: input.Cache}
	if betas != "" {
		for beta := range strings.SplitSeq(betas, ",") {
			settings.betas = append(settings.betas, strings.TrimSpace(beta))
		}
	}

	if input.Output != nil {
		settings.effort = input.Output.Effort
		switch settings.effort {
		case "", "low", "medium", "high", "xhigh", "max":
		default:
			return nil, errMessagesInput
		}
	}

	if t := input.Thinking; t != nil {
		settings.thinking, settings.budget, settings.display = t.Type, t.Budget, t.Display
		if t.Display != "" && t.Display != "omitted" && t.Display != "summarized" {
			return nil, errMessagesInput
		}

		switch t.Type {
		case "disabled":
			if t.Budget != 0 || t.Display != "" || settings.effort != "" {
				return nil, errMessagesInput
			}
		case "enabled", "adaptive":
			if t.Type == "enabled" && (t.Budget < 1024 || input.Max > 0 && t.Budget >= input.Max) ||
				t.Type == "adaptive" && t.Budget != 0 || input.Temperature != nil || input.TopP != nil ||
				input.Choice != nil && (input.Choice.Type == "any" || input.Choice.Type == "tool") {
				return nil, errMessagesInput
			}
		default:
			return nil, errMessagesInput
		}
	}

	for _, tool := range input.Tools {
		settings.tools = append(settings.tools, tool.Cache)
	}

	collect := func(data json.RawMessage, dst *[]*requestCache) error {
		blocks, err := listenerBlocks(data)
		if err != nil {
			return err
		}

		for _, b := range blocks {
			*dst = append(*dst, b.Cache)
		}

		return nil
	}
	if input.System != nil && collect(input.System, &settings.system) != nil {
		return nil, errMessagesInput
	}

	for _, message := range input.Messages {
		if collect(message.Content, &settings.blocks) != nil {
			return nil, errMessagesInput
		}
	}

	var count int
	short := false
	for _, list := range [][]*requestCache{settings.tools, settings.system, settings.blocks, {settings.top}} {
		for _, c := range list {
			if c == nil {
				continue
			}

			count++
			if count > 4 || c.Type != "ephemeral" || c.TTL != "" && c.TTL != "5m" && c.TTL != "1h" || short && c.TTL == "1h" {
				return nil, errMessagesInput
			}

			short = c.TTL != "1h"
		}
	}

	settings.cache = count != 0
	if !settings.cache {
		if settings.thinking == "" && settings.effort == "" && len(settings.betas) == 0 {
			return nil, nil
		}

		settings.tools, settings.system, settings.blocks = nil, nil, nil
	}

	return settings, nil
}

func (c *messagesControls) supports(options AnthropicOptions) bool {
	if c == nil {
		return true
	}

	if c.cache && !options.RequestCache || (c.thinking != "" && c.thinking != "disabled" || c.effort != "") && !options.AdaptiveThinking {
		return false
	}

	for _, beta := range c.betas {
		if !slices.ContainsFunc(strings.Split(options.Betas, ","), func(name string) bool { return strings.TrimSpace(name) == beta }) {
			return false
		}
	}

	return true
}

func (c *messagesControls) available(config Config) bool {
	for _, m := range config.Models {
		if !m.Disabled && m.Protocol == AnthropicMessages && c.supports(m.Anthropic.withDefaults()) {
			return true
		}

	}

	return false
}

func (c *messagesControls) disablesThinking() bool {
	return c != nil && c.thinking == "disabled"
}

func (c *messagesControls) apply(options AnthropicOptions, payload map[string]any, system []messageBlock, messages []nativeMessage, count bool) error {
	if c == nil {
		return nil
	}

	if !c.supports(options) {
		return errMessagesInput
	}

	if c.thinking != "" {
		thinking := map[string]any{"type": c.thinking}
		if c.budget != 0 {
			if maxTokens, ok := payload["max_tokens"].(int); ok && c.budget >= maxTokens {
				return errMessagesInput
			}

			thinking["budget_tokens"] = c.budget
		}

		if c.display != "" {
			thinking["display"] = c.display
		}

		payload["thinking"] = thinking
		if c.disablesThinking() {
			if output, ok := payload["output_config"].(map[string]any); ok {
				delete(output, "effort")
				if len(output) == 0 {
					delete(payload, "output_config")
				}
			}
		}
	}

	if c.effort != "" {
		output, _ := payload["output_config"].(map[string]any)
		if output == nil {
			output = make(map[string]any)
		}

		output["effort"] = c.effort
		payload["output_config"] = output
	}

	if !c.cache || count {
		return nil
	}

	delete(payload, "cache_control")
	if c.top != nil {
		payload["cache_control"] = c.top
	}

	tools, _ := payload["tools"].([]map[string]any)
	if len(c.tools) != len(tools) || len(c.system) != len(system) {
		return errMessagesInput
	}

	for i, tool := range tools {
		if c.tools[i] != nil {
			tool["cache_control"] = c.tools[i]
		}
	}

	for i := range system {
		system[i].Cache = c.system[i]
	}

	at := 0
	for _, m := range messages {
		for i, b := range m.Content {
			if b.Type == "thinking" || b.Type == "redacted_thinking" {
				continue
			}

			if at >= len(c.blocks) {
				return errMessagesInput
			}

			m.Content[i].Cache = c.blocks[at]
			at++
		}
	}

	if at != len(c.blocks) {
		return errMessagesInput
	}

	return nil
}

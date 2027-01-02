package gateway

import (
	"encoding/json"
	"errors"
)

type AnthropicOptions struct {
	Betas              string `json:"betas,omitempty"`
	RequestCache       bool   `json:"request_cache,omitempty"`
	AdaptiveThinking   bool   `json:"adaptive_thinking"`
	DefaultOutput      int    `json:"default_output_tokens"`
	CacheTTL           string `json:"cache_ttl"`
	ServiceTier        string `json:"service_tier"`
	DisableSampling    bool   `json:"disable_sampling"`
	DisableStructured  bool   `json:"disable_structured_output"`
	DisableForcedTools bool   `json:"disable_forced_tools"`
}

func (options *AnthropicOptions) withDefaults() AnthropicOptions {
	var result AnthropicOptions
	if options != nil {
		result = *options
	}

	if result.DefaultOutput == 0 {
		result.DefaultOutput = defaultMessagesOutput
	}

	return result
}

func (options AnthropicOptions) validate() error {
	if options.Betas != "" && !reviewedBetas(options.Betas) {
		return errors.New("anthropic.betas contains duplicate or unsupported beta features")
	}

	if options.DefaultOutput < 1 {
		return errors.New("anthropic.default_output_tokens must be positive")
	}

	if options.CacheTTL != "" && options.CacheTTL != "5m" && options.CacheTTL != "1h" {
		return errors.New("anthropic.cache_ttl must be empty, 5m or 1h")
	}

	if options.ServiceTier != "" && options.ServiceTier != "auto" && options.ServiceTier != "standard_only" {
		return errors.New("anthropic.service_tier must be empty, auto or standard_only")
	}

	return nil
}

type messagesRequirements struct {
	document     bool
	unsupported  bool
	sampling     bool
	bothSampling bool
	singleTool   bool
	structured   bool
	forced       bool
}

func messagesNeeds(body map[string]json.RawMessage) messagesRequirements {
	var needs messagesRequirements
	for key, raw := range body {
		if string(raw) == "null" {
			continue
		}

		switch key {
		case "messages", "input", "instructions", "model", "stream", "stream_options", "tools",
			"max_tokens", "max_output_tokens", "max_completion_tokens", "stop", "user", "metadata", "safety_identifier":
		case "parallel_tool_calls":
			needs.singleTool = string(raw) == "false" && body["tools"] != nil && string(body["tool_choice"]) != `"none"`
		case "temperature", "top_p":
			needs.bothSampling = needs.sampling
			needs.sampling = true
		case "reasoning_effort", "reasoning":
		case "text", "response_format":
			needs.structured = true
		case "tool_choice":
			needs.forced = string(raw) != `"auto"` && string(raw) != `"none"`
		case "store", "background", "logprobs":
			if string(raw) != "false" {
				needs.unsupported = true
			}
		case "n":
			if string(raw) != "1" {
				needs.unsupported = true
			}
		case "include":
			var fields []string
			if json.Unmarshal(raw, &fields) != nil || len(fields) > 1 || len(fields) == 1 && fields[0] != "reasoning.encrypted_content" {
				needs.unsupported = true
			}
		case "service_tier":
			if string(raw) != `"auto"` && string(raw) != `"default"` {
				needs.unsupported = true
			}
		case "truncation":
			if string(raw) != `"disabled"` {
				needs.unsupported = true
			}
		default:
			needs.unsupported = true
		}
	}

	return needs
}

func (options AnthropicOptions) supports(needs messagesRequirements) bool {
	return !needs.unsupported && !needs.bothSampling && !(needs.sampling && options.DisableSampling) &&
		!(needs.structured && options.DisableStructured) && !(needs.forced && options.DisableForcedTools)
}

func messagesFormat(api string, body map[string]json.RawMessage) (json.RawMessage, error) {
	raw := body["response_format"]
	if api == ResponsesAPI && body["text"] != nil {
		var text map[string]json.RawMessage
		if json.Unmarshal(body["text"], &text) != nil || len(text) > 1 || len(text) == 1 && text["format"] == nil {
			return nil, errMessagesInput
		}

		raw = text["format"]
	}

	if raw == nil || string(raw) == "null" {
		return nil, nil
	}

	var format struct {
		Type   string
		Schema json.RawMessage
		Nested struct{ Schema json.RawMessage } `json:"json_schema"`
	}
	if json.Unmarshal(raw, &format) != nil {
		return nil, errMessagesInput
	}

	if format.Type == "text" {
		return nil, nil
	}

	if api == ChatAPI {
		format.Schema = format.Nested.Schema
	}

	if format.Type != "json_schema" || len(format.Schema) == 0 || format.Schema[0] != '{' {
		return nil, errMessagesInput
	}

	return format.Schema, nil
}

func (options AnthropicOptions) apply(api string, body map[string]json.RawMessage, payload map[string]any, count bool) error {
	if !options.supports(messagesNeeds(body)) {
		return errMessagesInput
	}

	schema, err := messagesFormat(api, body)
	if err != nil {
		return err
	}

	output := make(map[string]any)
	if schema != nil {
		output["format"] = map[string]any{"type": "json_schema", "schema": schema}
	}

	if raw := body["reasoning"]; raw != nil {
		var fields map[string]json.RawMessage
		if json.Unmarshal(raw, &fields) != nil || len(fields) > 1 || len(fields) == 1 && fields["effort"] == nil {
			return errMessagesInput
		}
	}

	effort, err := requestedEffort(api, body)
	if err != nil {
		return errMessagesInput
	}

	switch effort {
	case "off", "none":
		payload["thinking"] = map[string]string{"type": "disabled"}
	case "", "low", "medium", "high", "xhigh", "max":
		if options.AdaptiveThinking {
			needs := messagesNeeds(body)
			if needs.forced || needs.sampling {
				return errMessagesInput
			}

			payload["thinking"] = map[string]string{"type": "adaptive"}
		} else if effort != "" {
			return errMessagesInput
		}

		if effort != "" {
			output["effort"] = effort
		}
	default:
		return errMessagesInput
	}

	if len(output) > 0 {
		payload["output_config"] = output
	}

	if count {
		return nil
	}

	if options.CacheTTL != "" {
		payload["cache_control"] = map[string]string{"type": "ephemeral", "ttl": options.CacheTTL}
	}

	if string(body["service_tier"]) == `"default"` {
		options.ServiceTier = "standard_only"
	}

	if options.ServiceTier != "" {
		payload["service_tier"] = options.ServiceTier
	}

	if raw := body["stop"]; raw != nil && string(raw) != "null" {
		var stops []string
		var stop string
		if json.Unmarshal(raw, &stop) == nil {
			stops = []string{stop}
		} else if json.Unmarshal(raw, &stops) != nil {
			return errMessagesInput
		}

		payload["stop_sequences"] = stops
	}

	for _, key := range []string{"temperature", "top_p"} {
		if raw := body[key]; raw != nil && string(raw) != "null" {
			var value float64
			if json.Unmarshal(raw, &value) != nil || value < 0 || value > 1 {
				return errMessagesInput
			}

			payload[key] = value
		}
	}

	return nil
}

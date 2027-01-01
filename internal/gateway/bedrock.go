package gateway

import (
	"crypto/rand"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"regexp"
	"slices"
	"strings"

	"github.com/heucuva/llmgw/internal/codec"
)

const (
	BedrockConverse = "bedrock-converse"
	bedrockPrefix   = "https://bedrock-runtime."
	bedrockSuffix   = ".amazonaws.com"
)

var bedrockModel = regexp.MustCompile(`^((us|eu|apac)\.)?(anthropic\.claude|amazon\.nova)-[a-z0-9]+([.-][a-z0-9]+)*(:[0-9]+)?$`)

func BedrockRegions() []string {
	return []string{
		"ap-northeast-1", "ap-northeast-2", "ap-northeast-3", "ap-south-1", "ap-south-2",
		"ap-southeast-1", "ap-southeast-2", "ca-central-1", "eu-central-1", "eu-central-2",
		"eu-north-1", "eu-south-1", "eu-south-2", "eu-west-1", "eu-west-2", "eu-west-3",
		"sa-east-1", "us-east-1", "us-east-2", "us-west-2",
	}
}

func BedrockURL(region string) string {
	return bedrockPrefix + region + bedrockSuffix
}

func (target Target) bedrockRegion() string {
	host, ok := strings.CutPrefix(target.BaseURL, bedrockPrefix)
	if !ok {
		return ""
	}

	region, ok := strings.CutSuffix(host, bedrockSuffix)
	if !ok {
		return ""
	}

	return region
}

func (target Target) BedrockGeography() string {
	prefix, _, _ := strings.Cut(target.Model, ".")
	switch prefix {
	case "us", "eu", "apac":
		return strings.ToUpper(prefix)
	}

	return ""
}

type bedrockGeneration struct {
	worker    Endpoint
	streaming bool
}

func (generation *bedrockGeneration) payload(api string, data []byte) (string, []byte, error) {
	worker := generation.worker
	if err := worker.validateHostedChat(); err != nil {
		return "", nil, err
	}

	var body map[string]json.RawMessage
	if json.Unmarshal(data, &body) != nil || !worker.nativeTextInput(api, body) {
		return "", nil, errHostedChatInput
	}

	if raw := body["stream"]; raw != nil && json.Unmarshal(raw, &generation.streaming) != nil {
		return "", nil, errHostedChatInput
	}

	_, system, messages, err := worker.nativeInput(api, body)
	if err != nil || len(messages) == 0 || messages[0].Role != "user" || messages[len(messages)-1].Role != "user" {
		return "", nil, errHostedChatInput
	}

	type textBlock struct {
		Text string `json:"text"`
	}
	blocks := func(content []messageBlock) []textBlock {
		result := make([]textBlock, len(content))
		for index, block := range content {
			result[index].Text = block.Text
		}

		return result
	}

	turns := make([]map[string]any, len(messages))
	for index, message := range messages {
		turns[index] = map[string]any{"role": message.Role, "content": blocks(message.Content)}
	}

	payload := map[string]any{"messages": turns}
	if len(system) > 0 {
		payload["system"] = blocks(system)
	}

	config := make(map[string]any)
	limit, err := worker.nativeLimit(body)
	if err != nil {
		return "", nil, errHostedChatInput
	}

	if limit > 0 {
		config["maxTokens"] = limit
	}

	for name, field := range map[string]string{"temperature": "temperature", "top_p": "topP"} {
		if raw := body[name]; raw != nil {
			var value float64
			if string(raw) == "null" || json.Unmarshal(raw, &value) != nil || value < 0 || value > 1 {
				return "", nil, errHostedChatInput
			}

			config[field] = value
		}
	}

	if raw := body["stop"]; raw != nil && string(raw) != "null" {
		var stop string
		var stops []string
		if json.Unmarshal(raw, &stop) == nil {
			stops = []string{stop}
		} else if json.Unmarshal(raw, &stops) != nil {
			return "", nil, errHostedChatInput
		}

		if len(stops) == 0 || slices.Contains(stops, "") {
			return "", nil, errHostedChatInput
		}

		config["stopSequences"] = stops
	}

	if len(config) > 0 {
		payload["inferenceConfig"] = config
	}

	path := "model/" + worker.Model + "/converse"
	if generation.streaming {
		path += "-stream"
	}

	return path, planJSON(payload), nil
}

var errBedrockReply = errors.New("invalid or unsupported Bedrock Converse reply")

type bedrockUsage struct {
	Input  *int `json:"inputTokens"`
	Output *int `json:"outputTokens"`
	Total  *int `json:"totalTokens"`
	Read   int  `json:"cacheReadInputTokens"`
	Write  int  `json:"cacheWriteInputTokens"`
}

func (usage *bedrockUsage) translated() (*messagesUsage, error) {
	if usage == nil {
		return nil, nil
	}

	if usage.Input == nil || usage.Output == nil {
		return nil, errBedrockReply
	}

	counts := &messagesUsage{Input: *usage.Input, Output: *usage.Output, Read: usage.Read, Write: usage.Write}
	if !counts.valid() || usage.Total != nil && *usage.Total != counts.Input+counts.Output+counts.Read+counts.Write {
		return nil, errBedrockReply
	}

	return counts, nil
}

func bedrockStop(reason string) string {
	switch reason {
	case "end_turn", "stop_sequence", "max_tokens", "model_context_window_exceeded":
		return reason
	case "guardrail_intervened", "content_filtered":
		return "refusal"
	}

	return ""
}

func (generation *bedrockGeneration) response(api string, response *http.Response) (*http.Response, error) {
	if response.StatusCode != http.StatusOK {
		defer response.Body.Close()
		code := "upstream_error"
		switch response.StatusCode {
		case http.StatusTooManyRequests:
			code = "rate_limit_error"
		case http.StatusForbidden, http.StatusUnauthorized:
			code = "authentication_error"
		case http.StatusBadRequest:
			code = "invalid_request_error"
		}

		return providerJSON(response, planJSON(map[string]any{"error": map[string]string{"type": code, "code": code, "message": "Bedrock: " + code}})), nil
	}

	if generation.streaming {
		if !strings.HasPrefix(response.Header.Get("Content-Type"), "application/vnd.amazon.eventstream") {
			response.Body.Close()
			return nil, errBedrockReply
		}

		generation.stream(api, response)
		return response, nil
	}

	defer response.Body.Close()
	if !strings.HasPrefix(response.Header.Get("Content-Type"), "application/json") {
		return nil, errBedrockReply
	}

	var native struct {
		Output struct {
			Message struct {
				Role    string
				Content json.RawMessage
			}
		}
		StopReason string
		Usage      *bedrockUsage
	}
	limit := int64(generation.worker.settings().ReplyBytes)
	data, err := io.ReadAll(io.LimitReader(response.Body, limit+1))
	if err != nil || int64(len(data)) > limit || json.Unmarshal(data, &native) != nil || native.Output.Message.Role != "assistant" {
		return nil, errBedrockReply
	}

	reply := messagesReply{Model: generation.worker.Model, ID: "bedrock_" + rand.Text(), Stop: bedrockStop(native.StopReason)}
	var content []struct {
		Text *string `json:"text"`
	}
	if codec.Decode(native.Output.Message.Content, &content) != nil || reply.Stop == "" {
		return nil, errBedrockReply
	}

	for _, part := range content {
		if part.Text == nil {
			return nil, errBedrockReply
		}

		if *part.Text != "" {
			reply.Content = append(reply.Content, messageBlock{Type: "text", Text: *part.Text})
		}
	}

	if len(reply.Content) == 0 && reply.Stop == "end_turn" {
		return nil, errBedrockReply
	}

	reply.Usage, err = native.Usage.translated()
	if err != nil {
		return nil, err
	}

	result, err := reply.translated(api, nil)
	if err != nil {
		return nil, errBedrockReply
	}

	return providerJSON(response, planJSON(result)), nil
}

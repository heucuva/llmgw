package gateway

import (
	"encoding/json"
	"errors"
	"regexp"
	"slices"
	"strings"

	"github.com/heucuva/llmgw/internal/codec"
)

const (
	AzureOpenAIChat = "azure-openai-chat"
	BedrockMantle   = "bedrock-mantle"
	CerebrasChat    = "cerebras-chat"
	CerebrasURL     = "https://api.cerebras.ai/v1"
	DeepSeekChat    = "deepseek-chat"
	DeepSeekURL     = "https://api.deepseek.com"
	FoundryChat     = "foundry-chat"
	MistralChat     = "mistral-chat"
	MistralURL      = "https://api.mistral.ai/v1"
	NVIDIAChat      = "nvidia-chat"
	NVIDIAURL       = "https://integrate.api.nvidia.com/v1"
	SambaNovaChat   = "sambanova-chat"
	SambaNovaURL    = "https://api.sambanova.ai/v1"
)

var (
	errHostedChatInput = errors.New("unsupported hosted request, completion limit or streaming option")
	azureOpenAIBase    = regexp.MustCompile(`^https://[a-z0-9][a-z0-9-]{0,61}[a-z0-9]\.(openai|services\.ai)\.azure\.com/openai/v1$`)
	azureDeployment    = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._-]*$`)
	mantleModel        = regexp.MustCompile(`^[a-zA-Z0-9][a-zA-Z0-9._-]*(:[0-9]+)?$`)
)

func MantleRegions() []string {
	return []string{
		"ap-northeast-1", "ap-south-1", "ap-southeast-2", "ap-southeast-3", "eu-central-1",
		"eu-north-1", "eu-south-1", "eu-west-1", "eu-west-2", "sa-east-1", "us-east-1", "us-east-2", "us-west-2",
	}
}

func MantleURL(region, prefix string) string {
	return "https://bedrock-mantle." + region + ".api.aws" + prefix
}

func (target Target) HostedDeployment() bool {
	switch target.Protocol {
	case AzureOpenAIChat, BedrockConverse, BedrockMantle, FoundryChat, VertexGenerateContent:
		return true
	}

	return false
}

func (target Target) HostedChat() bool {
	switch target.Protocol {
	case CerebrasChat, DeepSeekChat, MistralChat, NVIDIAChat, OpenRouterChat, SambaNovaChat:
		return true
	}

	return target.HostedDeployment()
}

func (target Target) ValidHostedChatURL() bool {
	switch target.Protocol {
	case AzureOpenAIChat:
		return azureOpenAIBase.MatchString(target.BaseURL)
	case FoundryChat:
		return azureOpenAIBase.MatchString(target.BaseURL) && strings.HasSuffix(target.BaseURL, ".services.ai.azure.com/openai/v1")
	case BedrockMantle:
		return slices.ContainsFunc(MantleRegions(), func(region string) bool {
			return target.BaseURL == MantleURL(region, "/v1") || target.BaseURL == MantleURL(region, "/openai/v1")
		})
	case BedrockConverse:
		return slices.Contains(BedrockRegions(), target.bedrockRegion())
	case VertexGenerateContent:
		return target.VertexLocation() != ""
	case CerebrasChat:
		return target.BaseURL == CerebrasURL
	case DeepSeekChat:
		return target.BaseURL == DeepSeekURL
	case MistralChat:
		return target.BaseURL == MistralURL
	case NVIDIAChat:
		return target.BaseURL == NVIDIAURL
	case OpenRouterChat:
		return target.BaseURL == OpenRouterURL
	case SambaNovaChat:
		return target.BaseURL == SambaNovaURL
	default:
		return false
	}
}

func (worker Endpoint) validateHostedChat() error {
	if !worker.Remote || !worker.ValidHostedChatURL() || worker.Account == "" && !providerKeyName.MatchString(worker.KeyEnv) ||
		worker.Account != "" && worker.KeyEnv != "" {
		return errors.New("hosted Chat requires the official HTTPS base URL, remote routing and a per-model key_env or matching provider account")
	}

	chat := slices.Contains(worker.APIs, ChatAPI)
	if worker.NPU != nil || worker.IsClassifier() || worker.Vision || worker.DisableChatTools != chat {
		return errors.New("hosted text generation requires no vision, NPU or classifier and disable_chat_tools only when Chat is enabled")
	}

	if worker.HostedDeployment() {
		if worker.Pool == plannerPool {
			return errors.New("text-only hosted deployments cannot serve as tool planners")
		}

		if worker.Protocol == VertexGenerateContent && !vertexModel.MatchString(worker.Model) {
			return errors.New("Vertex AI requires one Google Gemini model ID")
		}

		if worker.Protocol == BedrockConverse && !bedrockModel.MatchString(worker.Model) {
			return errors.New("Bedrock requires a Claude or Nova model ID with an optional us., eu. or apac. prefix")
		}

		if worker.Protocol == BedrockMantle && !mantleModel.MatchString(worker.Model) {
			return errors.New("Bedrock Mantle requires a single model ID")
		}

		if (worker.Protocol == AzureOpenAIChat || worker.Protocol == FoundryChat) && !azureDeployment.MatchString(worker.Model) {
			return errors.New("Azure OpenAI and Foundry require one deployment name")
		}

		if worker.Protocol == FoundryChat && !slices.Equal(worker.APIs, []string{ChatAPI}) {
			return errors.New("Foundry requires only the Chat API")
		}

		responses := slices.Contains(worker.APIs, ResponsesAPI)
		if !(len(worker.APIs) == 1 && (chat || responses) || len(worker.APIs) == 2 && chat && responses) {
			return errors.New("expected Chat, Responses or both without duplicates")
		}

		return nil
	}

	if !slices.Equal(worker.APIs, []string{ChatAPI}) {
		return errors.New("hosted Chat requires only the Chat API")
	}

	if worker.Protocol == OpenRouterChat {
		return worker.validateOpenRouter()
	}

	return nil
}

func (worker Endpoint) hostedChatPayload(api string, data []byte) ([]byte, error) {
	if err := worker.validateHostedChat(); err != nil {
		return nil, err
	}

	var body map[string]json.RawMessage
	if worker.Protocol == BedrockConverse || worker.Protocol == VertexGenerateContent ||
		!slices.Contains(worker.APIs, api) || json.Unmarshal(data, &body) != nil || body == nil {
		return nil, errHostedChatInput
	}

	body["model"] = planJSON(worker.Model)
	if api == ResponsesAPI && (worker.Protocol == AzureOpenAIChat || worker.Protocol == BedrockMantle) {
		return statelessResponsesPayload(body)
	}

	if api != ChatAPI || body["messages"] == nil {
		return nil, errHostedChatInput
	}

	switch worker.Protocol {
	case OpenRouterChat:
		if !validPinnedChat(body) {
			return nil, errOpenRouterInput
		}

		body["provider"] = planJSON(map[string]any{"only": []string{worker.OpenRouterProvider}, "allow_fallbacks": false})
		return json.Marshal(body)

	case AzureOpenAIChat, BedrockMantle, CerebrasChat, FoundryChat, NVIDIAChat, SambaNovaChat:
		if !validPinnedChat(body) || worker.Protocol != AzureOpenAIChat && body["max_tokens"] != nil && body["max_completion_tokens"] != nil {
			return nil, errHostedChatInput
		}

		switch worker.Protocol {
		case AzureOpenAIChat, BedrockMantle, CerebrasChat:
			return json.Marshal(body)
		}
	}

	if limit := body["max_completion_tokens"]; limit != nil {
		if body["max_tokens"] != nil {
			return nil, errHostedChatInput
		}

		body["max_tokens"] = limit
		delete(body, "max_completion_tokens")
	}

	if raw := body["stream_options"]; worker.Protocol == MistralChat && raw != nil {
		var options struct {
			IncludeUsage bool `json:"include_usage"`
		}
		if codec.Decode(raw, &options) != nil {
			return nil, errHostedChatInput
		}

		delete(body, "stream_options")
	}

	return json.Marshal(body)
}

func nativeStops(raw json.RawMessage) ([]string, bool) {
	var stop string
	var stops []string
	if json.Unmarshal(raw, &stop) == nil {
		stops = []string{stop}
	} else if json.Unmarshal(raw, &stops) != nil {
		return nil, false
	}

	return stops, len(stops) > 0 && !slices.Contains(stops, "")
}

func (worker Endpoint) nativeTextInput(api string, body map[string]json.RawMessage) bool {
	if !slices.Contains(worker.APIs, api) {
		return false
	}

	for field, raw := range body {
		switch field {
		case "model", "temperature", "top_p", "stream":
		case "store":
			if string(raw) != "false" {
				return false
			}
		case "messages", "max_tokens", "max_completion_tokens", "stop", "stream_options":
			if api != ChatAPI {
				return false
			}
		case "input", "max_output_tokens", "instructions":
			if api != ResponsesAPI || field == "instructions" && raw[0] != '"' {
				return false
			}
		default:
			return false
		}
	}

	if api == ChatAPI {
		return validPinnedChat(body)
	}

	input := body["input"]
	return api == ResponsesAPI && len(input) != 0 && (input[0] == '"' || pinnedResponsesMessages(input))
}

func statelessResponsesPayload(body map[string]json.RawMessage) ([]byte, error) {
	for field, raw := range body {
		switch field {
		case "model", "input", "stream", "max_output_tokens", "temperature", "top_p":
			continue

		case "instructions":
			if len(raw) == 0 || raw[0] != '"' {
				return nil, errHostedChatInput
			}

		case "store":
			if string(raw) != "false" {
				return nil, errHostedChatInput
			}

		default:
			return nil, errHostedChatInput
		}
	}

	input := body["input"]
	if len(input) == 0 || input[0] != '"' && !pinnedResponsesMessages(input) {
		return nil, errHostedChatInput
	}

	body["store"] = planJSON(false)
	return json.Marshal(body)
}

func pinnedResponsesMessages(raw json.RawMessage) bool {
	var messages []struct {
		Type    string          `json:"type"`
		Role    string          `json:"role"`
		Content json.RawMessage `json:"content"`
	}
	if codec.Decode(raw, &messages) != nil || len(messages) == 0 {
		return false
	}

	for _, message := range messages {
		if message.Type != "" && message.Type != "message" || !pinnedMessageText(message.Role, message.Content, "input_text") {
			return false
		}
	}

	return true
}

func validPinnedChat(body map[string]json.RawMessage) bool {
	if !pinnedChatText(body["messages"]) {
		return false
	}

	for field := range body {
		switch field {
		case "model", "messages", "stream", "max_tokens", "max_completion_tokens", "temperature", "top_p",
			"stop", "seed", "frequency_penalty", "presence_penalty", "reasoning_effort", "logit_bias", "logprobs", "top_logprobs", "n":
			continue

		case "stream_options":
			var options struct {
				IncludeUsage bool `json:"include_usage"`
			}
			if codec.Decode(body[field], &options) != nil {
				return false
			}

		case "store":
			if string(body[field]) != "false" {
				return false
			}

		default:
			return false
		}
	}

	return true
}

func pinnedChatText(raw json.RawMessage) bool {
	var messages []struct {
		Role    string          `json:"role"`
		Name    string          `json:"name"`
		Content json.RawMessage `json:"content"`
	}
	if codec.Decode(raw, &messages) != nil || len(messages) == 0 {
		return false
	}

	for _, message := range messages {
		if !pinnedMessageText(message.Role, message.Content, "text") {
			return false
		}
	}

	return true
}

func pinnedMessageText(role string, content json.RawMessage, partType string) bool {
	switch role {
	case "user", "system", "developer", "assistant":
	default:
		return false
	}

	if len(content) != 0 && content[0] == '"' {
		return true
	}

	var parts []struct {
		Type string  `json:"type"`
		Text *string `json:"text"`
	}
	if codec.Decode(content, &parts) != nil || len(parts) == 0 {
		return false
	}

	for _, part := range parts {
		if part.Type != partType || part.Text == nil {
			return false
		}
	}

	return true
}

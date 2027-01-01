package setup

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"net"
	"net/netip"
	"net/url"
	"regexp"
	"slices"
	"strings"

	"github.com/heucuva/llmgw/internal/codec"
	"github.com/heucuva/llmgw/internal/gateway"
	"github.com/heucuva/llmgw/internal/units"
)

var envName = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]*$`)

var chatPresets = []struct{ id, name, baseURL, keyEnv, protocol string }{
	{"ollama-native", "Ollama (native Chat)", "http://127.0.0.1:11434", "", gateway.OllamaChat},
	{"lmstudio", "LM Studio", "http://127.0.0.1:1234/v1", "", ""},
	{"llamacpp", "llama.cpp", "http://127.0.0.1:9931/v1", "", ""},
	{"vllm", "vLLM", "http://127.0.0.1:8000/v1", "", ""},
	{"sglang", "SGLang", "http://127.0.0.1:30000/v1", "", ""},
	{"groq", "Groq", "https://api.groq.com/openai/v1", "GROQ_API_KEY", ""},
	{"together", "Together AI", "https://api.together.ai/v1", "TOGETHER_API_KEY", ""},
	{"fireworks", "Fireworks AI", "https://api.fireworks.ai/inference/v1", "FIREWORKS_API_KEY", ""},
	{"openrouter", "OpenRouter", gateway.OpenRouterURL, "OPENROUTER_API_KEY", gateway.OpenRouterChat},
	{"xai", "xAI (deprecated Chat)", "https://api.grok.com/v1", "XAI_API_KEY", ""},
	{"deepseek", "DeepSeek", gateway.DeepSeekURL, "DEEPSEEK_API_KEY", gateway.DeepSeekChat},
	{"mistral", "Mistral AI", gateway.MistralURL, "MISTRAL_API_KEY", gateway.MistralChat},
	{"cerebras", "Cerebras", gateway.CerebrasURL, "CEREBRAS_API_KEY", gateway.CerebrasChat},
	{"nvidia", "NVIDIA", gateway.NVIDIAURL, "NVIDIA_API_KEY", gateway.NVIDIAChat},
	{"sambanova", "SambaNova", gateway.SambaNovaURL, "SAMBANOVA_API_KEY", gateway.SambaNovaChat},
	{"azure", "Azure OpenAI", "", "AZURE_OPENAI_API_KEY", gateway.AzureOpenAIChat},
	{"foundry", "Microsoft Foundry", "", "FOUNDRY_API_KEY", gateway.FoundryChat},
	{"bedrock", "Amazon Bedrock", "", "AWS_BEARER_TOKEN_BEDROCK", gateway.BedrockConverse},
	{"mantle", "Amazon Bedrock Mantle", "", "AWS_BEARER_TOKEN_BEDROCK", gateway.BedrockMantle},
	{"vertex", "Google Vertex AI", "", "GOOGLE_OAUTH_ACCESS_TOKEN", gateway.VertexGenerateContent},
}

func localChatURL(raw string) bool {
	base, err := url.Parse(raw)
	if err != nil || base.Scheme != "http" && base.Scheme != "https" || base.User != nil ||
		base.EscapedPath() != "/v1" || base.RawQuery != "" || base.ForceQuery || strings.Contains(raw, "#") {
		return false
	}

	address, err := netip.ParseAddrPort(base.Host)
	return err == nil && address.Addr().IsLoopback() && address.Addr().Zone() == "" && address.Port() != 0 && base.Port() == fmt.Sprint(address.Port())
}

func remote(target gateway.Target) bool {
	base, err := url.Parse(target.BaseURL)
	if err != nil {
		return true
	}

	model := strings.ToLower(target.Model)
	return !net.ParseIP(base.Hostname()).IsLoopback() && !strings.EqualFold(base.Hostname(), "localhost") ||
		strings.HasSuffix(model, ":cloud") || strings.HasSuffix(model, "-cloud")
}

type modelRow struct {
	Name     string `json:"name"`
	Model    string `json:"model"`
	Provider string `json:"provider"`
	Enabled  bool   `json:"enabled"`
}

type modelEdit struct {
	Model    string      `json:"model"`
	Capacity units.Slots `json:"capacity"`
	BaseURL  *string     `json:"base_url,omitempty"`
	KeyEnv   *string     `json:"key_env,omitempty"`
}

func (s *session) editModel(model *gateway.Model) error {
	current := modelEdit{Model: model.Model, Capacity: model.Capacity}
	if model.Account == "" && model.NPU == nil {
		if model.Protocol != gateway.OllamaChat {
			current.KeyEnv = &model.KeyEnv
		}

		if !model.Remote {
			current.BaseURL = &model.BaseURL
		}
	}

	answer, err := s.askPrompt(Prompt{ID: "model-edit", Title: "Edit " + model.Name, Edit: &current})
	if err != nil {
		return err
	}

	var change modelEdit
	if err := codec.Decode([]byte(answer), &change); err != nil {
		return fmt.Errorf("invalid model settings: %w", err)
	}

	if (current.BaseURL == nil) != (change.BaseURL == nil) || (current.KeyEnv == nil) != (change.KeyEnv == nil) {
		return errors.New("unexpected connection settings for this registration")
	}

	model.Model, model.Capacity = strings.TrimSpace(change.Model), change.Capacity
	if model.Model == "" || model.Capacity < 1 {
		return errors.New("enter a model ID and a positive capacity or unlimited")
	}

	if change.KeyEnv != nil {
		keyEnv := strings.TrimSpace(*change.KeyEnv)
		if (keyEnv != "" || model.HostedChat() || model.Remote && model.KeyEnv != "") && !envName.MatchString(keyEnv) {
			return errors.New("expected an environment variable name")
		}

		model.KeyEnv = keyEnv
	}

	if change.BaseURL != nil {
		model.BaseURL = strings.TrimSpace(*change.BaseURL)
		base, err := url.Parse(model.BaseURL)
		if err != nil || base.Hostname() == "" || base.Scheme != "http" && base.Scheme != "https" || base.User != nil ||
			base.RawQuery != "" || base.ForceQuery || base.Fragment != "" || remote(model.Target) {
			return errors.New("local registrations require a loopback HTTP(S) URL and local model ID")
		}
	}

	if model.Remote {
		s.markHosted(model.Name)
	}

	return nil
}

func (s *session) providerLabel(model gateway.Model) string {
	if model.NPU != nil {
		return "NPU"
	}

	base := model.BaseURL
	if model.Account != "" {
		base = s.Config.ProviderAccounts[model.Account].BaseURL
	}

	base = strings.TrimRight(base, "/")
	for _, preset := range chatPresets {
		if preset.protocol != "" && model.Protocol == preset.protocol || preset.baseURL != "" && preset.baseURL == base && preset.protocol != gateway.OllamaChat {
			return preset.name
		}
	}

	switch model.Protocol {
	case gateway.AnthropicMessages:
		return "Anthropic Claude"
	case gateway.GeminiGenerateContent:
		return "Gemini Developer API"
	}

	switch base {
	case "https://api.openai.com/v1":
		return "OpenAI"
	case gateway.OllamaURL, fmt.Sprintf("http://127.0.0.1:%d/v1", s.Config.Runtime.WithDefaults().OllamaPort):
		return "Ollama"
	}

	if endpoint, err := url.Parse(base); err == nil && endpoint.Host != "" {
		return endpoint.Host
	}

	return "Custom"
}

func (s *session) modelTable() error {
	for {
		prompt := Prompt{ID: "model-list", Title: "Models", Default: "continue"}
		for _, model := range s.Config.Models {
			prompt.Models = append(prompt.Models, modelRow{
				Name: model.Name, Model: model.Model, Provider: s.providerLabel(model), Enabled: !model.Disabled,
			})
		}

		answer, err := s.askPrompt(prompt)
		if err != nil {
			return err
		}

		action, name, _ := strings.Cut(answer, ":")
		switch action {
		case "continue":
			return nil
		case "new":
			if err := s.selectProvider(); err != nil {
				return err
			}
		case "import":
			if err := s.importCatalog(); err != nil {
				return err
			}
		case "edit", "enable", "disable":
			model := s.Config.Model(name)
			if model == nil {
				return errors.New("unknown model registration")
			}

			if action == "edit" {
				if err := s.editModel(model); err != nil {
					return err
				}

				continue
			}

			model.Disabled = action == "disable"
			if model.Remote && !model.Disabled {
				s.markHosted(name)
			}
		default:
			return errors.New("unexpected model action")
		}
	}
}

func (s *session) selectProvider() error {
	var names []string
	for _, model := range s.Config.Models {
		names = append(names, model.Name+" ("+model.Model+")")
	}

	providers := []Choice{
		choice("keep", "Keep current models", "Use the configured models: "+strings.Join(names, ", ")),
		choice("import", "Import a model file", "Load an llmgw catalog or an OpenClaw models.json file."),
		choice("ollama", "Ollama", "Run a model locally with an Ollama server."),
		choice("openai", "OpenAI", "Use OpenAI with an API key from an environment variable."),
		choice("anthropic", "Anthropic Claude", "Use the native Messages API with an environment variable for the API key."),
		choice("gemini", "Gemini Developer API", "Use Google's native generateContent API with an environment variable for the API key."),
		choice("custom", "Custom provider", "Connect to another OpenAI-compatible server."),
	}
	for _, preset := range chatPresets {
		switch preset.protocol {
		case gateway.OllamaChat:
			providers = append(providers, choice(preset.id, preset.name, "Use an installed local model via /api/chat on numeric loopback, without credentials."))
			continue
		case gateway.AzureOpenAIChat:
			providers = append(providers, choice(preset.id, preset.name, "Azure OpenAI v1 Chat or Responses with an explicit resource and deployment."))
			continue
		case gateway.FoundryChat:
			providers = append(providers, choice(preset.id, preset.name, "Text Chat for a non-OpenAI deployment supporting Foundry v1 Chat Completions."))
			continue
		case gateway.BedrockMantle:
			providers = append(providers, choice(preset.id, preset.name, "Bedrock Mantle Chat or Responses with an explicit region and model-specific API path."))
			continue
		case gateway.BedrockConverse:
			providers = append(providers, choice(preset.id, preset.name, "Amazon Bedrock Converse with an explicit source region and Claude or Nova ID."))
			continue
		case gateway.VertexGenerateContent:
			providers = append(providers, choice(preset.id, preset.name, "Google Vertex AI with an explicit project, location, Gemini model and OAuth access token."))
			continue
		}

		location := "local"
		if preset.keyEnv != "" {
			location = "hosted"
		}

		providers = append(providers, choice(preset.id, preset.name, preset.name+" "+location+" Chat Completions at "+preset.baseURL))
	}

	fallback := "keep"
	if s.ModelTable {
		providers = providers[2:]
		fallback = "ollama"
	}

	source, err := s.ask("source", "Choose a model provider", fallback, providers...)
	if err != nil {
		return err
	}

	switch source {
	case "keep":
		return nil
	case "import":
		return s.importCatalog()
	default:
		return s.provider(source)
	}
}

func (s *session) importCatalog() error {
	data, err := s.ask("file", "Choose a trusted JSON or YAML model file (use environment references, not secrets)", "")
	if err != nil {
		return err
	}

	return s.importModels([]byte(data))
}

func (s *session) models() error {
	if s.ModelTable {
		if err := s.modelTable(); err != nil {
			return err
		}
	} else if err := s.selectProvider(); err != nil {
		return err
	}

	var err error
	if s.mode == "full" && !s.ModelTable {
		group := s.Config.Pool("classification")
		if len(group.Members) == 1 {
			if model := s.Config.Model(group.Members[0].Model); model != nil && model.NPU == nil {
				model.BaseURL, err = s.ask("classifier-url", "Local classifier URL (Chat with JSON schema)", model.BaseURL)
				if err != nil {
					return err
				}

				model.Model, err = s.ask("classifier", "Local classifier model", model.Model)
				if err != nil {
					return err
				}
			}
		}
	}

	routing := Prompt{ID: "remote", Title: "Allow remote routing?"}
	hosted := len(s.hostedChat) > 0
	for _, model := range s.Config.Models {
		if !model.Remote || model.Disabled && !s.hostedChat[model.Name] {
			continue
		}

		name := model.Name
		switch model.Protocol {
		case gateway.OpenRouterChat:
			name += " (" + model.Model + " via " + model.OpenRouterProvider + ")"
		case gateway.AzureOpenAIChat, gateway.FoundryChat:
			name += " (deployment: " + model.Model + "; APIs: " + strings.Join(model.APIs, ", ") + ")"
		case gateway.BedrockMantle, gateway.CerebrasChat, gateway.NVIDIAChat, gateway.SambaNovaChat:
			name += " (model: " + model.Model + "; APIs: " + strings.Join(model.APIs, ", ") + ")"
		case gateway.BedrockConverse, gateway.VertexGenerateContent:
			name += " (model: " + model.Model + "; APIs: " + strings.Join(model.APIs, ", ") + ")"
			if model.Protocol == gateway.VertexGenerateContent {
				if model.VertexLocation() == "global" {
					name += " - Global: Google may route worldwide"
				}
			} else if geography := model.BedrockGeography(); geography != "" {
				name += " - " + geography + " profile: AWS may route across regions"
			}
		}

		routing.Destinations = append(routing.Destinations, Destination{Name: name, Endpoint: model.BaseURL})
	}

	if len(routing.Destinations) > 0 || s.mode == "full" {
		s.Config.AllowRemote, err = s.askYes(routing, s.Config.AllowRemote && !hosted,
			"Allow prompts to leave this machine.",
			"Send prompts only to local models.")
		if err != nil {
			return err
		}

		if hosted && !s.Config.AllowRemote {
			return ErrCanceled
		}
	}

	if s.mode == "quick" && s.action == "new" {
		workers := s.candidates()
		if len(workers) != 0 && !slices.ContainsFunc(workers, func(model gateway.Model) bool {
			return slices.Contains(model.APIs, gateway.ChatAPI)
		}) {
			s.Config.Runtime.CLIResponses = new(true)
			s.notes = append(s.notes, "These workers require the Responses API. CLI Responses enabled; browser chat requires Chat Completions.")
		}
	}

	return nil
}

func (s *session) provider(source string) error {
	model := gateway.Model{Name: gateway.DefaultName, Capacity: 1, APIs: []string{gateway.ChatAPI}}
	chatPreset := false
	switch source {
	case "anthropic":
		model.Name, model.BaseURL, model.KeyEnv = "anthropic", "https://api.anthropic.com/v1", "ANTHROPIC_API_KEY"
		model.Protocol, model.Vision = gateway.AnthropicMessages, true
		model.APIs = []string{gateway.ChatAPI, gateway.ResponsesAPI}
	case "gemini":
		model.Name, model.BaseURL, model.KeyEnv = "gemini", "https://generativelanguage.googleapis.com/v1beta", "GEMINI_API_KEY"
		model.Protocol, model.Vision = gateway.GeminiGenerateContent, true
		model.APIs = []string{gateway.ChatAPI, gateway.ResponsesAPI}
	case "openai":
		model.Name, model.Model, model.BaseURL, model.KeyEnv = "openai", "gpt-4.1-mini", "https://api.openai.com/v1", "OPENAI_API_KEY"
	case "ollama":
		model.BaseURL, model.Model = gateway.OllamaURL, "qwen2.5:3b"
	case "custom":
		model.Name = "custom"
	default:
		for _, preset := range chatPresets {
			if preset.id != source {
				continue
			}

			chatPreset = true
			model.DisableChatTools = true
			model.Name, model.BaseURL, model.KeyEnv = preset.id, preset.baseURL, preset.keyEnv
			model.Protocol = preset.protocol
			model.Remote = preset.keyEnv != ""
			break
		}
	}

	title, suggestion := "Registration name (same name replaces a model)", model.Name
	if s.ModelTable {
		title = "Registration name"
		for suffix := 2; s.Config.Model(suggestion) != nil; suffix++ {
			suggestion = fmt.Sprintf("%s-%d", model.Name, suffix)
		}
	}

	name, err := s.ask("name", title, suggestion)
	if err != nil {
		return err
	}

	if s.ModelTable && s.Config.Model(name) != nil {
		return errors.New("registration already exists; choose another name or edit the existing model")
	}

	model.Name = name
	if current := s.Config.Model(name); !chatPreset && s.action == "edit" && current != nil && current.Protocol == model.Protocol {
		model = *current
	}

	hosted := chatPreset && model.Remote
	if !hosted {
		urlPrompt := "Provider base URL including /v1"
		if model.Protocol == gateway.OllamaChat {
			urlPrompt = "Ollama server URL with numeric loopback address and port only (no /v1)"
		} else if chatPreset {
			urlPrompt = "Local server URL with numeric loopback address, port and /v1"
		} else if model.Protocol == gateway.GeminiGenerateContent {
			urlPrompt = "Gemini Developer API base URL including /v1beta"
		}

		model.BaseURL, err = s.ask("url", urlPrompt, model.BaseURL)
		if err != nil {
			return err
		}
	}

	modelPrompt := "Provider model ID"
	switch model.Protocol {
	case gateway.OllamaChat:
		modelPrompt = "Exact installed local Ollama model ID (no cloud models)"

	case gateway.OpenRouterChat:
		modelPrompt = "OpenRouter model ID (author/model, no routing suffix)"

	case gateway.AzureOpenAIChat, gateway.FoundryChat:
		host := "services.ai.azure.com"
		if model.Protocol == gateway.AzureOpenAIChat {
			host, err = s.ask("azure-host", "Choose the Azure resource host", "cancel",
				choice("openai.azure.com", "Azure OpenAI", "RESOURCE.openai.azure.com"),
				choice("services.ai.azure.com", "Microsoft Foundry", "RESOURCE.services.ai.azure.com"),
				choice("cancel", "Cancel", "Cancel setup without saving."))
			if err != nil {
				return err
			}

			if host == "cancel" {
				return ErrCanceled
			}
		}

		resource, err := s.ask(source+"-resource", "Azure resource name (without the host suffix)", "")
		if err != nil {
			return err
		}

		model.BaseURL = "https://" + strings.ToLower(resource) + "." + host + "/openai/v1"
		if !model.ValidHostedChatURL() {
			return errors.New("enter a single Azure resource name, not a URL")
		}

		modelPrompt = "Exact Azure deployment name (not the underlying model ID)"

	case gateway.BedrockMantle:
		var regions []Choice
		for _, region := range gateway.MantleRegions() {
			regions = append(regions, choice(region, region, gateway.MantleURL(region, "")))
		}

		regions = append(regions, choice("cancel", "Cancel", "Cancel setup without saving."))
		region, err := s.ask("mantle-region", "Choose the Bedrock Mantle region", "cancel", regions...)
		if err != nil {
			return err
		}

		if region == "cancel" {
			return ErrCanceled
		}

		prefix, err := s.ask("mantle-path", "Choose the path shown on the AWS model card", "cancel",
			choice("/v1", "/v1", gateway.MantleURL(region, "/v1")),
			choice("/openai/v1", "/openai/v1", gateway.MantleURL(region, "/openai/v1")),
			choice("cancel", "Cancel", "Cancel setup without saving."))
		if err != nil {
			return err
		}

		if prefix == "cancel" {
			return ErrCanceled
		}

		model.BaseURL = gateway.MantleURL(region, prefix)
		modelPrompt = "Exact Bedrock Mantle model ID for this region and path"

	case gateway.BedrockConverse:
		var regions []Choice
		for _, region := range gateway.BedrockRegions() {
			regions = append(regions, choice(region, region, gateway.BedrockURL(region)))
		}

		regions = append(regions, choice("cancel", "Cancel", "Cancel setup without saving."))
		region, err := s.ask("bedrock-region", "Choose the Bedrock source region", "cancel", regions...)
		if err != nil {
			return err
		}

		if region == "cancel" {
			return ErrCanceled
		}

		model.BaseURL = gateway.BedrockURL(region)
		modelPrompt = "Exact Claude or Nova ID (us., eu. and apac. profiles can route across regions)"

	case gateway.VertexGenerateContent:
		project, err := s.ask("vertex-project", "Google Cloud project ID (not a name or number)", "")
		if err != nil {
			return err
		}

		var locations []Choice
		for _, location := range gateway.VertexLocations() {
			base := gateway.VertexURL(project, location)
			if base == "" {
				return errors.New("enter a Google Cloud project ID using 6 to 30 lowercase letters, digits or hyphens, starting with a letter and ending with a letter or digit")
			}

			if location == "global" {
				base += " - Google may route worldwide"
			}

			locations = append(locations, choice(location, location, base))
		}

		locations = append(locations, choice("cancel", "Cancel", "Cancel setup without saving."))
		location, err := s.ask("vertex-location", "Choose the Vertex AI location (no data residency guarantee)", "cancel", locations...)
		if err != nil {
			return err
		}

		if location == "cancel" {
			return ErrCanceled
		}

		model.BaseURL = gateway.VertexURL(project, location)
		modelPrompt = "Exact Google Gemini model ID (gemini-...)"
	}

	model.Model, err = s.ask("model", modelPrompt, model.Model)
	if err != nil {
		return err
	}

	if chatPreset && model.Model == "" {
		return errors.New("enter the exact provider model ID")
	}

	if model.Protocol == gateway.OllamaChat {
		return s.registerChatPreset(model)
	}

	if chatPreset && !hosted && (!localChatURL(model.BaseURL) || remote(model.Target)) {
		return errors.New("local Chat presets require a numeric loopback URL with a port and /v1 and a local model")
	}

	if model.HostedDeployment() && model.Protocol != gateway.FoundryChat {
		apis, err := s.ask(source+"-apis", "Which client APIs should use this model?", "chat",
			choice("chat", "Chat", "Text Chat Completions only."),
			choice("responses", "Responses", "Stateless text Responses only (store: false)."),
			choice("both", "Chat and Responses", "Share capacity across text Chat and stateless Responses."))
		if err != nil {
			return err
		}

		switch apis {
		case "responses":
			model.APIs = []string{gateway.ResponsesAPI}
			model.DisableChatTools = false
		case "both":
			model.APIs = []string{gateway.ChatAPI, gateway.ResponsesAPI}
		}
	}

	if model.Protocol == gateway.OpenRouterChat {
		model.OpenRouterProvider, err = s.ask("openrouter-provider", "OpenRouter provider slug (one provider, no fallback)", "")
		if err != nil {
			return err
		}

		if model.OpenRouterProvider == "" {
			return errors.New("enter an explicit OpenRouter provider slug")
		}
	}

	keyPrompt := "API key environment variable name only (- for none)"
	if model.Protocol == gateway.VertexGenerateContent {
		keyPrompt = "Required OAuth access token environment variable name only (operator renews the token)"
	} else if hosted {
		keyPrompt = "Required API key environment variable name only"
	}

	model.KeyEnv, err = s.ask("key", keyPrompt, model.KeyEnv)
	if err != nil {
		return err
	}

	if model.KeyEnv == "-" {
		model.KeyEnv = ""
	}

	if (hosted || model.KeyEnv != "") && !envName.MatchString(model.KeyEnv) {
		return errors.New("expected a variable name, not an API key")
	}

	if chatPreset {
		return s.registerChatPreset(model)
	}

	model.Remote = remote(model.Target)
	if source != "custom" && s.action == "new" {
		model.APIs = []string{gateway.ChatAPI, gateway.ResponsesAPI}
	}

	if s.mode == "full" {
		apis, err := s.ask("apis", "Supported APIs (comma-separated chat/completions, responses)", strings.Join(model.APIs, ","))
		if err != nil {
			return err
		}

		model.APIs = strings.Split(apis, ",")
		for index := range model.APIs {
			model.APIs[index] = strings.TrimSpace(model.APIs[index])
		}

		model.Vision, err = s.yes("vision", "Does this model support image input?", model.Vision,
			"Allow requests with images to use this model.",
			"Exclude this model from requests that include images.")
		if err != nil {
			return err
		}

		if err := s.settings("limits", "Model options: general and task capability ratings, capacity, reasoning and token limits", &model); err != nil {
			return err
		}
	}

	return s.register([]gateway.Model{model})
}

func (s *session) registerChatPreset(model gateway.Model) error {
	if group := s.Config.Pool("classification"); slices.ContainsFunc(group.Members, func(member gateway.Member) bool {
		return member.Model == model.Name
	}) {
		return errors.New("Chat registration must be separate from the classifier")
	}

	if current := s.Config.Model(model.Name); s.action == "edit" && current != nil {
		if current.Account != "" {
			return errors.New("choose a different registration name to preserve the named provider account")
		}

		if current.Remote == model.Remote && current.Target == model.Target {
			model.Settings, model.Capacity, model.Disabled = current.Settings, current.Capacity, current.Disabled
			model.Capability, model.TaskCapabilities = current.Capability, current.TaskCapabilities
		}
	}

	if s.mode == "full" {
		limits := struct {
			gateway.Settings
			Capacity units.Slots `json:"capacity"`
		}{model.Settings, model.Capacity}
		if err := s.settings("limits", "Chat options: capacity, scheduling, reasoning and token limits", &limits); err != nil {
			return err
		}

		model.Settings, model.Capacity = limits.Settings, limits.Capacity
	}

	if model.Remote {
		s.markHosted(model.Name)
	} else {
		if s.localChat == nil {
			s.localChat = make(map[string]bool)
		}

		s.localChat[model.Name] = true
	}

	return s.register([]gateway.Model{model})
}

func (s *session) markHosted(name string) {
	if s.hostedChat == nil {
		s.hostedChat = make(map[string]bool)
	}

	s.hostedChat[name] = true
}

func (s *session) register(models []gateway.Model) error {
	if len(models) == 0 {
		return errors.New("no compatible models found")
	}

	if s.action == "new" && !s.ModelTable {
		s.Config.RemoveModel(gateway.DefaultName)
	}

	seen := make(map[string]bool)
	for _, model := range models {
		if seen[model.Name] {
			return fmt.Errorf("duplicate model %q in catalog", model.Name)
		}

		seen[model.Name] = true
		if current := s.Config.Model(model.Name); current != nil {
			if s.ModelTable && current.Account != "" && current.Account != model.Account {
				return errors.New("choose a different registration name to preserve the named provider account")
			}

			*current = model
		} else {
			s.Config.Models = append(s.Config.Models, model)
		}
	}

	return nil
}

func (s *session) importModels(data []byte) error {
	data = bytes.TrimSpace(bytes.TrimPrefix(data, []byte("\xef\xbb\xbf")))
	if !json.Valid(data) {
		converted, err := codec.YAMLToJSON(data)
		if err != nil {
			return fmt.Errorf("read model catalog: %w", err)
		}

		data = converted
	}

	if bytes.HasPrefix(data, []byte("[")) {
		data = append(append([]byte(`{"models":`), data...), '}')
	}

	var catalog struct {
		Providers map[string]provider `json:"providers"`
	}
	if err := json.Unmarshal(data, &catalog); err != nil {
		return errors.New("expected a model catalog or profile")
	}

	if catalog.Providers != nil {
		return s.openClaw(catalog.Providers)
	}

	imported, err := gateway.DecodeForSetup("models.json", data)
	if err != nil {
		return err
	}

	// Expand imported templates, never replace the destination's templates,
	// administration settings, routing or vault configuration.
	imported = imported.WithPools()
	if s.action == "new" {
		if classifier := imported.Pool("classification"); len(classifier.Members) > 0 {
			s.Config.RemoveModel("classifier")
			s.Config.Pool("classification").Members = classifier.Members
		}
	}

	resolved, err := json.Marshal(imported.Models)
	if err != nil {
		return err
	}

	var models []gateway.Model
	if err := json.Unmarshal(resolved, &models); err != nil {
		return err
	}

	for _, model := range models {
		if model.KeyEnv != "" && !envName.MatchString(model.KeyEnv) {
			return fmt.Errorf("model %q: key_env must name an environment variable", model.Name)
		}

		if model.HostedChat() {
			if current := s.Config.Model(model.Name); current != nil && current.Account != "" {
				return errors.New("choose a different registration name to preserve the named provider account")
			}

			s.markHosted(model.Name)
		}

		if price, ok := imported.Costs.PerMillion[model.Name]; ok {
			s.price(model.Name, price)
		} else if price, ok := imported.Costs.PerMillion[model.Model]; ok {
			s.price(model.Name, price)
		}
	}

	return s.register(models)
}

type provider struct {
	BaseURL string          `json:"baseUrl"`
	API     string          `json:"api"`
	APIKey  json.RawMessage `json:"apiKey"`
	Models  []struct {
		ID            string      `json:"id"`
		API           string      `json:"api"`
		Input         []string    `json:"input"`
		ContextWindow units.Count `json:"contextWindow"`
		MaxTokens     units.Count `json:"maxTokens"`
		Cost          *struct {
			gateway.TokenRates
			Read  *float64 `json:"cacheRead"`
			Write *float64 `json:"cacheWrite"`
		} `json:"cost"`
	} `json:"models"`
}

func (s *session) price(name string, rates gateway.TokenRates) {
	if s.Config.Costs.PerMillion == nil {
		s.Config.Costs.PerMillion = make(map[string]gateway.TokenRates)
	}

	s.Config.Costs.PerMillion[name] = rates
}

func (s *session) openClaw(providers map[string]provider) error {
	var models []gateway.Model
	for _, name := range slices.Sorted(maps.Keys(providers)) {
		source := providers[name]
		var key string
		if len(source.APIKey) > 0 {
			var ref struct{ Source, ID string }
			var value string
			switch {
			case json.Unmarshal(source.APIKey, &ref) == nil && ref.Source == "env":
				key = ref.ID
			case json.Unmarshal(source.APIKey, &value) == nil && strings.HasPrefix(value, "${") && strings.HasSuffix(value, "}"):
				key = value[2 : len(value)-1]
			case strings.HasSuffix(value, "_API_KEY"):
				key = value
			}

			if !envName.MatchString(key) {
				answer, err := s.ask("provider-key-"+name, name+": ignoring stored credentials. Enter the API key variable name or leave blank for none", "")
				if err != nil {
					return err
				}

				if answer != "" && !envName.MatchString(answer) {
					return errors.New("expected an environment variable name")
				}

				key = answer
			}
		}

		for _, item := range source.Models {
			api := item.API
			if api == "" {
				api = source.API
			}

			base := source.BaseURL
			var protocol string
			switch api {
			case gateway.AnthropicMessages, gateway.GeminiGenerateContent:
				protocol, api = api, gateway.ChatAPI
			case "openai-completions", "":
				api = gateway.ChatAPI
			case "openai-responses":
				api = gateway.ResponsesAPI
			case "ollama":
				api = gateway.ChatAPI
				base = strings.TrimSuffix(strings.TrimSuffix(base, "/"), "/v1") + "/v1"
			default:
				s.notes = append(s.notes, fmt.Sprintf("Skipped %s/%s (unsupported API %s)", name, item.ID, api))
				continue
			}

			model := gateway.Model{
				Name: name + "/" + item.ID, Capacity: 1, APIs: []string{api},
				Target: gateway.Target{BaseURL: base, Model: item.ID, KeyEnv: key, Protocol: protocol},
				Vision: slices.Contains(item.Input, "image"),
			}
			if protocol != "" {
				model.APIs = append(model.APIs, gateway.ResponsesAPI)
				model.MaxOutputTokens = item.MaxTokens
			}

			model.Remote = remote(model.Target)
			if item.MaxTokens > 0 && item.ContextWindow > item.MaxTokens {
				model.ContextTokens, model.MaxOutputTokens = item.ContextWindow, item.MaxTokens
			}

			if item.Cost != nil {
				rates := item.Cost.TokenRates
				if rates.CachedInput == nil {
					rates.CachedInput = item.Cost.Read
				}

				if rates.CacheWrite == nil {
					rates.CacheWrite = item.Cost.Write
				}

				if protocol == gateway.AnthropicMessages && rates.CacheWrite5m == nil {
					rates.CacheWrite5m = item.Cost.Write
				}

				s.price(model.Name, rates)
			}

			models = append(models, model)
		}
	}

	return s.register(models)
}

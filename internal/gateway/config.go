package gateway

import (
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"os"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/heucuva/llmgw/internal/accounting"
	"github.com/heucuva/llmgw/internal/adminauth"
	"github.com/heucuva/llmgw/internal/apikey"
	"github.com/heucuva/llmgw/internal/documents"
	"github.com/heucuva/llmgw/internal/openai"
	"github.com/heucuva/llmgw/internal/profile"
	"github.com/heucuva/llmgw/internal/routing"
	"github.com/heucuva/llmgw/internal/telemetry"
	"github.com/heucuva/llmgw/internal/units"
)

const (
	ChatAPI                  = openai.ChatAPI
	ResponsesAPI             = openai.ResponsesAPI
	EmbeddingsAPI            = "embeddings"
	AnthropicMessages        = "anthropic-messages"
	GeminiGenerateContent    = "google-generative-ai"
	OllamaURL                = "http://127.0.0.1:11434/v1"
	DefaultName              = "local"
	maxLegacyCooldownMinutes = 24 * 60
)

const (
	priorityStrategy       = "priority"
	roundRobinStrategy     = "round-robin"
	fastestStrategy        = "fastest"
	specializationStrategy = "specialization"
)

func legacyCooldown(minutes int) (units.Duration, error) {
	if minutes < 1 || minutes > maxLegacyCooldownMinutes {
		return 0, fmt.Errorf("legacy cooldown minutes must be between 1 and %d", maxLegacyCooldownMinutes)
	}

	return units.Duration(time.Duration(minutes) * time.Minute), nil
}

type Config struct {
	control                *controlHub
	Extensions             *ExtensionPolicy `json:"extensions,omitempty"`
	extensions             map[string]*extensionSlot
	MCP                    *MCPPolicy          `json:"mcp,omitempty"`
	LocalRuntimes          *LocalRuntimePolicy `json:"local_runtimes,omitempty"`
	runtimes               *runtimeFleet
	Purposes               map[string]ModelPurpose  `json:"purposes,omitempty"`
	OpenAIFiles            *FileInputPolicy         `json:"openai_files,omitempty"`
	Sessions               *SessionPolicy           `json:"sessions,omitempty"`
	Agents                 map[string]AgentProfile  `json:"agents,omitempty"`
	AgentTemplates         map[string]AgentTemplate `json:"agent_templates,omitempty"`
	AgentTeams             map[string]AgentTeam     `json:"agent_teams,omitempty"`
	AgentCards             map[string]string        `json:"agent_cards,omitempty"`
	AssistantVault         *apikey.Config           `json:"assistant_vault,omitempty"`
	ProviderVault          *apikey.Config           `json:"provider_vault,omitempty"`
	providers              *apikey.ProviderStore
	providerEnv            map[string]string
	EmbeddingSpaces        map[string]EmbeddingSpace     `json:"embedding_spaces,omitempty"`
	ProviderAccounts       map[string]ProviderAccount    `json:"provider_accounts,omitempty"`
	ProviderContracts      map[string]string             `json:"provider_contracts,omitempty"`
	DefaultProviderAccount string                        `json:"default_provider_account,omitempty"`
	UserProviderAccounts   map[string]string             `json:"user_provider_accounts,omitempty"`
	Listen                 string                        `json:"listen"`
	AnthropicListener      bool                          `json:"anthropic_listener,omitempty"`
	AnthropicAliases       []string                      `json:"anthropic_aliases,omitempty"`
	Admin                  *adminauth.Config             `json:"admin,omitempty"`
	APIKeys                *apikey.Config                `json:"api_keys,omitempty"`
	ListenerAccess         *ListenerAccess               `json:"listener_access,omitempty"`
	ManagedTools           *ManagedToolPolicy            `json:"managed_tools,omitempty"`
	Research               *ResearchPolicy               `json:"research,omitempty"`
	Notifications          *NotificationPolicy           `json:"notifications,omitempty"`
	PlannerCache           *documents.Config             `json:"planner_cache,omitempty"`
	Planner                PlannerPolicy                 `json:"planner,omitzero"`
	Prompts                ModelPrompts                  `json:"prompts,omitzero"`
	Router                 WorkflowRouting               `json:"router,omitzero"`
	Workflows              map[string]WorkflowDefinition `json:"workflows,omitempty"`
	ReadLoop               ReadLoopPolicy                `json:"read_loop,omitzero"`
	Watchdog               ReasoningWatchdog             `json:"reasoning_watchdog,omitzero"`
	Runtime                Runtime                       `json:"runtime,omitzero"`
	Costs                  CostPolicy                    `json:"costs,omitzero"`
	Operations             *accounting.Policy            `json:"operations,omitempty"`
	Telemetry              *telemetry.Policy             `json:"telemetry,omitempty"`
	AllowRemote            bool                          `json:"allow_remote"`
	ExplicitDefaults       bool                          `json:"explicit_defaults,omitempty"`
	Models                 []Model                       `json:"models,omitempty"`
	Pools                  []PoolConfig                  `json:"pools,omitempty"`
	Classification         ClassificationPolicy          `json:"classification,omitzero"`
	Rules                  RuleSet                       `json:"rules,omitzero"`
	Escalation             *EscalationPolicy             `json:"escalation,omitempty"`
	Endpoints              []Endpoint                    `json:"endpoints,omitempty"`

	templates modelTemplates
}

func classifierEndpoint(target Target) Endpoint {
	return Endpoint{
		Name:      "classifier",
		Target:    target,
		Priority:  10,
		Capacity:  1,
		Workloads: []Workload{Classification},
		APIs:      []string{ChatAPI},
	}
}

func DefaultConfig() Config {
	config := Config{
		Listen: "127.0.0.1:8080",
		Models: []Model{
			{
				Name: DefaultName, Target: Target{BaseURL: OllamaURL, Model: "qwen2.5:3b"},
				Capacity: 1, APIs: []string{ChatAPI, ResponsesAPI}, Settings: Settings{Priority: new(10)},
			},
			{
				Name: "classifier", Target: Target{BaseURL: OllamaURL, Model: "qwen2.5:0.5b"},
				Capacity: 1, APIs: []string{ChatAPI}, Settings: Settings{Priority: new(10)},
			},
		},
	}.WithPools()
	config.Pool(classifierPool).Members = []Member{{Model: "classifier"}}
	for _, name := range []Workload{Simple, Standard, Complex} {
		config.Pool(string(name)).Members = []Member{{Model: DefaultName}}
	}

	return config
}

func (config Config) Validate() error {
	if err := config.validateExtensions(); err != nil {
		return err
	}

	if err := config.validateMCP(); err != nil {
		return err
	}

	if err := config.validateLocalRuntimes(); err != nil {
		return err
	}

	if err := config.validateProviderContracts(); err != nil {
		return err
	}

	if err := config.validateInferenceExtensions(); err != nil {
		return err
	}

	for index, alias := range config.AnthropicAliases {
		if alias == ModelID || !routeName.MatchString(alias) || slices.Contains(config.AnthropicAliases[:index], alias) {
			return errors.New("anthropic_aliases must contain unique gateway aliases")
		}
	}

	host, port, err := net.SplitHostPort(config.Listen)
	if err != nil || !net.ParseIP(host).IsLoopback() || !validPort(port) {
		return errors.New("listen must be a loopback IP and port, e.g. 127.0.0.1:8080")
	}

	if config.APIKeys != nil {
		if err := config.APIKeys.Validate(); err != nil {
			return err
		}
	}

	if _, err := config.listenerPermissions(); err != nil {
		return err
	}

	if err := config.validateAgents(); err != nil {
		return err
	}

	if config.Research != nil {
		if err := config.Research.validate(config.ListenerAccess); err != nil {
			return err
		}

		if err := config.validateWebResearch(); err != nil {
			return err
		}
	}

	if config.Notifications != nil {
		if err := config.Notifications.validate(config.ListenerAccess); err != nil {
			return err
		}
	}

	if config.ManagedTools != nil {
		if trees := config.ManagedTools.Worktrees; trees != nil && (config.Sessions == nil || trees.MaxBytes > config.Sessions.QuotaBytes) {
			return errors.New("managed worktrees require sessions and a byte limit within the encrypted quota")
		}

		if err := config.ManagedTools.validate(config.ListenerAccess); err != nil {
			return err
		}
	}

	if config.Admin != nil {
		if err := config.Admin.Validate(config.APIKeys); err != nil {
			return err
		}
	}

	if err := config.validateIndependentVaults(); err != nil {
		return err
	}

	if config.Operations != nil {
		if err := config.Operations.Validate(); err != nil {
			return err
		}
		for _, limit := range config.Operations.Limits {
			if limit.Spend > 0 && !config.Costs.Enabled {
				return errors.New("spend limits require enabled costs")
			}
		}
	}
	if config.Telemetry != nil {
		if err := config.Telemetry.Validate(); err != nil {
			return err
		}
	}

	if config.Sessions != nil {
		if config.AssistantVault == nil || config.APIKeys == nil || config.ListenerAccess == nil {
			return errors.New("sessions requires assistant_vault, api_keys and listener_access")
		}

		if err := config.Sessions.validate(); err != nil {
			return err
		}

		if err := config.validateCoding(); err != nil {
			return err
		}

		if err := config.validateMedia(); err != nil {
			return err
		}

		if err := config.validateControl(); err != nil {
			return err
		}

		if config.Sessions.AllowThreadLinks && config.ListenerAccess.Identity == nil {
			return errors.New("sessions.allow_thread_links requires listener_access.identity")
		}

		if err := config.validateIncognito(); err != nil {
			return err
		}

		if err := config.validateMemory(); err != nil {
			return err
		}

		if err := config.validateWork(); err != nil {
			return err
		}

		if err := config.validateFlows(); err != nil {
			return err
		}

		if web := config.Sessions.WebChat; web != nil {
			if err := web.validate(config.Listen); err != nil {
				return err
			}
		}

		if sharing := config.Sessions.Sharing; sharing != nil {
			if config.ListenerAccess.ShareApproval == nil || sharing.TTL <= 0 || sharing.MaxGrants < 1 {
				return errors.New("sessions.sharing requires listener_access.share_approval, positive ttl and max_grants")
			}
		}
	}

	if err := config.PlannerCache.Validate(); err != nil {
		return err
	}

	if config.PlannerCache.Persists() && config.APIKeys == nil {
		return errors.New("persistent planner_cache requires api_keys")
	}

	if err := config.modelPrompts().validate(); err != nil {
		return err
	}

	if _, err := config.Planner.compile(); err != nil {
		return err
	}

	if err := config.ReadLoop.validate(); err != nil {
		return err
	}

	if err := config.Runtime.Validate(); err != nil {
		return err
	}

	if err := config.mixedProfile(); err != nil {
		return err
	}

	if policy := config.Escalation; policy != nil {
		if policy.Cooldown <= 0 {
			return errors.New("escalation.cooldown must be a positive Go duration, e.g. 15m")
		}

		if !policy.Schedule.Valid() {
			return errors.New("invalid escalation schedule")
		}

		switch policy.Strategy {
		case "", priorityStrategy, roundRobinStrategy, specializationStrategy:
		default:
			return fmt.Errorf("unknown escalation strategy %q", policy.Strategy)
		}
	}

	names := make(map[string]bool)
	for _, worker := range config.Endpoints {
		if names[worker.Name] {
			return fmt.Errorf("duplicate endpoint %q", worker.Name)
		}

		names[worker.Name] = true
		if err := worker.legacyWorkloads(); err != nil {
			return err
		}

		if worker.Exceptional && config.Escalation == nil {
			return fmt.Errorf("exceptional endpoint %q needs a shared escalation policy", worker.Name)
		}
	}

	config = config.WithPools()
	if err := config.validateProviderAccounts(port); err != nil {
		return err
	}

	if err := config.Costs.withDefaults().validate(config.Models); err != nil {
		return err
	}

	return config.validatePools(port)
}

func (worker Endpoint) validate(port string) error {
	if worker.Anthropic != nil {
		if worker.Protocol != AnthropicMessages {
			return fmt.Errorf("model %q: anthropic settings require protocol %s", worker.Name, AnthropicMessages)
		}

		if err := worker.Anthropic.withDefaults().validate(); err != nil {
			return fmt.Errorf("model %q: %w", worker.Name, err)
		}
	}

	if worker.OpenRouterProvider != "" && worker.Protocol != OpenRouterChat {
		return fmt.Errorf("model %q: openrouter_provider requires protocol %s", worker.Name, OpenRouterChat)
	}

	if worker.Protocol == OllamaChat {
		if err := worker.validateOllama(); err != nil {
			return fmt.Errorf("model %q: %w", worker.Name, err)
		}
	} else if worker.HostedChat() {
		if err := worker.validateHostedChat(); err != nil {
			return fmt.Errorf("model %q: %w", worker.Name, err)
		}
	} else if worker.Protocol != "" && (!nativeGeneration(worker.Protocol) || worker.IsClassifier() || worker.NPU != nil) {
		return fmt.Errorf("unsupported generation protocol %q for model %q", worker.Protocol, worker.Name)
	}

	if worker.Protocol == GeminiGenerateContent && !geminiModelID.MatchString(strings.TrimPrefix(worker.Model, "models/")) {
		return fmt.Errorf("model %q: invalid Gemini model ID", worker.Name)
	}

	if err := worker.Target.validate(worker.Remote, port); err != nil {
		return fmt.Errorf("model %q: %w",
			worker.Name,
			err)
	}

	if worker.Capacity < 1 {
		return fmt.Errorf("model %q: capacity must be positive", worker.Name)
	}

	if len(worker.APIs) == 0 {
		return fmt.Errorf("model %q: apis must list at least one supported API (%s or %s)", worker.Name, ChatAPI, ResponsesAPI)
	}

	if slices.Contains(worker.APIs, EmbeddingsAPI) {
		if len(worker.APIs) != 1 || worker.Protocol != "" || worker.NPU != nil || worker.IsClassifier() || worker.Exceptional ||
			worker.Vision || worker.DisableChatTools || worker.ContextTokens != 0 || worker.MaxInputTokens != 0 || worker.MaxOutputTokens != 0 ||
			worker.TokenCounter != "" && worker.TokenCounter != openai.ProviderCount || worker.ReasoningEffort != "" || len(worker.ReasoningEfforts) != 0 ||
			worker.FixedReasoningEffort != "" || worker.ChatToolReasoningEffort != "" {
			return fmt.Errorf("model %q: embeddings require a dedicated OpenAI-compatible registration without generation controls", worker.Name)
		}

		return nil
	}

	if !openai.ValidCounter(worker.TokenCounter) || (worker.IsClassifier() && worker.TokenCounter != "" && worker.TokenCounter != openai.ProviderCount) {
		return fmt.Errorf("invalid token_counter %q for model %q", worker.TokenCounter, worker.Name)
	}

	if worker.ContextTokens > 0 && (worker.TokenCounter == "" || worker.TokenCounter == openai.ProviderCount) {
		switch worker.Protocol {
		case BedrockConverse, BedrockMantle, CerebrasChat, FoundryChat, NVIDIAChat, OllamaChat, SambaNovaChat, VertexGenerateContent:
			return fmt.Errorf("model %q: %s context limits require a local token_counter", worker.Name, worker.Protocol)
		}
	}

	if worker.DisableChatTools && (worker.IsClassifier() || !slices.Contains(worker.APIs, ChatAPI) || worker.ChatToolReasoningEffort != "") {
		return fmt.Errorf("model %q: disable_chat_tools requires a Chat generation endpoint without chat_tool_reasoning_effort", worker.Name)
	}

	if effort := worker.ChatToolReasoningEffort; effort != "" {
		if worker.IsClassifier() || !slices.Contains(worker.APIs, ChatAPI) || worker.FixedReasoningEffort != "" {
			return fmt.Errorf("model %q: chat_tool_reasoning_effort requires a Chat generation endpoint without fixed_reasoning_effort", worker.Name)
		}

		if !routing.ValidEffort(effort) || (len(worker.ReasoningEfforts) > 0 && !slices.Contains(worker.ReasoningEfforts, effort)) {
			return fmt.Errorf("model %q: unsupported chat_tool_reasoning_effort %q", worker.Name, effort)
		}
	}

	if (worker.IsClassifier() || worker.Exceptional) && !slices.Contains(worker.APIs, ChatAPI) {
		return fmt.Errorf("model %q must support %s", worker.Name, ChatAPI)
	}

	if worker.IsClassifier() {
		if worker.Remote {
			return fmt.Errorf("classifier %q must be local", worker.Name)
		}

		if len(worker.Workloads) != 1 || worker.Exceptional || len(worker.Specialties) != 0 {
			return fmt.Errorf("classifier %q must be dedicated to classification", worker.Name)
		}

		if worker.ReasoningEffort != "" || worker.ContextTokens != 0 || worker.MaxInputTokens != 0 || worker.MaxOutputTokens != 0 {
			return fmt.Errorf("classifier %q uses a fixed text-only classification request; remove generation controls", worker.Name)
		}

		return nil
	}

	if !worker.Exceptional && len(worker.Specialties) != 0 {
		return fmt.Errorf("specialties require an exceptional model: %q", worker.Name)
	}

	if worker.MaxInputTokens < 0 || worker.MaxInputTokens > worker.ContextTokens {
		return fmt.Errorf("model %q: max_input_tokens must be non-negative and cannot exceed context_tokens", worker.Name)
	}

	if worker.ContextTokens < 0 || worker.MaxOutputTokens < 0 ||
		(worker.ContextTokens > 0 && (worker.MaxOutputTokens == 0 || worker.MaxOutputTokens >= worker.ContextTokens)) {
		return fmt.Errorf("endpoint %q needs non-negative token limits and a positive output cap below its context budget", worker.Name)
	}

	if worker.FixedReasoningEffort != "" && (!routing.ValidEffort(worker.FixedReasoningEffort) ||
		worker.ReasoningEffort != "" || len(worker.ReasoningEfforts) > 0) {
		return fmt.Errorf("invalid or conflicting fixed_reasoning_effort for %q", worker.Name)
	}

	if worker.ReasoningEffort != "" && (!routing.ValidEffort(worker.ReasoningEffort) ||
		(len(worker.ReasoningEfforts) > 0 && !slices.Contains(worker.ReasoningEfforts, worker.ReasoningEffort))) {
		return fmt.Errorf("invalid reasoning_effort for %q", worker.Name)
	}

	for index, effort := range worker.ReasoningEfforts {
		if !routing.ValidEffort(effort) || slices.Contains(worker.ReasoningEfforts[:index], effort) {
			return fmt.Errorf("invalid or duplicate reasoning_efforts entry for %q", worker.Name)
		}
	}

	for _, api := range worker.APIs {
		if api != ChatAPI && api != ResponsesAPI {
			return fmt.Errorf("unknown API %q", api)
		}
	}

	return nil
}

func validPort(port string) bool {
	number, err := strconv.ParseUint(port, 10, 16)
	return err == nil && number > 0
}

func Load(path string) (Config, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return Config{}, err
	}

	return decodeConfig(path, data)
}

func decodeConfig(path string, data []byte) (Config, error) {
	config, err := DecodeForSetup(path, data)
	if err != nil {
		return Config{}, err
	}

	if err := config.ValidateProfile(path); err != nil {
		return Config{}, err
	}

	return config.WithPools(), nil
}

func (config Config) ValidateProfile(path string) error {
	if err := config.checkVaultPath(path); err != nil {
		return err
	}

	return config.Validate()
}

// DecodeForSetup permits repair of incomplete profiles. Never serve the
// result or save it without validation.
func DecodeForSetup(path string, data []byte) (Config, error) {
	var stored struct {
		Config
		Templates        modelTemplates    `json:"model_templates"`
		Models           []json.RawMessage `json:"models"`
		LegacyClassifier *Target           `json:"classifier"`
		Endpoints        []struct {
			Endpoint
			LegacyCooldown int `json:"escalation_cooldown_minutes,omitempty"`
		} `json:"endpoints"`
	}

	if err := profile.Decode(path, data, &stored); err != nil {
		return Config{}, err
	}

	config := stored.Config
	config.templates = stored.Templates
	if err := config.loadModels(stored.Models); err != nil {
		return Config{}, err
	}

	for _, item := range stored.Endpoints {
		if stored.LegacyClassifier != nil && item.IsClassifier() {
			return Config{}, errors.New("cannot mix the legacy classifier field with classification endpoints")
		}

		if item.LegacyCooldown != 0 {
			if config.Escalation != nil || item.Exceptional || item.Cooldown != 0 {
				return Config{}, errors.New("cannot mix legacy endpoint cooldowns with shared escalation; set escalation.cooldown once")
			}

			cooldown, err := legacyCooldown(item.LegacyCooldown)
			if err != nil {
				return Config{}, err
			}

			config.Escalation = &EscalationPolicy{Cooldown: cooldown, Strategy: priorityStrategy}
			item.Exceptional = true
		}

		config.Endpoints = append(config.Endpoints, item.Endpoint)
	}

	if stored.LegacyClassifier != nil {
		config.Endpoints = append(config.Endpoints, classifierEndpoint(*stored.LegacyClassifier))
	}

	if err := config.mixedProfile(); err != nil {
		return Config{}, err
	}

	return config, nil
}

func (config Config) Save(path string) error {
	return config.save(path, false)
}

func (config Config) SaveNew(path string) error {
	return config.save(path, true)
}

func (config Config) save(path string, createOnly bool) error {
	if err := config.ValidateProfile(path); err != nil {
		return err
	}

	config = config.WithPools()
	document := profile.Document{Settings: config.fileSettings(), Indent: config.Runtime.ProfileIndent}
	if config.ExplicitDefaults {
		document.YAMLOverrides = config.yamlOverrides().compactSettings()
	}

	return document.Write(path, createOnly)
}

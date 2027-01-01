package gateway

import (
	"cmp"
	"encoding/json"
	"errors"
	"fmt"
	"reflect"
	"slices"
	"strings"
	"time"

	"github.com/heucuva/llmgw/internal/openai"
	"github.com/heucuva/llmgw/internal/schedule"
	"github.com/heucuva/llmgw/internal/units"
)

const (
	classifierPool          = "classification"
	plannerPool             = "planner"
	exceptionalPool         = "exceptional"
	defaultCooldown         = units.Duration(15 * time.Minute)
	defaultCooldownRequests = 1
)

type Settings struct {
	Priority         *int             `json:"priority,omitempty"`
	Cooldown         units.Duration   `json:"cooldown,omitempty"`
	CooldownRequests *int             `json:"cooldown_requests,omitempty"`
	Schedule         *schedule.Weekly `json:"schedule,omitempty"`
	ReasoningEffort  string           `json:"reasoning_effort,omitempty"`
	ContextTokens    units.Count      `json:"context_tokens,omitempty"`
	MaxInputTokens   units.Count      `json:"max_input_tokens,omitempty"`
	MaxOutputTokens  units.Count      `json:"max_output_tokens,omitempty"`
	Specialties      []string         `json:"specialties,omitzero"`
}

type Model struct {
	Target
	Name                    string         `json:"name"`
	PricingProvider         string         `json:"pricing_provider,omitempty"`
	Capability              int            `json:"capability,omitempty"`
	TaskCapabilities        map[string]int `json:"task_capabilities,omitempty"`
	Remote                  bool           `json:"remote,omitempty"`
	Disabled                bool           `json:"disabled,omitempty"`
	Capacity                units.Slots    `json:"capacity"`
	APIs                    []string       `json:"apis"`
	PlanningAPI             string         `json:"planning_api,omitempty"`
	DisableChatTools        bool           `json:"disable_chat_tools,omitempty"`
	TokenCounter            string         `json:"token_counter,omitempty"`
	Vision                  bool           `json:"vision,omitempty"`
	ReasoningEfforts        []string       `json:"reasoning_efforts,omitempty"`
	FixedReasoningEffort    string         `json:"fixed_reasoning_effort,omitempty"`
	ChatToolReasoningEffort string         `json:"chat_tool_reasoning_effort,omitempty"`
	Settings

	source *modelSource
}

type Member struct {
	Model    string      `json:"model"`
	Capacity units.Slots `json:"capacity,omitempty"`
	Disabled bool        `json:"disabled,omitempty"`
	Settings
}

type PoolConfig struct {
	Name               string            `json:"name"`
	Classifications    []Workload        `json:"classifications"`
	Priority           int               `json:"priority,omitempty"`
	Strategy           string            `json:"strategy,omitempty"`
	Capacity           units.Slots       `json:"capacity,omitempty"`
	Disabled           bool              `json:"disabled,omitempty"`
	ReasoningEffortMap map[string]string `json:"reasoning_effort_map,omitempty"`
	Defaults           Settings          `json:"defaults,omitzero"`
	Members            []Member          `json:"members,omitempty"`
}

func (settings Settings) cooldownLimit() int {
	if settings.CooldownRequests != nil {
		return *settings.CooldownRequests
	}

	return defaultCooldownRequests
}

func (settings Settings) explicit() map[string]any {
	var cooldown *units.Duration
	var requests *int
	if settings.Cooldown != 0 {
		cooldown = &settings.Cooldown
		requests = new(settings.cooldownLimit())
	}

	return map[string]any{
		"priority":          settings.Priority,
		"cooldown":          cooldown,
		"cooldown_requests": requests,
		"schedule":          settings.Schedule,
		"reasoning_effort":  settings.ReasoningEffort,
		"context_tokens":    settings.ContextTokens,
		"max_input_tokens":  settings.MaxInputTokens,
		"max_output_tokens": settings.MaxOutputTokens,
		"specialties":       settings.Specialties,
	}
}

func (policy PlannerPolicy) explicit() any {
	var expanded struct {
		PlannerPolicy
		FollowupWorkload Workload `json:"followup_workload"`
		MaxQueuedCalls   int      `json:"max_queued_calls"`
		Compaction       struct {
			CompactionPolicy
			Specialist struct {
				SpecialistEscalation
				AllowedSourcePools      []string `json:"allowed_source_pools"`
				DeniedSourcePools       []string `json:"denied_source_pools"`
				AllowedDestinationPools []string `json:"allowed_destination_pools"`
				DeniedDestinationPools  []string `json:"denied_destination_pools"`
			} `json:"specialist_escalation"`
		} `json:"compaction"`
	}
	expanded.PlannerPolicy = policy.withDefaults()
	expanded.FollowupWorkload = policy.FollowupWorkload
	expanded.MaxQueuedCalls = policy.MaxQueuedCalls
	expanded.Compaction.CompactionPolicy = expanded.PlannerPolicy.Compaction
	specialist := &expanded.Compaction.Specialist
	specialist.SpecialistEscalation = expanded.PlannerPolicy.Compaction.SpecialistEscalation
	specialist.AllowedSourcePools = specialist.SpecialistEscalation.AllowedSourcePools
	specialist.DeniedSourcePools = specialist.SpecialistEscalation.DeniedSourcePools
	specialist.AllowedDestinationPools = specialist.SpecialistEscalation.AllowedDestinationPools
	specialist.DeniedDestinationPools = specialist.SpecialistEscalation.DeniedDestinationPools
	return expanded
}

// ProfileJSON preserves template definitions and explicit defaults when relocating a profile.
func (config Config) ProfileJSON() ([]byte, error) {
	return json.MarshalIndent(config.WithPools().fileSettings(), "", "  ")
}

func (config Config) fileSettings() any {
	if !config.ExplicitDefaults {
		return config.compactSettings()
	}

	config.Rules = config.Rules.withDefaults()
	config.Rules.ResponseLoop = slices.Clone(config.Rules.ResponseLoop)
	for index := range config.Rules.ResponseLoop {
		limits := &config.Rules.ResponseLoop[index].Then
		limits.PeriodRunes = cmp.Or(limits.PeriodRunes, maxLoopPeriod)
		limits.Stride = cmp.Or(limits.Stride, loopStride)
		limits.MinWords = cmp.Or(limits.MinWords, minLoopWords)
		limits.MaxTools = cmp.Or(limits.MaxTools, maxLoopTools)
		limits.ToolBytes = cmp.Or(limits.ToolBytes, maxToolBytes)
	}

	config.ReadLoop = config.ReadLoop.withDefaults()
	config.Watchdog = config.Watchdog.withDefaults()
	config.Runtime = config.Runtime.WithDefaults()
	config.Costs = config.Costs.withDefaults()
	config.PlannerCache = config.PlannerCache.WithDefaults()
	config.Router, config.Workflows = config.workflowDefaults()
	if config.Admin != nil {
		config.Admin = new(config.Admin.WithDefaults())
	}

	if config.APIKeys != nil {
		config.APIKeys = new(config.APIKeys.WithDefaults())
	}

	if config.AssistantVault != nil {
		config.AssistantVault = new(config.AssistantVault.WithDefaults())
	}

	if config.ProviderVault != nil {
		config.ProviderVault = new(config.ProviderVault.WithDefaults())
	}

	policy := config.Classification.withDefaults()

	labels := make(map[Workload]any)
	for name, label := range policy.Labels {
		labels[name] = map[string]any{
			"description": label.Description,
			"examples":    label.Examples,
			"disabled":    label.Disabled,
		}
	}

	models := make([]any, 0, len(config.Models))
	for _, model := range config.Models {
		if config.templates != nil && model.source != nil {
			models = append(models, storedModel(model))
			continue
		}

		fields := model.Settings.explicit()
		fields["name"], fields["model"], fields["base_url"] = model.Name, model.Model, model.BaseURL
		fields["protocol"] = model.Protocol
		fields["account"] = model.Account
		if model.Protocol == AnthropicMessages {
			fields["anthropic"] = model.Anthropic.withDefaults()
		}

		if model.Protocol == OpenRouterChat {
			fields["openrouter_provider"] = model.OpenRouterProvider
		}

		fields["pricing_provider"] = model.PricingProvider
		fields["capability"] = model.Capability
		fields["task_capabilities"] = model.TaskCapabilities
		if model.NPU != nil {
			fields["npu"] = model.NPU.WithDefaults()
		}

		fields["key_env"], fields["remote"], fields["disabled"] = model.KeyEnv, model.Remote, model.Disabled
		fields["capacity"], fields["apis"], fields["vision"] = model.Capacity, model.APIs, model.Vision
		fields["planning_api"] = model.PlanningAPI
		fields["disable_chat_tools"] = model.DisableChatTools
		fields["token_counter"] = cmp.Or(model.TokenCounter, openai.ProviderCount)
		fields["reasoning_efforts"], fields["fixed_reasoning_effort"] = model.ReasoningEfforts, model.FixedReasoningEffort
		fields["chat_tool_reasoning_effort"] = model.ChatToolReasoningEffort
		models = append(models, fields)
	}

	pools := make([]map[string]any, 0, len(config.Pools))
	for _, group := range config.Pools {
		members := make([]map[string]any, 0, len(group.Members))
		for _, member := range group.Members {
			fields := member.Settings.explicit()
			fields["model"], fields["capacity"], fields["disabled"] = member.Model, member.Capacity, member.Disabled
			members = append(members, fields)
		}

		pools = append(pools, map[string]any{
			"name":                 group.Name,
			"classifications":      group.Classifications,
			"disabled":             group.Disabled,
			"priority":             group.Priority,
			"strategy":             cmp.Or(group.Strategy, priorityStrategy),
			"reasoning_effort_map": group.ReasoningEffortMap,
			"capacity":             group.Capacity,
			"defaults":             group.Defaults.explicit(),
			"members":              members,
		})
	}

	return struct {
		Config
		AnthropicListener bool             `json:"anthropic_listener"`
		Planner           any              `json:"planner"`
		Classification    map[string]any   `json:"classification"`
		Templates         modelTemplates   `json:"model_templates,omitempty"`
		Models            []any            `json:"models"`
		Pools             []map[string]any `json:"pools"`
	}{
		Config:            config,
		AnthropicListener: config.AnthropicListener,
		Planner:           config.Planner.explicit(),
		Templates:         config.templates,
		Classification: map[string]any{
			"media_placeholder": policy.MediaPlaceholder,
			"tool_placeholder":  policy.ToolPlaceholder,
			"prompt":            policy.Prompt,
			"labels":            labels,
			"category_prompt":   policy.CategoryPrompt,
			"categories":        policy.Categories,
			"retry_pool":        policy.RetryPool,
		},
		Models: models,
		Pools:  pools,
	}
}

func (config Config) yamlOverrides() Config {
	defaults := (Config{}).WithPools()
	policy := explicitClassification()
	if config.Classification.MediaPlaceholder == policy.MediaPlaceholder {
		config.Classification.MediaPlaceholder = ""
	}

	if config.Classification.ToolPlaceholder == policy.ToolPlaceholder {
		config.Classification.ToolPlaceholder = ""
	}

	if config.Classification.Prompt == policy.Prompt && reflect.DeepEqual(config.Classification.Labels, policy.Labels) {
		config.Classification.Prompt = ""
		config.Classification.Labels = nil
	}

	if config.Classification.CategoryPrompt == defaultCategoryPrompt {
		config.Classification.CategoryPrompt = ""
	}

	if reflect.DeepEqual(config.Classification.Categories, policy.Categories) {
		config.Classification.Categories = nil
	}

	if config.Classification.RetryPool == defaults.Classification.RetryPool {
		config.Classification.RetryPool = ""
	}

	config.Models = slices.Clone(config.Models)
	for index := range config.Models {
		if config.Models[index].source == nil && config.Models[index].TokenCounter == openai.ProviderCount {
			config.Models[index].TokenCounter = ""
		}
	}

	config.Pools = slices.Clone(config.Pools)
	for index := range config.Pools {
		group := &config.Pools[index]
		if group.Strategy == priorityStrategy {
			group.Strategy = ""
		}

		if original := defaults.Pool(group.Name); original != nil {
			if slices.Equal(group.Classifications, original.Classifications) {
				group.Classifications = nil
			}

			if group.Defaults.Cooldown == original.Defaults.Cooldown {
				group.Defaults.Cooldown = 0
			}
		}
	}

	return config
}

func (settings *Settings) apply(overrides Settings) {
	if overrides.Priority != nil {
		settings.Priority = overrides.Priority
	}

	if overrides.Schedule != nil {
		settings.Schedule = overrides.Schedule
	}

	if overrides.Cooldown != 0 {
		settings.Cooldown = overrides.Cooldown
		settings.CooldownRequests = overrides.CooldownRequests
	}

	if overrides.ReasoningEffort != "" {
		settings.ReasoningEffort = overrides.ReasoningEffort
	}

	if overrides.ContextTokens != 0 {
		settings.ContextTokens = overrides.ContextTokens
	}

	if overrides.MaxInputTokens != 0 {
		settings.MaxInputTokens = overrides.MaxInputTokens
	}

	if overrides.MaxOutputTokens != 0 {
		settings.MaxOutputTokens = overrides.MaxOutputTokens
	}

	if overrides.Specialties != nil {
		settings.Specialties = overrides.Specialties
	}
}

func (group PoolConfig) endpoint(model Model, member Member) Endpoint {
	settings := group.Defaults
	settings.apply(model.Settings)
	settings.apply(member.Settings)
	worker := Endpoint{
		Target:                  model.Target,
		Name:                    model.Name,
		Remote:                  model.Remote,
		APIs:                    model.APIs,
		Disabled:                group.Disabled || model.Disabled || member.Disabled,
		Capacity:                model.Capacity,
		Workloads:               group.Classifications,
		Vision:                  model.Vision,
		ReasoningEfforts:        model.ReasoningEfforts,
		FixedReasoningEffort:    model.FixedReasoningEffort,
		ChatToolReasoningEffort: model.ChatToolReasoningEffort,
		DisableChatTools:        model.DisableChatTools,
		ReasoningEffort:         settings.ReasoningEffort,
		ContextTokens:           settings.ContextTokens,
		MaxInputTokens:          settings.MaxInputTokens,
		MaxOutputTokens:         settings.MaxOutputTokens,
		TokenCounter:            cmp.Or(model.TokenCounter, openai.ProviderCount),
		Exceptional:             group.Name == exceptionalPool,
		Specialties:             settings.Specialties,
		Cooldown:                settings.Cooldown,
		CooldownRequests:        settings.CooldownRequests,
		Schedule:                settings.Schedule,
		Pool:                    group.Name,
		effortMap:               group.ReasoningEffortMap,
		planningAPI:             model.PlanningAPI,
	}
	if worker.planningAPI == "" {
		worker.planningAPI = ChatAPI
		if !slices.Contains(model.APIs, ChatAPI) {
			worker.planningAPI = ResponsesAPI
		}
	}

	if settings.Priority != nil {
		worker.Priority = *settings.Priority
	}

	if member.Capacity != 0 && member.Capacity != units.UnlimitedSlots {
		worker.Capacity = member.Capacity
	}

	if (group.Name == classifierPool || group.Name == exceptionalPool) && slices.Contains(worker.APIs, ChatAPI) {
		worker.APIs = []string{ChatAPI}
	}

	switch group.Name {
	case classifierPool:
		worker.planningAPI = ChatAPI
		worker.Vision = false
		worker.ReasoningEfforts = nil
		worker.FixedReasoningEffort = ""
		worker.DisableChatTools = false
	case plannerPool:
		worker.Specialties = nil
	}

	return worker
}

func (config *Config) Pool(name string) *PoolConfig {
	for index := range config.Pools {
		if config.Pools[index].Name == name {
			return &config.Pools[index]
		}
	}

	return nil
}

func (config *Config) Model(name string) *Model {
	for index := range config.Models {
		if config.Models[index].Name == name {
			return &config.Models[index]
		}
	}

	return nil
}

func (config *Config) RemoveModel(name string) {
	config.Models = slices.DeleteFunc(config.Models, func(model Model) bool { return model.Name == name })
	for index := range config.Pools {
		group := &config.Pools[index]
		group.Members = slices.DeleteFunc(group.Members, func(member Member) bool { return member.Model == name })
	}
}

func (worker Endpoint) legacyWorkloads() error {
	if len(worker.Workloads) == 0 || (worker.IsClassifier() && len(worker.Workloads) != 1) ||
		(worker.Exceptional && !slices.Equal(worker.Workloads, []Workload{Complex})) {
		return fmt.Errorf("invalid legacy workloads for %q", worker.Name)
	}

	for _, work := range worker.Workloads {
		if work != Simple && work != Standard && work != Complex && work != Classification {
			return fmt.Errorf("unknown legacy workload %q; use a pool for custom classifications", work)
		}
	}

	return nil
}

func (config *Config) SetEndpoint(worker Endpoint) error {
	if err := worker.legacyWorkloads(); err != nil {
		return err
	}

	config.setEndpoint(worker)
	return nil
}

func (config *Config) setEndpoint(worker Endpoint) {
	model := Model{
		Target:                  worker.Target,
		TokenCounter:            worker.TokenCounter,
		Name:                    worker.Name,
		Remote:                  worker.Remote,
		Disabled:                worker.Disabled,
		Capacity:                worker.Capacity,
		APIs:                    worker.APIs,
		Vision:                  worker.Vision,
		ReasoningEfforts:        worker.ReasoningEfforts,
		FixedReasoningEffort:    worker.FixedReasoningEffort,
		ChatToolReasoningEffort: worker.ChatToolReasoningEffort,
		DisableChatTools:        worker.DisableChatTools,
		Settings: Settings{
			Priority:         &worker.Priority,
			Schedule:         worker.Schedule,
			Cooldown:         worker.Cooldown,
			CooldownRequests: worker.CooldownRequests,
			ReasoningEffort:  worker.ReasoningEffort,
			ContextTokens:    worker.ContextTokens,
			MaxInputTokens:   worker.MaxInputTokens,
			MaxOutputTokens:  worker.MaxOutputTokens,
			Specialties:      worker.Specialties,
		},
	}
	if existing := config.Model(worker.Name); existing != nil {
		*existing = model
	} else {
		config.Models = append(config.Models, model)
	}

	for index := range config.Pools {
		group := &config.Pools[index]
		switch group.Name {
		case classifierPool, string(Simple), string(Standard), string(Complex), exceptionalPool:
		default:
			continue
		}

		wanted := !worker.Exceptional && slices.Contains(worker.Workloads, Workload(group.Name)) || worker.Exceptional && group.Name == exceptionalPool
		position := slices.IndexFunc(group.Members, func(member Member) bool { return member.Model == worker.Name })
		if !wanted && position >= 0 {
			group.Members = slices.Delete(group.Members, position, position+1)
		} else if wanted && position < 0 {
			group.Members = append(group.Members, Member{Model: worker.Name})
		}
	}
}

func (config Config) WithPools() Config {
	config.Pools = slices.Clone(config.Pools)
	for _, name := range []string{classifierPool, string(Simple), string(Standard), string(Complex), exceptionalPool} {
		group := config.Pool(name)
		if group == nil {
			config.Pools = append(config.Pools, PoolConfig{Name: name})
			group = &config.Pools[len(config.Pools)-1]
		}

		if group.Classifications == nil {
			label := Workload(name)
			if name == exceptionalPool {
				label = Complex
			}

			group.Classifications = []Workload{label}
		}

		if name == exceptionalPool && group.Defaults.Cooldown == 0 {
			group.Defaults.Cooldown = defaultCooldown
		}
	}

	if config.Classification.RetryPool == "" {
		config.Classification.RetryPool = string(Standard)
	}

	if policy := config.Escalation; policy != nil {
		group := config.Pool(exceptionalPool)
		group.Strategy = policy.Strategy
		group.Defaults.Cooldown, group.Defaults.Schedule = policy.Cooldown, policy.Schedule
	}

	for _, worker := range config.Endpoints {
		config.setEndpoint(worker)
	}

	config.Endpoints, config.Escalation = nil, nil
	return config
}

func (config Config) mixedProfile() error {
	if (config.Endpoints != nil || config.Escalation != nil) && (config.templates != nil || config.Models != nil || config.Pools != nil ||
		config.Classification.MediaPlaceholder != "" || config.Classification.ToolPlaceholder != "" ||
		config.Classification.Prompt != "" || config.Classification.Labels != nil || config.Classification.RetryPool != "" ||
		config.Classification.CategoryPrompt != "" || config.Classification.Categories != nil) {
		return errors.New("cannot mix legacy endpoints or escalation with models, pools or classification")
	}

	return nil
}

func (settings Settings) validate(specialties map[string]bool) error {
	if (settings.Priority != nil && *settings.Priority < 0) || settings.Cooldown < 0 || settings.ContextTokens < 0 || settings.MaxInputTokens < 0 || settings.MaxOutputTokens < 0 {
		return errors.New("priority, cooldown and token limits cannot be negative")
	}

	if settings.CooldownRequests != nil && (settings.Cooldown == 0 || *settings.CooldownRequests < 1) {
		return errors.New("cooldown_requests must be positive and requires a cooldown at the same level")
	}

	if !settings.Schedule.Valid() {
		return errors.New("invalid schedule")
	}

	if settings.ReasoningEffort != "" && !validEffort(settings.ReasoningEffort) {
		return fmt.Errorf("invalid reasoning effort %q", settings.ReasoningEffort)
	}

	for index, name := range settings.Specialties {
		if slices.Contains(settings.Specialties[:index], name) || !specialties[name] {
			return fmt.Errorf("invalid or duplicate specialty %q", name)
		}
	}

	return nil
}

func (group PoolConfig) validate(policy ClassificationPolicy, labels []Workload, specialties map[string]bool, compactor bool) error {
	if !routeName.MatchString(group.Name) || group.Priority < 0 || group.Capacity < 0 {
		return fmt.Errorf("invalid pool name, priority or capacity for %q", group.Name)
	}

	switch group.Strategy {
	case "", priorityStrategy, roundRobinStrategy:
	case fastestStrategy:
		if group.Name == classifierPool || group.Name == plannerPool || group.Name == exceptionalPool {
			return errors.New("fastest requires an ordinary answer pool")
		}
	case specializationStrategy:
		if group.Name != exceptionalPool {
			return errors.New("specialization requires the exceptional pool")
		}
	default:
		return fmt.Errorf("unknown pool strategy %q", group.Strategy)
	}

	if err := group.Defaults.validate(specialties); err != nil {
		return fmt.Errorf("pool %q defaults: %w", group.Name, err)
	}

	for input, output := range group.ReasoningEffortMap {
		if (input != "default" && !validEffort(input)) || !validEffort(output) {
			return fmt.Errorf("pool %q: invalid reasoning_effort_map entry %q: %q", group.Name, input, output)
		}
	}

	if group.Name == plannerPool {
		if len(group.Classifications) != 0 {
			return errors.New("planner pool cannot accept ordinary classifications")
		}

		return nil
	}

	if group.Name == classifierPool {
		if len(group.ReasoningEffortMap) > 0 {
			return errors.New("classification pool cannot map reasoning effort")
		}

		if !slices.Equal(group.Classifications, []Workload{Classification}) {
			return errors.New("classification pool must be dedicated to classification")
		}

		return nil
	}

	builtin := group.Name == string(Simple) || group.Name == string(Standard) || group.Name == string(Complex)
	dedicated := !builtin && group.Classifications != nil
	if len(group.Classifications) == 0 && !dedicated && group.Name != exceptionalPool && group.Name != policy.RetryPool && !compactor {
		return fmt.Errorf("pool %q has no classifications", group.Name)
	}

	for index, name := range group.Classifications {
		if (!slices.Contains(labels, name) && !policy.Labels[name].Disabled) || slices.Contains(group.Classifications[:index], name) {
			return fmt.Errorf("pool %q: unknown or duplicate classification %q", group.Name, name)
		}
	}

	return nil
}

func (config Config) validatePools(port string) error {
	if err := config.Watchdog.validate(); err != nil {
		return fmt.Errorf("reasoning_watchdog: %w", err)
	}

	for index, name := range config.Watchdog.Models {
		if slices.Contains(config.Watchdog.Models[:index], name) || !slices.ContainsFunc(config.Pools, func(group PoolConfig) bool {
			return group.Name != classifierPool && group.Name != plannerPool && group.Name != exceptionalPool &&
				slices.ContainsFunc(group.Members, func(member Member) bool { return member.Model == name })
		}) {
			return fmt.Errorf("reasoning_watchdog.models: expected a unique ordinary worker, got %q", name)
		}
	}

	stages := config.Rules.withDefaults()
	if _, err := stages.compile(); err != nil {
		return err
	}

	rules, err := config.Classification.rules()
	if err != nil {
		return err
	}

	for index, rule := range stages.Category {
		if rules.category == nil || !slices.Contains(rules.category.choices, rule.Then) {
			return fmt.Errorf("rules.category[%d]: unknown or disabled category %q",
				index,
				rule.Then)
		}
	}

	for _, rule := range stages.PromotedLabel {
		if !slices.Contains(rules.labels, rule.Then) && !config.Classification.Labels[rule.Then].Disabled {
			return fmt.Errorf("rules.promoted_label: unknown classification %q", rule.Then)
		}
	}

	specialties := make(map[string]bool, len(stages.Specialty))
	for _, rule := range stages.Specialty {
		specialties[rule.Then] = true
	}

	retry := config.Classification.RetryPool
	if retry == classifierPool || retry == exceptionalPool || retry == plannerPool || config.Pool(retry) == nil {
		return fmt.Errorf("classification.retry_pool %q must name an ordinary pool", retry)
	}

	models := make(map[string]Model)
	for _, model := range config.Models {
		if _, ok := models[model.Name]; ok || strings.TrimSpace(model.Name) == "" || strings.ContainsAny(model.Name, "\r\n") {
			return errors.New("model names must be non-empty and unique")
		}

		if err := model.Settings.validate(specialties); err != nil {
			return fmt.Errorf("model %q: %w", model.Name, err)
		}

		base := PoolConfig{}.endpoint(model, Member{})
		base.Specialties = nil
		if err := base.validate(port); err != nil {
			return err
		}

		if model.PlanningAPI != "" && model.PlanningAPI != ChatAPI && model.PlanningAPI != ResponsesAPI {
			return fmt.Errorf("model %q: unknown planning_api %q", model.Name, model.PlanningAPI)
		}

		if model.Capability < 0 || model.Capability > 4 {
			return fmt.Errorf("model %q: capability must be 1 through 4, or 0 for automatic", model.Name)
		}

		for task, rating := range model.TaskCapabilities {
			_, builtin := defaultMessages.Classification.Categories[task]
			if _, custom := config.Classification.Categories[task]; !builtin && !custom {
				return fmt.Errorf("model %q: unknown task category %q", model.Name, task)
			}

			if rating < 1 || rating > 4 {
				return fmt.Errorf("model %q: task_capabilities.%s must be 1 through 4", model.Name, task)
			}
		}

		models[model.Name] = model
	}

	if err := config.validateEmbeddingSpaces(models); err != nil {
		return err
	}

	groups := make(map[string]bool)
	ordinaryPools := make(map[string]bool)
	roles := make(map[string]string)
	availableRoutes := make(map[Workload]bool)
	var enabled, classifierEnabled, plannerEnabled bool
	for _, group := range config.Pools {
		if groups[group.Name] {
			return fmt.Errorf("duplicate pool %q", group.Name)
		}

		groups[group.Name] = true
		compactor := slices.Contains(config.Planner.Compaction.SpecialistEscalation.Pools, group.Name)
		if err := group.validate(config.Classification, rules.labels, specialties, compactor); err != nil {
			return err
		}

		role := "answer"
		if group.Name == classifierPool || group.Name == exceptionalPool {
			role = group.Name
		}

		seen := make(map[string]bool)
		for _, member := range group.Members {
			model, ok := models[member.Model]
			if !ok || seen[member.Model] {
				return fmt.Errorf("pool %q: unknown or duplicate model %q", group.Name, member.Model)
			}

			if slices.Contains(model.APIs, EmbeddingsAPI) {
				return fmt.Errorf("pool %q: embedding model %q belongs in embedding_spaces", group.Name, member.Model)
			}

			if model.NPU != nil && role != classifierPool {
				return fmt.Errorf("model %q: managed NPU workers require the classification pool", model.Name)
			}

			if group.Name != plannerPool {
				if previous := roles[member.Model]; previous != "" && previous != role {
					return fmt.Errorf("model %q cannot mix %s and %s roles", member.Model, previous, role)
				}

				roles[member.Model] = role
			}

			seen[member.Model] = true
			if err := member.Settings.validate(specialties); err != nil {
				return fmt.Errorf("pool %q model %q: %w", group.Name, member.Model, err)
			}

			worker := group.endpoint(model, member)
			if worker.Capacity > model.Capacity || (model.ContextTokens > 0 && worker.ContextTokens > model.ContextTokens) ||
				(model.MaxInputTokens > 0 && worker.MaxInputTokens > model.MaxInputTokens) ||
				(model.MaxOutputTokens > 0 && worker.MaxOutputTokens > model.MaxOutputTokens) {
				return fmt.Errorf("pool %q exceeds limits for model %q", group.Name, model.Name)
			}

			if err := worker.validate(port); err != nil {
				return fmt.Errorf("pool %q: %w", group.Name, err)
			}

			if model.Cooldown > 0 && member.Cooldown == 0 && worker.ContextTokens > 0 && worker.TokenCounter == openai.ProviderCount {
				return fmt.Errorf("pool %q model %q: context_tokens with a model cooldown requires a local token_counter; provider counting would consume the cooldown", group.Name, model.Name)
			}

			if !worker.Disabled && (!worker.Remote || config.AllowRemote) {
				if group.Name != plannerPool && role == "answer" {
					ordinaryPools[group.Name] = true
				}

				if group.Name == plannerPool {
					plannerEnabled = true
				} else if worker.IsClassifier() {
					classifierEnabled = true
				} else if !compactor || len(group.Classifications) != 0 || group.Name == exceptionalPool || group.Name == retry {
					enabled = true
					if !group.Disabled && group.Name != exceptionalPool {
						for _, label := range group.Classifications {
							availableRoutes[label] = true
						}
					}
				}
			}
		}
	}

	registry, err := config.registry()
	if err != nil {
		return err
	}

	for _, rule := range registry.Workloads {
		if !availableRoutes[rule.Then] {
			return fmt.Errorf("router.workloads: no enabled pool for %q", rule.Then)
		}
	}
	for name, definition := range registry.definitions {
		for key, input := range definition.Inputs {
			for _, option := range input.Options {
				if pool := option.PoolName(); pool != "" && !ordinaryPools[pool] {
					return fmt.Errorf("workflows.%s.inputs.%s: no enabled ordinary pool named %q", name, key, pool)
				}
			}
		}

		for role, label := range config.Workflows[name].RoleRoutes {
			if !slices.Contains(definition.Roles, role) || !availableRoutes[label] {
				return fmt.Errorf("workflows.%s: invalid role route %q: %q", name, role, label)
			}
		}
		for _, step := range definition.Steps {
			for category, pool := range step.CategoryPools {
				if category != "*" && (rules.category == nil || !slices.Contains(rules.category.choices, category)) {
					return fmt.Errorf("workflows.%s step %s: unknown or disabled category %q", name, step.Name, category)
				}

				if !ordinaryPools[pool] {
					return fmt.Errorf("workflows.%s step %s: no enabled ordinary pool named %q", name, step.Name, pool)
				}
			}

			if step.Pool != "" && !ordinaryPools[step.Pool] {
				return fmt.Errorf("workflows.%s step %s: no enabled ordinary pool named %q", name, step.Name, step.Pool)
			}

			if step.Workload != "" && !availableRoutes[step.Workload] {
				return fmt.Errorf("workflows.%s: no enabled pool for %q", name, step.Workload)
			}
		}
	}
	for index, rule := range stages.Route {
		switch name := rule.Then.Workflow; name {
		case "", directFlow, delegateFlow, parallelFlow, reviewFlow:
		default:
			if registry.definitions[name] == nil && !registry.disabled[name] {
				return fmt.Errorf("rules.route[%d]: unknown workflow %q", index, name)
			}
		}
		for _, name := range rule.Then.Prefer {
			if roles[name] != "answer" {
				return fmt.Errorf("rules.route[%d]: expected an ordinary worker, got %q",
					index,
					name)
			}
		}
	}

	if err := config.Planner.Compaction.validatePools(groups); err != nil {
		return err
	}

	if label := config.Planner.FollowupWorkload; label != "" && !availableRoutes[label] {
		return fmt.Errorf("planner.followup_workload: no enabled ordinary pool for %q", label)
	}

	for role, label := range config.Planner.RoleRoutes {
		if !slices.Contains(rules.labels, label) || !availableRoutes[label] {
			return fmt.Errorf("planner.role_routes: role %q requires an enabled ordinary pool for %q", role, label)
		}
	}

	for label := range config.Planner.Workflows {
		if label != Simple && label != Standard && label != Complex && !slices.Contains(rules.labels, label) {
			return fmt.Errorf("planner.workflows: unknown classification %q", label)
		}
	}

	if planner := config.Pool(plannerPool); planner != nil {
		if !planner.Disabled && (config.APIKeys == nil || !plannerEnabled) {
			return errors.New("planner requires api_keys and an enabled planner model allowed by allow_remote")
		}

		for _, member := range planner.Members {
			if roles[member.Model] == classifierPool {
				return errors.New("planner cannot share a classification model")
			}
		}
	}

	if planner := config.Pool(plannerPool); config.Planner.Mode == adaptiveMode && (planner == nil || planner.Disabled) {
		return errors.New("adaptive mode requires an enabled planner pool")
	}

	if !classifierEnabled || !enabled {
		return errors.New("configure an enabled classification model and an enabled answering model in pools")
	}

	return nil
}

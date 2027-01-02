package gateway

import (
	"cmp"
	"errors"
	"fmt"
	"slices"

	"github.com/heucuva/llmgw/internal/openai"
	"github.com/heucuva/llmgw/internal/routing"
	"github.com/heucuva/llmgw/internal/units"
)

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
		if (input != "default" && !routing.ValidEffort(input)) || !routing.ValidEffort(output) {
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

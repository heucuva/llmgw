package gateway

import (
	"errors"
	"fmt"
	"slices"

	"github.com/heucuva/llmgw/internal/routing"
	"github.com/heucuva/llmgw/internal/schedule"
	"github.com/heucuva/llmgw/internal/units"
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

	if settings.ReasoningEffort != "" && !routing.ValidEffort(settings.ReasoningEffort) {
		return fmt.Errorf("invalid reasoning effort %q", settings.ReasoningEffort)
	}

	for index, name := range settings.Specialties {
		if slices.Contains(settings.Specialties[:index], name) || !specialties[name] {
			return fmt.Errorf("invalid or duplicate specialty %q", name)
		}
	}

	return nil
}

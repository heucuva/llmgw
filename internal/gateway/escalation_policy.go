package gateway

import (
	"errors"

	"github.com/heucuva/llmgw/internal/codec"
	"github.com/heucuva/llmgw/internal/schedule"
	"github.com/heucuva/llmgw/internal/units"
)

type EscalationPolicy struct {
	Cooldown units.Duration   `json:"cooldown"`
	Strategy string           `json:"strategy,omitempty"`
	Schedule *schedule.Weekly `json:"schedule,omitempty"`
}

func (policy *EscalationPolicy) UnmarshalJSON(data []byte) error {
	type current EscalationPolicy
	var stored struct {
		current
		LegacyMinutes *int `json:"cooldown_minutes"`
	}
	if err := codec.Decode(data, &stored); err != nil {
		return err
	}

	if stored.LegacyMinutes != nil {
		if stored.Cooldown != 0 {
			return errors.New("specify only escalation.cooldown, not both cooldown and cooldown_minutes")
		}

		cooldown, err := legacyCooldown(*stored.LegacyMinutes)
		if err != nil {
			return err
		}

		stored.Cooldown = cooldown
	}

	if stored.Cooldown == 0 {
		return errors.New("escalation.cooldown requires a positive duration")
	}

	*policy = EscalationPolicy(stored.current)
	return nil
}

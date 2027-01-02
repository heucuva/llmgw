package accounting

import (
	"cmp"
	"errors"
	"fmt"
	"math"
	"strings"
)

type CostPolicy struct {
	Enabled       bool                  `json:"enabled"`
	Currency      string                `json:"currency"`
	MonthlyBudget float64               `json:"monthly_budget"`
	UseCatalog    *bool                 `json:"use_catalog,omitempty"`
	CatalogDir    string                `json:"catalog_dir"`
	PerMillion    map[string]TokenRates `json:"per_million"`
	LongContext   *LongContextRates     `json:"long_context,omitempty"`
}

func (policy CostPolicy) WithDefaults() CostPolicy {
	policy.Currency = cmp.Or(policy.Currency, "USD")
	if policy.UseCatalog == nil {
		policy.UseCatalog = new(true)
	}

	if policy.PerMillion == nil {
		policy.PerMillion = make(map[string]TokenRates)
	}

	return policy
}

func (policy CostPolicy) ValidateCards(known map[string]bool) error {
	if len(policy.Currency) != 3 || strings.Trim(policy.Currency, "ABCDEFGHIJKLMNOPQRSTUVWXYZ") != "" {
		return errors.New("costs.currency must be a three-letter uppercase currency code")
	}

	if policy.MonthlyBudget < 0 || math.IsNaN(policy.MonthlyBudget) || math.IsInf(policy.MonthlyBudget, 0) {
		return errors.New("costs.monthly_budget must be finite and nonnegative")
	}

	if err := validateRates("costs.per_million", policy.PerMillion, known); err != nil {
		return err
	}

	if long := policy.LongContext; long != nil {
		if long.AboveInputTokens <= 0 || len(long.PerMillion) == 0 {
			return errors.New("costs.long_context requires a positive above_input_tokens and at least one per_million rate card")
		}

		return validateRates("costs.long_context.per_million", long.PerMillion, known)
	}

	return nil
}

func validateRates(field string, cards map[string]TokenRates, known map[string]bool) error {
	for name, rates := range cards {
		if name == "" || known != nil && !known[name] {
			return fmt.Errorf("%s: unknown model %q", field, name)
		}

		for _, price := range []*float64{rates.Input, rates.CachedInput, rates.CacheWrite, rates.CacheWrite5m, rates.CacheWrite1h, rates.CacheWrite12h, rates.Output} {
			if price != nil && (*price < 0 || math.IsNaN(*price) || *price > math.MaxFloat64/math.MaxInt64) {
				return fmt.Errorf("%s.%s: rates must be finite, nonnegative and fit the token range", field, name)
			}
		}
	}

	return nil
}

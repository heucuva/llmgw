package gateway

import (
	"cmp"
	"fmt"
	"maps"
	"slices"
	"time"

	"github.com/heucuva/llmgw/internal/accounting"
)

type (
	TokenRates       = accounting.TokenRates
	LongContextRates = accounting.LongContextRates
	CostLine         = accounting.CostLine
	ModelCost        = accounting.ModelCost
	CostReport       = accounting.CostReport
)

type CostPolicy accounting.CostPolicy

func (policy CostPolicy) withDefaults() CostPolicy {
	return CostPolicy(accounting.CostPolicy(policy).WithDefaults())
}

func (policy CostPolicy) validate(models []Model) error {
	known := make(map[string]bool)
	for _, model := range models {
		if model.PricingProvider != "" && !routeName.MatchString(model.PricingProvider) {
			return fmt.Errorf("model %q: invalid pricing_provider %q", model.Name, model.PricingProvider)
		}

		known[model.Name], known[model.Model] = true, true
	}

	if err := accounting.CostPolicy(policy).ValidateCards(known); err != nil {
		return err
	}

	_, err := policy.catalog(models)
	return err
}

type costTokens struct {
	input, cached, writes, writes5m, writes1h, writes12h, output int64
}

func (usage *tokenUsage) billableTokens() (costTokens, bool) {
	if usage == nil {
		return costTokens{}, false
	}

	tokens := costTokens{
		input:  int64(cmp.Or(usage.PromptTokens, usage.InputTokens)),
		output: int64(cmp.Or(usage.CompletionTokens, usage.OutputTokens)),
	}
	if tokens.input < 0 || tokens.output < 0 || tokens == (costTokens{}) {
		return costTokens{}, false
	}

	if details := cmp.Or(usage.PromptDetails, usage.InputDetails); details != nil {
		tokens.cached, tokens.writes, tokens.writes12h = details.CachedTokens, details.CacheWriteTokens, details.CacheWriteTokens12h
		if split := details.CacheWriteDetails; split != nil {
			remaining := tokens.writes
			for _, count := range []int64{split.TTL5mTokens, split.TTL1hTokens, split.TTL30mTokens, split.TTL12hTokens} {
				if count < 0 || count > remaining {
					return costTokens{}, false
				}

				remaining -= count
			}

			if remaining != 0 {
				return costTokens{}, false
			}

			tokens.writes5m, tokens.writes1h = split.TTL5mTokens, split.TTL1hTokens
			tokens.writes, tokens.writes12h = split.TTL30mTokens, split.TTL12hTokens
		}
	}

	tokens.cached = cmp.Or(tokens.cached, usage.CachedTokens, usage.PromptCacheHits)
	for _, count := range []int64{tokens.cached, tokens.writes, tokens.writes5m, tokens.writes1h, tokens.writes12h} {
		if count < 0 || count > tokens.input {
			return costTokens{}, false
		}

		tokens.input -= count
	}

	return tokens, true
}

type CostTotals = accounting.Totals

type costLedger struct {
	accounts   map[string]CostTotals
	currency   string
	budget     float64
	registered []string
	rates      map[string]modelRateCard
	since      time.Time
	models     map[string]*ModelCost
}

type modelRateCard struct {
	account  string
	standard TokenRates
	long     TokenRates
	above    int64
}

func profileRates(cards map[string]TokenRates, model Model) (TokenRates, bool) {
	if price, ok := cards[model.Name]; ok {
		return price, true
	}

	price, ok := cards[model.Model]
	return price, ok
}

// StandardRates resolves the same prices as usage accounting without
// requiring the user to enable the ledger.
func (config Config) StandardRates() (map[string]TokenRates, error) {
	config.Costs.Enabled = true
	ledger, err := newCostLedger(config)
	if err != nil {
		return nil, err
	}

	prices := make(map[string]TokenRates, len(ledger.rates))
	for name, card := range ledger.rates {
		prices[name] = card.standard
	}

	return prices, nil
}

func newCostLedger(config Config) (*costLedger, error) {
	if !config.Costs.Enabled {
		return nil, nil
	}

	policy := config.Costs.withDefaults()
	catalog, err := policy.catalog(config.Models)
	if err != nil {
		return nil, err
	}

	ledger := &costLedger{
		accounts: make(map[string]CostTotals),
		currency: policy.Currency,
		budget:   policy.MonthlyBudget,
		rates:    make(map[string]modelRateCard, len(config.Models)),
		since:    time.Now().UTC(),
		models:   make(map[string]*ModelCost),
	}
	for _, model := range config.Models {
		ledger.registered = append(ledger.registered, model.Name)
		rates := modelRateCard{account: model.Account}
		if price, ok := profileRates(policy.PerMillion, model); ok {
			rates.standard = price
		} else if prices, ok := catalog.lookup(model.PricingProvider, model.BaseURL); ok && prices.Currency == policy.Currency && !model.HostedDeployment() {
			rates.standard = prices.PerMillion[model.Model]
			if long := prices.LongContext; long != nil {
				if price, ok := long.PerMillion[model.Model]; ok {
					rates.long, rates.above = price, long.AboveInputTokens
				}
			}
		}

		if long := policy.LongContext; long != nil {
			if price, ok := profileRates(long.PerMillion, model); ok {
				rates.long, rates.above = price, long.AboveInputTokens
			}
		}

		ledger.rates[model.Name] = rates
	}

	return ledger, nil
}

func (stats *statistics) inheritCosts(previous *statistics, next *costLedger) {
	previous.mu.Lock()
	defer previous.mu.Unlock()
	if prior := previous.costs; prior != nil && next != nil && prior.currency == next.currency {
		next.since, next.models, next.accounts = prior.since, prior.models, prior.accounts
		previous.costs = nil
	} else if stats == previous && prior != nil {
		for index := range stats.minutes {
			stats.minutes[index].Cost = 0
		}
	}

	stats.costs = next
}

func (ledger *costLedger) rollMonth(now time.Time) {
	now = now.UTC()
	if now.Month() != ledger.since.Month() || now.Year() != ledger.since.Year() {
		ledger.since = time.Date(now.Year(), now.Month(), 1, 0, 0, 0, 0, time.UTC)
		clear(ledger.models)
		clear(ledger.accounts)
	}
}

func (ledger *costLedger) record(name string, usage *tokenUsage, bin *Minute) (charge CostTotals) {
	ledger.rollMonth(time.Unix(bin.Time, 0))
	model := ledger.models[name]
	if model == nil {
		model = &ModelCost{Name: name}
		ledger.models[name] = model
	}

	card := ledger.rates[name]
	charge.Calls = 1
	defer func() {
		model.CostTotals.Add(charge)
		if card.account != "" {
			totals := ledger.accounts[card.account]
			totals.Add(charge)
			ledger.accounts[card.account] = totals
		}
	}()

	tokens, ok := usage.billableTokens()
	if !ok {
		charge.MissingUsage++
		return
	}

	add := func(item string, count int64, rate *float64) {
		bin.Cost += model.AddLine(&charge, item, count, rate)
	}

	rates := card.standard
	if card.above > 0 && int64(cmp.Or(usage.PromptTokens, usage.InputTokens)) > card.above {
		rates = card.long
	}

	add("input", tokens.input, rates.Input)
	add("cached_input", tokens.cached, rates.CachedInput)
	add("cache_write", tokens.writes, rates.CacheWrite)
	add("cache_write_5m", tokens.writes5m, rates.CacheWrite5m)
	add("cache_write_1h", tokens.writes1h, rates.CacheWrite1h)
	add("cache_write_12h", tokens.writes12h, rates.CacheWrite12h)
	add("output", tokens.output, rates.Output)
	return charge
}

func (ledger *costLedger) snapshot(now time.Time) *CostReport {
	if ledger == nil {
		return nil
	}

	ledger.rollMonth(now)
	report := &CostReport{Currency: ledger.currency, MonthlyBudget: ledger.budget, Since: ledger.since.Unix(), Models: make([]ModelCost, 0, len(ledger.registered))}
	report.Accounts = maps.Clone(ledger.accounts)
	for _, name := range ledger.registered {
		if ledger.models[name] == nil {
			report.Models = append(report.Models, ModelCost{Name: name})
		}
	}

	for _, totals := range ledger.models {
		model := *totals
		model.Lines = slices.Clone(model.Lines)
		report.Models = append(report.Models, model)
		report.CostTotals.Add(model.CostTotals)
	}

	slices.SortFunc(report.Models, func(left, right ModelCost) int {
		return cmp.Or(cmp.Compare(right.Estimated, left.Estimated), cmp.Compare(left.Name, right.Name))
	})
	return report
}

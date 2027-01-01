package gateway

import (
	"cmp"
	"errors"
	"fmt"
	"maps"
	"math"
	"slices"
	"strings"
	"time"
)

const (
	defaultCurrency = "USD"
	priceUnit       = 1_000_000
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

type LongContextRates struct {
	AboveInputTokens int64                 `json:"above_input_tokens"`
	PerMillion       map[string]TokenRates `json:"per_million"`
}

type TokenRates struct {
	Input         *float64 `json:"input,omitempty"`
	CachedInput   *float64 `json:"cached_input,omitempty"`
	CacheWrite    *float64 `json:"cache_write,omitempty"`
	CacheWrite5m  *float64 `json:"cache_write_5m,omitempty"`
	CacheWrite1h  *float64 `json:"cache_write_1h,omitempty"`
	CacheWrite12h *float64 `json:"cache_write_12h,omitempty"`
	Output        *float64 `json:"output,omitempty"`
}

func (policy CostPolicy) withDefaults() CostPolicy {
	policy.Currency = cmp.Or(policy.Currency, defaultCurrency)
	if policy.UseCatalog == nil {
		policy.UseCatalog = new(true)
	}

	if policy.PerMillion == nil {
		policy.PerMillion = make(map[string]TokenRates)
	}

	return policy
}

func (policy CostPolicy) validate(models []Model) error {
	known := make(map[string]bool)
	for _, model := range models {
		if model.PricingProvider != "" && !routeName.MatchString(model.PricingProvider) {
			return fmt.Errorf("model %q: invalid pricing_provider %q", model.Name, model.PricingProvider)
		}

		known[model.Name], known[model.Model] = true, true
	}

	if err := policy.validateCards(known); err != nil {
		return err
	}

	_, err := policy.catalog(models)
	return err
}

func (policy CostPolicy) validateCards(known map[string]bool) error {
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

type CostTotals struct {
	Calls          int64   `json:"calls"`
	MissingUsage   int64   `json:"missing_usage"`
	Tokens         int64   `json:"tokens"`
	UnpricedTokens int64   `json:"unpriced_tokens"`
	Estimated      float64 `json:"estimated"`
}

func (totals *CostTotals) add(cost CostTotals) {
	totals.Calls += cost.Calls
	totals.MissingUsage += cost.MissingUsage
	totals.Tokens += cost.Tokens
	totals.UnpricedTokens += cost.UnpricedTokens
	totals.Estimated += cost.Estimated
}

type CostLine struct {
	Item           string  `json:"item"`
	Tokens         int64   `json:"tokens"`
	UnpricedTokens int64   `json:"unpriced_tokens"`
	Estimated      float64 `json:"estimated"`
}

type ModelCost struct {
	CostTotals
	Name  string     `json:"name"`
	Lines []CostLine `json:"lines"`
}

type CostReport struct {
	CostTotals
	Accounts      map[string]CostTotals `json:"accounts,omitempty"`
	Currency      string                `json:"currency"`
	MonthlyBudget float64               `json:"monthly_budget"`
	Since         int64                 `json:"since"`
	Models        []ModelCost           `json:"models"`
}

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

func (ledger *costLedger) record(name string, usage *tokenUsage, bin *Minute) {
	ledger.rollMonth(time.Unix(bin.Time, 0))
	model := ledger.models[name]
	if model == nil {
		model = &ModelCost{Name: name}
		ledger.models[name] = model
	}

	card := ledger.rates[name]
	charge := CostTotals{Calls: 1}
	defer func() {
		model.CostTotals.add(charge)
		if card.account != "" {
			totals := ledger.accounts[card.account]
			totals.add(charge)
			ledger.accounts[card.account] = totals
		}
	}()

	tokens, ok := usage.billableTokens()
	if !ok {
		charge.MissingUsage++
		return
	}

	add := func(item string, count int64, rate *float64) {
		if count == 0 {
			return
		}

		index := slices.IndexFunc(model.Lines, func(line CostLine) bool { return line.Item == item })
		if index < 0 {
			index = len(model.Lines)
			model.Lines = append(model.Lines, CostLine{Item: item})
		}

		line := &model.Lines[index]
		charge.Tokens += count
		line.Tokens += count
		if rate == nil {
			line.UnpricedTokens += count
			charge.UnpricedTokens += count
			return
		}

		amount := float64(count) * *rate / priceUnit
		line.Estimated += amount
		charge.Estimated += amount
		bin.Cost += amount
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
		report.CostTotals.add(model.CostTotals)
	}

	slices.SortFunc(report.Models, func(left, right ModelCost) int {
		return cmp.Or(cmp.Compare(right.Estimated, left.Estimated), cmp.Compare(left.Name, right.Name))
	})
	return report
}

package gateway

import (
	"cmp"
	"context"
	"crypto/rand"
	"errors"
	"net/http"
	"sync/atomic"
	"time"

	"github.com/heucuva/llmgw/internal/accounting"
	"github.com/heucuva/llmgw/internal/apikey"
	"github.com/heucuva/llmgw/internal/telemetry"
)

type operationRun struct{}

func WithOperationRun(ctx context.Context, id string) context.Context {
	return context.WithValue(ctx, operationRun{}, id)
}

var errLedgerUnavailable = errors.New("operations ledger unavailable")

func operationStatus(err error) int {
	if errors.Is(err, accounting.ErrBudget) {
		return http.StatusTooManyRequests
	}
	return http.StatusServiceUnavailable
}

type operations struct {
	currency string
	ledger   *accounting.Ledger
	exporter *telemetry.Exporter
	failed   atomic.Bool
}

type operationsSummary struct {
	accounting.Report
	Unavailable bool `json:"unavailable"`
}

func (c Config) BillingCurrency() string {
	return c.Costs.withDefaults().Currency
}

func startOperations(c Config) (*operations, error) {
	if c.Operations == nil && c.Telemetry == nil {
		return nil, nil
	}
	var ops operations
	ops.currency = c.BillingCurrency()
	var err error
	if c.Operations != nil {
		ops.ledger, err = c.Operations.Open(c.BillingCurrency())
		if err != nil {
			return nil, err
		}
	}
	ops.exporter, err = telemetry.Start(c.Telemetry)
	return &ops, err
}

func (o *operations) close() error {
	if o == nil {
		return nil
	}
	return o.exporter.Close()
}

func (o *operations) summary() *operationsSummary {
	if o == nil || o.ledger == nil {
		return nil
	}
	report, err := o.ledger.Report(time.Now(), false)
	return &operationsSummary{report, err != nil || o.failed.Load()}
}

func (stats *statistics) reserveAttempt(ctx context.Context, worker Endpoint, user string) (string, error) {
	o := stats.operations
	if o == nil || o.ledger == nil {
		return "", nil
	}
	entry, _ := ctx.Value(identityKey{}).(apikey.Entry)
	run, _ := ctx.Value(operationRun{}).(string)
	if run == "" {
		run = rand.Text()
	}
	return o.reserve(time.Now(), run, cmp.Or(user, entry.Username, "@local"), cmp.Or(worker.Account, worker.Name), worker.Name)
}

func (o *operations) reserve(now time.Time, run, user, provider, model string) (string, error) {
	id, err := o.ledger.Reserve(now, run, user, provider, model)
	if err != nil && !errors.Is(err, accounting.ErrBudget) {
		o.failed.Store(true)
		return "", errLedgerUnavailable
	}

	return id, err
}

func (stats *statistics) finishAttempt(id string, worker Endpoint, start time.Time, usage *tokenUsage) {
	cost := stats.generation(worker.Name, worker.Pool, start, usage)
	stats.operations.settle(id, start, cost)
}

func (o *operations) media(user, pool, model string, charge **MediaCharge) (func(), error) {
	start := time.Now()
	var id string
	if o.ledger != nil {
		var err error
		id, err = o.reserve(start, rand.Text(), user, pool, model)
		if err != nil {
			return nil, err
		}
	}
	return func() {
		cost := CostTotals{Calls: 1, MissingUsage: 1}
		if c := *charge; c != nil && c.EstimatedUSD != nil && o.currency == "USD" {
			cost.Estimated, cost.MissingUsage = *c.EstimatedUSD, 0
		}
		o.settle(id, start, cost)
	}, nil
}

func (o *operations) settle(id string, start time.Time, cost CostTotals) {
	if o == nil {
		return
	}
	o.exporter.Observe(start, cost.Tokens)
	if o.ledger != nil && o.ledger.Settle(time.Now(), id, cost) != nil {
		o.failed.Store(true)
	}
}

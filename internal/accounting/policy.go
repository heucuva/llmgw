package accounting

import (
	"encoding/json"
	"errors"
	"math"
	"time"

	"github.com/heucuva/llmgw/internal/apikey"
)

type Policy struct {
	Vault   apikey.Config `json:"vault"`
	Days    int           `json:"retention_days"`
	Reserve float64       `json:"reserve_per_attempt,omitempty"`
	Limits  []Limit       `json:"limits,omitempty"`
}

func (p Policy) Validate() error {
	if err := p.Vault.Validate(); err != nil {
		return err
	}
	if p.Vault.UnlockFile == "" || p.Days < 1 || p.Days > 365 || p.Reserve < 0 || p.Reserve > 1e12 || math.IsNaN(p.Reserve) {
		return errors.New("operations requires a separate file-unlocked vault, 1-365 retention_days and a finite reserve")
	}
	for _, limit := range p.Limits {
		if limit.Window != "day" && limit.Window != "month" || limit.Window == "month" && p.Days < 31 ||
			limit.Attempts < 0 || limit.Spend < 0 || limit.Spend > 1e12 || math.IsNaN(limit.Spend) ||
			limit.Attempts == 0 && limit.Spend == 0 || limit.Spend > 0 && (p.Reserve <= 0 || p.Reserve > limit.Spend) ||
			limit.AlertPercent < 0 || limit.AlertPercent > 100 {
			return errors.New("invalid operations limit; monthly limits need at least 31 days retention")
		}
	}
	return nil
}

func (p Policy) Init(currency string) error {
	if err := p.Validate(); err != nil {
		return err
	}
	if err := p.Vault.InitAssistant(nil); err != nil {
		return err
	}
	store, err := p.Vault.OpenAssistant(nil)
	if err != nil {
		return err
	}
	data, err := json.Marshal(state{Version: 1, Currency: currency})
	if err != nil {
		return err
	}
	return store.CreateState(MaxBytes, data)
}

func (p Policy) Open(currency string) (*Ledger, error) {
	if err := p.Validate(); err != nil {
		return nil, err
	}
	store, err := p.Vault.OpenAssistant(nil)
	if err != nil {
		return nil, err
	}
	ledger := &Ledger{policy: p, store: store, currency: currency}
	return ledger, ledger.access(time.Now(), false, func(*state) error { return nil })
}

package accounting

import (
	"crypto/rand"
	"encoding/json"
	"errors"
	"slices"
	"sync"
	"time"

	"github.com/heucuva/llmgw/internal/apikey"
	"github.com/heucuva/llmgw/internal/codec"
)

const MaxBytes = 32 << 20

var ErrBudget = errors.New("operational budget exhausted")

type state struct {
	Version  int       `json:"version"`
	Currency string    `json:"currency"`
	Receipts []Receipt `json:"receipts"`
}

type Ledger struct {
	mu       sync.Mutex
	policy   Policy
	store    *apikey.AssistantStore
	currency string
}

func (l *Ledger) access(now time.Time, write bool, visit func(*state) error) error {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.store.State(MaxBytes, write, func(data []byte) ([]byte, error) {
		var s state
		if codec.Decode(data, &s) != nil || s.Version != 1 || s.Currency != l.currency {
			return nil, errors.New("incompatible operations ledger")
		}
		cutoff := now.UTC().AddDate(0, 0, -l.policy.Days)
		s.Receipts = slices.DeleteFunc(s.Receipts, func(r Receipt) bool { return r.At.Before(cutoff) })
		if err := visit(&s); err != nil {
			return nil, err
		}
		if !write {
			return nil, nil
		}
		return json.Marshal(s)
	})
}

func (s *state) total(limit Limit, now time.Time) Summary {
	var total Summary
	start := limit.since(now)
	for _, r := range s.Receipts {
		if !r.At.Before(start) && limit.matches(r.User, r.Provider) {
			total.record(r)
		}
	}
	return total
}

func (l *Ledger) Reserve(now time.Time, run, user, provider, model string) (string, error) {
	r := Receipt{ID: rand.Text(), Run: run, User: user, Provider: provider, Model: model, At: now.UTC(), State: "reserved", Held: l.policy.Reserve, Totals: Totals{Calls: 1}}
	err := l.access(now, true, func(s *state) error {
		for _, limit := range l.policy.Limits {
			if !limit.matches(user, provider) {
				continue
			}
			total := s.total(limit, now)
			if limit.Attempts > 0 && total.Calls >= limit.Attempts || limit.Spend > 0 && total.Estimated+total.Held+r.Held > limit.Spend {
				return ErrBudget
			}
		}
		s.Receipts = append(s.Receipts, r)
		return nil
	})
	return r.ID, err
}

func (l *Ledger) Settle(now time.Time, id string, cost Totals) error {
	return l.access(now, true, func(s *state) error {
		for i := len(s.Receipts) - 1; i >= 0; i-- {
			r := &s.Receipts[i]
			if r.ID != id || r.State != "reserved" {
				continue
			}
			cost.Calls = 1
			r.Totals = cost
			r.State = "unknown"
			if cost.MissingUsage == 0 && cost.UnpricedTokens == 0 {
				r.State, r.Held = "measured", 0
			} else {
				r.Held = max(0, r.Held-cost.Estimated)
			}
			return nil
		}
		return errors.New("no matching open reservation")
	})
}

func (l *Ledger) Decision(now time.Time, run, user, action string) error {
	return l.access(now, true, func(s *state) error {
		s.Receipts = append(s.Receipts, Receipt{ID: rand.Text(), Run: run, At: now.UTC(), User: user, State: action})
		return nil
	})
}

func (l *Ledger) Report(now time.Time, detail bool) (Report, error) {
	var result Report
	err := l.access(now, false, func(s *state) error {
		month := Limit{Window: "month"}
		result = Report{Currency: l.currency, Day: s.total(Limit{Window: "day"}, now), Month: s.total(month, now)}
		for i, limit := range l.policy.Limits {
			total := s.total(limit, now)
			threshold := float64(limit.AlertPercent) / 100
			if threshold == 0 {
				threshold = 1
			}
			if limit.Spend > 0 && total.Estimated+total.Held >= limit.Spend*threshold ||
				limit.Attempts > 0 && float64(total.Calls) >= float64(limit.Attempts)*threshold {
				result.Alerts = append(result.Alerts, i)
			}
		}
		if detail {
			result.Users, result.Providers = make(map[string]Summary), make(map[string]Summary)
			result.Receipts = s.Receipts
			for _, r := range s.Receipts {
				if r.At.Before(month.since(now)) || r.Calls == 0 {
					continue
				}
				u, p := result.Users[r.User], result.Providers[r.Provider]
				u.record(r)
				p.record(r)
				result.Users[r.User], result.Providers[r.Provider] = u, p
			}
		}
		return nil
	})
	return result, err
}

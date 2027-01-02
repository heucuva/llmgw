package gateway

import (
	jsonv2 "encoding/json/v2"
	"errors"
	"regexp"
	"slices"
	"time"
)

// Statement records cannot collide with a legal credential name.
const statementPrefix = "@statement:"

type ProviderStatement struct {
	Account      string    `json:"account"`
	Start        time.Time `json:"start"`
	End          time.Time `json:"end"`
	AsOf         time.Time `json:"as_of"`
	Currency     string    `json:"currency,omitempty"`
	BilledMicros *int64    `json:"billed_micros,omitempty"`
	Unit         string    `json:"unit,omitempty"`
	Limit        *int64    `json:"limit,omitempty"`
	Remaining    *int64    `json:"remaining,omitempty"`
}

func (account ProviderAccount) statementBinding() string {
	return workDigest([]string{account.binding(), account.KeyEnv})
}

var currencyCode = regexp.MustCompile(`^[A-Z]{3}$`)

func (config Config) ImportProviderStatement(name string, data []byte) error {
	account, ok := config.ProviderAccounts[name]
	if !ok || !config.providers.Matches(config.ProviderVault) {
		return errors.New("statement import requires a registered account and unlocked provider vault")
	}

	var s ProviderStatement
	if jsonv2.Unmarshal(data, &s, jsonv2.RejectUnknownMembers(true)) != nil || s.Account != name || s.Start.IsZero() ||
		!s.End.After(s.Start) || s.AsOf.Before(s.Start) || s.AsOf.After(time.Now()) || s.BilledMicros == nil && s.Limit == nil ||
		s.BilledMicros == nil && s.Currency != "" || s.BilledMicros != nil && (*s.BilledMicros < 0 || !currencyCode.MatchString(s.Currency)) ||
		s.Limit == nil && (s.Unit != "" || s.Remaining != nil) || s.Limit != nil && (s.Remaining == nil || *s.Remaining < 0 || *s.Remaining > *s.Limit ||
		s.Unit != "tokens" && s.Unit != "requests" && s.Unit != "credits") {
		return errors.New("invalid statement account, period, timestamp, currency, amount or quota")
	}

	return providerCredentials(config.providers, true, func(records *[]providerCredential) error {
		next := providerCredential{Name: statementPrefix + name, Binding: account.statementBinding(), Statement: &s}
		i := slices.IndexFunc(*records, func(r providerCredential) bool { return r.Name == next.Name })
		if i < 0 {
			*records = append(*records, next)
			return nil
		}

		old := (*records)[i]
		if old.Binding == next.Binding && old.Statement != nil && !s.AsOf.After(old.Statement.AsOf) {
			return errors.New("import requires a newer statement")
		}

		(*records)[i] = next
		return nil
	})
}

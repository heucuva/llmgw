package gateway

import (
	"os"
	"path/filepath"
	"testing"
)

func TestProviderPricing(t *testing.T) {
	directory := t.TempDir()
	catalog, err := loadPricing(directory)
	if err != nil {
		t.Fatal(err)
	}

	prices, ok := catalog.lookup("", "https://API.OpenAI.com/v1")
	if !ok || prices.Provider != "openai" || len(prices.PerMillion) != 4 {
		t.Fatal("missing embedded OpenAI prices")
	}

	if _, ok := catalog.lookup("", "https://api.openai.com.example/v1"); ok {
		t.Fatal("matched a different provider by hostname prefix")
	}

	path := filepath.Join(directory, "other.json")
	const secondProvider = `{"provider":"other","hosts":["api.other.example"],"currency":"USD",
		"per_million":{"gpt-6-luna":{"input":9}},
		"long_context":{"above_input_tokens":1000,"per_million":{"gpt-6-luna":{"input":18}}}}`
	if err := os.WriteFile(path, []byte(secondProvider), 0600); err != nil {
		t.Fatal(err)
	}

	catalog, err = loadPricing(directory)
	if err != nil {
		t.Fatal(err)
	}

	other, ok := catalog.lookup("", "https://api.other.example/v1")
	if !ok || *other.PerMillion["gpt-6-luna"].Input != 9 || *prices.PerMillion["gpt-6-luna"].Input != 0.10 {
		t.Fatal("model IDs must be scoped to their provider")
	}

	config := DefaultConfig()
	config.Costs = CostPolicy{Enabled: true, CatalogDir: directory}
	for alias, endpoint := range map[string]string{
		"first": "https://api.openai.com/v1", "second": "https://api.other.example/v1",
		"proxy": "https://proxy.example/v1", "unrelated": "http://localhost:8000/v1",
	} {
		config.Models = append(config.Models, Model{Name: alias, Target: Target{Model: "gpt-6-luna", BaseURL: endpoint}})
	}
	config.Model("proxy").PricingProvider = "other"
	check := func(name string, input int, price float64) {
		t.Helper()
		ledger, err := newCostLedger(config)
		if err != nil {
			t.Fatal(err)
		}

		var bin Minute
		ledger.record(name, &tokenUsage{InputTokens: input}, &bin)
		if price < 0 {
			if ledger.models[name].UnpricedTokens != int64(input) {
				t.Fatalf("unexpected price for %s", name)
			}

			return
		}

		if bin.Cost != float64(input)*price/priceUnit || ledger.models[name].UnpricedTokens != 0 {
			t.Fatalf("wrong price for %s: %+v", name, ledger.models[name])
		}
	}

	check("first", 1001, 0.10)
	check("second", 1000, 9)
	check("proxy", 1001, 18)
	check("unrelated", 1001, -1)
	config.Costs.Currency = "CAD"
	check("first", 1001, -1)
	config.Costs.Currency = "USD"
	config.Costs.UseCatalog = new(false)
	check("first", 1001, -1)
	config.Costs.UseCatalog = nil
	config.Costs.PerMillion = map[string]TokenRates{"first": {Input: new(0.0)}, "gpt-6-luna": {Input: new(3.0)}}
	check("first", 300000, 0)
	check("second", 300000, 3)
}

func TestInstalledPricingOverrides(t *testing.T) {
	directory := t.TempDir()
	path := filepath.Join(directory, "openai.json")
	for _, invalid := range []string{
		`{"provider":"different","currency":"USD","per_million":{"id":{"input":1}}}`,
		`{"provider":"openai","currency":"USD","per_million":{"id":{"input":-1}}}`,
		`{"provider":"openai","currency":"USD","per_million":{"id":{"unknown":1}}}`,
		`{"provider":"openai","currency":"USD","per_million":{"id":{"input":1}},"long_context":{"above_input_tokens":0}}`,
	} {
		if err := os.WriteFile(path, []byte(invalid), 0600); err != nil {
			t.Fatal(err)
		}

		if _, err := loadPricing(directory); err == nil {
			t.Fatalf("accepted invalid catalog: %s", invalid)
		}
	}

	const replacement = `{"provider":"openai","hosts":["api.openai.com"],"currency":"USD","per_million":{"id":{"input":7}}}`
	if err := os.WriteFile(path, []byte(replacement), 0600); err != nil {
		t.Fatal(err)
	}

	catalog, err := loadPricing(directory)
	if err != nil {
		t.Fatal(err)
	}

	prices, ok := catalog.lookup("", "https://api.openai.com/v1")
	if !ok || len(prices.PerMillion) != 1 || *prices.PerMillion["id"].Input != 7 {
		t.Fatal("installed prices must replace the embedded provider")
	}
}

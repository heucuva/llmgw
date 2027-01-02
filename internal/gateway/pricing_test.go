package gateway

import (
	"os"
	"path/filepath"
	"reflect"
	"testing"

	"github.com/heucuva/llmgw/internal/accounting"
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

		if bin.Cost != float64(input)*price/accounting.PriceUnit || ledger.models[name].UnpricedTokens != 0 {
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

func TestBedrockPricing(t *testing.T) {
	catalog, err := loadPricing(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	prices, ok := catalog.lookup("bedrock", "")
	if !ok || prices.LongContext == nil || prices.LongContext.AboveInputTokens != 272000 {
		t.Fatal("missing embedded Bedrock pricing or unexpected long-context threshold")
	}
	for _, model := range []struct {
		upstream string
		bedrock  string
		long     bool
	}{
		{"glm-5.3-bedrock", "global.zai.glm-5.3", false},
		{"glm-5.4-bedrock", "global.zai.glm-5.4", false},
		{"gpt-5.6-luna", "global.openai.gpt-5.6-luna", true},
		{"gpt-5.6-sol", "global.openai.gpt-5.6-sol", true},
		{"gpt-6-luna", "global.openai.gpt-6-luna", true},
		{"gpt-6.1-sol", "global.openai.gpt-6.1-sol", true},
		{"gpt-6.1-terra", "global.openai.gpt-6.1-terra", true},
		{"gpt-6.2-astra", "global.openai.gpt-6.2-astra", true},
		{"gpt-6.2-sol", "global.openai.gpt-6.2-sol", true},
		{"gpt-6.3-astra", "global.openai.gpt-6.3-astra", true},
		{"gpt-oss-20b", "openai.gpt-oss-20b-1:0", false},
		{"grok-4.7", "global.xai.grok-4.7", false},
		{"kimi-k3-bedrock", "global.moonshotai.kimi-k3", false},
	} {
		standard := prices.PerMillion[model.bedrock]
		if standard.Input == nil || standard.Output == nil || !reflect.DeepEqual(standard, prices.PerMillion[model.upstream]) {
			t.Errorf("standard rates for %q must match %q", model.upstream, model.bedrock)
		}
		long, nativeOK := prices.LongContext.PerMillion[model.bedrock]
		alias, aliasOK := prices.LongContext.PerMillion[model.upstream]
		if nativeOK != model.long || aliasOK != model.long || !reflect.DeepEqual(long, alias) {
			t.Errorf("long-context rates for %q must match %q", model.upstream, model.bedrock)
		}
	}

	for _, id := range []string{
		"openai.gpt-5.6-luna", "openai.gpt-5.6-sol", "openai.gpt-5.6-terra",
		"openai.gpt-6-astra", "openai.gpt-6-luna", "openai.gpt-6-sol",
		"openai.gpt-6.1-sol", "openai.gpt-6.1-terra", "openai.gpt-6.2-astra",
		"openai.gpt-6.2-sol", "openai.gpt-6.3-astra",
	} {
		for _, cards := range []map[string]TokenRates{prices.PerMillion, prices.LongContext.PerMillion} {
			regional, global := cards[id], cards["global."+id]
			if regional.Input == nil || regional.Output == nil || global.Input == nil || global.Output == nil || reflect.DeepEqual(regional, global) {
				t.Errorf("expected separate regional and global rates for %q", id)
			}
		}
	}
	if llama := prices.PerMillion["meta.llama3-3-70b-instruct-v1:0"]; llama.Input == nil || llama.Output == nil {
		t.Error("missing regional Llama 3.3 70B rates")
	}

	for _, id := range []string{
		"kimi-k3.1-pro", "kimi-k3.1-pro-together", "kimi-k3", "kimi-k3-together",
		"gemini-4-neon", "gemini-4-carbon", "gemini-4-argon", "gemini-3.8-flash", "gemini-3.1-pro-preview",
		"deepseek-v4-1-flash-1214", "deepseek-v4.1-flash-1017", "deepseek-v4.1-flash-1017-together",
		"deepseek-v4.1-flash", "deepseek-v4.1-flash-together", "deepseek-v4-pro-ga-260813",
		"glm-5.3", "glm-5.3-together", "glm-5.3-flash", "glm-5.3-flash-together", "glm-5-2-260617", "minimax-m4",
	} {
		rates := prices.PerMillion[id]
		if rates.Input == nil || rates.CachedInput == nil || rates.Output == nil || *rates.Input <= 0 || *rates.CachedInput <= 0 || *rates.Output <= 0 {
			t.Errorf("missing gateway input, cached input or output price for %q", id)
		}
	}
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

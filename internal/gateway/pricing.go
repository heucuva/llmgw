package gateway

import (
	"embed"
	"fmt"
	"io/fs"
	"net/url"
	"os"
	"path/filepath"
	"strings"

	"github.com/heucuva/llmgw/internal/accounting"
	"github.com/heucuva/llmgw/internal/codec"
)

//go:embed pricing/*.json
var bundledPricing embed.FS

type providerPricing struct {
	Provider    string                `json:"provider"`
	Hosts       []string              `json:"hosts"`
	Currency    string                `json:"currency"`
	PerMillion  map[string]TokenRates `json:"per_million"`
	LongContext *LongContextRates     `json:"long_context,omitempty"`
}

type pricingCatalog struct {
	providers map[string]providerPricing
	hosts     map[string]string
}

func (policy CostPolicy) catalog(models []Model) (pricingCatalog, error) {
	if !policy.Enabled || policy.UseCatalog != nil && !*policy.UseCatalog {
		return pricingCatalog{}, nil
	}

	catalog, err := loadPricing(policy.CatalogDir)
	if err != nil {
		return pricingCatalog{}, fmt.Errorf("costs: %w", err)
	}

	for _, model := range models {
		if model.PricingProvider != "" {
			if _, ok := catalog.providers[model.PricingProvider]; !ok {
				return pricingCatalog{}, fmt.Errorf("model %q: unknown pricing_provider %q", model.Name, model.PricingProvider)
			}
		}
	}

	return catalog, nil
}

func loadPricing(directory string) (pricingCatalog, error) {
	catalog := pricingCatalog{providers: make(map[string]providerPricing), hosts: make(map[string]string)}
	bundled, err := fs.Sub(bundledPricing, "pricing")
	if err != nil {
		return pricingCatalog{}, err
	}

	if err := catalog.read(bundled); err != nil {
		return pricingCatalog{}, err
	}

	if directory == "" {
		executable, err := os.Executable()
		if err != nil {
			return pricingCatalog{}, err
		}

		directory = filepath.Join(filepath.Dir(executable), "pricing")
		if _, err := os.Stat(directory); os.IsNotExist(err) {
			directory = ""
		}
	}

	if directory != "" {
		if err := catalog.read(os.DirFS(directory)); err != nil {
			return pricingCatalog{}, fmt.Errorf("pricing directory %q: %w", directory, err)
		}
	}

	for provider, prices := range catalog.providers {
		for _, host := range prices.Hosts {
			host = strings.ToLower(host)
			if host == "" || strings.ContainsAny(host, " /:*@?#\\") || catalog.hosts[host] != "" {
				return pricingCatalog{}, fmt.Errorf("pricing: invalid or duplicate provider host %q", host)
			}

			catalog.hosts[host] = provider
		}
	}

	return catalog, nil
}

func (catalog pricingCatalog) read(source fs.FS) error {
	entries, err := fs.ReadDir(source, ".")
	if err != nil {
		return err
	}

	for _, entry := range entries {
		name := entry.Name()
		if entry.IsDir() || !strings.HasSuffix(name, ".json") {
			continue
		}

		data, err := fs.ReadFile(source, name)
		if err != nil {
			return err
		}

		var prices providerPricing
		if err := codec.Decode(data, &prices); err != nil {
			return fmt.Errorf("%s: %w", name, err)
		}

		if !routeName.MatchString(prices.Provider) || name != prices.Provider+".json" {
			return fmt.Errorf("%s: expected a provider matching the file name", name)
		}

		if prices.Currency == "" || len(prices.PerMillion) == 0 {
			return fmt.Errorf("%s: currency and per_million rates are required", name)
		}

		policy := CostPolicy{Currency: prices.Currency, PerMillion: prices.PerMillion, LongContext: prices.LongContext}
		if err := accounting.CostPolicy(policy).ValidateCards(nil); err != nil {
			return fmt.Errorf("%s: %w", name, err)
		}

		catalog.providers[prices.Provider] = prices
	}

	return nil
}

func (catalog pricingCatalog) lookup(provider, endpoint string) (providerPricing, bool) {
	if provider == "" {
		address, err := url.Parse(endpoint)
		if err != nil {
			return providerPricing{}, false
		}

		provider = catalog.hosts[strings.ToLower(address.Hostname())]
	}

	prices, found := catalog.providers[provider]
	return prices, found
}

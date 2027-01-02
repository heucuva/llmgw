package gateway

import (
	"context"
	"encoding/json"
	jsonv2 "encoding/json/v2"
	"errors"
	"fmt"
	"io"
	"os"
	"slices"
	"strings"
	"unicode"

	"github.com/gofrs/flock"
	"github.com/heucuva/llmgw/internal/profile"
)

func ProviderInventory() map[string][]string {
	return map[string][]string{
		"native": strings.Fields("anthropic google amazon-bedrock amazon-bedrock-mantle microsoft-foundry ollama"),
		"preset": strings.Fields("llama-cpp lmstudio nvidia openrouter sglang together vllm xai cerebras deepseek fireworks groq mistral sambanova"),
		"pinned-contract": strings.Fields("bifrost clawrouter copilot-proxy huggingface litellm llmman minimax omlx openai opencode-go requesty " +
			"abliteration arcee baseten byteplus celeris chutes cloudflare-ai-gateway cohere deepinfra fastino featherless gmi kilocode kimi levanto liquid-ai longcat meta moonshot nace novita opencode particle perplexity qianfan qwen radius stencil stepfun subq synthetic tencent typesafe venice vercel-ai-gateway volcengine xiaomi zai"),
		"pinned-embeddings":  {"voyage"},
		"typed-decision":     {"rerank"},
		"unsupported-native": strings.Fields("apple-fm github-copilot anthropic-vertex onnx"),
	}
}

func (config Config) validateProviderContracts() error {
	if len(config.ProviderContracts) == 0 {
		return nil
	}

	inventory := ProviderInventory()
	for name, service := range config.ProviderContracts {
		m := config.Model(name)
		if m == nil || m.Protocol != "" || m.NPU != nil || m.Remote && (!strings.HasPrefix(m.BaseURL, "https://") || m.Account == "" && m.KeyEnv == "") ||
			!slices.Contains(inventory["pinned-contract"], service) && !(service == "voyage" && slices.Equal(m.APIs, []string{EmbeddingsAPI})) {
			return fmt.Errorf("provider_contracts.%s requires a supported compatible registration, HTTPS and explicit credentials for remote services", name)
		}
	}

	return nil
}

func (worker Endpoint) checkContract(data []byte) error {
	var fields map[string]json.RawMessage
	var model string
	if jsonv2.Unmarshal(data, &fields) != nil || json.Unmarshal(fields["model"], &model) != nil || model != worker.Model {
		return errors.New("compatible contract requires the pinned model")
	}

	for name := range fields {
		switch strings.ToLower(name) {
		case "models", "provider", "providers", "route", "routing", "fallbacks", "transforms", "plugins",
			"api_base", "base_url", "api_key", "extra_headers", "extra_body", "deployment_id":
			return errors.New("compatible contract does not accept provider or routing overrides")
		}
	}

	return nil
}

type ProviderCatalog struct {
	Registration string          `json:"registration"`
	Binding      string          `json:"binding"`
	Models       []ProviderModel `json:"models"`
}

type CatalogReview struct {
	Previous  *ProviderCatalog `json:"previous,omitempty"`
	Candidate ProviderCatalog  `json:"candidate"`
	Revision  string           `json:"revision"`
	Applied   bool             `json:"applied"`
}

func (config Config) catalogBinding(name string) string {
	m := config.Model(name)
	if m == nil {
		return ""
	}

	return workDigest([]any{config.plannerBinding(*m), config.ProviderContracts[name]})
}

func (config Config) catalogPath(path, name string) string {
	return path + ".catalog-" + workDigest(name)[:16] + ".json"
}

func (config Config) validateCatalog(catalog ProviderCatalog, name string) error {
	if catalog.Registration != name || catalog.Binding == "" || catalog.Binding != config.catalogBinding(name) || len(catalog.Models) == 0 ||
		len(planJSON(catalog)) > int(config.Runtime.WithDefaults().ReplyBytes) {
		return errors.New("empty, oversized or mismatched model catalog")
	}

	seen := make(map[string]bool)
	m := config.Model(name)
	for _, item := range catalog.Models {
		if item.ID == "" || strings.TrimSpace(item.ID) != item.ID || strings.IndexFunc(item.ID+item.Name, unicode.IsControl) >= 0 ||
			item.Account != m.Account || item.Protocol != m.Protocol || item.MaxInput < 0 || item.MaxOutput < 0 || seen[item.ID] {
			return errors.New("invalid provider model metadata")
		}

		seen[item.ID] = true
	}

	return nil
}

func (config Config) CachedCatalog(path, name string) (*ProviderCatalog, error) {
	file := config.catalogPath(path, name)
	if err := config.CheckArchivePath(file); err != nil {
		return nil, err
	}

	info, err := os.Lstat(file)
	if err != nil {
		return nil, err
	}

	if !info.Mode().IsRegular() {
		return nil, errors.New("catalog requires a regular file")
	}

	f, err := os.Open(file)
	if err != nil {
		return nil, err
	}

	defer f.Close()
	limit := int64(config.Runtime.WithDefaults().ReplyBytes)
	data, err := io.ReadAll(io.LimitReader(f, limit+1))
	var catalog ProviderCatalog
	if err != nil || int64(len(data)) > limit || jsonv2.Unmarshal(data, &catalog, jsonv2.RejectUnknownMembers(true)) != nil {
		return nil, errors.New("invalid cached provider catalog")
	}

	return &catalog, config.validateCatalog(catalog, name)
}

func (config Config) RefreshCatalog(ctx context.Context, path, name, revision string) (CatalogReview, error) {
	var review CatalogReview
	models, err := config.DiscoverModels(ctx, name)
	if err != nil {
		return review, err
	}

	slices.SortFunc(models, func(a, b ProviderModel) int { return strings.Compare(a.ID, b.ID) })
	review.Candidate = ProviderCatalog{Registration: name, Binding: config.catalogBinding(name), Models: models}
	if err := config.validateCatalog(review.Candidate, name); err != nil {
		return review, err
	}

	file := config.catalogPath(path, name)
	if revision != "" {
		if err := config.CheckArchivePath(file + ".lock"); err != nil {
			return review, err
		}

		lock := flock.New(file + ".lock")
		defer lock.Close()
		if ok, err := lock.TryLock(); err != nil || !ok {
			return review, errors.New("catalog is busy or unavailable")
		}
	}

	review.Previous, err = config.CachedCatalog(path, name)
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return review, err
	}

	review.Revision = workDigest([]any{config.Fingerprint(), review.Previous, review.Candidate})
	if revision == "" {
		return review, nil
	}

	current, err := Load(path)
	if err != nil || current.Fingerprint() != config.Fingerprint() || revision != review.Revision {
		return review, errors.New("profile or catalog changed; preview the refresh again")
	}

	doc := profile.Document{Settings: review.Candidate}
	data, err := json.MarshalIndent(review.Candidate, "", "  ")
	if err != nil || len(data)+1 > int(config.Runtime.WithDefaults().ReplyBytes) {
		return review, errors.New("catalog exceeds local reply budget")
	}

	doc.Indent = 2
	if err := doc.Write(file, review.Previous == nil); err != nil {
		return review, err
	}

	review.Applied = true
	return review, nil
}

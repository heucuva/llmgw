package setup

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"net"
	"net/url"
	"regexp"
	"slices"
	"strings"

	"github.com/heucuva/llmgw/internal/codec"
	"github.com/heucuva/llmgw/internal/gateway"
	"github.com/heucuva/llmgw/internal/units"
)

var envName = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]*$`)

func remote(target gateway.Target) bool {
	base, err := url.Parse(target.BaseURL)
	if err != nil {
		return true
	}

	model := strings.ToLower(target.Model)
	return !net.ParseIP(base.Hostname()).IsLoopback() && !strings.EqualFold(base.Hostname(), "localhost") ||
		strings.HasSuffix(model, ":cloud") || strings.HasSuffix(model, "-cloud")
}

func (s *session) models() error {
	var names []string
	for _, model := range s.Config.Models {
		names = append(names, model.Name+" ("+model.Model+")")
	}

	source, err := s.ask("source", "Choose a model provider", "keep",
		choice("keep", "Keep current models", "Use the configured models: "+strings.Join(names, ", ")),
		choice("import", "Import a model file", "Load an llmgw catalog or an OpenClaw models.json file."),
		choice("ollama", "Ollama", "Run a model locally with an Ollama server."),
		choice("openai", "OpenAI", "Use OpenAI with an API key from an environment variable."),
		choice("custom", "Custom provider", "Connect to another OpenAI-compatible server."))
	if err != nil {
		return err
	}

	switch source {
	case "keep":
	case "import":
		data, err := s.ask("file", "Choose a trusted JSON or YAML model file (use environment references, not secrets)", "")
		if err != nil {
			return err
		}

		if err := s.importModels([]byte(data)); err != nil {
			return err
		}
	default:
		if err := s.provider(source); err != nil {
			return err
		}
	}

	if s.mode == "full" {
		group := s.Config.Pool("classification")
		if len(group.Members) == 1 {
			if model := s.Config.Model(group.Members[0].Model); model != nil && model.NPU == nil {
				model.BaseURL, err = s.ask("classifier-url", "Local classifier URL (Chat with JSON schema)", model.BaseURL)
				if err != nil {
					return err
				}

				model.Model, err = s.ask("classifier", "Local classifier model", model.Model)
				if err != nil {
					return err
				}
			}
		}
	}

	routing := Prompt{ID: "remote", Title: "Allow remote routing?"}
	for _, model := range s.Config.Models {
		if model.Remote && !model.Disabled {
			routing.Destinations = append(routing.Destinations, Destination{Name: model.Name, Endpoint: model.BaseURL})
		}
	}

	if len(routing.Destinations) > 0 || s.mode == "full" {
		s.Config.AllowRemote, err = s.askYes(routing, s.Config.AllowRemote,
			"Allow prompts to leave this machine.",
			"Send prompts only to local models.")
	}

	if s.mode == "quick" && s.action == "new" {
		workers := s.candidates()
		if len(workers) != 0 && !slices.ContainsFunc(workers, func(model gateway.Model) bool {
			return slices.Contains(model.APIs, gateway.ChatAPI)
		}) {
			s.Config.Runtime.CLIResponses = new(true)
			s.notes = append(s.notes, "These workers require the Responses API. CLI Responses enabled; browser chat requires Chat Completions.")
		}
	}

	return err
}

func (s *session) provider(source string) error {
	model := gateway.Model{Name: gateway.DefaultName, Capacity: 1, APIs: []string{gateway.ChatAPI}}
	switch source {
	case "openai":
		model.Name, model.Model, model.BaseURL, model.KeyEnv = "openai", "gpt-4.1-mini", "https://api.openai.com/v1", "OPENAI_API_KEY"
	case "ollama":
		model.BaseURL, model.Model = gateway.OllamaURL, "qwen2.5:3b"
	case "custom":
		model.Name = "custom"
	}

	name, err := s.ask("name", "Registration name (same name replaces a model)", model.Name)
	if err != nil {
		return err
	}

	model.Name = name
	if current := s.Config.Model(name); current != nil && s.action == "edit" {
		model = *current
	}

	model.BaseURL, err = s.ask("url", "Provider base URL including /v1", model.BaseURL)
	if err != nil {
		return err
	}

	model.Model, err = s.ask("model", "Provider model ID", model.Model)
	if err != nil {
		return err
	}

	model.KeyEnv, err = s.ask("key", "API key environment variable name only (- for none)", model.KeyEnv)
	if err != nil {
		return err
	}

	if model.KeyEnv == "-" {
		model.KeyEnv = ""
	}

	if model.KeyEnv != "" && !envName.MatchString(model.KeyEnv) {
		return errors.New("expected a variable name, not an API key")
	}

	model.Remote = remote(model.Target)
	if source != "custom" && s.action == "new" {
		model.APIs = []string{gateway.ChatAPI, gateway.ResponsesAPI}
	}

	if s.mode == "full" {
		apis, err := s.ask("apis", "Supported APIs (comma-separated chat/completions, responses)", strings.Join(model.APIs, ","))
		if err != nil {
			return err
		}

		model.APIs = strings.Split(apis, ",")
		for index := range model.APIs {
			model.APIs[index] = strings.TrimSpace(model.APIs[index])
		}

		model.Vision, err = s.yes("vision", "Does this model support image input?", model.Vision,
			"Allow requests with images to use this model.",
			"Exclude this model from requests that include images.")
		if err != nil {
			return err
		}

		if err := s.settings("limits", "Model options: general and task capability ratings, capacity, reasoning and token limits", &model); err != nil {
			return err
		}
	}

	return s.register([]gateway.Model{model})
}

func (s *session) register(models []gateway.Model) error {
	if len(models) == 0 {
		return errors.New("no compatible models found")
	}

	if s.action == "new" {
		s.Config.RemoveModel(gateway.DefaultName)
	}

	seen := make(map[string]bool)
	for _, model := range models {
		if seen[model.Name] {
			return fmt.Errorf("duplicate model %q in catalog", model.Name)
		}

		seen[model.Name] = true
		if current := s.Config.Model(model.Name); current != nil {
			*current = model
		} else {
			s.Config.Models = append(s.Config.Models, model)
		}
	}

	return nil
}

func (s *session) importModels(data []byte) error {
	data = bytes.TrimSpace(bytes.TrimPrefix(data, []byte("\xef\xbb\xbf")))
	if !json.Valid(data) {
		converted, err := codec.YAMLToJSON(data)
		if err != nil {
			return fmt.Errorf("read model catalog: %w", err)
		}

		data = converted
	}

	if bytes.HasPrefix(data, []byte("[")) {
		data = append(append([]byte(`{"models":`), data...), '}')
	}

	var catalog struct {
		Providers map[string]provider `json:"providers"`
	}
	if err := json.Unmarshal(data, &catalog); err != nil {
		return errors.New("expected a model catalog or profile")
	}

	if catalog.Providers != nil {
		return s.openClaw(catalog.Providers)
	}

	imported, err := gateway.DecodeForSetup("models.json", data)
	if err != nil {
		return err
	}

	// Expand imported templates, never replace the destination's templates,
	// administration settings, routing or vault configuration.
	imported = imported.WithPools()
	if s.action == "new" {
		if classifier := imported.Pool("classification"); len(classifier.Members) > 0 {
			s.Config.RemoveModel("classifier")
			s.Config.Pool("classification").Members = classifier.Members
		}
	}

	resolved, err := json.Marshal(imported.Models)
	if err != nil {
		return err
	}

	var models []gateway.Model
	if err := json.Unmarshal(resolved, &models); err != nil {
		return err
	}

	for _, model := range models {
		if model.KeyEnv != "" && !envName.MatchString(model.KeyEnv) {
			return fmt.Errorf("model %q: key_env must name an environment variable", model.Name)
		}

		if price, ok := imported.Costs.PerMillion[model.Name]; ok {
			s.price(model.Name, price)
		} else if price, ok := imported.Costs.PerMillion[model.Model]; ok {
			s.price(model.Name, price)
		}
	}

	return s.register(models)
}

type provider struct {
	BaseURL string          `json:"baseUrl"`
	API     string          `json:"api"`
	APIKey  json.RawMessage `json:"apiKey"`
	Models  []struct {
		ID            string              `json:"id"`
		API           string              `json:"api"`
		Input         []string            `json:"input"`
		ContextWindow units.Count         `json:"contextWindow"`
		MaxTokens     units.Count         `json:"maxTokens"`
		Cost          *gateway.TokenRates `json:"cost"`
	} `json:"models"`
}

func (s *session) price(name string, rates gateway.TokenRates) {
	if s.Config.Costs.PerMillion == nil {
		s.Config.Costs.PerMillion = make(map[string]gateway.TokenRates)
	}

	s.Config.Costs.PerMillion[name] = rates
}

func (s *session) openClaw(providers map[string]provider) error {
	var models []gateway.Model
	for _, name := range slices.Sorted(maps.Keys(providers)) {
		source := providers[name]
		var key string
		if len(source.APIKey) > 0 {
			var ref struct{ Source, ID string }
			var value string
			switch {
			case json.Unmarshal(source.APIKey, &ref) == nil && ref.Source == "env":
				key = ref.ID
			case json.Unmarshal(source.APIKey, &value) == nil && strings.HasPrefix(value, "${") && strings.HasSuffix(value, "}"):
				key = value[2 : len(value)-1]
			case strings.HasSuffix(value, "_API_KEY"):
				key = value
			}

			if !envName.MatchString(key) {
				answer, err := s.ask("provider-key-"+name, name+": ignoring stored credentials. Enter the API key variable name or leave blank for none", "")
				if err != nil {
					return err
				}

				if answer != "" && !envName.MatchString(answer) {
					return errors.New("expected an environment variable name")
				}

				key = answer
			}
		}

		for _, item := range source.Models {
			api := item.API
			if api == "" {
				api = source.API
			}

			base := source.BaseURL
			switch api {
			case "openai-completions", "":
				api = gateway.ChatAPI
			case "openai-responses":
				api = gateway.ResponsesAPI
			case "ollama":
				api = gateway.ChatAPI
				base = strings.TrimSuffix(strings.TrimSuffix(base, "/"), "/v1") + "/v1"
			default:
				s.notes = append(s.notes, fmt.Sprintf("Skipped %s/%s (unsupported API %s)", name, item.ID, api))
				continue
			}

			model := gateway.Model{
				Name: name + "/" + item.ID, Capacity: 1, APIs: []string{api},
				Target: gateway.Target{BaseURL: base, Model: item.ID, KeyEnv: key},
				Vision: slices.Contains(item.Input, "image"),
			}
			model.Remote = remote(model.Target)
			if item.MaxTokens > 0 && item.ContextWindow > item.MaxTokens {
				model.ContextTokens, model.MaxOutputTokens = item.ContextWindow, item.MaxTokens
			}

			if item.Cost != nil {
				s.price(model.Name, *item.Cost)
			}

			models = append(models, model)
		}
	}

	return s.register(models)
}

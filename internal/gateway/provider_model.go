package gateway

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"regexp"
	"slices"
	"strings"
	"time"
)

type ProviderModel struct {
	ID        string `json:"id"`
	Name      string `json:"display_name,omitempty"`
	Account   string `json:"account,omitempty"`
	Protocol  string `json:"protocol,omitempty"`
	MaxInput  int    `json:"max_input_tokens,omitempty"`
	MaxOutput int    `json:"max_tokens,omitempty"`
}

var geminiModelID = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9_.-]*$`)

func geminiBase(base string) string {
	return strings.TrimSuffix(strings.TrimRight(base, "/"), "/v1beta") + "/v1beta"
}

type providerPage struct {
	Data []ProviderModel `json:"data"`
	More bool            `json:"has_more"`
	Last string          `json:"last_id"`
}

func (page *providerPage) decode(protocol string, data []byte) bool {
	if protocol != GeminiGenerateContent {
		return json.Unmarshal(data, page) == nil && page.Data != nil
	}

	var catalog struct {
		Models []struct {
			Name    string   `json:"name"`
			Display string   `json:"displayName"`
			Input   int      `json:"inputTokenLimit"`
			Output  int      `json:"outputTokenLimit"`
			Methods []string `json:"supportedGenerationMethods"`
		} `json:"models"`
		Next string `json:"nextPageToken"`
	}
	if json.Unmarshal(data, &catalog) != nil || catalog.Models == nil || len(catalog.Models) == 0 && catalog.Next != "" {
		return false
	}

	for _, model := range catalog.Models {
		id, ok := strings.CutPrefix(model.Name, "models/")
		if !ok || !geminiModelID.MatchString(id) {
			return false
		}

		if slices.Contains(model.Methods, "generateContent") {
			page.Data = append(page.Data, ProviderModel{ID: id, Name: model.Display, MaxInput: model.Input, MaxOutput: model.Output})
		}
	}

	page.More, page.Last = catalog.Next != "", catalog.Next
	return true
}

func (config Config) CheckDiscovery(name string) error {
	if config.Sessions != nil && config.Sessions.Control != nil && config.Sessions.Control.NodeModels[name].Device != "" {
		return errors.New("paired services do not have an HTTP catalog")
	}
	if config.ownsServer(name) {
		return errors.New("dedicated local models use the registered model only")
	}

	model := config.Model(name)
	if model == nil || model.Disabled || model.NPU != nil {
		return errors.New("discovery requires an enabled HTTP model registration")
	}

	if model.HostedDeployment() || model.Protocol == OllamaChat {
		return errors.New("this provider requires an explicit inference target and does not support discovery")
	}

	if model.Remote && !config.AllowRemote {
		return errors.New("remote discovery requires allow_remote")
	}

	return nil
}

func (config Config) DiscoverModels(ctx context.Context, name string) ([]ProviderModel, error) {
	if err := config.CheckDiscovery(name); err != nil {
		return nil, err
	}

	model := config.Model(name)
	if err := config.Validate(); err != nil {
		return nil, err
	}

	worker := Endpoint{Target: model.Target, Remote: model.Remote, accounts: config.providerPolicy()}
	key, err := worker.providerKey(ctx)
	if err != nil {
		return nil, err
	}

	settings := config.Runtime.WithDefaults()
	ctx, cancel := context.WithTimeout(ctx, time.Duration(settings.RequestTimeout))
	defer cancel()
	base := strings.TrimRight(model.BaseURL, "/")
	var cursor string
	switch model.Protocol {
	case AnthropicMessages:
		base = strings.TrimSuffix(base, "/v1") + "/v1"
		cursor = "after_id"
	case GeminiGenerateContent:
		base, cursor = geminiBase(base), "pageToken"
	}

	request, err := http.NewRequestWithContext(ctx, http.MethodGet, base+"/models", nil)
	if err != nil {
		return nil, err
	}

	model.providerHeaders(request.Header, key)
	var models []ProviderModel
	ids := make(map[string]bool)
	cursors := make(map[string]bool)
	remaining := int64(settings.ReplyBytes)
	for {
		response, err := client.Do(request)
		if err != nil {
			return nil, fmt.Errorf("provider discovery: %w", err)
		}

		if response.StatusCode != http.StatusOK {
			response.Body.Close()
			return nil, fmt.Errorf("provider discovery returned HTTP %d", response.StatusCode)
		}

		data, err := io.ReadAll(io.LimitReader(response.Body, remaining+1))
		response.Body.Close()
		remaining -= int64(len(data))
		var page providerPage
		if err != nil || remaining < 0 || !page.decode(model.Protocol, data) {
			return nil, errors.New("invalid or oversized provider catalog")
		}

		for _, item := range page.Data {
			if strings.TrimSpace(item.ID) == "" || ids[item.ID] || item.MaxInput < 0 || item.MaxOutput < 0 {
				return nil, errors.New("invalid or duplicate provider model")
			}

			ids[item.ID] = true
			item.Account, item.Protocol = model.Account, model.Protocol
			models = append(models, item)
		}

		if !page.More {
			return models, nil
		}

		if cursor == "" || page.Last == "" || cursors[page.Last] || model.Protocol == AnthropicMessages && len(page.Data) == 0 {
			return nil, errors.New("invalid provider catalog cursor")
		}

		cursors[page.Last] = true
		request.URL.RawQuery = url.Values{cursor: {page.Last}}.Encode()
	}
}

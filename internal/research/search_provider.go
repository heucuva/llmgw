package research

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"strconv"
)

type SearchProvider struct {
	Kind       string   `json:"kind"`
	Endpoint   string   `json:"endpoint"`
	KeyEnv     string   `json:"key_env,omitempty"`
	Model      string   `json:"model,omitempty"`
	USDPerCall *float64 `json:"usd_per_call,omitempty"`
}

func (p SearchProvider) Native() bool {
	return p.Kind == "openai" || p.Kind == "anthropic"
}

func (p SearchProvider) Request(ctx context.Context, query string, limit int, key string) (*http.Request, error) {
	var payload map[string]any
	switch p.Kind {
	case "tavily":
		payload = map[string]any{"query": query, "max_results": limit, "include_answer": false}
	case "exa":
		payload = map[string]any{"query": query, "numResults": limit, "contents": map[string]any{"highlights": true}}
	case "firecrawl":
		payload = map[string]any{"query": query, "limit": limit}
	case "parallel":
		payload = map[string]any{"objective": query, "max_results": limit}
	case "openai":
		payload = map[string]any{"model": p.Model, "input": query, "store": false, "tools": []any{map[string]string{"type": "web_search"}},
			"tool_choice": "required", "max_tool_calls": 1, "max_output_tokens": 2048, "include": []string{"web_search_call.action.sources"}}
	case "anthropic":
		payload = map[string]any{"model": p.Model, "max_tokens": 2048, "messages": []any{map[string]string{"role": "user", "content": query}},
			"tools": []any{map[string]any{"type": "web_search_20250305", "name": "web_search", "max_uses": 1}}}
	}

	method := http.MethodGet
	var data []byte
	if payload != nil {
		method = http.MethodPost
		data, _ = json.Marshal(payload)
	}

	req, err := http.NewRequestWithContext(ctx, method, p.Endpoint, bytes.NewReader(data))
	if err != nil {
		return nil, ErrPage
	}

	req.Header.Set("Accept", "application/json")
	if payload == nil {
		params := req.URL.Query()
		params.Set("q", query)
		if p.Kind == "brave" {
			params.Set("count", strconv.Itoa(limit))
			params.Set("text_decorations", "false")
		} else {
			params.Set("format", "json")
		}
		req.URL.RawQuery = params.Encode()
	} else {
		req.Header.Set("Content-Type", "application/json")
	}

	switch p.Kind {
	case "brave":
		req.Header.Set("X-Subscription-Token", key)
	case "anthropic":
		req.Header.Set("Anthropic-Version", "2023-06-01")
		req.Header.Set("X-Api-Key", key)
	case "parallel", "exa":
		req.Header.Set("X-Api-Key", key)
	default:
		if key != "" {
			req.Header.Set("Authorization", "Bearer "+key)
		}
	}

	return req, nil
}

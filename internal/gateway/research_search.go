package gateway

import (
	"bytes"
	"cmp"
	"context"
	"encoding/json"
	"mime"
	"net"
	"net/http"
	"os"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"
)

type researchUsage struct {
	Provider string   `json:"provider"`
	Calls    int      `json:"calls"`
	USD      *float64 `json:"estimated_usd,omitempty"`
	Input    *int64   `json:"input_tokens,omitempty"`
	Output   *int64   `json:"output_tokens,omitempty"`
}

type searchResponse struct {
	Results []researchPage `json:"results"`
	Usage   researchUsage  `json:"usage"`
	Limited bool           `json:"limited,omitempty"`
}

func (p SearchProvider) request(ctx context.Context, query string, limit int) (*http.Request, error) {
	key := os.Getenv(p.KeyEnv)
	if p.KeyEnv != "" && key == "" {
		return nil, errWorkDenied
	}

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
		method, data = http.MethodPost, planJSON(payload)
	}

	req, err := http.NewRequestWithContext(ctx, method, p.Endpoint, bytes.NewReader(data))
	if err != nil {
		return nil, errResearchPage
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

type searchHit struct {
	URL, Title, Description, Content, Text, Age, PublishedDate string
	Published                                                  string `json:"published_date"`
	Highlights, Excerpts                                       []string
}

func searchHits(kind string, data []byte, usage *researchUsage) ([]searchHit, error) {
	var wire struct {
		Results []searchHit
		Web     struct{ Results []searchHit }
		Data    struct{ Web []searchHit }
		Success *bool
		Error   json.RawMessage
		Status  string
		Usage   struct {
			Input  *int64 `json:"input_tokens"`
			Output *int64 `json:"output_tokens"`
		}
		Output []struct {
			Type    string
			Action  struct{ Sources []searchHit }
			Content []struct {
				Annotations []struct{ Type, URL, Title string }
			}
		}
		Content []struct {
			Type      string
			Content   json.RawMessage
			Citations []struct {
				URL, Title string
				Quote      string `json:"cited_text"`
			}
		}
	}
	if json.Unmarshal(data, &wire) != nil || len(wire.Error) > 0 && string(wire.Error) != "null" || wire.Success != nil && !*wire.Success {
		return nil, errResearchPage
	}

	usage.Input, usage.Output = wire.Usage.Input, wire.Usage.Output
	var hits []searchHit
	switch kind {
	case "brave":
		hits = wire.Web.Results
	case "firecrawl":
		hits = wire.Data.Web
	case "openai":
		if wire.Status != "completed" {
			return nil, errResearchPage
		}

		var sources []searchHit
		for _, item := range wire.Output {
			if item.Type == "web_search_call" {
				sources = append(sources, item.Action.Sources...)
			}
			for _, part := range item.Content {
				for _, citation := range part.Annotations {
					if citation.Type == "url_citation" {
						hits = append(hits, searchHit{URL: citation.URL, Title: citation.Title})
					}
				}
			}
		}
		hits = append(hits, sources...)
	case "anthropic":
		var sources []searchHit
		for _, item := range wire.Content {
			if item.Type == "web_search_tool_result" {
				var results []struct{ URL, Title string }
				if json.Unmarshal(item.Content, &results) != nil {
					return nil, errResearchPage
				}

				for _, result := range results {
					sources = append(sources, searchHit{URL: result.URL, Title: result.Title})
				}
			}
			for _, citation := range item.Citations {
				hits = append(hits, searchHit{URL: citation.URL, Title: citation.Title, Text: citation.Quote})
			}
		}
		hits = append(hits, sources...)
	default:
		hits = wire.Results
	}

	if hits == nil {
		return nil, errResearchPage
	}

	return hits, nil
}

func (f *researchFetcher) search(ctx context.Context, name, query string) (searchResponse, error) {
	web := f.policy.Web
	provider := web.Providers[name]
	result := searchResponse{Usage: researchUsage{Provider: name}, Results: []researchPage{}}
	req, err := provider.request(ctx, query, web.MaxResults)
	if err != nil {
		return result, err
	}

	result.Usage.Calls = 1
	var response *http.Response
	if net.ParseIP(req.URL.Hostname()).IsLoopback() {
		local := f.transport.Clone()
		local.DialContext = new(net.Dialer).DialContext
		response, err = local.RoundTrip(req)
	} else {
		response, err = f.publicRequest(ctx, req)
	}
	if err != nil {
		return result, errResearchPage
	}

	data, err := f.readBody(response)
	content, params, parseErr := mime.ParseMediaType(response.Header.Get("Content-Type"))
	if err != nil || parseErr != nil || content != "application/json" || !utf8.Valid(data) ||
		params["charset"] != "" && !strings.EqualFold(params["charset"], "utf-8") {
		return result, errResearchPage
	}

	hits, err := searchHits(provider.Kind, data, &result.Usage)
	if err != nil {
		return result, err
	}

	result.Usage.USD = provider.USDPerCall
	seen := map[string]bool{}
	now := time.Now().UTC()
	for _, hit := range hits {
		hit.URL, _, _ = strings.Cut(hit.URL, "#")
		if seen[hit.URL] {
			continue
		}
		if len(result.Results) == web.MaxResults || !(ResearchGrant{Public: true}).allows(hit.URL) {
			result.Limited = true
			continue
		}

		seen[hit.URL] = true
		text := cmp.Or(hit.Description, hit.Content, hit.Text, strings.Join(hit.Excerpts, " "), strings.Join(hit.Highlights, " "))
		page := researchPage{Name: name, URL: hit.URL, Title: researchClip(hit.Title, 256), Published: researchClip(cmp.Or(hit.PublishedDate, hit.Published, hit.Age), 64),
			RetrievedAt: now, ContentType: "search-result", Text: researchClip(text, int(f.policy.TextBytes)), Truncated: len(text) > int(f.policy.TextBytes)}
		result.Results = append(result.Results, page)
	}

	return result, nil
}

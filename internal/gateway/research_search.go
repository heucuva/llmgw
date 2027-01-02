package gateway

import (
	"cmp"
	"context"
	"mime"
	"net"
	"net/http"
	"os"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/heucuva/llmgw/internal/research"
)

type (
	researchUsage = research.Usage
)

type searchResponse struct {
	Results []researchPage `json:"results"`
	Usage   researchUsage  `json:"usage"`
	Limited bool           `json:"limited,omitempty"`
}

func (f *researchFetcher) search(ctx context.Context, name, query string) (searchResponse, error) {
	web := f.policy.Web
	provider := web.Providers[name]
	result := searchResponse{Usage: researchUsage{Provider: name}, Results: []researchPage{}}
	key := os.Getenv(provider.KeyEnv)
	if provider.KeyEnv != "" && key == "" {
		return result, errWorkDenied
	}

	req, err := provider.Request(ctx, query, web.MaxResults, key)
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

	hits, err := research.DecodeHits(provider.Kind, data, &result.Usage)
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
		if len(result.Results) == web.MaxResults || !(ResearchGrant{Public: true}).Allows(hit.URL) {
			result.Limited = true
			continue
		}

		seen[hit.URL] = true
		text := cmp.Or(hit.Description, hit.Content, hit.Text, strings.Join(hit.Excerpts, " "), strings.Join(hit.Highlights, " "))
		page := researchPage{Name: name, URL: hit.URL, Title: research.Clip(hit.Title, 256), Published: research.Clip(cmp.Or(hit.PublishedDate, hit.Published, hit.Age), 64),
			RetrievedAt: now, ContentType: "search-result", Text: research.Clip(text, int(f.policy.TextBytes)), Truncated: len(text) > int(f.policy.TextBytes)}
		result.Results = append(result.Results, page)
	}

	return result, nil
}

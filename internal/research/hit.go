package research

import (
	"encoding/json"
)

type Hit struct {
	URL, Title, Description, Content, Text, Age, PublishedDate string
	Published                                                  string `json:"published_date"`
	Highlights, Excerpts                                       []string
}

func DecodeHits(kind string, data []byte, usage *Usage) ([]Hit, error) {
	var wire struct {
		Results []Hit
		Web     struct{ Results []Hit }
		Data    struct{ Web []Hit }
		Success *bool
		Error   json.RawMessage
		Status  string
		Usage   struct {
			Input  *int64 `json:"input_tokens"`
			Output *int64 `json:"output_tokens"`
		}
		Output []struct {
			Type    string
			Action  struct{ Sources []Hit }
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
		return nil, ErrPage
	}

	usage.Input, usage.Output = wire.Usage.Input, wire.Usage.Output
	var hits []Hit
	switch kind {
	case "brave":
		hits = wire.Web.Results
	case "firecrawl":
		hits = wire.Data.Web
	case "openai":
		if wire.Status != "completed" {
			return nil, ErrPage
		}

		var sources []Hit
		for _, item := range wire.Output {
			if item.Type == "web_search_call" {
				sources = append(sources, item.Action.Sources...)
			}
			for _, part := range item.Content {
				for _, citation := range part.Annotations {
					if citation.Type == "url_citation" {
						hits = append(hits, Hit{URL: citation.URL, Title: citation.Title})
					}
				}
			}
		}
		hits = append(hits, sources...)
	case "anthropic":
		var sources []Hit
		for _, item := range wire.Content {
			if item.Type == "web_search_tool_result" {
				var results []struct{ URL, Title string }
				if json.Unmarshal(item.Content, &results) != nil {
					return nil, ErrPage
				}

				for _, result := range results {
					sources = append(sources, Hit{URL: result.URL, Title: result.Title})
				}
			}
			for _, citation := range item.Citations {
				hits = append(hits, Hit{URL: citation.URL, Title: citation.Title, Text: citation.Quote})
			}
		}
		hits = append(hits, sources...)
	default:
		hits = wire.Results
	}

	if hits == nil {
		return nil, ErrPage
	}

	return hits, nil
}

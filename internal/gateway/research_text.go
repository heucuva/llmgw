package gateway

import (
	"bytes"
	"mime"
	"strings"
	"unicode/utf8"

	"golang.org/x/net/html"
)

func extractResearchPage(contentType string, data []byte, limit int) (*researchPage, error) {
	kind, params, err := mime.ParseMediaType(contentType)
	if err != nil || !utf8.Valid(data) || bytes.IndexByte(data, 0) >= 0 {
		return nil, errResearchPage
	}

	if charset, present := params["charset"]; present && !strings.EqualFold(charset, "utf-8") {
		return nil, errResearchPage
	}

	var text string
	switch kind {
	case "text/plain":
		text = strings.TrimSpace(string(data))
	case "text/html":
		root, err := html.Parse(bytes.NewReader(data))
		if err != nil {
			return nil, errResearchPage
		}

		var out strings.Builder
		appendResearchText(&out, root)
		text = out.String()
	default:
		return nil, errResearchPage
	}

	if text == "" {
		return nil, errResearchPage
	}

	truncated := len(text) > limit
	if truncated {
		for limit > 0 && !utf8.RuneStart(text[limit]) {
			limit--
		}

		text = text[:limit]
	}

	return &researchPage{ContentType: kind, Text: text, Truncated: truncated}, nil
}

func appendResearchText(out *strings.Builder, node *html.Node) {
	switch node.Type {
	case html.ElementNode:
		switch node.Data {
		case "head", "script", "style", "noscript", "template", "iframe", "object", "svg", "canvas", "audio", "video":
			return
		}

		for _, attr := range node.Attr {
			if attr.Key == "hidden" || attr.Key == "aria-hidden" && strings.EqualFold(attr.Val, "true") {
				return
			}
		}
	case html.TextNode:
		for word := range strings.FieldsSeq(node.Data) {
			if out.Len() > 0 {
				out.WriteByte(' ')
			}

			out.WriteString(word)
		}
	}

	for child := node.FirstChild; child != nil; child = child.NextSibling {
		appendResearchText(out, child)
	}
}

package gateway

import (
	"bytes"
	"mime"
	"net/url"
	"strings"
	"unicode/utf8"

	"golang.org/x/net/html"
)

func extractResearchPage(contentType string, data []byte, limit int) (*researchPage, error) {
	var page researchPage
	if err := page.extract(contentType, data, limit); err != nil {
		return nil, err
	}

	return &page, nil
}

func (page *researchPage) extract(contentType string, data []byte, limit int) error {
	kind, params, err := mime.ParseMediaType(contentType)
	if err != nil || !utf8.Valid(data) || bytes.IndexByte(data, 0) >= 0 {
		return errResearchPage
	}

	if charset, present := params["charset"]; present && !strings.EqualFold(charset, "utf-8") {
		return errResearchPage
	}

	var text string
	switch kind {
	case "text/plain":
		text = strings.TrimSpace(string(data))
	case "text/html":
		root, err := html.Parse(bytes.NewReader(data))
		if err != nil {
			return errResearchPage
		}

		if page.URL != "" {
			root = page.article(root)
		}

		var out strings.Builder
		appendResearchText(&out, root)
		text = out.String()
	default:
		return errResearchPage
	}

	if text == "" {
		return errResearchPage
	}

	page.ContentType, page.Truncated, page.Text = kind, len(text) > limit, researchClip(text, limit)
	return nil
}

func researchClip(text string, limit int) string {
	if len(text) <= limit {
		return text
	}

	for limit > 0 && !utf8.RuneStart(text[limit]) {
		limit--
	}

	return text[:limit]
}

func (page *researchPage) article(root *html.Node) *html.Node {
	attr := func(node *html.Node, key string) string {
		for _, a := range node.Attr {
			if a.Key == key {
				return a.Val
			}
		}

		return ""
	}

	best, score := root, 0
	var visit func(*html.Node) int
	visit = func(node *html.Node) int {
		if node.Type == html.TextNode {
			return len(strings.TrimSpace(node.Data))
		}

		switch node.Data {
		case "title":
			if node.FirstChild != nil {
				page.Title = researchClip(node.FirstChild.Data, 256)
			}
		case "meta":
			if attr(node, "property") == "article:published_time" || attr(node, "name") == "date" {
				page.Published = researchClip(attr(node, "content"), 64)
			}
		case "time":
			if page.Published == "" {
				page.Published = researchClip(attr(node, "datetime"), 64)
			}
		case "nav", "aside", "footer", "form", "script", "style", "noscript", "template", "iframe", "object", "svg", "canvas", "audio", "video":
			node.Parent.RemoveChild(node)
			return 0
		}

		for _, a := range node.Attr {
			if a.Key == "hidden" || a.Key == "aria-hidden" && strings.EqualFold(a.Val, "true") {
				node.Parent.RemoveChild(node)
				return 0
			}
		}

		size := 0
		for child := node.FirstChild; child != nil; {
			next := child.NextSibling
			size += visit(child)
			child = next
		}

		if node.Data == "a" {
			return 0
		}

		if (node.Data == "main" || node.Data == "article" || attr(node, "role") == "main") && size > score {
			best, score = node, size
		}

		return size
	}
	visit(root)

	base, err := url.Parse(page.URL)
	if err == nil {
		for node := range best.Descendants() {
			href := attr(node, "href")
			if node.Data != "a" || href == "" || strings.HasPrefix(href, "#") {
				continue
			}

			if link, err := base.Parse(href); err == nil && len(link.String()) <= 8192 {
				link.Fragment = ""
				page.links = append(page.links, link.String())
				if len(page.links) == 64 {
					break
				}
			}
		}
	}

	return best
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

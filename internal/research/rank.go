package research

import (
	"cmp"
	"net/url"
	"slices"
	"strings"
	"unicode"
)

// RankHits preserves provider order for ties and prefers relevant new
// hosts over repeated results, not over a match from a known host.
func RankHits(hits, prior []Page, question, query string) []Page {
	words := func(text string) []string {
		return strings.FieldsFunc(strings.ToLower(text), func(r rune) bool {
			return !unicode.IsLetter(r) && !unicode.IsDigit(r)
		})
	}
	terms := make(map[string]bool)
	for _, term := range words(question + " " + query) {
		if len(term) >= 3 {
			terms[term] = true
		}
	}

	host := func(page Page) string {
		address, err := url.Parse(page.URL)
		if err != nil {
			return ""
		}
		return strings.TrimPrefix(strings.ToLower(address.Hostname()), "www.")
	}
	used := make(map[string]bool)
	for _, page := range prior {
		used[host(page)] = true
	}

	type candidate struct {
		page  Page
		score int
	}
	var ranked []candidate
	for _, page := range hits {
		seen := make(map[string]bool)
		for _, term := range words(page.Title + " " + page.Text) {
			if terms[term] {
				seen[term] = true
			}
		}

		score := 4 * len(seen)
		if page.Published != "" {
			score++
		}
		if page.Text != "" && !page.Truncated {
			score++
		}
		ranked = append(ranked, candidate{page, score})
	}
	slices.SortStableFunc(ranked, func(a, b candidate) int { return cmp.Compare(b.score, a.score) })

	var fresh, repeated, unrelated []Page
	for _, item := range ranked {
		name := host(item.page)
		switch {
		case item.score < 4:
			unrelated = append(unrelated, item.page)
		case used[name]:
			repeated = append(repeated, item.page)
		default:
			fresh = append(fresh, item.page)
			used[name] = true
		}
	}

	return slices.Concat(fresh, repeated, unrelated)
}

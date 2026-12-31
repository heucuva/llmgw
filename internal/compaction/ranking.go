package compaction

import (
	"cmp"
	"regexp"
	"slices"
	"strings"
	"unicode"
)

type historyTerms map[string]struct{}

func termsForHistory(text string) historyTerms {
	terms := make(historyTerms)
	for term := range strings.FieldsFuncSeq(text, func(letter rune) bool {
		return !unicode.IsLetter(letter) && !unicode.IsNumber(letter)
	}) {
		terms[strings.ToLower(term)] = struct{}{}
	}

	return terms
}

func (terms historyTerms) similarity(other historyTerms) float64 {
	if len(terms) > len(other) {
		terms, other = other, terms
	}

	if len(terms) == 0 {
		return 0
	}

	common := 0
	for term := range terms {
		if _, ok := other[term]; ok {
			common++
		}
	}

	return float64(common) / float64(len(terms)+len(other)-common)
}

func (adaptive AdaptivePolicy) rank(turns []adaptiveTurn, order []int, signal *regexp.Regexp) {
	type priority struct {
		duplicate bool
		relevance float64
		salient   bool
	}
	scores := make([]priority, len(turns))
	query := termsForHistory(turns[len(turns)-1].question)
	var newer []historyTerms
	for _, number := range order {
		turn := turns[number]
		text := turn.question + "\n" + strings.Join(turn.replies, "\n")
		terms := termsForHistory(text)
		score := priority{relevance: query.similarity(terms), salient: signal.MatchString(text)}
		if threshold := *adaptive.SimilarityPercent; threshold > 0 {
			for _, other := range newer {
				if terms.similarity(other) >= float64(threshold)/fullBudgetPercent {
					score.duplicate = true
					break
				}
			}

			if len(newer) == adaptive.SimilarityWindow {
				newer = newer[1:]
			}

			newer = append(newer, terms)
		}

		scores[number] = score
	}

	slices.SortFunc(order, func(left, right int) int {
		first, second := scores[left], scores[right]
		if first.duplicate != second.duplicate {
			if first.duplicate {
				return -1
			}

			return 1
		}

		if first.relevance != second.relevance {
			return cmp.Compare(first.relevance, second.relevance)
		}

		if first.salient != second.salient {
			if first.salient {
				return 1
			}

			return -1
		}

		return cmp.Compare(left, right)
	})
}

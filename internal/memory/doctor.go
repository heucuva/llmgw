package memory

import (
	"strings"
	"unicode"
)

// DoctorReference selects only product notes, never live diagnostic or private state.
func DoctorReference(question string, product map[string]string) string {
	const maxQuestionBytes = 16 << 10
	if len(question) > maxQuestionBytes {
		question = question[:maxQuestionBytes]
	}

	words := make(map[string]bool)
	for word := range strings.FieldsFuncSeq(strings.ToLower(question), func(r rune) bool {
		return !unicode.IsLetter(r) && !unicode.IsDigit(r)
	}) {
		words[word] = true
	}
	has := func(terms string) bool {
		for term := range strings.FieldsSeq(terms) {
			if words[term] {
				return true
			}
		}
		return false
	}

	if !has("llmgw webchat livez readyz") && !(words["doctor"] && has("gateway check checks fix repair repairs chat findings")) {
		return ""
	}

	topics := [...]struct{ terms, key string }{
		{"doctor checks check deep fix repairs findings diagnostics", "doctor"},
		{"livez readyz health readiness liveness", "health"},
		{"memory memories recall notes knowledge", "memory"},
		{"webchat chat conversations sessions", "webchat"},
		{"access listener grants roles permissions keys admin vault", "access"},
		{"routing route routes classifier models providers pools fallback", "routing"},
		{"setup config configuration env install start serve", "quickstart"},
	}
	notes := []string{product["overview"]}
	const maxTopics = 2
	for _, topic := range topics {
		if has(topic.terms) {
			notes = append(notes, product[topic.key])
			if len(notes) == 1+maxTopics {
				break
			}
		}
	}
	if len(notes) == 1 {
		notes = append(notes, product["quickstart"])
	}

	return strings.Join(notes, "\n")
}

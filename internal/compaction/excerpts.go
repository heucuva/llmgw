package compaction

import (
	"bytes"
	"encoding/json"
	"slices"
	"strings"
	"unicode/utf8"
)

func (policy Policy) Excerpt(text string) string {
	threshold := max(policy.ExcerptRunes, policy.InputMinExcerptRunes)
	if len(text) <= threshold || utf8.RuneCountInString(text) <= threshold {
		return text
	}

	if policy.ExcerptRunes == 0 {
		return policy.Omission
	}

	head := policy.ExcerptRunes - policy.ExcerptRunes/2
	start, end := 0, len(text)
	for range head {
		_, size := utf8.DecodeRuneInString(text[start:])
		start += size
	}

	for range policy.ExcerptRunes - head {
		_, size := utf8.DecodeLastRuneInString(text[:end])
		end -= size
	}

	return text[:start] + policy.Omission + text[end:]
}

func (policy Policy) CompactText(text, role, callID string, seen map[string]string) string {
	if role == "assistant" && slices.Contains(policy.Methods, AssistantExcerpts) {
		return policy.Excerpt(text)
	}

	if role != "tool" {
		return text
	}

	original := text
	for _, method := range policy.Methods {
		switch method {
		case JSON:
			var buffer bytes.Buffer
			if json.Compact(&buffer, []byte(text)) == nil {
				text = buffer.String()
			}

		case Deduplicate:
			if callID == "" {
				continue
			}

			if id := seen[original]; id != "" && id != callID {
				return string(encode(map[string]string{"duplicate_of": id}))
			}

			seen[original] = callID

		case ToolExcerpts:
			text = policy.Excerpt(text)
		}
	}

	return text
}

type excerptStrategy struct {
	api      string
	policy   Policy
	pass     int
	passes   int
	fallback []int
	saved    bool
}

func (policy Policy) excerpts(api string, local bool) *excerptStrategy {
	var fallback []int
	if local && *policy.LocalOmissionFallback {
		if strings.TrimSpace(policy.Omission) != policy.Omission {
			fallback = append(fallback, policy.InputMinExcerptRunes)
		}

		if half := policy.InputMinExcerptRunes / 2; half >= 2 {
			fallback = append(fallback, half)
		}

		fallback = append(fallback, 0)
	}

	return &excerptStrategy{api: api, policy: policy, passes: policy.InputRecounts + len(fallback), fallback: fallback}
}

func (strategy *excerptStrategy) Passes() int {
	return strategy.passes
}

func (strategy *excerptStrategy) Next(body map[string]json.RawMessage) (Pass, bool) {
	if strategy.pass >= strategy.passes {
		return Pass{}, false
	}

	strategy.pass++
	policy := &strategy.policy
	saved, longest := policy.RewriteInput(strategy.api, body, nil)
	strategy.saved = strategy.saved || saved > 0
	pass := Pass{
		SavedBytes: saved, ExcerptRunes: policy.ExcerptRunes,
		StopOnStall: len(strategy.fallback) == 0 || policy.ExcerptRunes > policy.InputMinExcerptRunes,
	}
	if strategy.pass >= policy.InputRecounts || longest <= policy.InputMinExcerptRunes {
		if len(strategy.fallback) == 0 || !strategy.saved || longest == 0 {
			strategy.pass = strategy.passes
			return pass, true
		}

		policy.Omission = strings.TrimSpace(policy.Omission)
		policy.ExcerptRunes, strategy.fallback = strategy.fallback[0], strategy.fallback[1:]
		return pass, true
	}

	policy.ExcerptRunes = max(policy.InputMinExcerptRunes, longest/2)
	if strategy.pass+1 == policy.InputRecounts {
		policy.ExcerptRunes = policy.InputMinExcerptRunes
	}

	return pass, true
}

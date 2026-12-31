package compaction

import (
	"encoding/json"
	"regexp"
	"slices"
	"strings"
	"unicode/utf8"
)

type turnCheckpoint struct {
	user, last int
	message    json.RawMessage
}

func (policy Policy) signalExcerpt(text string, signal *regexp.Regexp) string {
	if len(text) <= policy.ExcerptRunes || utf8.RuneCountInString(text) <= policy.ExcerptRunes {
		return text
	}

	var lines []string
	for line := range strings.SplitSeq(text, "\n") {
		if signal.MatchString(line) {
			lines = append(lines, line)
		}
	}

	if len(lines) > 0 {
		text = strings.Join(lines, "\n")
	}

	return policy.Excerpt(text)
}

func (policy Policy) checkpointMessage(turn adaptiveTurn, signal *regexp.Regexp) json.RawMessage {
	slices.Reverse(turn.replies)
	policy.ExcerptRunes, policy.InputMinExcerptRunes = policy.Adaptive.CheckpointRunes, 1
	reply := policy.signalExcerpt(strings.Join(turn.replies, "\n"), signal)
	note := encode(struct {
		Excerpt string `json:"assistant_excerpt,omitempty"`
		Tools   int    `json:"tool_results,omitempty"`
	}{reply, turn.tools})
	return encode(struct {
		Role    string `json:"role"`
		Content string `json:"content"`
	}{"assistant", policy.Adaptive.CheckpointLabel + string(note)})
}

package gateway

import (
	"cmp"
	"errors"
	"hash/maphash"
	"math"
	"slices"
	"strings"
	"unicode"
)

type ReasoningWatchdog struct {
	Models           []string          `json:"models"`
	ObserveOnly      bool              `json:"observe_only"`
	MaxAttempts      int               `json:"max_attempts,omitempty"`
	RescueMessage    string            `json:"rescue_message,omitempty"`
	WindowWords      int               `json:"window_words,omitempty"`
	HistoryWindows   int               `json:"history_windows,omitempty"`
	SustainedWindows int               `json:"sustained_windows,omitempty"`
	WarnScore        float64           `json:"warn_score,omitempty"`
	StopScore        float64           `json:"stop_score,omitempty"`
	RevisionWords    []string          `json:"revision_words"`
	Weights          *ReasoningWeights `json:"weights,omitempty"`
}

type ReasoningWeights struct {
	Repetition float64 `json:"repetition"`
	LowNovelty float64 `json:"low_novelty"`
	Cycling    float64 `json:"cycling"`
	Revision   float64 `json:"revision"`
	Budget     float64 `json:"budget"`
}

func (policy ReasoningWatchdog) withDefaults() ReasoningWatchdog {
	if policy.Models == nil {
		policy.Models = []string{}
	}

	policy.MaxAttempts = cmp.Or(policy.MaxAttempts, 2)
	policy.RescueMessage = cmp.Or(policy.RescueMessage, "This component failed because the worker stopped making progress. No partial answer or tool calls were accepted. Use completed work to answer, revise the task, or delegate a different approach.")
	policy.WindowWords = cmp.Or(policy.WindowWords, 48)
	policy.HistoryWindows = cmp.Or(policy.HistoryWindows, 6)
	policy.SustainedWindows = cmp.Or(policy.SustainedWindows, 2)
	policy.WarnScore = cmp.Or(policy.WarnScore, 0.5)
	policy.StopScore = cmp.Or(policy.StopScore, 0.7)
	if policy.RevisionWords == nil {
		policy.RevisionWords = []string{"wait", "actually", "instead", "reconsider", "alternatively"}
	}

	if policy.Weights == nil {
		policy.Weights = &ReasoningWeights{Repetition: 0.45, LowNovelty: 0.35, Cycling: 0.2, Revision: 0.12, Budget: 0.08}
	}

	return policy
}

func (policy ReasoningWatchdog) validate() error {
	policy = policy.withDefaults()
	if strings.TrimSpace(policy.RescueMessage) == "" {
		return errors.New("rescue_message must not be blank")
	}

	if policy.MaxAttempts < 1 || policy.WindowWords < 2 || policy.HistoryWindows < 1 || policy.SustainedWindows < 1 {
		return errors.New("expected positive watchdog limits and window_words >= 2")
	}

	if !(policy.WarnScore > 0 && policy.WarnScore <= policy.StopScore && policy.StopScore <= 1) {
		return errors.New("expected 0 < warn_score <= stop_score <= 1")
	}

	weights := policy.Weights
	for _, weight := range []float64{weights.Repetition, weights.LowNovelty, weights.Cycling, weights.Revision, weights.Budget} {
		if !(weight >= 0 && weight <= 1) {
			return errors.New("expected watchdog weights in [0,1]")
		}
	}

	if weights.Revision+weights.Budget >= policy.StopScore || weights.Repetition+weights.LowNovelty+weights.Cycling+weights.Revision+weights.Budget < policy.StopScore {
		return errors.New("stop_score must be reachable and require more than revision and budget signals")
	}

	for _, word := range policy.RevisionWords {
		if word == "" || strings.IndexFunc(word, func(char rune) bool { return !unicode.IsLetter(char) }) >= 0 {
			return errors.New("revision_words must contain individual words")
		}
	}

	return nil
}

type wordPair struct {
	previous uint64
	current  uint64
}

type reasoningWindow struct {
	words map[uint64]bool
	pairs map[wordPair]bool
}

type reasoningWatch struct {
	policy    ReasoningWatchdog
	word      maphash.Hash
	inWord    bool
	cues      map[uint64]bool
	history   []reasoningWindow
	window    reasoningWindow
	last      uint64
	count     int
	revisions int
	words     int
	budget    int
	streak    int
	peak      float64
	warned    bool
	stopped   bool
}

func newReasoningWatch(policy ReasoningWatchdog, budget int) *reasoningWatch {
	watch := &reasoningWatch{policy: policy.withDefaults(), budget: budget, cues: make(map[uint64]bool)}
	for _, word := range watch.policy.RevisionWords {
		watch.cues[maphash.String(watch.word.Seed(), strings.ToLower(word))] = true
	}

	return watch
}

func (watch *reasoningWatch) add(fragment string) bool {
	for _, char := range fragment {
		if unicode.In(char, unicode.Han, unicode.Hiragana, unicode.Katakana) {
			if watch.endWord() {
				return true
			}

			watch.word.WriteString(string(char))
			watch.inWord = true
		} else if unicode.IsLetter(char) || unicode.IsNumber(char) {
			watch.word.WriteString(string(unicode.ToLower(char)))
			watch.inWord = true
			continue
		}

		if watch.endWord() {
			return true
		}
	}

	return false
}

func (watch *reasoningWatch) endWord() bool {
	if !watch.inWord {
		return false
	}

	watch.inWord = false
	word := watch.word.Sum64()
	watch.word.Reset()
	if watch.count == 0 {
		watch.window = reasoningWindow{words: make(map[uint64]bool), pairs: make(map[wordPair]bool)}
	} else {
		watch.window.pairs[wordPair{watch.last, word}] = true
	}

	watch.window.words[word] = true
	watch.last = word
	watch.words++
	watch.count++
	if watch.cues[word] {
		watch.revisions++
	}

	if watch.count < watch.policy.WindowWords {
		return false
	}

	if len(watch.history) > 0 {
		watch.evaluate()
	}

	if len(watch.history) == watch.policy.HistoryWindows {
		watch.history = slices.Delete(watch.history, 0, 1)
	}

	watch.history = append(watch.history, watch.window)
	watch.count, watch.revisions = 0, 0
	return watch.stopped
}

func (watch *reasoningWatch) evaluate() {
	var known int
	for word := range watch.window.words {
		if slices.ContainsFunc(watch.history, func(prior reasoningWindow) bool { return prior.words[word] }) {
			known++
		}
	}

	var best, last float64
	for _, prior := range watch.history {
		var shared int
		for pair := range watch.window.pairs {
			if prior.pairs[pair] {
				shared++
			}
		}

		last = float64(shared) / float64(len(watch.window.pairs))
		best = max(best, last)
	}

	weights := watch.policy.Weights
	score := weights.Repetition*best + weights.LowNovelty*float64(known)/float64(len(watch.window.words)) + weights.Cycling*(best-last)
	if watch.revisions > 0 {
		score += weights.Revision
	}

	if watch.budget > 0 {
		score += weights.Budget * math.Min(1, float64(watch.words)/float64(watch.budget))
	}

	watch.peak = max(watch.peak, min(1, score))
	watch.warned = watch.peak >= watch.policy.WarnScore
	if score < watch.policy.StopScore {
		watch.streak = 0
		return
	}

	watch.streak++
	watch.stopped = !watch.policy.ObserveOnly && watch.streak >= watch.policy.SustainedWindows
}

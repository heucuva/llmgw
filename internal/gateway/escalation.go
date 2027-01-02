package gateway

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"slices"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/heucuva/llmgw/internal/openai"
)

func (workers *pool) evaluateEscalation(ctx context.Context, classifier Endpoint, judge classifierFacts, raw json.RawMessage, text string, work Workload, needs *requirements) error {
	limits, err := workers.policy.classify.Decide(judge)
	if err != nil {
		return err
	}

	facts, answer := needs.inspectEscalation(raw, text, limits)
	facts.requestFacts, facts.Label = judge.requestFacts, string(work)
	if workers.policy.responseLoop.Enabled() {
		var compact bytes.Buffer
		if err := json.Compact(&compact, raw); err != nil {
			return err
		}

		needs.loopKey = needs.scopedDigest(compact.Bytes())
		workers.mu.Lock()
		needs.loopRetry = workers.now().Before(workers.loopRetries[needs.loopKey])
		workers.mu.Unlock()
		facts.ResponseLoop = needs.loopRetry
	}

	if workers.exceptional != nil && workers.exceptional.Strategy == specializationStrategy {
		needs.specialty, err = workers.policy.specialty.Decide(facts)
		if err != nil {
			return err
		}
	}

	action, err := workers.policy.escalation.Decide(facts)
	if err != nil || action.Promote == "" {
		return err
	}

	if action.DeduplicateBy == "answer" && answer != "" {
		needs.taskID = needs.scopedDigest([]byte(answer))
	}

	if action.Judge != nil {
		if !classifier.IsClassifier() || !workers.canEscalate(*needs) {
			return nil
		}

		approved, err := action.Judge.approve(ctx, classifier, facts.Text, limits, workers.stats)
		if errors.Is(err, errInsufficientQuota) {
			return err
		}

		if !approved {
			return nil
		}
	}

	label, err := workers.policy.promotedLabel.Decide(facts)
	if err != nil {
		return err
	}

	needs.escalation = action.Promote
	if slices.Contains(workers.rules.Labels, label) {
		needs.promotedLabel = label
	}

	return nil
}

func userRequest(text string) string {
	text = strings.TrimSpace(text)
	if rest, ok := strings.CutPrefix(text, "<current_datetime>"); ok {
		text = copilotRequest(text, rest)
	}

	for _, name := range []string{"userRequest", "user_query"} {
		open, close := "<"+name+">", "</"+name+">"
		if strings.HasSuffix(text, close) {
			if start := strings.LastIndex(text, open); start >= 0 {
				return strings.TrimSpace(text[start+len(open) : len(text)-len(close)])
			}
		}
	}

	return text
}

// Copilot Chat can send the request between a timestamp and a file list
// instead of wrapping the request itself. Leave ordinary markup alone.
func copilotRequest(original, rest string) string {
	stamp, body, ok := strings.Cut(rest, "</current_datetime>")
	if !ok || !(strings.HasPrefix(body, "\n") || strings.HasPrefix(body, "\r\n")) {
		return original
	}

	if _, err := time.Parse(time.RFC3339, stamp); err != nil {
		return original
	}

	if strings.HasSuffix(body, "</tagged_files>") {
		if start := strings.LastIndex(body, "\n<tagged_files>"); start >= 0 {
			body = body[:start]
		}
	}

	if request := strings.TrimSpace(body); request != "" {
		return request
	}

	return original
}

func (needs *requirements) scopedDigest(data []byte) [sha256.Size]byte {
	if needs.identity == "" {
		return sha256.Sum256(data)
	}

	digest := sha256.New()
	digest.Write([]byte(needs.identity + "\x00"))
	digest.Write(data)
	var result [sha256.Size]byte
	digest.Sum(result[:0])
	return result
}

func (needs *requirements) inspectEscalation(raw json.RawMessage, text string, limits ClassifierLimits) (routingFacts, string) {
	task := userRequest(text)
	needs.taskID = needs.scopedDigest([]byte(task))
	facts := routingFacts{Text: limits.Sample(task)}
	facts.Runes = utf8.RuneCountInString(facts.Text)
	var messages []openai.ChatMessage
	if json.Unmarshal(raw, &messages) != nil || len(messages) == 0 {
		return facts, ""
	}

	var root json.RawMessage
	for _, message := range messages {
		if message.Role != "user" {
			continue
		}

		if root != nil {
			needs.taskID = needs.scopedDigest(append([]byte(task+"\x00"), root...))
			break
		}

		root = message.Content
	}

	last := messages[len(messages)-1]
	facts.LastRole = last.Role
	if last.Role == "tool" {
		facts.ToolRepeats = repeatedTools(messages)
	}

	if last.Role != "user" {
		return facts, ""
	}

	if fields := strings.Fields(task); len(fields) > 0 {
		facts.FirstWord = fields[0]
	}

	history := messages[:len(messages)-1]
	facts.FirstTurn = task != "" && !slices.ContainsFunc(history, func(prior openai.ChatMessage) bool {
		return prior.Role != "system" && prior.Role != "developer"
	})

	answer, repeats := repeatedAnswers(history)
	if repeats > 0 {
		facts.AnswerRepeats = repeats
		facts.AnswerRunes = utf8.RuneCountInString(answer)
		facts.SameRequest = bytes.Equal(last.Content, history[len(history)-2].Content)
	}

	return facts, answer
}

func repeatedTools(messages []openai.ChatMessage) int {
	var name, arguments string
	var output json.RawMessage
	var repeats int
	for index := len(messages) - 2; index >= 0; index -= 2 {
		request, result := messages[index], messages[index+1]
		if request.Role != "assistant" || len(request.ToolCalls) != 1 || result.Role != "tool" ||
			len(result.Content) == 0 || bytes.Equal(result.Content, []byte("null")) {
			break
		}

		call := request.ToolCalls[0]
		if call.Type != "function" || call.ID == "" || call.ID != result.ToolCallID || call.Function.Name == "" || call.Function.Arguments == nil {
			break
		}

		if repeats > 0 && (name != call.Function.Name || arguments != *call.Function.Arguments || !bytes.Equal(output, result.Content)) {
			break
		}

		name, arguments, output = call.Function.Name, *call.Function.Arguments, result.Content
		repeats++
	}

	return repeats
}

func repeatedAnswers(messages []openai.ChatMessage) (string, int) {
	var previous string
	var repeats int
	for index := len(messages) - 1; index >= 1; index -= 2 {
		message := messages[index]
		var answer string
		if messages[index-1].Role != "user" || message.Role != "assistant" || len(message.ToolCalls) != 0 || json.Unmarshal(message.Content, &answer) != nil {
			break
		}

		answer = strings.TrimSpace(answer)
		if answer == "" || (repeats > 0 && answer != previous) {
			break
		}

		previous = answer
		repeats++
	}

	return previous, repeats
}

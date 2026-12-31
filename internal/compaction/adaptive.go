package compaction

import (
	"bytes"
	"encoding/json"
	"regexp"
	"slices"
	"strings"
	"sync"
)

type adaptiveHistory struct {
	window      historyWindow
	steps       []Pass
	pass        int
	compressed  map[int]json.RawMessage
	micro       map[int]json.RawMessage
	checkpoints map[int]turnCheckpoint
	ranked      func() []int
	fallback    *excerptStrategy
	retained    json.RawMessage
}

type adaptiveTurn struct {
	user, last int
	pinned     bool
	question   string
	replies    []string
	tools      int
	bytes      int
}

func (policy Policy) adaptiveHistory(window historyWindow) *adaptiveHistory {
	history := &adaptiveHistory{window: window}
	if len(window.items) == 0 {
		return history
	}

	settings := policy.Adaptive
	protect := regexp.MustCompile(settings.ToolErrorPattern)
	signal := regexp.MustCompile(settings.SignalPattern)
	recent := *settings.KeepRecentTools
	turns := make([]adaptiveTurn, slices.Max(window.turns)+1)
	history.compressed = make(map[int]json.RawMessage)
	history.micro = make(map[int]json.RawMessage)
	var compressedBytes, clearedBytes int
	for index, raw := range slices.Backward(window.items) {
		number := window.turns[index]
		if number == 0 {
			continue
		}

		turn := &turns[number]
		turn.last = max(index, turn.last)
		var item map[string]json.RawMessage
		if json.Unmarshal(raw, &item) != nil {
			return &adaptiveHistory{}
		}

		var role, kind string
		if item["role"] != nil && json.Unmarshal(item["role"], &role) != nil || item["type"] != nil && json.Unmarshal(item["type"], &kind) != nil {
			return &adaptiveHistory{}
		}

		key := "content"
		switch {
		case role == "user":
			turn.user = index
			var ok bool
			turn.question, ok = historyText(item[key])
			turn.pinned = turn.pinned || !ok
			continue
		case role == "assistant":
			if content := item[key]; content != nil && string(content) != "null" {
				if text, ok := historyText(content); ok {
					turn.replies = append(turn.replies, text)
				} else {
					turn.pinned = true
				}
			}

			turn.bytes += len(raw)
			continue
		case kind == "function_call_output":
			key = "output"
		case role == "tool":
		default:
			turn.bytes += len(raw)
			continue
		}

		turn.tools++
		turn.bytes += len(raw)
		if recent > 0 {
			recent--
			turn.pinned = true
			continue
		}

		text, ok := historyText(item[key])
		if !ok || failedTool(item, protect) || protect.MatchString(text) {
			turn.pinned = true
			continue
		}

		if slices.Contains(settings.Stages, Compress) {
			short := shortenToolItem(item, key, text, func(value string) string { return policy.compressResult(value, signal) })
			if short != nil && len(short) < len(raw) {
				history.compressed[index] = short
				compressedBytes += len(raw) - len(short)
				turn.bytes -= len(raw) - len(short)
				raw = short
			}
		}

		if slices.Contains(settings.Stages, Micro) {
			short := shortenToolItem(item, key, text, func(value string) string {
				if len(value) > len(policy.Omission) {
					return policy.Omission
				}

				return value
			})
			if short != nil && len(short) < len(raw) {
				history.micro[index] = short
				clearedBytes += len(raw) - len(short)
				turn.bytes -= len(raw) - len(short)
			}
		}
	}

	if int64(compressedBytes) >= int64(policy.MinSavingsBytes) {
		history.steps = append(history.steps, Pass{Stage: Compress})
	}

	if len(history.steps) < policy.InputRecounts && clearedBytes > 0 && int64(compressedBytes+clearedBytes) >= int64(policy.MinSavingsBytes) {
		history.steps = append(history.steps, Pass{Stage: Micro})
	}

	if window.removable == 0 || len(history.steps) == policy.InputRecounts {
		return history
	}

	var eligible []int
	saved := compressedBytes + clearedBytes
	history.checkpoints = make(map[int]turnCheckpoint)
	for number := window.first + window.removable; number > window.first; number-- {
		turn := turns[number]
		if turn.pinned {
			continue
		}

		eligible = append(eligible, number)
		if !slices.Contains(settings.Stages, Checkpoint) || len(turn.replies) == 0 && turn.tools == 0 {
			continue
		}

		message := policy.checkpointMessage(turn, signal)
		if len(message) < turn.bytes {
			history.checkpoints[number] = turnCheckpoint{turn.user, turn.last, message}
			saved += turn.bytes - len(message)
		}
	}

	if len(history.checkpoints) > 0 && int64(saved) >= int64(policy.MinSavingsBytes) {
		history.steps = append(history.steps, Pass{Stage: Checkpoint})
	}

	if slices.Contains(settings.Stages, Ranked) && len(history.steps) < policy.InputRecounts {
		passes := min(len(eligible), policy.InputRecounts-len(history.steps))
		history.ranked = sync.OnceValue(func() []int {
			if passes > 1 {
				settings.rank(turns, eligible, signal)
			}

			return eligible
		})
		for pass := 1; pass <= passes; pass++ {
			history.steps = append(history.steps, Pass{Stage: Ranked, RemovedTurns: dropCount(len(eligible), pass, passes)})
		}
	}

	return history
}

func (history *adaptiveHistory) Passes() int {
	if history.fallback != nil {
		return len(history.steps) + history.fallback.Passes()
	}

	return len(history.steps)
}

func (history *adaptiveHistory) Next(body map[string]json.RawMessage) (Pass, bool) {
	if history.pass >= len(history.steps) {
		if history.fallback == nil {
			return Pass{}, false
		}

		field := history.window.field
		original := len(body[field])
		if history.retained != nil {
			body[field] = history.retained
		}

		step, ok := history.fallback.Next(body)
		if !ok {
			return Pass{}, false
		}

		step.Stage = AssistantExcerpts
		if len(history.steps) > 0 {
			step.RemovedTurns = history.steps[len(history.steps)-1].RemovedTurns
		}

		if step.SavedBytes > 0 {
			step.SavedBytes = original - len(body[field])
		}

		return step, true
	}

	step := history.steps[history.pass]
	history.pass++
	dropped := make(map[int]bool, step.RemovedTurns)
	if step.RemovedTurns > 0 {
		for _, number := range history.ranked()[:step.RemovedTurns] {
			dropped[number] = true
		}
	}

	window := history.window
	items := make([]json.RawMessage, 0, len(window.items))
	for index, raw := range window.items {
		number := window.turns[index]
		if dropped[number] {
			continue
		}

		if folded, ok := history.checkpoints[number]; (step.Stage == Checkpoint || step.Stage == Ranked) && ok && index != folded.user {
			if index == folded.last {
				items = append(items, folded.message)
			}

			continue
		}

		if replacement := history.micro[index]; step.Stage != Compress && replacement != nil {
			raw = replacement
		} else if replacement := history.compressed[index]; replacement != nil {
			raw = replacement
		}

		items = append(items, raw)
	}

	step.SavedBytes = window.replace(body, items)
	if history.fallback != nil && history.pass == len(history.steps) {
		history.retained = body[window.field]
	}

	return step, true
}

func shortenToolItem(item map[string]json.RawMessage, key, text string, reduce func(string) string) json.RawMessage {
	content := item[key]
	var short json.RawMessage
	if content[0] == '[' {
		short = compactContent(content, "", func(part, _ string) string { return reduce(part) })
	} else if reduced := reduce(text); len(reduced) < len(text) {
		short = encode(reduced)
	}

	if short == nil || len(short) >= len(content) {
		return nil
	}

	item[key] = short
	encoded := encode(item)
	item[key] = content
	return encoded
}

func (policy Policy) compressResult(text string, signal *regexp.Regexp) string {
	if trimmed := strings.TrimSpace(text); strings.HasPrefix(trimmed, "{") || strings.HasPrefix(trimmed, "[") {
		var compact bytes.Buffer
		if json.Compact(&compact, []byte(trimmed)) == nil {
			return compact.String()
		}
	}

	if !strings.Contains(text, "\n") {
		return policy.Excerpt(text)
	}

	var folded strings.Builder
	var previous string
	repeated := false
	for line := range strings.Lines(text) {
		if line == previous {
			if !repeated {
				folded.WriteString(policy.Omission)
			}

			repeated = true
			continue
		}

		folded.WriteString(line)
		previous, repeated = line, false
	}

	if folded.Len() < len(text) {
		text = folded.String()
	}

	return policy.signalExcerpt(text, signal)
}

func failedTool(item map[string]json.RawMessage, protect *regexp.Regexp) bool {
	return string(item["is_error"]) == "true" || string(item["isError"]) == "true" ||
		string(item["success"]) == "false" || item["error"] != nil && string(item["error"]) != "null" || protect.Match(item["status"])
}

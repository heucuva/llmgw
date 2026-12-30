package gateway

import (
	"bytes"
	"cmp"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"math"
	"slices"
	"strings"
	"time"
	"unicode"

	"github.com/heucuva/go-llmgw/internal/units"
)

const (
	maxLoopRetries = 512
	maxLoopPeriod  = 2048
	loopStride     = 16
	minLoopWords   = 8
	maxLoopTools   = 16
	maxToolBytes   = 8192
)

func (workers *pool) rememberLoop(needs requirements, window units.Duration) {
	if workers.exceptional == nil {
		return
	}

	workers.mu.Lock()
	defer workers.mu.Unlock()
	if workers.escalated[needs.taskID] {
		return
	}

	if workers.loopRetries == nil {
		workers.loopRetries = make(map[[sha256.Size]byte]time.Time)
	}

	now := workers.now()
	var oldest [sha256.Size]byte
	var first time.Time
	for key, expires := range workers.loopRetries {
		if !now.Before(expires) {
			delete(workers.loopRetries, key)
		} else if first.IsZero() || expires.Before(first) {
			oldest, first = key, expires
		}
	}

	if len(workers.loopRetries) >= workers.runtime.LoopRetries {
		delete(workers.loopRetries, oldest)
	}

	workers.loopRetries[needs.loopKey] = now.Add(time.Duration(window))
}

type LoopLimits struct {
	MinRepeats  int            `json:"min_repeats"`
	MinRunes    units.Count    `json:"min_runes"`
	Similarity  float64        `json:"similarity"`
	RetryWindow units.Duration `json:"retry_window"`
	PeriodRunes units.Count    `json:"period_runes,omitempty"`
	Stride      int            `json:"stride,omitempty"`
	MinWords    int            `json:"min_words,omitempty"`
	MaxTools    int            `json:"max_tools,omitempty"`
	ToolBytes   units.ByteSize `json:"tool_bytes,omitempty"`
}

func (limits LoopLimits) validate() error {
	period := cmp.Or(int(limits.PeriodRunes), maxLoopPeriod)
	if limits.MinRepeats < 2 || limits.MinRunes <= 0 || period < int(limits.MinRunes) || period > math.MaxInt/2/limits.MinRepeats {
		return errors.New("expected at least two repeats and a representable window with period_runes >= min_runes > 0")
	}

	if limits.Similarity <= 0 || limits.Similarity > 1 || limits.RetryWindow <= 0 {
		return errors.New("expected similarity in (0,1] and a positive retry_window")
	}

	if min(limits.Stride, limits.MinWords, limits.MaxTools) < 0 || limits.ToolBytes < 0 {
		return errors.New("negative detector limits are invalid")
	}

	return nil
}

type loopText struct {
	recent   []rune
	sentence []rune
	words    map[string]int
	count    int
	repeats  int
	length   int
}

func (text *loopText) add(fragment string, limits LoopLimits, prose bool) bool {
	period := cmp.Or(int(limits.PeriodRunes), maxLoopPeriod)
	window := period * limits.MinRepeats
	stride := cmp.Or(limits.Stride, loopStride)
	for _, char := range fragment {
		char = unicode.ToLower(char)
		if prose {
			if strings.ContainsRune(".!?\n\u3002\uff01\uff1f", char) {
				if text.endSentence(limits) {
					return true
				}
			} else if len(text.sentence) <= period {
				text.sentence = append(text.sentence, char)
			}
		}

		if unicode.IsSpace(char) {
			char = ' '
			if len(text.recent) == 0 || text.recent[len(text.recent)-1] == char {
				continue
			}
		}

		if len(text.recent) == 2*window {
			text.recent = text.recent[:copy(text.recent, text.recent[window:])]
		}

		text.recent = append(text.recent, char)
		if len(text.recent)%stride == 0 && text.periodic(limits) {
			return true
		}
	}

	return false
}

func (text *loopText) periodic(limits LoopLimits) bool {
	data := text.recent
	end := len(data)
	if end < int(limits.MinRunes) {
		return false
	}

	for size := 1; size <= min(cmp.Or(int(limits.PeriodRunes), maxLoopPeriod), end/limits.MinRepeats); size++ {
		if data[end-1] != data[end-1-size] {
			continue
		}

		start := end - max(int(limits.MinRunes), size*limits.MinRepeats)
		if slices.Equal(data[start:end-size], data[start+size:]) {
			return slices.ContainsFunc(data[end-size:], func(char rune) bool {
				return unicode.IsLetter(char) || unicode.IsNumber(char)
			})
		}
	}

	return false
}

func (text *loopText) endSentence(limits LoopLimits) bool {
	line := text.sentence
	text.sentence = text.sentence[:0]
	if len(line) == 0 {
		return false
	}

	words := strings.FieldsFunc(string(line), func(char rune) bool { return !unicode.IsLetter(char) })
	if len(line) > cmp.Or(int(limits.PeriodRunes), maxLoopPeriod) || len(words) < cmp.Or(limits.MinWords, minLoopWords) || slices.ContainsFunc(line, unicode.IsNumber) {
		text.words = nil
		return false
	}

	counts := make(map[string]int, len(words))
	var common int
	for _, word := range words {
		counts[word]++
		if counts[word] <= text.words[word] {
			common++
		}
	}

	if float64(2*common) < limits.Similarity*float64(len(words)+text.count) {
		text.repeats, text.length = 0, 0
	}

	text.words, text.count = counts, len(words)
	text.repeats++
	text.length += len(line)
	return text.repeats >= limits.MinRepeats && text.length >= int(limits.MinRunes)
}

type loopGuard struct {
	limits    LoopLimits
	readTools []string
	content   loopText
	reasoning loopText
	tools     map[int]*loopTool
	lastCall  [sha256.Size]byte
	callCount int
}

type loopTool struct {
	text      loopText
	name      string
	args      strings.Builder
	oversized bool
}

type loopFunction struct {
	Name      string
	Arguments string
}

type loopMessage struct {
	Content          string
	Reasoning        string
	ReasoningContent string        `json:"reasoning_content"`
	FunctionCall     *loopFunction `json:"function_call"`
	ToolCalls        []struct {
		Index    *int
		Function loopFunction
	} `json:"tool_calls"`
}

func (guard *loopGuard) inspect(data []byte) bool {
	var event struct {
		Choices []struct {
			Index        int
			Delta        loopMessage
			Message      *loopMessage
			FinishReason string `json:"finish_reason"`
		}
		Error json.RawMessage
	}
	if json.Unmarshal(data, &event) != nil || (event.Error != nil && string(event.Error) != "null") {
		return false
	}

	for _, choice := range event.Choices {
		if choice.Index != 0 || choice.FinishReason == "length" || choice.FinishReason == "content_filter" {
			continue
		}

		message := &choice.Delta
		if choice.Message != nil {
			message = choice.Message
		}

		thinking := message.ReasoningContent
		if thinking == "" {
			thinking = message.Reasoning
		}

		if guard.content.add(message.Content, guard.limits, true) || guard.reasoning.add(thinking, guard.limits, true) {
			return true
		}

		if message.FunctionCall != nil && guard.tool(0, *message.FunctionCall) {
			return true
		}

		for position, call := range message.ToolCalls {
			if call.Index != nil {
				position = *call.Index
			}

			if guard.tool(position, call.Function) {
				return true
			}
		}

		if choice.Message != nil || choice.FinishReason != "" {
			return guard.finish()
		}
	}

	return false
}

func (guard *loopGuard) finish() bool {
	if guard.content.periodic(guard.limits) || guard.reasoning.periodic(guard.limits) ||
		guard.content.endSentence(guard.limits) || guard.reasoning.endSentence(guard.limits) {
		return true
	}

	for _, tool := range guard.tools {
		if tool.text.periodic(guard.limits) {
			return true
		}
	}

	return false
}

func (guard *loopGuard) tool(index int, function loopFunction) bool {
	if guard.tools == nil {
		guard.tools = make(map[int]*loopTool)
	}

	tool := guard.tools[index]
	if tool == nil {
		if len(guard.tools) >= cmp.Or(guard.limits.MaxTools, maxLoopTools) {
			return false
		}

		tool = &loopTool{}
		guard.tools[index] = tool
	}

	if tool.text.add(function.Arguments, guard.limits, false) {
		return true
	}

	if tool.oversized || len(function.Name)+tool.args.Len()+len(function.Arguments) > cmp.Or(int(guard.limits.ToolBytes), maxToolBytes) {
		tool.oversized = true
		guard.callCount = 0
		return false
	}

	if function.Name != "" {
		tool.name = function.Name
	}

	tool.args.WriteString(function.Arguments)
	args := strings.TrimSpace(tool.args.String())
	if tool.name == "" || !strings.HasSuffix(args, "}") {
		return false
	}

	var call bytes.Buffer
	call.WriteString(tool.name)
	call.WriteByte(0)
	if json.Compact(&call, []byte(args)) != nil {
		return false
	}

	delete(guard.tools, index)
	if matchesTool(guard.readTools, tool.name) {
		guard.callCount = 0
		return false
	}

	digest := sha256.Sum256(call.Bytes())
	if digest != guard.lastCall {
		guard.lastCall, guard.callCount = digest, 0
	}

	guard.callCount++
	return guard.callCount >= guard.limits.MinRepeats || tool.text.periodic(guard.limits)
}

package gateway

import (
	"bufio"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"slices"
	"strconv"
	"strings"

	"github.com/heucuva/go-llmgw/internal/codec"
	"github.com/heucuva/go-llmgw/internal/npu"
	"github.com/tmaxmax/go-sse"
)

const (
	errClassifierDrift      classifierError = "classifier output diverged from its decision schema"
	errClassifierGeneration classifierError = "classifier returned a generation error"
	errClassifierGrammar    classifierError = "classifier reported an empty grammar stack during structured generation"
	decisionShape                           = `{"":""}`
)

func retryNPUDecision(err error) bool {
	return err == errClassifierDrift || err == errClassifierGeneration || err == errClassifierGrammar
}

func classifierGenerationError(data []byte) error {
	var envelope struct {
		classifierFailure
		Error *classifierFailure
	}
	if json.Unmarshal(data, &envelope) != nil {
		return errClassifierGeneration
	}

	failure := envelope.classifierFailure
	if envelope.Error != nil {
		failure = *envelope.Error
	}

	if failure.contextExceeded() {
		return errClassifierContext
	}

	if npu.IsGrammarStackError(failure.Message) {
		return errClassifierGrammar
	}

	return errClassifierGeneration
}

type decisionSchema struct {
	format  string
	field   string
	choices []string
}

type decisionPrefix struct {
	field  string
	labels []string
	step   int
	word   []byte
	escape []byte
}

func (prefix *decisionPrefix) add(content string) error {
	for _, char := range []byte(content) {
		if prefix.word != nil {
			if !prefix.match(char) {
				return errClassifierDrift
			}

			continue
		}

		if char == ' ' || char == '\n' || char == '\r' || char == '\t' {
			continue
		}

		if prefix.step == len(decisionShape) || char != decisionShape[prefix.step] {
			return errClassifierDrift
		}

		if char == '"' {
			prefix.word = []byte{}
		}

		prefix.step++
	}

	return nil
}

func (prefix *decisionPrefix) match(char byte) bool {
	options := prefix.labels
	if prefix.step == len(`{"`) {
		options = []string{prefix.field}
	}

	if char == '"' && len(prefix.escape) == 0 {
		matched := slices.Contains(options, string(prefix.word))
		prefix.word = nil
		prefix.step++
		return matched
	}

	if char == '\\' || len(prefix.escape) != 0 {
		prefix.escape = append(prefix.escape, char)
		if len(prefix.escape) <= len(`\u00`) {
			return strings.HasPrefix(`\u00`, string(prefix.escape))
		}

		if len(prefix.escape) < len(`\u0000`) {
			return true
		}

		value, err := strconv.ParseUint(string(prefix.escape[len(`\u00`):]), 16, 8)
		if err != nil {
			return false
		}

		char, prefix.escape = byte(value), nil
	}

	prefix.word = append(prefix.word, char)
	return slices.ContainsFunc(options, func(option string) bool {
		return strings.HasPrefix(option, string(prefix.word))
	})
}

type classifierMessage struct {
	reasoningFields
	Role         string
	Refusal      string
	ToolCalls    []json.RawMessage `json:"tool_calls"`
	FunctionCall *json.RawMessage  `json:"function_call"`
}

type decisionStream struct {
	decisionPrefix
	content strings.Builder
	usage   *tokenUsage
	stopped bool
}

func (watch *decisionStream) accept(data []byte, streaming bool) error {
	var chunk struct {
		Error   *json.RawMessage
		Usage   *tokenUsage
		Choices []struct {
			Index   int
			Finish  string `json:"finish_reason"`
			Message *classifierMessage
			Delta   *classifierMessage
		}
	}
	if json.Unmarshal(data, &chunk) != nil {
		return errClassifierDrift
	}

	if chunk.Error != nil {
		return classifierGenerationError(data)
	}

	if chunk.Usage != nil {
		watch.usage = chunk.Usage
		if streaming && len(chunk.Choices) == 0 {
			return nil
		}
	}

	if watch.stopped || len(chunk.Choices) != 1 || chunk.Choices[0].Index != 0 {
		return errClassifierDrift
	}

	choice := chunk.Choices[0]
	switch choice.Finish {
	case "length":
		return errClassifierLength
	case "content_filter":
		return classifierError("classifier decision was filtered")
	case "stop":
		watch.stopped = true
	case "":
	default:
		return errClassifierDrift
	}

	message := choice.Message
	if streaming {
		message = choice.Delta
		if message == nil && watch.stopped && choice.Message == nil {
			return nil
		}
	}

	if message == nil || (message.Role != "" && message.Role != "assistant") || message.Reasoning != "" || message.ReasoningContent != "" || message.Refusal != "" ||
		len(message.ToolCalls) != 0 || message.FunctionCall != nil {
		return errClassifierDrift
	}

	if err := watch.add(message.Content); err != nil {
		return err
	}

	watch.content.WriteString(message.Content)
	return nil
}

func (watch *decisionStream) read(response *http.Response, limit int64, eventBytes int, result any) error {
	reader := &io.LimitedReader{R: response.Body, N: limit + 1}
	if strings.HasPrefix(response.Header.Get("Content-Type"), "text/event-stream") {
		for event, err := range sse.Read(reader, &sse.ReadConfig{MaxEventSize: eventBytes}) {
			if reader.N == 0 || errors.Is(err, bufio.ErrTooLong) {
				return errClassifierDrift
			}

			if err != nil {
				return classifierError("classifier stream read failed")
			}

			if event.Type == "error" {
				return classifierGenerationError([]byte(event.Data))
			}

			if event.Data == "[DONE]" {
				watch.stopped = true
				break
			}

			if err := watch.accept([]byte(event.Data), true); err != nil {
				return err
			}

			if watch.stopped && watch.step != len(decisionShape) {
				return errClassifierDrift
			}
		}

		if !watch.stopped || reader.N == 0 {
			return errClassifierDrift
		}
	} else {
		data, err := io.ReadAll(reader)
		if err != nil {
			return classifierError("classifier response read failed")
		}

		if reader.N == 0 {
			return errClassifierDrift
		}

		if err := watch.accept(data, false); err != nil {
			return err
		}
	}

	if watch.step != len(decisionShape) || codec.Decode([]byte(watch.content.String()), result) != nil {
		return errClassifierDrift
	}

	return nil
}

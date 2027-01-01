package gateway

import (
	"bytes"
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"io"
	"maps"
	"net/http"
	"slices"
	"strings"

	"github.com/tmaxmax/go-sse"
)

var (
	errReasoningStalled = errors.New("reasoning stalled without a usable answer")
	errWatchStream      = errors.New("incomplete, invalid or oversized watched response")
)

type watchedReply struct {
	*reasoningWatch
	progress   *progressTask
	guard      *loopGuard
	limits     LoopLimits
	repetition loopText
	tag        string
	thinking   bool
	answered   bool
	sawDelta   bool
}

func (gateway *router) postGeneration(ctx context.Context, selected reservation, api string, body map[string]json.RawMessage, budget int, activity *requestLog) (*http.Response, error) {
	task := taskProgress(ctx)
	if !selected.compacting {
		task.report(progressStage{Stage: "generating", Pool: selected.worker.Pool})
	}

	worker := selected.worker
	watchLoop := api == ChatAPI && selected.limits.MinRepeats > 0
	stream := string(body["stream"]) == "true"
	streamProgress := task != nil && api == ResponsesAPI && !stream && (worker.Pool == plannerPool || activity.component) &&
		*gateway.planning.StreamUpstreamResponses
	reply := watchedReply{limits: selected.limits, progress: task}
	if watchLoop {
		reply.guard = &loopGuard{limits: selected.limits, readTools: gateway.readLoop.activeTools()}
	}

	if worker.watchReasoning {
		reply.reasoningWatch = newReasoningWatch(gateway.workers.watchdog, budget)
	}

	if worker.watchReasoning || streamProgress {
		body["stream"] = json.RawMessage("true")
		if api == ChatAPI && (!stream || gateway.options.RequestUsage) {
			requestStreamUsage(body)
		}
	}

	response, err := worker.post(ctx, api, body)
	if err != nil || response.StatusCode != http.StatusOK {
		return response, err
	}

	if task != nil {
		response.Body = &progressBody{ReadCloser: response.Body, task: task}
	}

	if !worker.watchReasoning && !watchLoop && !streamProgress {
		return response, nil
	}

	defer response.Body.Close()
	data, err := reply.read(response, api, stream, gateway.workers.runtime)
	if ctx.Err() != nil {
		return response, ctx.Err()
	}

	if reply.reasoningWatch != nil && reply.warned {
		gateway.workers.stats.reasoningWarning(worker.Name, worker.Pool, reply.stopped)
		if activity.logger != nil {
			activity.printf("#%d reasoning_watchdog endpoint=%q pool=%q score=%.3f words=%d stopped=%t",
				activity.id,
				worker.Name,
				worker.Pool,
				reply.peak,
				reply.words,
				reply.stopped)
		}
	}

	if err != nil {
		return response, err
	}

	response.Body = io.NopCloser(bytes.NewReader(data))
	response.ContentLength = int64(len(data))
	return response, nil
}

func stallKind(cause error) (code, event string) {
	if cause == errResponseLoop {
		return "response_loop", "response_loop"
	}

	return "reasoning_stalled", "reasoning"
}

func (gateway *router) afterStall(ctx context.Context, previous reservation, attempt int, cause error, needs *requirements, activity *requestLog) (reservation, int, error) {
	if ctx.Err() != nil {
		return reservation{}, http.StatusRequestTimeout, ctx.Err()
	}

	if attempt >= gateway.workers.watchdog.MaxAttempts {
		return reservation{}, http.StatusUnprocessableEntity, cause
	}

	next, err := gateway.workers.retryStalled(ctx, previous, *needs, cause)
	if ctx.Err() != nil && err != nil {
		return reservation{}, http.StatusRequestTimeout, ctx.Err()
	}

	if err != nil {
		return reservation{}, http.StatusServiceUnavailable, err
	}

	needs.effort = next.worker.mappedEffort(previous.facts.Effort)
	if activity.logger != nil {
		_, event := stallKind(cause)
		activity.printf("#%d %s_retry pool=%q previous=%q endpoint=%q attempt=%d",
			activity.id,
			event,
			next.worker.Pool,
			previous.worker.Name,
			next.worker.Name,
			attempt+1)
	}

	return next, 0, nil
}

func (reply *watchedReply) reason(text string) bool {
	if text == "" {
		return false
	}

	if !reply.policy.ObserveOnly && reply.limits.MinRepeats > 0 && reply.repetition.add(text, reply.limits, true) {
		reply.peak, reply.warned, reply.stopped = 1, true, true
		return true
	}

	return reply.add(text)
}

func (reply *watchedReply) tagged(text string) bool {
	if reply.answered || text == "" {
		return false
	}

	const open, close = "<think>", "</think>"
	text = reply.tag + text
	reply.tag = ""
	if !reply.thinking {
		text = strings.TrimLeft(text, " \t\r\n")
		if len(text) < len(open) && strings.HasPrefix(open, text) {
			reply.tag = text
			return false
		}

		if !strings.HasPrefix(text, open) {
			reply.answered = true
			return false
		}

		text, reply.thinking = text[len(open):], true
	}

	if before, _, found := strings.Cut(text, close); found {
		reply.answered = true
		return reply.reason(before)
	}

	if start := strings.LastIndexByte(text, '<'); start >= 0 && strings.HasPrefix(close, text[start:]) {
		reply.tag, text = text[start:], text[:start]
	}

	return reply.reason(text)
}

type reasoningFields struct {
	Content          string `json:"content"`
	Reasoning        string `json:"reasoning"`
	ReasoningContent string `json:"reasoning_content"`
}

func (reply *watchedReply) inspect(fields reasoningFields) bool {
	if text := cmp.Or(fields.ReasoningContent, fields.Reasoning); text != "" {
		return reply.reason(text)
	}

	return reply.tagged(fields.Content)
}

func (reply *watchedReply) inspectJSON(api string, data []byte) error {
	if api == ChatAPI {
		var chat struct {
			Choices []struct {
				Index   int
				Message reasoningFields
			}
		}
		if json.Unmarshal(data, &chat) != nil {
			return errWatchStream
		}

		for _, choice := range chat.Choices {
			if choice.Index == 0 && reply.inspect(choice.Message) {
				return errReasoningStalled
			}
		}
	} else {
		var response struct {
			Output []struct {
				Type    string
				Content []struct{ Text string }
				Summary []struct{ Text string }
			}
		}
		if json.Unmarshal(data, &response) != nil {
			return errWatchStream
		}

		for _, item := range response.Output {
			if item.Type != "reasoning" {
				continue
			}

			parts := item.Content
			if len(parts) == 0 {
				parts = item.Summary
			}

			for _, part := range parts {
				if reply.reason(part.Text) {
					return errReasoningStalled
				}
			}
		}
	}

	return nil
}

type chatFragment struct {
	Index int
	Delta struct {
		reasoningFields
		Refusal string
		Calls   []struct {
			Index int
			functionCall
		} `json:"tool_calls"`
		Function *loopFunction `json:"function_call"`
	}
	Finish string `json:"finish_reason"`
}

type chatAssembly struct {
	finish    string
	content   strings.Builder
	reasoning strings.Builder
	thinking  strings.Builder
	refusal   strings.Builder
	calls     map[int]*callParts
	legacy    *callParts
}

func (choice *chatAssembly) append(fragment chatFragment) {
	delta := fragment.Delta
	choice.content.WriteString(delta.Content)
	choice.reasoning.WriteString(delta.Reasoning)
	choice.thinking.WriteString(delta.ReasoningContent)
	choice.refusal.WriteString(delta.Refusal)
	if delta.Function != nil {
		if choice.legacy == nil {
			choice.legacy = &callParts{}
		}

		choice.legacy.call.Function.Name += delta.Function.Name
		choice.legacy.args.WriteString(delta.Function.Arguments)
	}

	for _, call := range delta.Calls {
		if choice.calls == nil {
			choice.calls = make(map[int]*callParts)
		}

		part := choice.calls[call.Index]
		if part == nil {
			part = &callParts{}
			choice.calls[call.Index] = part
		}

		part.call.ID = cmp.Or(call.ID, part.call.ID)
		part.call.Type = cmp.Or(call.Type, part.call.Type, "function")
		part.call.Function.Name += call.Function.Name
		part.args.WriteString(call.Function.Arguments)
	}
}

func (choice *chatAssembly) message() map[string]any {
	message := map[string]any{"role": "assistant", "content": nil}
	for name, text := range map[string]string{
		"content": choice.content.String(), "reasoning": choice.reasoning.String(),
		"reasoning_content": choice.thinking.String(), "refusal": choice.refusal.String(),
	} {
		if text != "" {
			message[name] = text
		}
	}

	if choice.legacy != nil {
		message["function_call"] = map[string]string{"name": choice.legacy.call.Function.Name, "arguments": choice.legacy.args.String()}
	}

	if len(choice.calls) > 0 {
		calls := make([]functionCall, 0, len(choice.calls))
		for _, index := range slices.Sorted(maps.Keys(choice.calls)) {
			part := choice.calls[index]
			part.call.Function.Arguments = part.args.String()
			calls = append(calls, part.call)
		}

		message["tool_calls"] = calls
	}

	return message
}

func (reply *watchedReply) read(response *http.Response, api string, stream bool, settings Runtime) ([]byte, error) {
	limit := int64(settings.ReplyBytes)
	reader := &io.LimitedReader{R: response.Body, N: limit + 1}
	if !strings.HasPrefix(response.Header.Get("Content-Type"), "text/event-stream") {
		data, err := io.ReadAll(reader)
		if err != nil || reader.N == 0 {
			return nil, errWatchStream
		}

		if reply.reasoningWatch != nil {
			if err := reply.inspectJSON(api, data); err != nil {
				return nil, err
			}

			if reply.endWord() {
				return nil, errReasoningStalled
			}
		}

		if reply.guard != nil && reply.guard.inspect(data) {
			return nil, errResponseLoop
		}

		return data, nil
	}

	var raw bytes.Buffer
	var source io.Reader = reader
	if stream {
		source = io.TeeReader(reader, &raw)
	}

	choices := make(map[int]*chatAssembly)
	metadata := make(map[string]json.RawMessage)
	var terminal json.RawMessage
	for event, err := range sse.Read(source, &sse.ReadConfig{MaxEventSize: int(settings.EventBytes)}) {
		if err != nil || reader.N == 0 {
			return nil, errWatchStream
		}

		if event.Data == "[DONE]" {
			break
		}

		data := []byte(event.Data)
		if api == ResponsesAPI {
			var part struct {
				Type  string
				Error *json.RawMessage
				Item  struct {
					Type string
				}
				Delta    json.RawMessage
				Response json.RawMessage
			}
			if json.Unmarshal(data, &part) != nil {
				return nil, errWatchStream
			}

			if event.Type == "error" || part.Type == "error" || part.Error != nil {
				if parseProviderFailure(data).insufficientQuota() {
					return nil, errInsufficientQuota
				}

				return nil, errWatchStream
			}

			part.Type = cmp.Or(part.Type, event.Type)
			reply.progress.responseOutput(part.Type, part.Item.Type)
			switch part.Type {
			case "response.reasoning_text.delta", "response.reasoning_summary_text.delta":
				if reply.reasoningWatch == nil {
					continue
				}

				var text string
				if json.Unmarshal(part.Delta, &text) != nil {
					return nil, errWatchStream
				}

				reply.sawDelta = true
				if reply.reason(text) {
					return nil, errReasoningStalled
				}
			case "response.completed", "response.incomplete", "response.failed":
				terminal = part.Response
				if part.Type == "response.failed" && parseProviderFailure(terminal).insufficientQuota() {
					return nil, errInsufficientQuota
				}

				if reply.reasoningWatch != nil && !reply.sawDelta {
					if err := reply.inspectJSON(api, terminal); err != nil {
						return nil, err
					}
				}
			}

			continue
		}

		var chunk struct {
			Choices []chatFragment
			Error   json.RawMessage
			Groq    groqStreamFields `json:"x_groq"`
		}
		if json.Unmarshal(data, &chunk) != nil || chunk.Groq.Error != "" {
			return nil, errWatchStream
		}

		if chunk.Error != nil && string(chunk.Error) != "null" {
			if parseProviderFailure(chunk.Error).insufficientQuota() {
				return nil, errInsufficientQuota
			}

			return nil, errWatchStream
		}

		if !stream {
			var fields map[string]json.RawMessage
			if json.Unmarshal(data, &fields) != nil {
				return nil, errWatchStream
			}

			for _, key := range []string{"id", "created", "model", "system_fingerprint", "service_tier", "usage", "timings"} {
				if field := fields[key]; field != nil && string(field) != "null" {
					metadata[key] = field
				}
			}

			if usage := chunk.Groq.Usage; metadata["usage"] == nil && usage != nil && string(usage) != "null" {
				metadata["usage"] = usage
			}
		}

		for _, fragment := range chunk.Choices {
			if reply.reasoningWatch != nil && fragment.Index == 0 && reply.inspect(fragment.Delta.reasoningFields) {
				return nil, errReasoningStalled
			}

			if fragment.Index == 0 && reply.progress != nil {
				delta := fragment.Delta
				if reply.thinking && !reply.answered {
					reply.progress.output("reasoning")
				} else {
					reply.progress.chatOutput(delta.reasoningFields, delta.Refusal, len(delta.Calls) > 0 || delta.Function != nil)
				}
			}

			choice := choices[fragment.Index]
			if choice == nil {
				choice = &chatAssembly{}
				choices[fragment.Index] = choice
			}

			if !stream {
				choice.append(fragment)
			}

			choice.finish = cmp.Or(fragment.Finish, choice.finish)
		}

		if reply.guard != nil && reply.guard.inspect(data) {
			return nil, errResponseLoop
		}
	}

	if reader.N == 0 || (api == ResponsesAPI && len(terminal) == 0) || (api == ChatAPI && len(choices) == 0) {
		return nil, errWatchStream
	}

	var output []map[string]any
	for _, index := range slices.Sorted(maps.Keys(choices)) {
		choice := choices[index]
		if choice.finish == "" {
			return nil, errWatchStream
		}

		if !stream {
			output = append(output, map[string]any{"index": index, "message": choice.message(), "finish_reason": choice.finish})
		}
	}

	if reply.reasoningWatch != nil && reply.endWord() {
		return nil, errReasoningStalled
	}

	if stream {
		return raw.Bytes(), nil
	}

	response.Header.Set("Content-Type", "application/json")
	if api == ResponsesAPI {
		return terminal, nil
	}

	metadata["object"], metadata["choices"] = json.RawMessage(`"chat.completion"`), planJSON(output)
	return json.Marshal(metadata)
}

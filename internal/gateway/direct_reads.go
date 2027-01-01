package gateway

import (
	"bytes"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"io"
	"slices"
	"strings"
	"time"
)

type directReads struct {
	policy   ReadLoopPolicy
	reader   fileReader
	window   readWindow
	timeline *readTimeline
	api      string
	limit    int
	held     bytes.Buffer
	parts    []*callParts
	index    map[[2]int]*callParts
	id       string
	prefix   responsePrefix
	complete bool
}

type callParts struct {
	call functionCall
	args strings.Builder
}

type readTimeline struct {
	history  *classificationHistory
	prefix   historyKey
	workflow string
}

func (gateway *router) readTimeline(api, identity string) *readTimeline {
	return &readTimeline{history: gateway.historyFor(identity), prefix: sha256.Sum256([]byte(api))}
}

func (timeline *readTimeline) batch(calls []functionCall) historyKey {
	digest := sha256.New()
	digest.Write(timeline.prefix[:])
	for _, call := range calls {
		io.WriteString(digest, call.ID)
		io.WriteString(digest, readFingerprint(call))
	}

	digest.Sum(timeline.prefix[:0])
	return timeline.prefix
}

type readReplay struct {
	turns   []planTurn
	seconds []int64
	first   int
	now     int64
}

func replayReads(turns []planTurn, timeline *readTimeline) readReplay {
	start := len(turns)
	for start > 0 && turns[start-1].Role != "user" {
		start--
	}

	replay := readReplay{turns: turns[start:], now: time.Now().Unix()}
	if timeline == nil {
		return replay
	}

	if start > 0 {
		timeline.prefix = sha256.Sum256(planJSON([]any{timeline.prefix, userRequest(turnText(turns[start-1]))}))
	}

	keys := make([]historyKey, len(replay.turns))
	last := -1
	for index, turn := range replay.turns {
		if turn.Role == "assistant" && len(turn.ToolCalls) != 0 {
			keys[index] = timeline.batch(turn.ToolCalls)
			last = index
		}
	}

	if last >= 0 {
		replay.seconds, replay.first = timeline.readSeconds(keys[:last+1], replay.now)
	} else if timeline.workflow == classifyRouting {
		timeline.workflow = ""
	}

	return replay
}

func (timeline *readTimeline) issued(calls []functionCall, second int64) {
	if timeline == nil || len(calls) == 0 {
		return
	}

	key := timeline.batch(calls)
	timeline.history.mu.Lock()
	defer timeline.history.mu.Unlock()
	timeline.history.rememberReadLocked(key, readIssue{second: second, workflow: timeline.workflow})
}

func (gateway *router) directReads(api, identity, workflow string, body map[string]json.RawMessage) *directReads {
	policy := gateway.readLoop
	names := policy.activeTools()
	if len(names) == 0 || string(body["tool_choice"]) == `"none"` {
		return nil
	}

	names = slices.Concat(names, policy.ShellTools, policy.EditTools)
	type toolName struct {
		Name     string
		Function struct{ Name string }
	}
	var tools []toolName
	if json.Unmarshal(body["tools"], &tools) != nil || !slices.ContainsFunc(tools, func(tool toolName) bool {
		return matchesTool(names, tool.Function.Name) || matchesTool(names, tool.Name)
	}) {
		return nil
	}

	turns, _ := plannerTurns(api, body)
	timeline := gateway.readTimeline(api, identity)
	if workflow != directFlow {
		timeline.workflow = workflow
	}

	replay := replayReads(turns, timeline)
	policy = gateway.readPolicy(timeline.workflow)
	window := policy.history(replay)
	guard := &directReads{policy: policy, api: api, window: window, timeline: timeline}
	if definitions, err := plannerTools(api, body["tools"]); err == nil && (body["n"] == nil || string(body["n"]) == "1") {
		guard.reader = policy.reader(definitions, body["tool_choice"])
	}

	notice := guard.reader.hint
	if window.exhausted(policy) {
		notice = strings.TrimSpace(notice + "\n" + policy.notice(window.Total >= policy.MaxReads))
	} else if *policy.MaxSequential > 0 && window.Paging.Pages >= *policy.MaxSequential {
		notice = strings.TrimSpace(notice + "\n" + policy.pageNotice())
	}

	if notice == "" {
		return guard
	}

	if api == ChatAPI {
		var messages []json.RawMessage
		if json.Unmarshal(body["messages"], &messages) == nil {
			body["messages"] = planJSON(append(messages, planJSON(textTurn("system", notice))))
		}
	} else {
		var instructions string
		if body["instructions"] == nil || json.Unmarshal(body["instructions"], &instructions) == nil {
			body["instructions"] = planJSON(strings.TrimSpace(instructions + "\n" + notice))
		}
	}

	return guard
}

func (guard *directReads) filter(calls []functionCall, activity *requestLog) *planTurn {
	pending := make([]pendingCall, len(calls))
	for index, call := range calls {
		pending[index].Call = call
	}

	var changed bool
	if guard.complete && activity.stage != "stream_error" && activity.stage != "interrupted" {
		pending, changed = guard.reader.batch(guard.policy, pending, activity)
	}

	var allowed []functionCall
	second := time.Now().Unix()
	for _, item := range pending {
		call := item.Call
		if denial := guard.window.screen(guard.policy, call, &guard.window.callerReads, second); denial.message != "" {
			activity.denyTool(guard.policy, call, denial)
			continue
		}

		allowed = append(allowed, call)
	}

	if !changed && len(allowed) == len(calls) {
		if guard.complete {
			guard.timeline.issued(allowed, second)
		}

		return nil
	}

	reply := planTurn{Role: "assistant", ToolCalls: allowed}
	if len(allowed) == 0 || !guard.complete || activity.stage == "stream_error" || slices.ContainsFunc(allowed, func(call functionCall) bool {
		return call.ID == "" || call.Function.Name == "" || !json.Valid([]byte(call.Function.Arguments))
	}) {
		reply = textTurn("assistant", activity.stopReply(guard.policy))
	}

	guard.timeline.issued(reply.ToolCalls, second)
	return &reply
}

type responseTool struct {
	Type, Name, Arguments, Status string
	CallID                        string `json:"call_id"`
}

func (item responseTool) call() functionCall {
	call := functionCall{ID: item.CallID, Type: "function"}
	call.Function.Name, call.Function.Arguments = item.Name, item.Arguments
	return call
}

func (guard *directReads) inspect(data []byte, activity *requestLog) *planTurn {
	if guard.api == ResponsesAPI {
		var response struct {
			Output []responseTool
			Status string
		}
		if json.Unmarshal(data, &response) != nil {
			return nil
		}

		guard.complete = response.Status == "completed"
		var calls []functionCall
		for _, item := range response.Output {
			if item.Type == "function_call" {
				if item.Status != "" && item.Status != "completed" {
					guard.complete = false
				}

				calls = append(calls, item.call())
			}
		}

		return guard.filter(calls, activity)
	}

	var response struct {
		Choices []struct {
			Message planTurn
			Finish  string `json:"finish_reason"`
		}
	}
	if json.Unmarshal(data, &response) == nil {
		if len(response.Choices) != 1 {
			guard.reader = fileReader{}
		}

		for _, choice := range response.Choices {
			guard.complete = choice.Finish == "tool_calls" || choice.Finish == "stop"
			if reply := guard.filter(choice.Message.ToolCalls, activity); reply != nil {
				return reply
			}
		}
	}

	return nil
}

func (guard *directReads) replaceTools(data []byte, calls []functionCall) []byte {
	var envelope map[string]json.RawMessage
	if len(calls) == 0 || json.Unmarshal(data, &envelope) != nil {
		return nil
	}

	if guard.api == ChatAPI {
		var choices []map[string]json.RawMessage
		var message map[string]json.RawMessage
		if json.Unmarshal(envelope["choices"], &choices) != nil || len(choices) != 1 || json.Unmarshal(choices[0]["message"], &message) != nil || message == nil {
			return nil
		}

		message["tool_calls"] = planJSON(calls)
		choices[0]["message"] = planJSON(message)
		envelope["choices"] = planJSON(choices)
		return planJSON(envelope)
	}

	var output []map[string]json.RawMessage
	if json.Unmarshal(envelope["output"], &output) != nil {
		return nil
	}

	kept := output[:0]
	for _, item := range output {
		if string(item["type"]) == `"function_call"` {
			var id string
			if len(calls) == 0 || json.Unmarshal(item["call_id"], &id) != nil || calls[0].ID != id {
				continue
			}

			item["name"] = planJSON(calls[0].Function.Name)
			item["arguments"] = planJSON(calls[0].Function.Arguments)
			calls = calls[1:]
		}

		kept = append(kept, item)
	}

	envelope["output"] = planJSON(kept)
	return planJSON(envelope)
}

func (guard *directReads) part(choice, index int) *callParts {
	key := [2]int{choice, index}
	if part := guard.index[key]; part != nil {
		return part
	}

	if guard.index == nil {
		guard.index = make(map[[2]int]*callParts)
	}

	part := &callParts{}
	guard.index[key] = part
	guard.parts = append(guard.parts, part)
	return part
}

func (guard *directReads) fragment(data []byte) {
	if guard.api == ResponsesAPI {
		var event struct {
			Type, Arguments string
			Index           int `json:"output_index"`
			Sequence        int `json:"sequence_number"`
			Item            responseTool
			Delta           json.RawMessage
			Response        struct {
				ID, Status string
				Output     []json.RawMessage
			}
		}
		if json.Unmarshal(data, &event) != nil {
			return
		}

		switch event.Type {
		case "response.output_item.added", "response.output_item.done":
			if event.Item.Type == "function_call" {
				guard.part(0, event.Index).call = event.Item.call()
			} else if len(guard.parts) > 0 {
				guard.reader = fileReader{}
			}
		case "response.function_call_arguments.delta":
			var delta string
			if json.Unmarshal(event.Delta, &delta) == nil {
				guard.part(0, event.Index).args.WriteString(delta)
			}
		case "response.function_call_arguments.done":
			guard.part(0, event.Index).call.Function.Arguments = event.Arguments
		case "response.completed":
			guard.complete = event.Response.Status == "completed"
			for index, raw := range event.Response.Output {
				var item responseTool
				if json.Unmarshal(raw, &item) == nil && item.Type == "function_call" {
					if item.Status != "" && item.Status != "completed" {
						guard.complete = false
					}

					guard.part(0, index).call = item.call()
				} else if index < guard.prefix.count {
					guard.prefix.items = append(guard.prefix.items, raw)
				}
			}
		}

		if len(guard.parts) == 0 {
			guard.prefix.sequence = event.Sequence + 1
			if event.Response.ID != "" {
				guard.prefix.id = event.Response.ID
			}

			if event.Type == "response.output_item.done" {
				guard.prefix.count++
			}
		}

		return
	}

	var event struct {
		ID      string
		Choices []struct {
			Index  int
			Finish string `json:"finish_reason"`
			Delta  struct {
				Content json.RawMessage `json:"content"`
				Calls   []struct {
					functionCall
					Index *int
				} `json:"tool_calls"`
			}
		}
	}
	if json.Unmarshal(data, &event) != nil {
		return
	}

	if event.ID != "" {
		guard.id = event.ID
	}

	for _, choice := range event.Choices {
		content := string(choice.Delta.Content)
		holding := len(guard.parts) > 0 || len(choice.Delta.Calls) > 0
		if choice.Index != 0 || holding && content != "" && content != "null" && content != `""` {
			guard.reader = fileReader{}
		}

		if choice.Finish != "" {
			guard.complete = choice.Index == 0 && (choice.Finish == "tool_calls" || choice.Finish == "stop")
		}

		for index, delta := range choice.Delta.Calls {
			if delta.Index != nil {
				index = *delta.Index
			}

			part := guard.part(choice.Index, index)
			if delta.ID != "" {
				part.call.ID, part.call.Type = delta.ID, "function"
			}

			part.call.Function.Name += delta.Function.Name
			part.args.WriteString(delta.Function.Arguments)
		}
	}
}

func (guard *directReads) hold(frame *bytes.Buffer) error {
	if len(guard.parts) == 0 {
		return nil
	}

	if frame.Len() > guard.limit-guard.held.Len() {
		return errors.New("tool stream exceeds runtime.reply_bytes")
	}

	_, err := frame.WriteTo(&guard.held)
	return err
}

func (guard *directReads) flush(dest io.Writer, activity *requestLog) error {
	calls := make([]functionCall, 0, len(guard.parts))
	for _, part := range guard.parts {
		call := part.call
		if call.Function.Arguments == "" {
			call.Function.Arguments = part.args.String()
		}

		calls = append(calls, call)
	}

	if replacement := guard.filter(calls, activity); replacement != nil {
		if guard.api == ResponsesAPI {
			sendPlanResponse(activity, true, *replacement, guard.prefix)
		} else {
			writePlanChat(activity, true, *replacement, guard.id)
		}

		return nil
	}

	_, err := guard.held.WriteTo(dest)
	return err
}

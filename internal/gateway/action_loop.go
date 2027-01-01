package gateway

import (
	"encoding/json"
	"slices"
	"strconv"
	"strings"
)

type actionHistory []string

func (history *actionHistory) admit(call functionCall, args map[string]json.RawMessage, limit, capacity int) bool {
	call.Function.Arguments = string(planJSON(args))
	key := readFingerprint(call)
	entries := *history
	if len(entries) > capacity {
		entries = entries[len(entries)-capacity:]
	}

	for _, previous := range entries {
		if previous != key {
			continue
		}

		limit--
		if limit == 0 {
			return false
		}
	}

	if len(entries) == capacity {
		entries = entries[1:]
	}

	*history = append(entries, key)
	return true
}

func actionArguments(call functionCall) map[string]json.RawMessage {
	var args map[string]json.RawMessage
	if json.Unmarshal([]byte(call.Function.Arguments), &args) != nil {
		return nil
	}

	for _, key := range []string{"explanation", "goal", "description"} {
		delete(args, key)
	}

	return args
}

func sameReplacement(args map[string]json.RawMessage) bool {
	for _, pair := range [][2]string{{"oldString", "newString"}, {"old_string", "new_string"}} {
		var oldText, newText *string
		if json.Unmarshal(args[pair[0]], &oldText) == nil && json.Unmarshal(args[pair[1]], &newText) == nil && oldText != nil && newText != nil && *oldText == *newText {
			return true
		}
	}

	return false
}

func unchangedPatch(patch string) bool {
	body, begin := strings.CutPrefix(patch, "*** Begin Patch\n")
	body, end := strings.CutSuffix(strings.TrimSuffix(body, "\n"), "\n*** End Patch")
	if !begin || !end {
		return false
	}

	var removed, added []string
	var update bool
	for line := range strings.SplitSeq(body, "\n") {
		switch {
		case strings.HasPrefix(line, "-"):
			removed = append(removed, line[1:])
			continue

		case strings.HasPrefix(line, "+"):
			added = append(added, line[1:])
			continue

		case strings.HasPrefix(line, "*** Update File: "):
			update = true

		case !strings.HasPrefix(line, " ") && !strings.HasPrefix(line, "@@") && line != "" && line != "*** End of File":
			return false
		}

		if !slices.Equal(removed, added) {
			return false
		}

		removed, added = removed[:0], added[:0]
	}

	return update && slices.Equal(removed, added)
}

func normalizeEdit(args map[string]json.RawMessage) bool {
	var replacements []map[string]json.RawMessage
	if json.Unmarshal(args["replacements"], &replacements) == nil && len(replacements) > 0 {
		unchanged := true
		for _, replacement := range replacements {
			delete(replacement, "explanation")
			if !sameReplacement(replacement) {
				unchanged = false
			}
		}

		args["replacements"] = planJSON(replacements)
		return unchanged
	}

	for _, field := range []string{"input", "patch"} {
		var patch string
		if json.Unmarshal(args[field], &patch) == nil && strings.HasPrefix(patch, "*** Begin Patch") {
			patch = strings.ReplaceAll(patch, "\r\n", "\n")
			args[field] = planJSON(strings.TrimSuffix(patch, "\n"))
			return unchangedPatch(patch)
		}
	}

	return sameReplacement(args)
}

func (window *readWindow) checkEdit(policy ReadLoopPolicy, call functionCall) string {
	if *policy.MaxIdenticalEdits == 0 {
		return ""
	}

	args := actionArguments(call)
	if len(args) == 0 {
		return ""
	}

	if normalizeEdit(args) || !window.Edits.admit(call, args, *policy.MaxIdenticalEdits, policy.ActionHistory) {
		return policy.EditNotice
	}

	return ""
}

func (window *readWindow) editResult(policy ReadLoopPolicy, output json.RawMessage) bool {
	text := strings.TrimSpace(turnText(planTurn{Content: output}))
	if text == "" || policy.editFailure.MatchString(text) {
		return false
	}

	var result struct {
		Changed, Success *bool
		IsError          bool
	}
	if strings.HasPrefix(text, "{") && json.Unmarshal([]byte(text), &result) == nil &&
		(result.IsError || result.Changed != nil && !*result.Changed || result.Success != nil && !*result.Success) {
		return false
	}

	*window = readWindow{Edits: window.Edits, BackgroundStarts: window.BackgroundStarts}
	return true
}

func (window *readWindow) checkCommand(policy ReadLoopPolicy, call functionCall) string {
	args := actionArguments(call)
	if len(args) == 0 {
		return ""
	}

	var mode string
	_ = json.Unmarshal(args["mode"], &mode)
	background := strings.EqualFold(mode, "async") || string(args["isBackground"]) == "true" || string(args["is_background"]) == "true"
	if background && *policy.MaxBackgroundStarts >= 0 && window.BackgroundStarts >= *policy.MaxBackgroundStarts {
		return policy.BackgroundNotice
	}

	if *policy.MaxIdenticalCommands > 0 {
		for _, key := range []string{"mode", "isBackground", "is_background", "timeout", "timeout_ms"} {
			delete(args, key)
		}

		if args["cmd"] != nil && args["command"] == nil {
			args["command"] = args["cmd"]
			delete(args, "cmd")
		}

		if command := args["command"]; command != nil {
			var text string
			if json.Unmarshal(command, &text) == nil {
				args["command"] = planJSON(strings.TrimSpace(text))
			}
		}

		if !window.Commands.admit(call, args, *policy.MaxIdenticalCommands, policy.ActionHistory) {
			return policy.CommandNotice
		}
	}

	if background {
		window.BackgroundStarts++
	}

	return ""
}

func (activity *requestLog) denyTool(policy ReadLoopPolicy, call functionCall, denial toolDenial) {
	activity.lastDenial = denial
	switch {
	case denial.rule != "":
		activity.readsDenied++
	case matchesTool(policy.EditTools, call.Function.Name):
		activity.editsDenied++
	default:
		activity.commandsDenied++
	}
}

func (activity *requestLog) deniedCalls() int {
	return activity.readsDenied + activity.editsDenied + activity.commandsDenied
}

func (activity *requestLog) stopReply(policy ReadLoopPolicy) string {
	denial := activity.lastDenial
	if denial.rule == "" {
		return policy.ActionStopReply
	}

	matches := denial.matches
	if matches != "" {
		matches = " " + matches
	}

	return strings.NewReplacer(
		"{rule}", denial.rule,
		"{limit}", strconv.Itoa(denial.limit),
		"{matches}", matches,
	).Replace(policy.StopReply)
}

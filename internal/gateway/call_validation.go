package gateway

import (
	"encoding/json"
	jsonv2 "encoding/json/v2"
	"errors"
	"slices"
	"strings"

	"github.com/google/jsonschema-go/jsonschema"
)

var errInvalidBatch = errors.New("invalid or unavailable model function call")

func validCallBatch(calls []functionCall, finish string) bool {
	if len(calls) == 0 {
		return finish != "tool_calls"
	}

	if finish != "tool_calls" && finish != "stop" {
		return false
	}

	seen := make(map[string]bool, len(calls))
	for _, call := range calls {
		if strings.TrimSpace(call.ID) == "" || seen[call.ID] || call.Type != "function" ||
			strings.TrimSpace(call.Function.Name) == "" || !objectArguments(call.Function.Arguments) {
			return false
		}

		seen[call.ID] = true
	}

	return true
}

func objectArguments(raw string) bool {
	var object map[string]json.RawMessage
	return jsonv2.Unmarshal([]byte(raw), &object) == nil && object != nil
}

func (spec functionSpec) acceptsArguments(args string) bool {
	var object map[string]any
	if jsonv2.Unmarshal([]byte(args), &object) != nil || object == nil {
		return false
	}

	if len(spec.Parameters) == 0 {
		return true
	}

	var schema jsonschema.Schema
	if json.Unmarshal(spec.Parameters, &schema) != nil {
		return false
	}

	// A nil loader permits references within this definition, never remote fetches.
	resolved, err := schema.Resolve(nil)
	return err == nil && resolved.Validate(object) == nil
}

func validPlannedCalls(body map[string]json.RawMessage, calls []functionCall) bool {
	if len(calls) == 0 {
		return true
	}

	var tools []planTool
	if json.Unmarshal(body["tools"], &tools) != nil {
		return false
	}

	plan := planState{Options: body, Tools: tools}
	for _, call := range calls {
		if internalCall(call) && !slices.ContainsFunc(tools, func(tool planTool) bool { return tool.Function.Name == call.Function.Name }) {
			return false
		}

		if !internalCall(call) && !plan.acceptsQueued(call) {
			return false
		}
	}

	return true
}

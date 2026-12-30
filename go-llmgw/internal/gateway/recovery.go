package gateway

import (
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"regexp"
	"slices"
	"strconv"
	"strings"

	"github.com/heucuva/go-llmgw/internal/documents"
)

const sessionLength = 8

var (
	issuedDocumentID = regexp.MustCompile(`^[A-Z2-7]{26,}$`)
	errRecoveryReply = errors.New("missing public handoff history")
)

type handoff struct {
	id    string
	scope string
}

func newHandoff(owner, api, id, session string, count int) handoff {
	const scopeBytes = 8
	size := strconv.Itoa(count)
	digest := sha256.Sum256(planJSON([]string{owner, api, id, session, size}))
	return handoff{id: id, scope: size + "_" + session + base64.RawURLEncoding.EncodeToString(digest[:scopeBytes])}
}

func (batch handoff) callID(index int) string {
	id := callPrefix + batch.id + "_" + strconv.Itoa(index)
	if batch.scope != "" {
		id += "_" + batch.scope
	}

	return id
}

func (gateway *router) recoverHandoff(plan *planState, owner, id string, outputs map[string]json.RawMessage) (*planState, error) {
	if !issuedDocumentID.MatchString(id) || len(outputs) == 0 {
		return nil, documents.ErrMissing
	}

	prefix := callPrefix + id + "_"
	last := plan.Messages[len(plan.Messages)-1].ToolCallID
	batch := handoff{id: id}
	count := len(outputs)
	if _, scope, scoped := strings.Cut(strings.TrimPrefix(last, prefix), "_"); scoped {
		size, tag, ok := strings.Cut(scope, "_")
		expected, err := strconv.Atoi(size)
		if !ok || err != nil || expected < len(outputs) || len(tag) < sessionLength || tag[:sessionLength] == gateway.session {
			return nil, documents.ErrMissing
		}

		count = expected
		batch = newHandoff(owner, plan.API, id, tag[:sessionLength], count)
	}

	incomplete := count != len(outputs)
	for key := range outputs {
		position, _, _ := strings.Cut(strings.TrimPrefix(key, prefix), "_")
		index, err := strconv.Atoi(position)
		if err != nil || index < 0 || key != batch.callID(index) || (batch.scope != "" && index >= count) {
			return nil, documents.ErrMissing
		}

		incomplete = incomplete || index >= len(outputs)
	}

	if !gateway.documents.BeginRecovery(id) {
		return nil, documents.ErrMissing
	}

	if gateway.planning.MissingToolState == "reply" || incomplete || !plan.completeHistory(len(outputs)) {
		gateway.documents.EndRecovery(id, "")
		return nil, errRecoveryReply
	}

	for _, call := range plan.Messages[len(plan.Messages)-len(outputs)-1].ToolCalls {
		name := gateway.planning.preview(call.Function.Name)
		if !slices.Contains(plan.ReturnedTools, name) {
			plan.ReturnedTools = append(plan.ReturnedTools, name)
		}
	}

	plan.recoveryID = id
	plan.Messages = append([]planTurn{textTurn("system", gateway.planning.RecoveryPrompt)}, plan.Messages...)
	return plan, nil
}

func (plan *planState) completeHistory(outputs int) bool {
	lastCall := len(plan.Messages) - outputs - 1
	if lastCall < 1 || len(plan.Messages[lastCall].ToolCalls) != outputs {
		return false
	}

	var hasUser bool
	var outstanding int
	pending := make(map[string]bool)
	for _, turn := range plan.Messages {
		if turn.Role == "tool" {
			if !pending[turn.ToolCallID] || len(turn.ToolCalls) != 0 || len(turn.Content) == 0 {
				return false
			}

			if turn.Content[0] != '"' && (turn.Content[0] != '[' || turnText(turn) == "") {
				return false
			}

			pending[turn.ToolCallID] = false
			outstanding--
			continue
		}

		if outstanding != 0 || turn.ToolCallID != "" || (len(turn.ToolCalls) > 0 && turn.Role != "assistant") {
			return false
		}

		switch turn.Role {
		case "user":
			hasUser = userRequest(turnText(turn)) != ""
		case "system", "developer", "assistant":
		default:
			return false
		}

		for _, call := range turn.ToolCalls {
			name := strings.TrimSpace(call.Function.Name)
			if _, seen := pending[call.ID]; seen || call.Type != "function" || call.ID == "" || name == "" || strings.HasPrefix(name, "llmgw_") {
				return false
			}

			arguments := strings.TrimSpace(call.Function.Arguments)
			if !strings.HasPrefix(arguments, "{") || !json.Valid([]byte(arguments)) {
				return false
			}

			pending[call.ID] = true
			outstanding++
		}
	}

	return hasUser && outstanding == 0
}

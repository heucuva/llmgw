package gateway

import (
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"regexp"
	"slices"
	"strconv"
	"strings"

	"github.com/heucuva/llmgw/internal/documents"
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

func deliveryKey(api string, body map[string]json.RawMessage, control planControl) string {
	digest := sha256.Sum256(planJSON([]any{api, control.mode, control.concurrent, control.queued, body}))
	return base64.RawURLEncoding.EncodeToString(digest[:])
}

type deliveryWriter struct {
	http.ResponseWriter
	failed bool
	bytes  int
}

func (writer *deliveryWriter) Write(data []byte) (int, error) {
	if writer.failed {
		return 0, io.ErrClosedPipe
	}

	written, err := writer.ResponseWriter.Write(data)
	writer.bytes += written
	if err != nil || written != len(data) {
		writer.failed = true
	}

	return written, err
}

func (writer *deliveryWriter) FlushError() error {
	err := http.NewResponseController(writer.ResponseWriter).Flush()
	if err != nil && !errors.Is(err, http.ErrNotSupported) {
		writer.failed = true
	}

	return err
}

func (gateway *router) deliverContinuation(req *http.Request, owner, api string, body map[string]json.RawMessage, control planControl, activity *requestLog, turn planTurn) {
	writer := &deliveryWriter{ResponseWriter: activity}
	if req.Context().Err() != nil {
		writer.failed = true
	} else if activity.status != 0 {
		writePlanBody(writer, api, true, turn)
	} else {
		stream := string(body["stream"]) == "true"
		sendPlan(writer, api, stream, turn)
		if !stream {
			writer.FlushError()
		}
	}

	if !writer.failed {
		return
	}

	activity.stage, activity.incomplete = "interrupted", true
	if len(turn.ToolCalls) != 0 && writer.bytes != 0 {
		activity.plannerError = "tool delivery interrupted after writing began"
		return
	}

	if err := gateway.documents.MarkUndelivered(owner, activity.deliveryID, deliveryKey(api, body, control)); err != nil {
		activity.plannerError = "could not retain interrupted delivery"
		return
	}

	activity.plannerError = "interrupted delivery saved for retry"
}

func (gateway *router) undelivered(owner, api string, body map[string]json.RawMessage, control planControl, activity *requestLog) (planTurn, bool) {
	id, data, err := gateway.documents.TakeUndelivered(owner, deliveryKey(api, body, control))
	if err != nil {
		return planTurn{}, false
	}
	defer clear(data)

	var plan planState
	if json.Unmarshal(data, &plan) != nil || plan.API != api || len(plan.Messages) == 0 || (plan.Checkpoint && plan.CheckpointReply == "") {
		return planTurn{}, false
	}

	if plan.Run != nil {
		if gateway.registry == nil {
			return planTurn{}, false
		}

		plan.flow = gateway.registry.definitions[plan.Workflow]
		if plan.flow == nil || plan.flow.signature != plan.Run.Signature {
			return planTurn{}, false
		}
	}

	if plan.Checkpoint {
		activity.Header().Set(ResumeHeader, id)
	}

	activity.deliveryID, activity.recovery = id, "redeliver"
	plan.savedID = id
	plan.responseHeaders(activity.Header())
	plan.snapshotHeader(activity.Header())
	return plan.publicReply(owner, gateway.session), true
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

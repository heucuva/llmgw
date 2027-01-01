package gateway

import (
	"crypto/rand"
	"encoding/json"
	"io"
	"net/http"
	"strings"
	"time"

	"github.com/heucuva/llmgw/internal/apikey"
	"github.com/heucuva/llmgw/internal/codec"
)

const (
	sessionHeader         = "X-LLMGW-Session"
	sessionResponsePrefix = "resp_"
)

func sessionOpenAIInput(api string, body map[string]json.RawMessage) (string, string, bool) {
	var previous string
	for name, value := range body {
		switch name {
		case "model", "temperature", "top_p":
		case "user":
			delete(body, name)
		case "stream", "store":
			if name == "stream" && string(value) != "false" || name == "store" && string(value) != "true" {
				return "", "", false
			}
		case "messages", "max_tokens", "max_completion_tokens":
			if api != ChatAPI {
				return "", "", false
			}
		case "input", "max_output_tokens":
			if api != ResponsesAPI {
				return "", "", false
			}
		case "instructions":
			var instructions string
			if api != ResponsesAPI || json.Unmarshal(value, &instructions) != nil {
				return "", "", false
			}
		case "previous_response_id":
			if api != ResponsesAPI || json.Unmarshal(value, &previous) != nil || string(value) != "null" && !apikey.ValidName(previous) {
				return "", "", false
			}

			delete(body, name)
		default:
			return "", "", false
		}
	}

	input := body["messages"]
	var text string
	if api == ResponsesAPI {
		input = body["input"]
		if json.Unmarshal(input, &text) == nil {
			return text, previous, strings.TrimSpace(text) != ""
		}
	}

	var messages []struct {
		Type    string `json:"type"`
		Role    string `json:"role"`
		Content string `json:"content"`
	}
	if codec.Decode(input, &messages) != nil || len(messages) != 1 || messages[0].Role != "user" ||
		messages[0].Type != "" && messages[0].Type != "message" {
		return "", "", false
	}

	text = messages[0].Content
	return text, previous, strings.TrimSpace(text) != ""
}

func sessionResponsesAnswer(data []byte) string {
	var result struct {
		Status string           `json:"status"`
		Error  *json.RawMessage `json:"error"`
		Output []struct {
			Type    string `json:"type"`
			Status  string `json:"status"`
			Role    string `json:"role"`
			Content []struct {
				Type string `json:"type"`
				Text string `json:"text"`
			} `json:"content"`
		} `json:"output"`
	}
	if json.Unmarshal(data, &result) != nil || result.Status != "completed" || result.Error != nil {
		return ""
	}

	var text strings.Builder
	for _, message := range result.Output {
		if message.Type != "message" || message.Role != "assistant" || len(message.Content) == 0 ||
			message.Status != "" && message.Status != "completed" {
			return ""
		}

		for _, part := range message.Content {
			if part.Type != "output_text" {
				return ""
			}

			text.WriteString(part.Text)
		}
	}

	return text.String()
}

func (handler *Handler) sessionOpenAI(out http.ResponseWriter, req *http.Request) {
	api := strings.TrimPrefix(req.URL.Path, "/v1/")
	id := req.Header.Get(sessionHeader)
	if api != ChatAPI && api != ResponsesAPI || len(req.Header.Values(sessionHeader)) != 1 || !apikey.ValidName(id) ||
		req.Context().Value(messagesRequestKey{}) != nil || !directInferenceHeaders(req.Header) {
		listenerError(out, req, http.StatusBadRequest, "expected a single session ID on a direct Chat or Responses request")
		return
	}

	entry, _ := req.Context().Value(identityKey{}).(apikey.Entry)
	permissions := handler.router.permissions
	if handler.config.Sessions == nil || !permissions.allows(entry.Username, scopeSessionRead) || !permissions.allows(entry.Username, scopeSessionWrite) {
		writeError(out, http.StatusForbidden, "session access denied")
		return
	}

	data, err := io.ReadAll(http.MaxBytesReader(out, req.Body, int64(handler.router.workers.runtime.RequestBytes)))
	defer clear(data)
	if err != nil {
		writeError(out, http.StatusRequestEntityTooLarge, "session input too large")
		return
	}

	var body map[string]json.RawMessage
	if codec.Decode(data, &body) != nil {
		writeError(out, http.StatusBadRequest, "invalid session input")
		return
	}

	var model string
	user, previous, valid := sessionOpenAIInput(api, body)
	if !valid || json.Unmarshal(body["model"], &model) != nil || model == "" {
		writeError(out, http.StatusBadRequest, "expected session model, one new user text and non-streaming options; omit store or set it to true")
		return
	}

	turn := sessionTurn{ID: rand.Text(), User: user}
	var chat conversation
	var flight *sessionFlight
	err = handler.withSessions(entry, func(index sessionIndex, owner string, now time.Time, policy SessionPolicy) (bool, error) {
		session := index.Sessions[id]
		if session == nil || session.Owner != owner || session.Username != entry.Username {
			return false, errSessionMissing
		}

		chat = session.Conversation
		if chat.Parent != "" {
			return false, errChildReadOnly
		}

		if previous != "" && previous != session.ResponseID {
			return false, errSessionMissing
		}

		if (previous == "" || len(req.Header.Values("If-Match")) != 0) && !sessionMatch(req, chat) {
			return false, errSessionChanged
		}

		if chat.Archived || session.Pending != nil {
			return false, errTurnConflict
		}

		if model != chat.modelAlias() {
			return false, errAgentChanged
		}

		var claimErr error
		flight, claimErr = handler.claimSessionTurn(req.Context(), entry, chat, turn.ID, "", false, false)
		return false, claimErr
	})
	if flight != nil {
		defer handler.releaseSessionTurn(id, flight)
	}

	if err != nil {
		sessionError(out, err)
		return
	}

	field := "messages"
	if api == ResponsesAPI {
		field = "input"
	}

	body[field] = sessionMessages(chat, user)
	reply, status := handler.router.sessionGeneration(flight.ctx, api, model, body)
	defer clear(reply)
	if req.Context().Err() != nil {
		return
	}

	if flight.ctx.Err() != nil {
		writeError(out, http.StatusRequestTimeout, "session generation canceled")
		return
	}

	if status >= http.StatusBadRequest {
		writeError(out, status, "session generation failed; no turn saved")
		return
	}

	var result map[string]json.RawMessage
	if status != http.StatusOK || json.Unmarshal(reply, &result) != nil || result == nil {
		writeError(out, http.StatusBadGateway, "invalid session reply")
		return
	}

	var responseID string
	if api == ResponsesAPI {
		turn.Assistant = sessionResponsesAnswer(reply)
		responseID = sessionResponsePrefix + rand.Text()
		result["id"], result["store"] = planJSON(responseID), planJSON(true)
		result["previous_response_id"] = planJSON(nil)
		if previous != "" {
			result["previous_response_id"] = planJSON(previous)
		}
	} else {
		turn.Assistant, _ = sessionChatAnswer(reply, status)
		result["id"] = planJSON("chatcmpl-" + turn.ID)
	}

	if strings.TrimSpace(turn.Assistant) == "" {
		writeError(out, http.StatusBadGateway, "expected a complete session text reply; no turn saved")
		return
	}

	if err := handler.commitSessionTurn(flight, entry, &chat, &turn, responseID); err != nil {
		sessionError(out, err)
		return
	}

	result["model"] = planJSON(model)
	out.Header().Set("Content-Type", "application/json")
	out.Header().Set("ETag", `"`+chat.Revision+`"`)
	json.NewEncoder(out).Encode(result)
}

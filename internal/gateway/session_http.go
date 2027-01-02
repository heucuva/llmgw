package gateway

import (
	"context"
	"crypto/rand"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"slices"
	"strings"
	"time"

	"github.com/heucuva/llmgw/internal/apikey"
	"github.com/heucuva/llmgw/internal/codec"
)

var (
	errChildReadOnly  = errors.New("child task sessions are read-only")
	errSessionMissing = errors.New("session unavailable")
	errSessionChanged = errors.New("expected the current session ETag in If-Match")
)

type sessionPatch struct {
	Project       *string `json:"project"`
	Agent         *string `json:"agent"`
	AgentRevision *string `json:"agent_revision"`
	Title         *string `json:"title"`
	Pinned        *bool   `json:"pinned"`
	Archived      *bool   `json:"archived"`
	Reset         bool    `json:"reset"`
}

func (chat *conversation) touch(now time.Time, policy SessionPolicy) {
	chat.Revision = rand.Text()
	chat.Updated = now
	chat.Expires = now.Add(time.Duration(policy.IdleTTL))
}

func (chat conversation) matches(query string) bool {
	if query == "" || strings.Contains(strings.ToLower(chat.Title), query) {
		return true
	}

	for _, turn := range chat.Turns {
		if strings.Contains(strings.ToLower(turn.User), query) || strings.Contains(strings.ToLower(turn.Assistant), query) {
			return true
		}
	}

	return false
}

func (index sessionIndex) list(owner, username, query string) []conversation {
	items := make([]conversation, 0)
	for _, session := range index.Sessions {
		if session.Owner == owner && session.Username == username && session.Conversation.matches(query) {
			metadata := session.Conversation
			metadata.Turns = nil
			items = append(items, metadata)
		}
	}

	slices.SortFunc(items, func(left, right conversation) int {
		if left.Pinned != right.Pinned {
			if left.Pinned {
				return -1
			}

			return 1
		}

		if order := right.Updated.Compare(left.Updated); order != 0 {
			return order
		}

		return strings.Compare(left.ID, right.ID)
	})
	return items
}

func (handler *Handler) withSessions(entry apikey.Entry, visit func(sessionIndex, string, time.Time, SessionPolicy) (bool, error)) error {
	return handler.withSessionContext(context.Background(), entry, visit)
}

func (handler *Handler) withSessionContext(ctx context.Context, entry apikey.Entry, visit func(sessionIndex, string, time.Time, SessionPolicy) (bool, error)) error {
	handler.mu.Lock()
	policy := *handler.config.Sessions
	keys, store := handler.router.options.Keys, handler.router.options.Assistant
	handler.mu.Unlock()
	return keys.WithOwner(entry, func(owner string) error {
		return policy.access(store, func(index sessionIndex, now time.Time) (bool, error) {
			if device, ok := ctx.Value(pairedKey{}).(pairedDevice); ok && (ctx.Err() != nil || device.match(index, owner) != nil) {
				return false, errDevice
			}
			if grant, ok := ctx.Value(webChatKey{}).(webChatGrant); ok && !grant.valid(owner, now) {
				return false, errWebChatDenied
			}

			return visit(index, owner, now, policy)
		})
	})
}

func sessionError(out http.ResponseWriter, err error) {
	var limited *agentLimitError
	switch {
	case errors.As(err, &limited):
		limited.write(out)
	case errors.Is(err, errWebChatDenied):
		webChatError(out, err)
	case errors.Is(err, errChildReadOnly):
		writeError(out, http.StatusForbidden, errChildReadOnly.Error())
	case errors.Is(err, errSessionMissing):
		writeError(out, http.StatusNotFound, errSessionMissing.Error())
	case errors.Is(err, errSessionChanged):
		writeError(out, http.StatusPreconditionFailed, errSessionChanged.Error())
	case errors.Is(err, errTurnConflict):
		writeError(out, http.StatusConflict, errTurnConflict.Error())
	case errors.Is(err, errAgentChanged):
		writeError(out, http.StatusConflict, errAgentChanged.Error())
	case errors.Is(err, errWorkspace):
		writeError(out, http.StatusNotFound, err.Error())
	case errors.Is(err, errWorkspaceChanged):
		writeError(out, http.StatusPreconditionFailed, err.Error())
	case errors.Is(err, errWorkspaceBudget):
		writeError(out, http.StatusRequestEntityTooLarge, err.Error())
	case errors.Is(err, errDraftChanged):
		writeError(out, http.StatusPreconditionFailed, errDraftChanged.Error())
	case errors.Is(err, apikey.ErrAssistantQuota):
		writeError(out, http.StatusInsufficientStorage, "assistant storage full")
	default:
		writeError(out, http.StatusServiceUnavailable, "assistant state unavailable")
	}
}

func sessionMatch(req *http.Request, chat conversation) bool {
	values := req.Header.Values("If-Match")
	return len(values) == 1 && values[0] == `"`+chat.Revision+`"`
}

func (handler *Handler) serveSession(out http.ResponseWriter, req *http.Request) {
	if !handler.beginRequest(out, req) {
		return
	}

	defer handler.finishRequest()
	entry, _ := req.Context().Value(identityKey{}).(apikey.Entry)
	id := req.PathValue("id")
	search := req.Pattern == "POST /v1/sessions/search"
	read := req.Method == http.MethodGet || req.Method == http.MethodHead || search
	var patch sessionPatch
	var query string
	if search || req.Method == http.MethodPatch || req.Method == http.MethodPost {
		data, err := io.ReadAll(http.MaxBytesReader(out, req.Body, int64(handler.Runtime().RequestBytes)))
		if err != nil {
			writeError(out, http.StatusRequestEntityTooLarge, "session request too large")
			return
		}

		if search {
			var input struct {
				Query string `json:"query"`
			}
			if codec.Decode(data, &input) != nil || strings.TrimSpace(input.Query) == "" {
				writeError(out, http.StatusBadRequest, "session search requires a query")
				return
			}

			query = strings.ToLower(strings.TrimSpace(input.Query))
		} else if codec.Decode(data, &patch) != nil || strings.TrimSpace(string(data)) == "null" ||
			req.Method == http.MethodPatch && patch == (sessionPatch{}) || req.Method == http.MethodPost && patch.Reset {
			writeError(out, http.StatusBadRequest, "invalid session settings")
			return
		}

		if req.Context().Value(webChatKey{}) != nil && req.Context().Value(dailyKey{}) == nil && patch != (sessionPatch{Title: patch.Title}) {
			writeError(out, http.StatusForbidden, "webchat can only set the session title")
			return
		}

		if patch.Project != nil && patch.Agent == nil || (patch.Agent == nil) != (patch.AgentRevision == nil) ||
			patch.Agent != nil && (*patch.Agent == "" || *patch.AgentRevision == "") {
			writeError(out, http.StatusBadRequest, "expected both agent and agent_revision")
			return
		}
	}

	var result any
	var revision string
	var canceled []*sessionFlight
	status := http.StatusOK
	err := handler.withSessionContext(req.Context(), entry, func(index sessionIndex, owner string, now time.Time, policy SessionPolicy) (bool, error) {
		if id == "" && read {
			result = map[string]any{"data": index.list(owner, entry.Username, query)}
			return false, nil
		}

		var chat conversation
		if id != "" {
			session := index.Sessions[id]
			if session == nil || session.Owner != owner || session.Username != entry.Username {
				return false, errSessionMissing
			}

			chat = session.Conversation
			if read {
				result, revision = chat, chat.Revision
				return false, nil
			}

			if !sessionMatch(req, chat) {
				return false, errSessionChanged
			}

			if chat.Parent != "" && req.Method != http.MethodDelete {
				return false, errChildReadOnly
			}

			if session.waiting() && req.Method == http.MethodPatch && !patch.Reset {
				return false, errTurnConflict
			}

			if session.Thread != nil && req.Method == http.MethodPatch && patch.Agent != nil && !patch.Reset {
				return false, errTurnConflict
			}

			if req.Method == http.MethodDelete || patch.Reset {
				removed := append(index.removeChildren(id), id)
				handler.mu.Lock()
				for _, target := range removed {
					if flight := handler.turns[target]; flight != nil {
						canceled = append(canceled, flight)
					}
				}

				handler.mu.Unlock()
			}
		}

		switch req.Method {
		case http.MethodDelete:
			handler.shares.revokeSnapshots(id, "")
			delete(index.Sessions, id)
			status = http.StatusNoContent
			return true, nil
		case http.MethodPost:
			chat.ID, chat.Created = rand.Text(), now
			chat.Pinned, chat.Archived = false, false
			chat.Turns = slices.Clone(chat.Turns)
			for position := range chat.Turns {
				chat.Turns[position].Cursor = rand.Text()
			}

			status = http.StatusCreated
		}

		if patch.Agent != nil {
			if patch.Project != nil {
				chat.Project = *patch.Project
			} else if chat.Project != "" && chat.Agent != *patch.Agent {
				return false, errAgentChanged
			}

			chat.Agent, chat.AgentRevision = *patch.Agent, *patch.AgentRevision
			if err := handler.router.checkAgent(chat, entry.Username); err != nil {
				return false, err
			}
		}

		if patch.Title != nil {
			chat.Title = *patch.Title
		}

		if patch.Pinned != nil {
			chat.Pinned = *patch.Pinned
		}

		if patch.Archived != nil {
			chat.Archived = *patch.Archived
		}

		if patch.Reset {
			handler.shares.revokeSnapshots(id, "")
			chat.Turns = nil
		}

		chat.touch(now, policy)
		if req.Method == http.MethodPost {
			created := &storedSession{Owner: owner, Username: entry.Username, Conversation: chat}
			if id != "" && !patch.Reset {
				created.NoteDigests = index.Sessions[id].NoteDigests
				created.ContextStart = index.Sessions[id].ContextStart
				created.Recalls = index.Sessions[id].Recalls
			}

			index.Sessions[chat.ID] = created
		} else {
			index.Sessions[id].Conversation = chat
			index.Sessions[id].ResponseID = ""
			if patch.Reset {
				index.Sessions[id].NoteDigests = nil
				index.Sessions[id].ContextStart = 0
				index.Sessions[id].Recalls = nil
				index.Sessions[id].Draft = nil
				index.Sessions[id].Receipt = nil
				index.Sessions[id].Pending = nil
				index.Sessions[id].Followups = nil
				index.Sessions[id].ForkRequest = ""
				index.Sessions[id].Thread = nil
				index.Sessions[id].ToolHistory = nil
			}
		}

		result, revision = chat, chat.Revision
		return true, nil
	})
	if err != nil {
		sessionError(out, err)
		return
	}

	for _, flight := range canceled {
		flight.cancel()
	}

	if req.Method == http.MethodDelete || patch.Reset {
		handler.queue.reschedule()
	}

	if revision != "" {
		out.Header().Set("ETag", `"`+revision+`"`)
	}

	if status == http.StatusNoContent {
		out.WriteHeader(status)
		return
	}

	out.Header().Set("Content-Type", "application/json")
	out.WriteHeader(status)
	json.NewEncoder(out).Encode(result)
}

package gateway

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	jsonv2 "encoding/json/v2"
	"errors"
	"io"
	"net/http"
	"slices"
	"strings"
	"time"

	"github.com/heucuva/llmgw/internal/apikey"
	"github.com/heucuva/llmgw/internal/units"
)

var (
	errTurnConflict = errors.New("session archived, busy or turn ID already used with different input")
	errTurnNotes    = errors.New("expected distinct note IDs and reviewed revisions")
	errNoteRevision = errors.New("selected note changed; review its current revision")
	errNoteBudget   = errors.New("selected notes exceed the recall budget")
)

type turnNoteReference struct {
	ID       string `json:"id"`
	Revision string `json:"revision"`
}

func (index sessionIndex) turnNotes(owner, username, agent string, refs []turnNoteReference, limits MemoryRecallPolicy) ([]string, error) {
	if len(refs) > limits.MaxResults {
		return nil, errNoteBudget
	}

	remaining := limits.MaxBytes
	seen := make(map[string]bool)
	texts := make([]string, 0, len(refs))
	for _, ref := range refs {
		if seen[ref.ID] || !apikey.ValidName(ref.ID) || !apikey.ValidName(ref.Revision) {
			return nil, errTurnNotes
		}

		seen[ref.ID] = true
		stored, ok := index.Notes[ref.ID]
		if !ok || stored.Owner != owner || stored.Username != username || !stored.Note.Recall || stored.Note.FactID != "" ||
			stored.Note.Agent != "" && stored.Note.Agent != agent || memorySecret(stored.Note.Text) {
			return nil, errNoteMissing
		}

		if stored.Note.Revision != ref.Revision {
			return nil, errNoteRevision
		}

		remaining -= units.ByteSize(len(stored.Note.Text))
		if remaining < 0 {
			return nil, errNoteBudget
		}

		texts = append(texts, stored.Note.Text)
	}

	return texts, nil
}

type sessionReply struct {
	header http.Header
	status int
	limit  int
	body   bytes.Buffer
}

func (reply *sessionReply) Header() http.Header {
	return reply.header
}

func (reply *sessionReply) WriteHeader(status int) {
	if reply.status == 0 {
		reply.status = status
	}
}

func (reply *sessionReply) Write(data []byte) (int, error) {
	reply.WriteHeader(http.StatusOK)
	if len(data) > reply.limit-reply.body.Len() {
		reply.status = http.StatusBadGateway
		return 0, errors.New("session reply too large")
	}

	return reply.body.Write(data)
}

func sessionMessages(chat conversation, user string) json.RawMessage {
	type message struct {
		Role    string `json:"role"`
		Content string `json:"content"`
	}
	var messages []message
	for _, turn := range chat.Turns[chat.contextStart:] {
		messages = append(messages, message{"user", turn.User}, message{"assistant", turn.Assistant})
	}

	messages = append(messages, message{"user", user})
	return planJSON(messages)
}

func (gateway *router) sessionGeneration(ctx context.Context, api, model string, input map[string]json.RawMessage) ([]byte, int) {
	input["model"], input["stream"], input["store"] = planJSON(model), planJSON(false), planJSON(false)
	if name, bound := strings.CutPrefix(model, agentPrefix); bound {
		if err := gateway.agents[name].apply(ctx, api, input); err != nil {
			return nil, http.StatusBadRequest
		}
	}

	body := planJSON(input)
	defer clear(body)
	if int64(len(body)) > int64(gateway.workers.runtime.RequestBytes) {
		return nil, http.StatusRequestEntityTooLarge
	}

	request, err := http.NewRequestWithContext(ctx, http.MethodPost, "/v1/"+api, bytes.NewReader(body))
	if err != nil {
		return nil, http.StatusInternalServerError
	}

	request.Header.Set(RunHeader, directFlow)
	reply := sessionReply{header: make(http.Header), limit: int(gateway.workers.runtime.ReplyBytes)}
	gateway.workers.accounts.refresh()
	gateway.route(&reply, request)
	return reply.body.Bytes(), reply.status
}

func (gateway *router) sessionAnswer(ctx context.Context, chat conversation, user string, parentLimit units.Count) (string, int) {
	input := map[string]json.RawMessage{"messages": sessionMessages(chat, user)}
	if parentLimit > 0 {
		input["max_completion_tokens"] = planJSON(int(parentLimit))
	}

	data, status := gateway.sessionGeneration(ctx, ChatAPI, chat.modelAlias(), input)
	defer clear(data)
	return sessionChatAnswer(data, status)
}

func sessionChatAnswer(data []byte, status int) (string, int) {
	if status >= http.StatusBadRequest {
		return "", status
	}

	var result struct {
		Error   *json.RawMessage `json:"error"`
		Choices []struct {
			Finish  string `json:"finish_reason"`
			Message struct {
				Role     string            `json:"role"`
				Content  string            `json:"content"`
				Tools    []json.RawMessage `json:"tool_calls"`
				Refusal  string            `json:"refusal"`
				Function *json.RawMessage  `json:"function_call"`
			} `json:"message"`
		} `json:"choices"`
	}
	if status != http.StatusOK || json.Unmarshal(data, &result) != nil || result.Error != nil || len(result.Choices) != 1 {
		return "", http.StatusBadGateway
	}

	choice := result.Choices[0]
	if choice.Finish != "stop" || choice.Message.Role != "" && choice.Message.Role != "assistant" ||
		strings.TrimSpace(choice.Message.Content) == "" || len(choice.Message.Tools) != 0 ||
		choice.Message.Refusal != "" || choice.Message.Function != nil {
		return "", http.StatusBadGateway
	}

	return choice.Message.Content, http.StatusOK
}

func (handler *Handler) serveSessionTurn(out http.ResponseWriter, req *http.Request) {
	if !handler.beginRequest(out, req) {
		return
	}

	defer handler.finishRequest()
	entry, _ := req.Context().Value(identityKey{}).(apikey.Entry)
	id := req.PathValue("id")
	var input struct {
		DraftRevision         string              `json:"draft_revision"`
		ID                    string              `json:"id"`
		User                  string              `json:"user"`
		Detach                bool                `json:"detach"`
		Queue                 bool                `json:"queue"`
		Notes                 json.RawMessage     `json:"notes"`
		AllowNoteRouting      bool                `json:"allow_note_routing"`
		Recall                *memorySelection    `json:"recall"`
		AutoCapture           bool                `json:"auto_capture"`
		IncludePreferences    bool                `json:"include_preferences"`
		Workspace             *workspaceSelection `json:"workspace"`
		AllowWorkspaceRouting bool                `json:"allow_workspace_routing"`
	}
	data, err := io.ReadAll(http.MaxBytesReader(out, req.Body, int64(handler.router.workers.runtime.RequestBytes)))
	if err != nil {
		writeError(out, http.StatusRequestEntityTooLarge, "session input too large")
		return
	}

	defer clear(data)
	if jsonv2.Unmarshal(data, &input, jsonv2.RejectUnknownMembers(true)) != nil || !apikey.ValidName(input.ID) || strings.TrimSpace(input.User) == "" {
		writeError(out, http.StatusBadRequest, "expected a turn id and user text")
		return
	}

	if input.Queue && !input.Detach {
		writeError(out, http.StatusBadRequest, "queue requires an explicit detached turn")
		return
	}

	var refs []turnNoteReference
	var noteDigest string
	if input.Notes != nil || input.AllowNoteRouting || input.Recall != nil || input.IncludePreferences {
		if input.Queue || !input.AllowNoteRouting || input.Recall != nil && input.Notes != nil ||
			input.IncludePreferences && (input.Notes != nil || input.Recall != nil) {
			writeError(out, http.StatusBadRequest, "notes require allow_note_routing: true and cannot be queued")
			return
		}

		limits := handler.recallPolicy(req, entry.Username)
		permissions := handler.router.permissions
		if req.Context().Value(webChatKey{}) != nil || limits == nil || !limits.AllowAttach ||
			!permissions.allows(entry.Username, scopeMemoryRead) || !permissions.allows(entry.Username, scopeMemoryAttach) {
			writeError(out, http.StatusForbidden, "direct local note attachment permission required")
			return
		}

		if input.IncludePreferences {
			noteDigest = workDigest("include_preferences")
		} else if input.Recall != nil {
			if err := input.Recall.validate(input.User); err != nil {
				memoryError(out, err)
				return
			}

			if !limits.AllowActive || handler.allowSelection(entry.Username, *input.Recall) != nil {
				memoryError(out, errMemoryDenied)
				return
			}

			digest := sha256.Sum256(planJSON(input.Recall))
			noteDigest = hex.EncodeToString(digest[:])
		} else {
			if jsonv2.Unmarshal(input.Notes, &refs, jsonv2.RejectUnknownMembers(true)) != nil || len(refs) == 0 {
				writeError(out, http.StatusBadRequest, errTurnNotes.Error())
				return
			}

			digest := sha256.Sum256(planJSON(refs))
			noteDigest = hex.EncodeToString(digest[:])
		}
	}

	if input.Workspace != nil || input.AllowWorkspaceRouting {
		if input.Queue || input.Workspace == nil || !input.AllowWorkspaceRouting || len(req.Header.Values(sessionHeader)) != 0 ||
			!directNativeRequest(req, handler.policySnapshot().Listen) ||
			req.Context().Value(webChatKey{}) != nil || !handler.router.permissions.allows(entry.Username, scopeWorkspace) {
			writeError(out, http.StatusForbidden, "native workspace permission and per-turn routing consent required")
			return
		}

		noteDigest = workDigest([]any{"workspace", input.Workspace, noteDigest})
	}

	if input.AutoCapture {
		if input.Queue || !handler.allowCapture(req, entry.Username) {
			memoryError(out, errMemoryDenied)
			return
		}

		digest := sha256.Sum256([]byte("auto_capture:" + noteDigest))
		noteDigest = hex.EncodeToString(digest[:])
	}

	if input.Queue && (handler.queue == nil || !handler.router.permissions.allows(entry.Username, scopeSessionQueue)) {
		writeError(out, http.StatusForbidden, "queued session turns are not enabled for this user")
		return
	}

	if input.Detach && (req.Context().Value(webChatKey{}) != nil || !handler.router.permissions.allows(entry.Username, scopeSessionDetach) || handler.config.Sessions.MaxDetached == 0) {
		writeError(out, http.StatusForbidden, "detached session turns are not enabled for this user")
		return
	}

	var chat conversation
	turn := sessionTurn{ID: input.ID, User: input.User}
	var replay bool
	var flight *sessionFlight
	err = handler.withSessionContext(req.Context(), entry, func(index sessionIndex, owner string, now time.Time, policy SessionPolicy) (bool, error) {
		session := index.Sessions[id]
		if session == nil || session.Owner != owner || session.Username != entry.Username {
			return false, errSessionMissing
		}

		chat = session.Conversation
		if chat.Parent != "" {
			return false, errChildReadOnly
		}

		for _, saved := range chat.Turns {
			if saved.ID != turn.ID {
				continue
			}

			if saved.User != turn.User || session.NoteDigests[turn.ID] != noteDigest {
				return false, errTurnConflict
			}

			turn, replay = saved, true
			return false, nil
		}

		if !sessionMatch(req, chat) {
			return false, errSessionChanged
		}

		if input.DraftRevision != "" && (session.Draft == nil || session.Draft.Revision != input.DraftRevision || session.Draft.User != turn.User) {
			return false, errDraftChanged
		}

		if chat.Archived || session.Pending != nil {
			return false, errTurnConflict
		}

		agent := handler.router.agents[chat.Agent]
		var texts []string
		if (len(refs) != 0 || input.Recall != nil || input.IncludePreferences) && index.paused(owner, entry.Username) {
			return false, errMemoryPaused
		}

		if input.IncludePreferences {
			if agent.PreferenceBytes <= 0 {
				return false, errMemoryDenied
			}

			for _, hit := range index.noteCandidates(owner, entry.Username, chat.Agent, memorySelection{}) {
				if hit.Preference {
					refs = append(refs, turnNoteReference{hit.ID, hit.Revision})
				}
			}

			slices.SortFunc(refs, func(a, b turnNoteReference) int { return strings.Compare(a.ID, b.ID) })
		}

		if len(refs) != 0 {
			limits := *policy.Memory.Recall
			if agent.MemoryBytes != nil {
				limits.MaxBytes = min(limits.MaxBytes, *agent.MemoryBytes)
			}

			if input.IncludePreferences {
				limits.MaxBytes = min(limits.MaxBytes, agent.PreferenceBytes)
			}

			var err error
			texts, err = index.turnNotes(owner, entry.Username, chat.Agent, refs, limits)
			if err != nil {
				return false, err
			}
		}

		var workspace string
		if input.Workspace != nil {
			if err := handler.router.checkAgent(chat, entry.Username); err != nil {
				return false, err
			}

			var err error
			workspace, err = agent.workspaceContext(chat.Project, *input.Workspace)
			if err != nil {
				return false, err
			}
		}

		var claimErr error
		waitingAhead := input.Detach && handler.queue != nil && index.nextQueued() != nil
		flight, claimErr = handler.claimSessionTurn(req.Context(), entry, chat, turn.ID, input.DraftRevision, input.Detach, waitingAhead)
		if input.Queue && errors.Is(claimErr, errDetachedLimit) {
			session.Receipt = newSessionReceipt(turn.ID, now)
			pending := pendingTurn{User: turn.User, DraftRevision: input.DraftRevision}
			return true, index.enqueue(session, pending, entry, *policy.DetachedQueue, now)
		}

		if claimErr != nil {
			return false, claimErr
		}

		flight.noteTexts, flight.noteDigest = texts, noteDigest
		flight.workspace = workspace
		if input.Recall != nil {
			flight.recall = input.Recall
			flight.candidates = index.noteCandidates(owner, entry.Username, chat.Agent, *input.Recall)
		}

		changed := false
		if input.AutoCapture {
			if _, err := index.compactSession(session, *policy.Memory, now, true); err != nil {
				return false, err
			}

			changed = chat.Revision != session.Conversation.Revision
			chat = session.Conversation
		}

		if !input.Detach {
			return changed, nil
		}

		flight.owner = owner
		session.Receipt = newSessionReceipt(turn.ID, now)
		return true, nil
	})
	if err != nil && flight != nil {
		handler.releaseSessionTurn(id, flight)
	}

	switch {
	case errors.Is(err, errTurnNotes):
		writeError(out, http.StatusBadRequest, err.Error())
		return
	case errors.Is(err, errNoteMissing):
		writeError(out, http.StatusNotFound, err.Error())
		return
	case errors.Is(err, errNoteRevision):
		writeError(out, http.StatusPreconditionFailed, err.Error())
		return
	case errors.Is(err, errNoteBudget):
		writeError(out, http.StatusRequestEntityTooLarge, err.Error())
		return
	case errors.Is(err, errDetachedLimit):
		writeError(out, http.StatusTooManyRequests, err.Error())
		return
	case err != nil:
		memoryError(out, err)
		return
	}

	if replay {
		writeSessionTurn(out, chat.Revision, turn)
		return
	}

	if input.Detach {
		out.Header().Set("Location", "/v1/sessions/"+id+"/turns/"+input.ID)
		if flight == nil {
			handler.queue.reschedule()
			writeAcceptedTurn(out, input.ID, taskQueued)
			return
		}

		go handler.runDetached(flight, entry, chat, turn)
		writeAcceptedTurn(out, input.ID, taskRunning)
		return
	}

	defer handler.releaseSessionTurn(id, flight)
	status, err := handler.completeSessionTurn(flight, entry, &chat, &turn)
	if req.Context().Err() != nil {
		return
	}

	if err != nil {
		memoryError(out, err)
		return
	}

	if status != http.StatusOK {
		writeError(out, status, "session generation failed; no turn saved")
		return
	}

	writeSessionTurn(out, chat.Revision, turn)
}

func (handler *Handler) runDetached(flight *sessionFlight, entry apikey.Entry, chat conversation, turn sessionTurn) {
	defer handler.releaseSessionTurn(chat.ID, flight)
	status, err := handler.completeSessionTurn(flight, entry, &chat, &turn)
	if err != nil || status != http.StatusOK {
		handler.endFailedTask(chat.ID, flight)
	}
}

func writeSessionTurn(out http.ResponseWriter, revision string, turn sessionTurn) {
	out.Header().Set("Content-Type", "application/json")
	out.Header().Set("ETag", `"`+revision+`"`)
	json.NewEncoder(out).Encode(turn)
}

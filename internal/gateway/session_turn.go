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
	"regexp"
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
	errToolBudget   = errors.New("session tool history exceeds the routing budget")
)

var sessionFunction = regexp.MustCompile(`^[a-zA-Z0-9_-]{1,64}$`)

func validToolMessages(messages []planTurn, calls map[string]bool) bool {
	if len(messages) < 2 {
		return false
	}

	last := 0
	for _, msg := range messages {
		switch msg.Role {
		case "assistant":
			if len(msg.ToolCalls) == 0 || msg.ToolError || len(msg.Content) != 0 && string(msg.Content) != "null" {
				return false
			}

			last = len(msg.ToolCalls)
			for _, call := range msg.ToolCalls {
				var args map[string]json.RawMessage
				if !apikey.ValidName(call.ID) || strings.HasPrefix(call.ID, callPrefix) || calls[call.ID] ||
					!sessionFunction.MatchString(call.Function.Name) || jsonv2.Unmarshal([]byte(call.Function.Arguments), &args) != nil || args == nil {
					return false
				}

				calls[call.ID] = true
			}
		case "tool":
			if len(msg.Content) == 0 || msg.Content[0] != '"' {
				return false
			}
		default:
			return false
		}
	}

	// Apply the same group, ordering and reserved-name checks as handoff recovery.
	plan := planState{Messages: append([]planTurn{textTurn("user", "request")}, messages...)}
	return last > 0 && plan.completeHistory(last)
}

func (s *storedSession) validTools(turns map[string]bool) bool {
	if len(s.ToolHistory) == 0 {
		return true
	}

	calls := make(map[string]bool)
	for id, group := range s.ToolHistory {
		if !turns[id] || s.NoteDigests[id] == "" || !validToolMessages(group, calls) {
			return false
		}
	}

	return true
}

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
	stream *sessionStream
}

func (reply *sessionReply) Flush() {}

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

	n, err := reply.body.Write(data)
	if reply.stream != nil && reply.status == http.StatusOK && strings.HasPrefix(reply.header.Get("Content-Type"), "text/event-stream") {
		reply.stream.consume(reply.body.Bytes())
	}

	return n, err
}

func sessionMessages(chat conversation, user string) json.RawMessage {
	return conversationMessages(chat, user, nil, nil)
}

func conversationMessages(chat conversation, user string, history map[string][]planTurn, group []planTurn) json.RawMessage {
	var messages []planTurn
	for _, turn := range chat.Turns[chat.contextStart:] {
		messages = append(messages, textTurn("user", turn.User))
		messages = append(messages, history[turn.ID]...)
		messages = append(messages, textTurn("assistant", turn.Assistant))
	}

	messages = append(messages, textTurn("user", user))
	messages = append(messages, group...)
	return planJSON(messages)
}

func (gateway *router) sessionGeneration(ctx context.Context, api, model string, input map[string]json.RawMessage) ([]byte, int) {
	return gateway.generateConversation(ctx, api, model, input, nil)
}

func (gateway *router) generateConversation(ctx context.Context, api, model string, input map[string]json.RawMessage, live *liveTurn) ([]byte, int) {
	input["model"], input["stream"], input["store"] = planJSON(model), planJSON(live != nil), planJSON(false)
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
	if live != nil {
		reply.stream = &sessionStream{live: live}
	}

	gateway.workers.accounts.refresh()
	gateway.routeConversation(&reply, request)
	if reply.stream != nil && reply.status == http.StatusOK && strings.HasPrefix(reply.header.Get("Content-Type"), "text/event-stream") {
		defer clear(reply.body.Bytes())
		return reply.stream.finish(reply.body.Bytes())
	}

	return reply.body.Bytes(), reply.status
}

func (gateway *router) routeConversation(reply *sessionReply, request *http.Request) {
	// The HTTP proxy aborts a partially written response on a broken stream.
	// A detached turn has no net/http server frame to catch that sentinel.
	defer func() {
		if failure := recover(); failure != nil {
			if failure != http.ErrAbortHandler {
				panic(failure)
			}

			reply.status = http.StatusBadGateway
		}
	}()

	gateway.route(reply, request)
}

func (gateway *router) sessionAnswer(ctx context.Context, chat conversation, user string, parentLimit units.Count) (string, int) {
	return gateway.conversationAnswer(ctx, chat, sessionMessages(chat, user), parentLimit, nil)
}

type turnUsageKey struct{}

func (gateway *router) conversationAnswer(ctx context.Context, chat conversation, messages json.RawMessage, parentLimit units.Count, live *liveTurn, effort ...string) (string, int) {
	input := map[string]json.RawMessage{"messages": messages}
	if len(effort) > 0 && effort[0] != "" {
		input["reasoning_effort"] = planJSON(effort[0])
	}
	if parentLimit > 0 {
		input["max_completion_tokens"] = planJSON(int(parentLimit))
	}

	data, status := gateway.generateConversation(ctx, ChatAPI, chat.modelAlias(), input, live)
	defer clear(data)
	if turn, ok := ctx.Value(turnUsageKey{}).(*sessionTurn); ok && status == http.StatusOK {
		var fields chatUsageFields
		if json.Unmarshal(data, &fields) == nil && fields.Usage != nil {
			u := fields.Usage
			turn.InputTokens = max(0, u.PromptTokens, u.InputTokens)
			turn.OutputTokens = max(0, u.CompletionTokens, u.OutputTokens)
		}
	}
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
		Live                  bool                `json:"live"`
		ToolMessages          []planTurn          `json:"tool_messages"`
		AllowToolRouting      bool                `json:"allow_tool_routing"`
		Notes                 json.RawMessage     `json:"notes"`
		AllowNoteRouting      bool                `json:"allow_note_routing"`
		Recall                *memorySelection    `json:"recall"`
		AutoCapture           bool                `json:"auto_capture"`
		IncludePreferences    bool                `json:"include_preferences"`
		Workspace             *workspaceSelection `json:"workspace"`
		AllowWorkspaceRouting bool                `json:"allow_workspace_routing"`
		Skills                []skillReference    `json:"skills"`
		AllowSkillRouting     bool                `json:"allow_skill_routing"`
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

	daily, isDaily := req.Context().Value(dailyKey{}).(DailyRequest)
	if input.Live && (!input.Detach || input.Queue || !isDaily && !handler.nativeSession(req) ||
		handler.config.Sessions.LiveReplayBytes == 0 || !handler.router.permissions.allows(entry.Username, scopeSessionLive)) {
		writeError(out, http.StatusForbidden, "live attachment requires a permitted immediate native detached turn")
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

		permissions := handler.router.permissions
		var limits *MemoryRecallPolicy
		if req.Context().Value(webChatKey{}) == nil {
			limits = handler.recallPolicy(req, entry.Username)
		} else if req.Context().Value(doctorWebChatKey{}) == true && input.Recall != nil &&
			*input.Recall == (memorySelection{Mode: "keyword"}) && !input.Detach {
			// The in-process doctor bridge can request one keyword search,
			// not arbitrary attachments, vectors or knowledge libraries.
			if policy := handler.memorySettings().Memory; policy != nil {
				limits = policy.Recall
			}
		}

		if limits == nil || !limits.AllowAttach ||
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

	calls := make(map[string]bool)
	if input.ToolMessages != nil || input.AllowToolRouting {
		if input.Queue || !input.AllowToolRouting || !handler.nativeSession(req) || handler.config.Sessions.ToolHistoryBytes == 0 ||
			!handler.router.permissions.allows(entry.Username, scopeSessionTools) {
			writeError(out, http.StatusForbidden, "native session tools and per-turn routing consent required")
			return
		}

		if input.ToolMessages != nil && !validToolMessages(input.ToolMessages, calls) {
			writeError(out, http.StatusBadRequest, "expected complete client-executed Chat tool groups")
			return
		}

		noteDigest = workDigest([]any{"tool_messages", input.ToolMessages, noteDigest})
	}

	if input.Queue && (handler.queue == nil || !handler.router.permissions.allows(entry.Username, scopeSessionQueue)) {
		writeError(out, http.StatusForbidden, "queued session turns are not enabled for this user")
		return
	}

	skillPolicy := handler.config.Sessions.Skills
	useSkills := skillPolicy != nil && !input.Detach && handler.nativeSession(req) && handler.router.permissions.allows(entry.Username, scopeSkillRead) && handler.router.permissions.allows(entry.Username, scopeSkillUse)
	if input.Skills != nil || input.AllowSkillRouting {
		if !useSkills || !input.AllowSkillRouting || len(input.Skills) == 0 {
			writeError(out, 403, "reviewed synchronous skill selection and routing consent required")
			return
		}
		noteDigest = workDigest([]any{"skills", input.Skills, noteDigest})
	}

	if isDaily && (daily.Attachment != "" || daily.Effort != "") {
		noteDigest = workDigest([]string{"daily", daily.Attachment, daily.FileRevision, daily.Effort})
	}
	if input.Detach && (req.Context().Value(webChatKey{}) != nil && !isDaily && req.Context().Value(talkHandoffKey{}) != true || !handler.router.permissions.allows(entry.Username, scopeSessionDetach) || handler.config.Sessions.MaxDetached == 0) {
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

		if chat.Archived || session.waiting() {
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
		if isDaily && daily.Attachment != "" {
			a := index.Attachments[daily.Attachment]
			if a.Owner != owner || a.Username != entry.Username || a.File.Revision != daily.FileRevision {
				return false, errSessionChanged
			}
			workspace = a.File.Text
		}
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

		var skills string
		if useSkills {
			var err error
			skills, err = index.skillContext(*skillPolicy, owner, entry.Username, handler.skillBinding(entry.Username), chat, input.User, input.Skills)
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
			return true, index.enqueue(req.Context(), session, pending, entry, *policy.DetachedQueue, now)
		}

		if claimErr != nil {
			return false, claimErr
		}

		flight.noteTexts, flight.noteDigest = texts, noteDigest
		flight.effort = daily.Effort
		flight.workspace = workspace
		flight.skills = skills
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

		if input.AllowToolRouting {
			for _, group := range session.ToolHistory {
				for _, msg := range group {
					for _, call := range msg.ToolCalls {
						if calls[call.ID] {
							return false, errTurnConflict
						}
					}
				}
			}

			var size int64
			if input.ToolMessages != nil {
				size = int64(len(planJSON(input.ToolMessages)))
			}

			for _, past := range chat.Turns[chat.contextStart:] {
				if group := session.ToolHistory[past.ID]; group != nil {
					size += int64(len(planJSON(group)))
				}
			}

			if size > int64(policy.ToolHistoryBytes) {
				return false, errToolBudget
			}

			flight.history, flight.group = session.ToolHistory, input.ToolMessages
		}

		if !input.Detach {
			return changed, nil
		}

		flight.owner = owner
		if input.Live {
			flight.live = newLiveTurn(entry.ID, int(policy.LiveReplayBytes))
		}

		session.Receipt = newSessionReceipt(turn.ID, now)
		return true, nil
	})
	if err != nil && flight != nil {
		handler.releaseSessionTurn(id, flight)
	}

	switch {
	case errors.Is(err, errToolBudget):
		writeError(out, http.StatusRequestEntityTooLarge, err.Error())
		return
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

	if skillPolicy != nil && skillPolicy.SuggestionSpace != "" && !isDaily && flight.skills == "" &&
		(useSkills || req.Context().Value(webChatKey{}) != nil) {
		names, err := handler.suggestSkills(req.Context(), entry, chat, turn.User, *skillPolicy)
		if err != nil {
			handler.workLog("skill suggestions unavailable; session answer unaffected")
		} else if len(names) > 0 {
			out.Header().Set("Content-Type", "application/json")
			out.Header().Set("ETag", `"`+chat.Revision+`"`)
			json.NewEncoder(out).Encode(struct {
				sessionTurn
				Names []string `json:"skill_suggestions"`
			}{turn, names})
			return
		}
	}

	writeSessionTurn(out, chat.Revision, turn)
}

func (handler *Handler) runDetached(flight *sessionFlight, entry apikey.Entry, chat conversation, turn sessionTurn) {
	defer handler.releaseSessionTurn(chat.ID, flight)
	status, err := handler.completeSessionTurn(flight, entry, &chat, &turn)
	if err != nil || status != http.StatusOK {
		handler.endFailedTask(chat.ID, flight)
		turn.Cursor = ""
	}

	if flight.live != nil {
		flight.live.end(turn.Cursor)
	}
}

func writeSessionTurn(out http.ResponseWriter, revision string, turn sessionTurn) {
	out.Header().Set("Content-Type", "application/json")
	out.Header().Set("ETag", `"`+revision+`"`)
	json.NewEncoder(out).Encode(turn)
}

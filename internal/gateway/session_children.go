package gateway

import (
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
	errChildLimit     = errors.New("session child capacity reached")
	errDelegateDenied = errors.New("agent delegation unavailable")
)

func (index sessionIndex) children(parent string) []string {
	var ids []string
	for id, session := range index.Sessions {
		if session.Conversation.Parent == parent {
			ids = append(ids, id)
		}
	}

	slices.Sort(ids)
	return ids
}

func (index sessionIndex) removeChildren(parent string) []string {
	ids := index.children(parent)
	for _, id := range ids {
		delete(index.Sessions, id)
	}

	return ids
}

func (handler *Handler) cancelChildren(out http.ResponseWriter, req *http.Request) {
	if !handler.beginRequest(out, req) {
		return
	}

	defer handler.finishRequest()
	entry, _ := req.Context().Value(identityKey{}).(apikey.Entry)
	parent := req.PathValue("id")
	var canceled int
	err := handler.withSessions(entry, func(index sessionIndex, owner string, now time.Time, policy SessionPolicy) (bool, error) {
		session := index.Sessions[parent]
		if session == nil || session.Owner != owner || session.Username != entry.Username || session.Conversation.Parent != "" {
			return false, errSessionMissing
		}

		if !sessionMatch(req, session.Conversation) {
			return false, errSessionChanged
		}

		children := index.children(parent)
		handler.mu.Lock()
		defer handler.mu.Unlock()
		for _, id := range children {
			flight := handler.turns[id]
			if flight != nil && flight.ctx.Err() == nil && index.Sessions[id].runningTask(flight) {
				flight.cancel()
				canceled++
			}
		}

		return false, nil
	})
	if err != nil {
		sessionError(out, err)
		return
	}

	out.Header().Set("Content-Type", "application/json")
	json.NewEncoder(out).Encode(map[string]int{"canceled": canceled})
}

func (handler *Handler) delegateSession(out http.ResponseWriter, req *http.Request) {
	if !handler.beginRequest(out, req) {
		return
	}

	defer handler.finishRequest()
	entry, _ := req.Context().Value(identityKey{}).(apikey.Entry)
	parent := req.PathValue("id")
	data, err := io.ReadAll(http.MaxBytesReader(out, req.Body, int64(handler.router.workers.runtime.RequestBytes)))
	defer clear(data)
	if err != nil {
		writeError(out, http.StatusRequestEntityTooLarge, "child task too large")
		return
	}

	var input struct {
		ID            string `json:"id"`
		User          string `json:"user"`
		Agent         string `json:"agent"`
		AgentRevision string `json:"agent_revision"`
	}
	if codec.Decode(data, &input) != nil || !apikey.ValidName(input.ID) || strings.TrimSpace(input.User) == "" ||
		!routeName.MatchString(input.Agent) || !apikey.ValidName(input.AgentRevision) {
		writeError(out, http.StatusBadRequest, "expected child task id, user text, agent and agent_revision")
		return
	}

	child := conversation{ID: rand.Text(), Parent: parent, Agent: input.Agent, AgentRevision: input.AgentRevision}
	var flight *sessionFlight
	err = handler.withSessionContext(req.Context(), entry, func(index sessionIndex, owner string, now time.Time, policy SessionPolicy) (bool, error) {
		session := index.Sessions[parent]
		if session == nil || session.Owner != owner || session.Username != entry.Username {
			return false, errSessionMissing
		}

		chat := session.Conversation
		if !sessionMatch(req, chat) {
			return false, errSessionChanged
		}

		profile := handler.router.agents[chat.Agent]
		if chat.Parent != "" || chat.Archived || !slices.Contains(profile.Delegates, child.Agent) ||
			handler.router.checkAgent(chat, entry.Username) != nil || handler.router.checkAgent(child, entry.Username) != nil {
			return false, errDelegateDenied
		}

		children := index.children(parent)
		for _, id := range children {
			if index.Sessions[id].Receipt.ID == input.ID {
				return false, errTurnConflict
			}
		}

		if len(children) >= policy.MaxChildren {
			return false, errChildLimit
		}

		if index.nextQueued() != nil {
			return false, errDetachedLimit
		}

		child.Created = now
		child.touch(now, policy)
		child.Expires = chat.Expires
		if limited := handler.router.admitAgent(chat.Agent, entry.Username); limited != nil {
			return false, limited
		}

		var claimErr error
		flight, claimErr = handler.claimSessionTurn(req.Context(), entry, child, input.ID, "", true, false)
		if claimErr != nil {
			return false, claimErr
		}

		flight.owner = owner
		flight.parentLimit = profile.MaxOutputTokens
		index.Sessions[child.ID] = &storedSession{Owner: owner, Username: entry.Username, Conversation: child, Receipt: newSessionReceipt(input.ID, now)}
		return true, nil
	})
	if err != nil {
		if flight != nil {
			handler.releaseSessionTurn(child.ID, flight)
		}

		switch {
		case errors.Is(err, errChildLimit), errors.Is(err, errDetachedLimit):
			writeError(out, http.StatusTooManyRequests, err.Error())
		case errors.Is(err, errDelegateDenied):
			writeError(out, http.StatusForbidden, err.Error())
		default:
			sessionError(out, err)
		}

		return
	}

	go handler.runDetached(flight, entry, child, sessionTurn{ID: input.ID, User: input.User})
	out.Header().Set("Location", "/v1/sessions/"+child.ID+"/turns/"+input.ID)
	out.Header().Set("Content-Type", "application/json")
	out.WriteHeader(http.StatusAccepted)
	json.NewEncoder(out).Encode(map[string]string{"id": input.ID, "session": child.ID, "state": "running"})
}

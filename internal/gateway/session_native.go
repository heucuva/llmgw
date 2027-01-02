package gateway

import (
	"encoding/json"
	jsonv2 "encoding/json/v2"
	"io"
	"net/http"
	"strings"
	"time"

	"github.com/heucuva/llmgw/internal/apikey"
)

func (handler *Handler) nativeSession(req *http.Request) bool {
	return !req.URL.ForceQuery && req.Context().Value(webChatKey{}) == nil && len(req.Header.Values(sessionHeader)) == 0 &&
		directInferenceHeaders(req.Header) && directNativeRequest(req, handler.policySnapshot().Listen)
}

func readNativeSession(out http.ResponseWriter, req *http.Request, input any, limit int64) bool {
	data, err := io.ReadAll(http.MaxBytesReader(out, req.Body, limit))
	defer clear(data)
	if err != nil {
		writeError(out, http.StatusRequestEntityTooLarge, "session input too large")
		return false
	}

	if jsonv2.Unmarshal(data, input, jsonv2.RejectUnknownMembers(true)) != nil {
		writeError(out, http.StatusBadRequest, "invalid session request")
		return false
	}

	return true
}

func (handler *Handler) registerConversationRoutes(register func(string, string, http.HandlerFunc)) {
	add := func(pattern, scope string, next http.HandlerFunc, scopes ...string) {
		for _, required := range scopes {
			next = handler.router.permissions.require(required, next)
		}

		register(pattern, scope, func(out http.ResponseWriter, req *http.Request) {
			if !handler.nativeSession(req) {
				writeError(out, http.StatusForbidden, "direct native session request required")
				return
			}

			out.Header().Set("Cache-Control", "no-store")
			next(out, req)
		})
	}

	p := handler.config.Sessions
	if p.Skills != nil {
		add("POST /v1/skills/{action}", scopeSkillRead, handler.serveSkills)
		add("POST /v1/skills/generate", scopeSkillRead, handler.serveSkills, scopeSkillWrite, scopeSessionRead, scopeChat)
	}

	if p.Incognito != nil {
		add("POST /v1/incognito", scopeIncognito, handler.serveIncognito)
		add("GET /v1/incognito/{id}", scopeIncognito, handler.serveIncognito)
		add("DELETE /v1/incognito/{id}", scopeIncognito, handler.serveIncognito)
		add("POST /v1/incognito/{id}/turns", scopeIncognito, handler.serveIncognito, scopeChat)
		add("DELETE /v1/incognito/{id}/turns/{turn}", scopeIncognito, handler.serveIncognito)
	}

	if p.AllowThreadLinks {
		add("PUT /v1/sessions/{id}/thread", scopeSessionLink, handler.sessionThread, scopePair, scopeSessionRead, scopeSessionWrite)
		add("POST /v1/session-links/resolve", scopeSessionLink, handler.sessionThread, scopePair, scopeSessionRead)
	}

	// Removing a stale private binding or waiting message must still be
	// possible after an operator disables the corresponding feature.
	add("DELETE /v1/sessions/{id}/thread", scopeSessionRead, handler.sessionThread, scopeSessionWrite)
	if p.ToolHistoryBytes > 0 {
		add("GET /v1/sessions/{id}/turns/{turn}/tools", scopeSessionTools, handler.sessionTools, scopeSessionRead)
	}

	if p.LiveReplayBytes > 0 {
		add("GET /v1/sessions/{id}/turns/{turn}/live", scopeSessionLive, handler.sessionLive, scopeSessionRead, scopeSessionDetach)
	}

	add("GET /v1/sessions/{id}/followups", scopeSessionRead, handler.sessionFollowups, scopeSessionSteer)
	add("DELETE /v1/sessions/{id}/followups/{turn}", scopeSessionRead, handler.sessionFollowups, scopeSessionWrite)
	if q := p.DetachedQueue; q != nil && q.MaxFollowups > 0 {
		for _, path := range []string{"/followups", "/followups/{turn}/confirm"} {
			add("POST /v1/sessions/{id}"+path, scopeSessionSteer, handler.sessionFollowups,
				scopeChat, scopeSessionRead, scopeSessionWrite, scopeSessionDetach, scopeSessionQueue)
		}
	}
}

type sessionThread struct {
	Registration string `json:"registration"`
	Thread       string `json:"thread"`
}

func (thread sessionThread) valid() bool {
	return routeName.MatchString(thread.Registration) && strings.TrimSpace(thread.Thread) != "" && len(thread.Thread) <= 256
}

func (s *storedSession) validThread(seen map[[3]string]bool) bool {
	if s.Thread == nil {
		return true
	}

	key := [3]string{s.Owner, s.Thread.Registration, s.Thread.Thread}
	if seen[key] || s.Conversation.Parent != "" || s.Conversation.Agent == "" || !s.Thread.valid() {
		return false
	}

	seen[key] = true
	return true
}

func (index sessionIndex) forgetThreads(name string) {
	for _, s := range index.Sessions {
		if s.Thread != nil && s.Thread.Registration == name {
			s.Thread = nil
		}
	}
}

func (handler *Handler) sessionThread(out http.ResponseWriter, req *http.Request) {
	if !handler.beginRequest(out, req) {
		return
	}

	defer handler.finishRequest()
	entry, _ := req.Context().Value(identityKey{}).(apikey.Entry)
	id := req.PathValue("id")
	if req.Method == http.MethodDelete {
		err := handler.withSessions(entry, func(index sessionIndex, owner string, now time.Time, p SessionPolicy) (bool, error) {
			s := index.Sessions[id]
			if s == nil || s.Owner != owner || s.Username != entry.Username || s.Thread == nil {
				return false, errSessionMissing
			}

			if !sessionMatch(req, s.Conversation) {
				return false, errSessionChanged
			}

			s.Thread = nil
			s.Conversation.touch(now, p)
			s.ResponseID = ""
			return true, nil
		})
		if err != nil {
			sessionError(out, err)
			return
		}

		out.WriteHeader(http.StatusNoContent)
		return
	}

	var input sessionThread
	if !readNativeSession(out, req, &input, int64(handler.Runtime().RequestBytes)) {
		return
	}

	r := handler.identity
	reg, ok := r.policy.Registrations[input.Registration]
	config := handler.policySnapshot()
	if !input.valid() || !ok || reg.User != entry.Username || !config.ListenerAccess.Profiles[reg.Profile].Scopes.permits(scopeChat) {
		sessionError(out, errSessionMissing)
		return
	}

	route := r.policy.resolve(reg.Sender, input.Thread)
	var chat conversation
	err := handler.router.options.Keys.WithSharingOwners(entry, reg.Bridge, func(owner, _ string, entries []apikey.Entry) error {
		return config.Sessions.access(handler.router.options.Assistant, func(index sessionIndex, now time.Time) (bool, error) {
			link := index.Links[input.Registration]
			if link.Owner != owner || link.Username != entry.Username || link.Binding != workDigest(reg) || link.Confirmed != r.epoch ||
				!activeIdentity(entries, reg.Bridge, link.BridgeKey, now) {
				return false, errSessionMissing
			}

			target := id
			for key, s := range index.Sessions {
				if s.Owner == owner && s.Username == entry.Username && s.Thread != nil && *s.Thread == input {
					if id != "" && id != key {
						return false, errTurnConflict
					}

					target = key
				}
			}

			s := index.Sessions[target]
			if s == nil || s.Owner != owner || s.Username != entry.Username {
				return false, errSessionMissing
			}

			chat = s.Conversation
			if chat.Parent != "" || route.Agent == "" || chat.Agent != route.Agent || chat.Project != route.Project ||
				handler.router.checkAgent(chat, entry.Username) != nil {
				return false, errAgentChanged
			}

			if id == "" {
				return false, nil
			}

			if !sessionMatch(req, chat) {
				return false, errSessionChanged
			}

			handler.mu.Lock()
			busy := handler.turns[id] != nil
			handler.mu.Unlock()
			if busy || s.Thread != nil || s.waiting() || chat.Archived {
				return false, errTurnConflict
			}

			s.Thread = &input
			chat.touch(now, *config.Sessions)
			s.Conversation, s.ResponseID = chat, ""
			return true, nil
		})
	})
	if err != nil {
		sessionError(out, err)
		return
	}

	chat.Turns = nil
	writeConversation(out, chat, http.StatusOK)
}

func (handler *Handler) sessionTools(out http.ResponseWriter, req *http.Request) {
	entry, _ := req.Context().Value(identityKey{}).(apikey.Entry)
	var messages []planTurn
	err := handler.withSessions(entry, func(index sessionIndex, owner string, now time.Time, policy SessionPolicy) (bool, error) {
		s := index.Sessions[req.PathValue("id")]
		if s == nil || s.Owner != owner || s.Username != entry.Username {
			return false, errSessionMissing
		}

		messages = s.ToolHistory[req.PathValue("turn")]
		if len(messages) == 0 {
			return false, errSessionMissing
		}

		return false, nil
	})
	if err != nil {
		sessionError(out, err)
		return
	}

	out.Header().Set("Content-Type", "application/json")
	json.NewEncoder(out).Encode(map[string]any{"tool_messages": messages})
}

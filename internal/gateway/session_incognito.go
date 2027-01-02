package gateway

import (
	"context"
	"crypto/rand"
	"encoding/json"
	jsonv2 "encoding/json/v2"
	"errors"
	"io"
	"net/http"
	"strings"
	"time"

	"github.com/heucuva/llmgw/internal/apikey"
	"github.com/heucuva/llmgw/internal/units"
)

type IncognitoPolicy struct {
	Model       string         `json:"model"`
	TTL         units.Duration `json:"ttl"`
	MaxSessions int            `json:"max_sessions"`
	MaxTurns    int            `json:"max_turns"`
	MaxBytes    units.ByteSize `json:"max_bytes"`
}

type incognitoChat struct {
	key, user string
	chat      conversation
}

func (config Config) validateIncognito() error {
	p := config.Sessions.Incognito
	if p != nil && (p.TTL <= 0 || p.TTL > units.Duration(15*time.Minute) || p.MaxSessions < 1 || p.MaxTurns < 1 ||
		p.MaxBytes < 1 || p.MaxBytes > maxRequestSize || !config.localChatModel(p.Model)) {
		return errors.New("sessions.incognito requires a pinned ordinary numeric-loopback Chat model, positive max_sessions and max_turns, max_bytes up to 16 MiB and ttl up to 15 minutes")
	}

	return nil
}

func (handler *Handler) expireIncognito(ctx context.Context) {
	defer close(handler.ephemeral.done)
	ticker := time.NewTicker(time.Second)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}

		handler.mu.Lock()
		snapshot := time.Now()
		idle := len(handler.incognito) == 0
		handler.mu.Unlock()
		if idle {
			continue
		}

		entries, err := handler.router.options.Keys.List()
		handler.mu.Lock()
		now := time.Now()
		for id, item := range handler.incognito {
			if !item.chat.Created.After(snapshot) && (err != nil || !now.Before(item.chat.Expires) || !activeIdentity(entries, item.user, item.key, now)) {
				handler.dropIncognito(id)
			}
		}

		handler.mu.Unlock()
	}
}

// Caller holds handler.mu. No assistant-store transaction is involved.
func (handler *Handler) dropIncognito(id string) {
	delete(handler.incognito, id)
	if flight := handler.turns[id]; flight != nil {
		flight.cancel()
	}
}

func (handler *Handler) serveIncognito(out http.ResponseWriter, req *http.Request) {
	if !handler.beginRequest(out, req) {
		return
	}

	defer handler.finishRequest()
	out.Header().Set("Cache-Control", "no-store")
	entry, _ := req.Context().Value(identityKey{}).(apikey.Entry)
	p := *handler.config.Sessions.Incognito
	id, turnID := req.PathValue("id"), req.PathValue("turn")
	send := id != "" && req.Method == http.MethodPost
	var input struct {
		ID   string `json:"id"`
		User string `json:"user"`
	}
	if send {
		if !readNativeSession(out, req, &input, min(int64(p.MaxBytes), int64(handler.Runtime().RequestBytes))) {
			return
		}

		if !apikey.ValidName(input.ID) || strings.TrimSpace(input.User) == "" {
			writeError(out, http.StatusBadRequest, "expected a turn id and user text")
			return
		}
	} else if req.ContentLength != 0 {
		writeError(out, http.StatusBadRequest, "expected an empty body")
		return
	}

	handler.mu.Lock()
	now := time.Now().UTC()
	if id == "" {
		for key, item := range handler.incognito {
			if !now.Before(item.chat.Expires) {
				handler.dropIncognito(key)
			}
		}

		if handler.closing || len(handler.incognito) >= p.MaxSessions {
			handler.mu.Unlock()
			writeError(out, http.StatusTooManyRequests, "incognito session limit reached")
			return
		}

		chat := conversation{ID: rand.Text(), Revision: rand.Text(), Created: now, Updated: now, Expires: now.Add(time.Duration(p.TTL))}
		if !entry.Expires.IsZero() && entry.Expires.Before(chat.Expires) {
			chat.Expires = entry.Expires
		}

		handler.incognito[chat.ID] = incognitoChat{entry.ID, entry.Username, chat}
		handler.mu.Unlock()
		out.Header().Set("Location", "/v1/incognito/"+chat.ID)
		writeConversation(out, chat, http.StatusCreated)
		return
	}

	item, ok := handler.incognito[id]
	chat := item.chat
	if !ok || entry.ID != item.key || entry.Username != item.user || !now.Before(chat.Expires) {
		handler.mu.Unlock()
		sessionError(out, errSessionMissing)
		return
	}

	if req.Method == http.MethodDelete && turnID != "" {
		flight := handler.turns[id]
		if flight == nil || flight.id != turnID {
			handler.mu.Unlock()
			sessionError(out, errSessionMissing)
			return
		}

		flight.cancel()
		handler.mu.Unlock()
		out.WriteHeader(http.StatusNoContent)
		return
	}

	if req.Method == http.MethodDelete {
		handler.dropIncognito(id)
		handler.mu.Unlock()
		out.WriteHeader(http.StatusNoContent)
		return
	}

	handler.mu.Unlock()
	if !send {
		writeConversation(out, chat, http.StatusOK)
		return
	}

	for _, saved := range chat.Turns {
		if saved.ID == input.ID {
			if saved.User != input.User {
				sessionError(out, errTurnConflict)
				return
			}

			writeSessionTurn(out, chat.Revision, saved)
			return
		}
	}

	if !sessionMatch(req, chat) {
		sessionError(out, errSessionChanged)
		return
	}

	if len(chat.Turns) >= p.MaxTurns {
		writeError(out, http.StatusTooManyRequests, "incognito turn limit reached")
		return
	}

	flight, err := handler.claimSessionTurn(req.Context(), entry, chat, input.ID, "", false, false)
	if err != nil {
		sessionError(out, err)
		return
	}

	defer handler.releaseSessionTurn(id, flight)
	handler.mu.Lock()
	current := handler.incognito[id].chat.Revision == chat.Revision
	handler.mu.Unlock()
	if !current {
		sessionError(out, errSessionChanged)
		return
	}

	answer, status := handler.incognitoAnswer(flight.ctx, entry, p, chat, input.User)
	if status != http.StatusOK {
		writeError(out, status, "incognito generation failed; no turn saved")
		return
	}

	turn := sessionTurn{ID: input.ID, User: input.User, Assistant: answer}
	chat.Turns = append(chat.Turns, turn)
	if int64(len(planJSON(chat.Turns))) > int64(p.MaxBytes) {
		writeError(out, http.StatusRequestEntityTooLarge, "incognito conversation full; no turn saved")
		return
	}

	entries, err := handler.router.options.Keys.List()
	handler.mu.Lock()
	now = time.Now().UTC()
	if err != nil || !activeIdentity(entries, entry.Username, entry.ID, now) || flight.ctx.Err() != nil ||
		handler.incognito[id].chat.Revision != chat.Revision || !now.Before(chat.Expires) {
		handler.mu.Unlock()
		sessionError(out, errSessionMissing)
		return
	}

	chat.Updated, chat.Revision = now, rand.Text()
	item.chat = chat
	handler.incognito[id] = item
	handler.mu.Unlock()
	writeSessionTurn(out, chat.Revision, turn)
}

func writeConversation(out http.ResponseWriter, chat conversation, status int) {
	out.Header().Set("Content-Type", "application/json")
	out.Header().Set("ETag", `"`+chat.Revision+`"`)
	out.WriteHeader(status)
	json.NewEncoder(out).Encode(chat)
}

// Reserve exactly the configured worker. In particular, do not enter the
// router, classifier, request log, planner cache or any fallback path.
func (handler *Handler) incognitoAnswer(ctx context.Context, entry apikey.Entry, p IncognitoPolicy, chat conversation, user string) (string, int) {
	workers := handler.router.workers
	worker, release, err := workers.acquireLocalChat(ctx, p.Model, entry.Username)
	if err != nil {
		return "", http.StatusServiceUnavailable
	}

	defer release()
	if worker.Name != p.Model || !localEmbeddingURL(worker.BaseURL) || worker.Remote || worker.Protocol != "" || worker.managed != nil || worker.Account != "" {
		return "", http.StatusForbidden
	}

	payload := map[string]json.RawMessage{"model": planJSON(worker.Model), "messages": sessionMessages(chat, user),
		"stream": planJSON(false), "store": planJSON(false)}
	maxOutput := int64(worker.MaxOutputTokens)
	if maxOutput == 0 {
		maxOutput = int64(p.MaxBytes)
	}

	payload["max_completion_tokens"] = planJSON(maxOutput)
	size := int64(len(planJSON(payload)))
	if size > min(int64(p.MaxBytes), int64(workers.runtime.RequestBytes)) || worker.MaxInputTokens > 0 && size > int64(worker.MaxInputTokens) {
		return "", http.StatusRequestEntityTooLarge
	}

	if worker.ContextTokens > 0 {
		if size >= int64(worker.ContextTokens) {
			return "", http.StatusRequestEntityTooLarge
		}

		payload["max_completion_tokens"] = planJSON(min(maxOutput, int64(worker.ContextTokens)-size))
	}

	entries, err := handler.router.options.Keys.List()
	if err != nil || !activeIdentity(entries, entry.Username, entry.ID, time.Now()) || ctx.Err() != nil {
		return "", http.StatusForbidden
	}

	start := time.Now()
	var usage chatUsageFields
	attempt, err := workers.stats.reserveAttempt(ctx, worker, entry.Username)
	if err != nil {
		return "", operationStatus(err)
	}
	defer func() { workers.stats.finishAttempt(attempt, worker, start, usage.Usage) }()
	response, err := worker.post(ctx, ChatAPI, payload)
	if err != nil {
		return "", http.StatusBadGateway
	}

	defer response.Body.Close()
	limit := int64(workers.runtime.ReplyBytes)
	data, err := io.ReadAll(io.LimitReader(response.Body, limit+1))
	defer clear(data)
	if err != nil || int64(len(data)) > limit || response.StatusCode != http.StatusOK || jsonv2.Unmarshal(data, &usage) != nil {
		return "", http.StatusBadGateway
	}

	return sessionChatAnswer(data, response.StatusCode)
}

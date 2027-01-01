package gateway

import (
	"encoding/json"
	jsonv2 "encoding/json/v2"
	"errors"
	"io"
	"net/http"
	"strings"
	"time"

	"github.com/heucuva/llmgw/internal/apikey"
)

const (
	notificationRedeem = "POST /v1/notifications/redeem"
	notificationInbox  = "GET /v1/notifications/inbox"
	notificationAck    = "POST /v1/notifications/inbox/{id}/acknowledge"
	notificationIssue  = "POST /v1/notifications/clients"
	notificationSend   = "POST /v1/notifications/clients/{id}/messages"
)

func (handler *Handler) serveNotification(out http.ResponseWriter, req *http.Request) {
	out.Header().Set("Cache-Control", "no-store")
	if !handler.beginRequest(out, req) {
		return
	}

	defer handler.finishRequest()
	handler.mu.Lock()
	listen := handler.config.Listen
	handler.mu.Unlock()
	if !directNativeRequest(req, listen) {
		writeError(out, http.StatusForbidden, "direct local notification access required")
		return
	}

	var value string
	switch req.Pattern {
	case notificationIssue, notificationSend:
		data, err := io.ReadAll(http.MaxBytesReader(out, req.Body, int64(handler.Runtime().RequestBytes)))
		defer clear(data)
		if err != nil {
			writeError(out, http.StatusRequestEntityTooLarge, "notification request too large")
			return
		}

		if req.Pattern == notificationIssue {
			var input struct {
				Name string `json:"name"`
			}
			if jsonv2.Unmarshal(data, &input, jsonv2.RejectUnknownMembers(true)) != nil || !apikey.ValidName(input.Name) {
				writeError(out, http.StatusBadRequest, "expected a notification client name")
				return
			}

			value = input.Name
		} else {
			var input struct {
				Text string `json:"text"`
			}
			if jsonv2.Unmarshal(data, &input, jsonv2.RejectUnknownMembers(true)) != nil || strings.TrimSpace(input.Text) == "" || strings.ContainsRune(input.Text, 0) {
				writeError(out, http.StatusBadRequest, "expected nonempty notification text")
				return
			}

			value = input.Text
		}
	default:
		if req.ContentLength != 0 {
			writeError(out, http.StatusBadRequest, "expected an empty request body")
			return
		}
	}

	switch req.Pattern {
	case notificationRedeem, notificationInbox, notificationAck:
		scheme := "Grant "
		if req.Pattern == notificationRedeem {
			scheme = "Code "
		}

		headers := req.Header.Values("Authorization")
		req.Header.Del("Authorization")
		if len(headers) != 1 || !strings.HasPrefix(headers[0], scheme) || !apikey.ValidName(headers[0][len(scheme):]) {
			writeError(out, http.StatusUnauthorized, errNotifyDenied.Error())
			return
		}

		value = headers[0][len(scheme):]
	}

	status, result, err := handler.applyNotification(req, value)
	if err != nil {
		switch {
		case errors.Is(err, errNotifyDenied):
			status = http.StatusUnauthorized
		case errors.Is(err, errNotifyFull):
			status = http.StatusTooManyRequests
		case errors.Is(err, errNotifyName):
			status = http.StatusConflict
		case errors.Is(err, errNotifyMissing):
			status = http.StatusNotFound
		case errors.Is(err, errNotifyLarge):
			status = http.StatusRequestEntityTooLarge
		default:
			writeError(out, http.StatusServiceUnavailable, "notification service unavailable")
			return
		}

		writeError(out, status, err.Error())
		return
	}

	if result != nil {
		out.Header().Set("Content-Type", "application/json")
	}

	out.WriteHeader(status)
	if result != nil {
		json.NewEncoder(out).Encode(result)
	}
}

func (handler *Handler) applyNotification(req *http.Request, value string) (int, any, error) {
	hub := handler.notifications
	hub.requests.Lock()
	defer hub.requests.Unlock()
	entry, _ := req.Context().Value(identityKey{}).(apikey.Entry)
	if entry.ID == "" {
		handler.mu.Lock()
		client := hub.lookup(value, req.Pattern != notificationRedeem)
		handler.mu.Unlock()
		if client == nil {
			return 0, nil, errNotifyDenied
		}
	}

	entries, err := handler.router.options.Keys.List()
	if err != nil {
		return 0, nil, err
	}

	active := make(map[string]apikey.Entry, len(entries))
	for _, key := range entries {
		active[key.ID] = key
	}

	handler.mu.Lock()
	defer handler.mu.Unlock()
	if handler.closing || handler.drained != nil || req.Context().Err() != nil {
		return http.StatusServiceUnavailable, nil, nil
	}

	now := time.Now().UTC()
	hub.prune(active, now)
	id := req.PathValue("id")
	switch req.Pattern {
	case notificationRedeem:
		info, grant, err := hub.redeem(value, now)
		return http.StatusOK, map[string]any{"client": info, "grant": grant}, err
	case notificationInbox, notificationAck:
		client := hub.lookup(value, true)
		if client == nil {
			return 0, nil, errNotifyDenied
		}

		if req.Pattern == notificationAck {
			return http.StatusNoContent, nil, client.acknowledge(id)
		}

		return http.StatusOK, map[string]any{"data": append([]notificationMessage{}, client.inbox...)}, nil
	}

	if current, ok := active[entry.ID]; !ok || current.Username != entry.Username || current.Expired(now) {
		return 0, nil, errNotifyDenied
	}

	switch req.Pattern {
	case notificationIssue:
		info, code, err := hub.issue(entry, value, now)
		return http.StatusCreated, map[string]any{"client": info, "code": code}, err
	case notificationSend:
		messageID, err := hub.send(entry, id, value, now)
		return http.StatusCreated, map[string]string{"id": messageID}, err
	case "GET /v1/notifications/clients":
		return http.StatusOK, map[string]any{"data": hub.list(entry)}, nil
	case "DELETE /v1/notifications/clients/{id}":
		client := hub.clients[id]
		if client == nil || client.entry.ID != entry.ID {
			return 0, nil, errNotifyMissing
		}

		delete(hub.clients, id)
		return http.StatusNoContent, nil, nil
	default:
		return 0, nil, errNotifyDenied
	}
}

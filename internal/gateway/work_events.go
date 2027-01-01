package gateway

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	jsonv2 "encoding/json/v2"
	"net"
	"net/http"
	"os"
	"slices"
	"strings"
	"time"

	"github.com/heucuva/llmgw/internal/apikey"
)

// Only the normalized event and a digest of the source ID may survive the
// reader. A bridge cannot supply a prompt, destination, credential or grant.
func readWorkEvent(kind string, data []byte) (workEvent, string, error) {
	var id string
	event := workEvent{Kind: kind, Count: 1}
	switch kind {
	case "gmail":
		var push struct {
			Message struct {
				ID        string    `json:"messageId"`
				Data      string    `json:"data"`
				Published time.Time `json:"publishTime"`
			} `json:"message"`
			Subscription string `json:"subscription"`
		}
		if jsonv2.Unmarshal(data, &push, jsonv2.RejectUnknownMembers(true)) != nil || push.Subscription == "" || !apikey.ValidName(push.Message.ID) {
			return event, "", errWorkInput
		}

		raw, err := base64.StdEncoding.DecodeString(push.Message.Data)
		if err != nil {
			raw, err = base64.RawURLEncoding.DecodeString(strings.TrimRight(push.Message.Data, "="))
		}

		defer clear(raw)
		var notice struct {
			Email   string          `json:"emailAddress"`
			History json.RawMessage `json:"historyId"`
		}
		var history json.Number
		if err != nil || jsonv2.Unmarshal(raw, &notice, jsonv2.RejectUnknownMembers(true)) != nil ||
			notice.Email == "" || json.Unmarshal(notice.History, &history) != nil || history == "" ||
			strings.Trim(string(history), "0123456789") != "" {
			return event, "", errWorkInput
		}

		event.Type, id = "mail_changed", push.Message.ID
	case "imap":
		var mail struct {
			Validity uint32 `json:"uidvalidity"`
			UID      uint32 `json:"uid"`
		}
		if jsonv2.Unmarshal(data, &mail, jsonv2.RejectUnknownMembers(true)) != nil || mail.UID == 0 || mail.Validity == 0 {
			return event, "", errWorkInput
		}

		event.Type, id = "mail_arrived", workDigest(mail)
	case "mcp":
		var notice struct {
			ID           string `json:"event_id"`
			Notification struct {
				Version string `json:"jsonrpc"`
				Method  string `json:"method"`
				Params  struct {
					URI string `json:"uri,omitempty"`
				} `json:"params,omitempty"`
			} `json:"notification"`
		}
		if jsonv2.Unmarshal(data, &notice, jsonv2.RejectUnknownMembers(true)) != nil || !apikey.ValidName(notice.ID) ||
			notice.Notification.Version != "2.0" || !slices.Contains([]string{"notifications/resources/updated",
			"notifications/resources/list_changed", "notifications/prompts/list_changed", "notifications/tools/list_changed"}, notice.Notification.Method) {
			return event, "", errWorkInput
		}

		event.Type, id = notice.Notification.Method, notice.ID
	case "webhook":
		var hook struct {
			ID    string `json:"id"`
			Type  string `json:"type"`
			Count int    `json:"count"`
		}
		if jsonv2.Unmarshal(data, &hook, jsonv2.RejectUnknownMembers(true)) != nil || !apikey.ValidName(hook.ID) ||
			!slices.Contains([]string{"changed", "alert", "ready", "heartbeat"}, hook.Type) || hook.Count < 1 || hook.Count > 1000000 {
			return event, "", errWorkInput
		}

		event.Type, event.Count, id = hook.Type, hook.Count, hook.ID
	default:
		return event, "", errWorkDenied
	}

	return event, workDigest([]string{kind, id}), nil
}

func (index sessionIndex) workSession(item *workItem) bool {
	if item.Session == "" {
		return true
	}

	session := index.Sessions[item.Session]
	return session != nil && session.Owner == item.Owner && session.Username == item.Entry.Username &&
		session.Conversation.Parent == "" && !session.Conversation.Archived
}

func (board workBoard) busy(job string) bool {
	for _, item := range board {
		if item.JobID == job && !item.terminal() {
			return true
		}
	}

	return false
}

func (handler *Handler) triggerWork(index sessionIndex, job *workItem, event workEvent, now time.Time, config Config) {
	state := job.Job
	state.Pending = nil
	job.touch(workActive, now)
	trigger := state.Trigger
	if state.LastState != "" && (trigger.Condition == "previous_failed" && state.LastState != workFailed && state.LastState != workInterrupted ||
		trigger.Condition == "previous_completed" && state.LastState != workDone) {
		state.Skipped++
		return
	}

	if trigger.Condition == "session_idle" {
		handler.mu.Lock()
		busy := handler.turns[job.Session] != nil
		handler.mu.Unlock()
		if session := index.Sessions[job.Session]; session == nil || session.Pending != nil || busy {
			state.Skipped++
			return
		}
	}

	if index.Work.busy(job.ID) {
		if trigger.Overlap == "coalesce" {
			state.Pending = &event
		} else {
			state.Skipped++
		}
		return
	}

	if !index.Work.room(job.Owner, job.Lane, config.Sessions.Work) {
		job.Alert = "capacity reached; purge history before resume"
		state.Pending = &event
		job.touch(workHeld, now)
		return
	}

	run := newWorkItem(job.workSpec, job.Entry, job.Owner, now)
	run.JobID, run.Deadline = job.ID, job.Deadline
	run.Binding = config.workBinding(run)
	if event.Kind != "" {
		run.Event = &event
	}

	index.Work[run.ID] = run
}

func (handler *Handler) scheduleWork(index sessionIndex, item *workItem, now time.Time, config Config) bool {
	state := item.Job
	if item.State != workActive || state == nil {
		return false
	}

	if state.Pending != nil && !index.Work.busy(item.ID) {
		handler.triggerWork(index, item, *state.Pending, now, config)
		return true
	}

	if state.Next.IsZero() {
		if state.Trigger.Source == "" && state.Pending == nil && !index.Work.busy(item.ID) {
			index.Work.finish(item, workDone, "", now)
			return true
		}
		return false
	}

	if now.Before(state.Next) {
		return false
	}

	due := state.Next
	state.Next = state.Trigger.advance(due, now)
	if now.Sub(due) >= time.Minute && state.Trigger.Misfire == "skip" {
		state.Skipped++
		item.touch(workActive, now)
		return true
	}

	handler.triggerWork(index, item, workEvent{}, now, config)
	return true
}

func (handler *Handler) lifecycleWork(index sessionIndex, item *workItem, now time.Time, config Config) {
	// Do not feed generated work or delivery outcomes back into the scheduler.
	if item.Job != nil || item.Parent != "" || item.JobID != "" {
		return
	}

	for _, job := range index.Work {
		if job.Job == nil || job.State != workActive || !job.owned(item.Owner, item.Entry.Username) || !now.Before(job.Deadline) ||
			config.Sessions.Work.Sources[job.Job.Trigger.Source].Kind != "lifecycle" || !config.allowsWork(job) {
			continue
		}

		handler.triggerWork(index, job, workEvent{Kind: "lifecycle", Type: item.State, Count: 1}, now, config)
	}
}

func (handler *Handler) acceptWorkEvent(entry apikey.Entry, id, source string, data []byte, config Config) (bool, error) {
	grant, ok := config.Sessions.Work.Sources[source]
	if !ok || grant.Bridge != entry.Username || grant.KeyName != entry.Name || grant.Kind == "lifecycle" {
		return false, errWorkDenied
	}

	event, digest, err := readWorkEvent(grant.Kind, data)
	if err != nil {
		return false, err
	}

	duplicate := false
	err = handler.withSessions(entry, func(index sessionIndex, _ string, now time.Time, policy SessionPolicy) (bool, error) {
		item := index.Work[id]
		if item == nil || item.Job == nil || item.Job.Trigger.Source != source || !config.allowsWork(item) {
			return false, errWorkDenied
		}

		if item.Job.Seen[digest] {
			duplicate = true
			return false, nil
		}

		if item.State != workActive || !now.Before(item.Deadline) || !index.workSession(item) {
			return false, errWorkState
		}

		if len(item.Job.Seen) >= policy.Work.MaxEvents {
			return false, errWorkFull
		}

		if item.Job.Seen == nil {
			item.Job.Seen = make(map[string]bool)
		}

		item.Job.Seen[digest] = true
		handler.triggerWork(index, item, event, now, config)
		return true, nil
	})
	return duplicate, err
}

func (handler *Handler) deliverWork(ctx context.Context, item *workItem, config Config) (string, string) {
	if item.Notify != "" {
		handler.mu.Lock()
		defer handler.mu.Unlock()
		if handler.closing || ctx.Err() != nil || handler.notifications == nil {
			return "failed", "paired delivery unavailable"
		}

		if _, err := handler.notifications.send(item.Entry, item.Notify, item.Result, time.Now().UTC()); err != nil {
			return "failed", "paired delivery unavailable"
		}

		return "delivered", ""
	}

	target := config.Sessions.Work.Webhooks[item.Webhook]
	key := os.Getenv(target.KeyEnv)
	if key == "" {
		return "failed", "delivery credential unavailable"
	}

	action := config.webhookAction(item)
	if _, err := handler.checkAction(item.Entry, action, false, item.Approval, item, false); err != nil {
		return "held", "delivery requires fresh authorization"
	}

	body := []byte(action.Input)
	defer clear(body)
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, target.URL, bytes.NewReader(body))
	if err != nil {
		return "failed", "delivery target invalid"
	}

	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", "Bearer "+key)
	req.Header.Set("Idempotency-Key", item.ID)
	dialer := new(net.Dialer)
	if !localEmbeddingURL(target.URL) {
		dialer.Control = researchGuard.Safe
	}

	transport := &http.Transport{DialContext: dialer.DialContext, DisableKeepAlives: true, DisableCompression: true,
		MaxResponseHeaderBytes: int64(handler.Runtime().HeaderBytes)}
	response, err := transport.RoundTrip(req)
	if err != nil {
		return "uncertain", "webhook outcome unknown; not replayed"
	}

	defer response.Body.Close()
	if response.StatusCode < 200 || response.StatusCode >= 300 {
		return "failed", "webhook rejected; not replayed"
	}

	return "delivered", ""
}

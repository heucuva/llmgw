package gateway

import (
	"context"
	"encoding/json"
	"net/http"
	"time"

	"github.com/heucuva/llmgw/internal/apikey"
)

type taskState uint8

const (
	taskRunning     taskState = 1
	taskCompleted   taskState = 2
	taskFailed      taskState = 3
	taskCanceled    taskState = 4
	taskInterrupted taskState = 5
	taskTimedOut    taskState = 6
	taskQueued      taskState = 7
	taskHeld        taskState = 8
)

var taskNames = [...]string{taskRunning: "running", taskCompleted: "completed", taskFailed: "failed",
	taskCanceled: "canceled", taskInterrupted: "interrupted", taskTimedOut: "timed_out", taskQueued: "queued", taskHeld: "held"}

type sessionReceipt struct {
	ID      string    `json:"id"`
	State   taskState `json:"state"`
	Started time.Time `json:"started_at"`
	Updated time.Time `json:"updated_at"`
}

func newSessionReceipt(id string, now time.Time) *sessionReceipt {
	stamp := now.Truncate(time.Second)
	return &sessionReceipt{ID: id, State: taskRunning, Started: stamp, Updated: stamp}
}

func (receipt *sessionReceipt) valid(turns map[string]bool) bool {
	return apikey.ValidName(receipt.ID) && receipt.State >= taskRunning && receipt.State <= taskHeld &&
		!receipt.Started.IsZero() && !receipt.Updated.Before(receipt.Started) &&
		(receipt.State != taskCompleted || turns[receipt.ID]) && (receipt.State != taskRunning || !turns[receipt.ID])
}

func (receipt *sessionReceipt) finish(state taskState, now time.Time) {
	receipt.State = state
	if stamp := now.Truncate(time.Second); stamp.After(receipt.Updated) {
		receipt.Updated = stamp
	}
}

func (session *storedSession) runningTask(flight *sessionFlight) bool {
	return session != nil && session.Owner == flight.owner && session.Receipt != nil &&
		session.Receipt.State == taskRunning && session.Receipt.ID == flight.id
}

func (policy SessionPolicy) recoverTasks(store *apikey.AssistantStore) (time.Time, error) {
	var next time.Time
	err := policy.access(store, func(index sessionIndex, now time.Time) (bool, error) {
		changed := index.holdPending(now)
		changed = index.recoverCoding(now) || changed
		for _, report := range index.Reports {
			if report.State == reportRunning {
				report.State, report.Reserve, changed = reportInterrupted, "", true
			}
		}
		changed = index.recoverFlows(now) || changed
		changed = index.Work.recover(now) || changed
		if memory := policy.Memory; memory != nil && memory.MaintenanceInterval > 0 {
			changed = index.maintainMemory(*memory, now) || changed
		}
		if reminders := policy.Reminders; reminders != nil && reminders.MinInterval > 0 {
			var due bool
			next, due = index.scheduleReminders(*reminders, now)
			changed = changed || due
		}

		for _, session := range index.Sessions {
			if receipt := session.Receipt; receipt != nil && receipt.State == taskRunning {
				receipt.finish(taskInterrupted, now)
				changed = true
			}
		}

		return changed, nil
	})
	return next, err
}

func (handler *Handler) endFailedTask(id string, flight *sessionFlight) {
	handler.mu.Lock()
	closing := handler.closing
	handler.mu.Unlock()
	state := taskFailed
	switch {
	case closing:
		state = taskInterrupted
	case flight.ctx.Err() == context.Canceled:
		state = taskCanceled
	case flight.ctx.Err() == context.DeadlineExceeded:
		state = taskTimedOut
	}

	err := handler.config.Sessions.access(handler.router.options.Assistant, func(index sessionIndex, now time.Time) (bool, error) {
		session := index.Sessions[id]
		if !session.runningTask(flight) {
			return false, nil
		}

		session.Receipt.finish(state, now)
		if !session.replacing(flight.id) || closing {
			session.holdFollowups()
		}

		return true, nil
	})
	if logger := handler.router.options.Logger; err != nil && logger != nil {
		logger.Print("detached task receipt unavailable; completion uncertain")
	}
}

func (handler *Handler) taskReceipt(session *storedSession, now time.Time) sessionReceipt {
	if session.Receipt == nil {
		return sessionReceipt{}
	}

	receipt := *session.Receipt
	if receipt.State == taskRunning {
		handler.mu.Lock()
		flight := handler.turns[session.Conversation.ID]
		if flight == nil || !flight.detached || flight.id != receipt.ID {
			receipt.finish(taskInterrupted, now)
		}

		handler.mu.Unlock()
	}

	return receipt
}

func (receipt sessionReceipt) metadata() map[string]any {
	if receipt.State == 0 {
		return nil
	}

	return map[string]any{
		"id": receipt.ID, "state": taskNames[receipt.State], "started_at": receipt.Started, "updated_at": receipt.Updated,
	}
}

func (handler *Handler) sessionTask(out http.ResponseWriter, req *http.Request) {
	if !handler.beginRequest(out, req) {
		return
	}

	defer handler.finishRequest()
	entry, _ := req.Context().Value(identityKey{}).(apikey.Entry)
	id := req.PathValue("id")
	var receipt sessionReceipt
	err := handler.withSessions(entry, func(index sessionIndex, owner string, now time.Time, policy SessionPolicy) (bool, error) {
		session := index.Sessions[id]
		if session == nil || session.Owner != owner || session.Username != entry.Username || session.Receipt == nil {
			return false, errSessionMissing
		}

		receipt = handler.taskReceipt(session, now)
		return false, nil
	})
	if err != nil {
		sessionError(out, err)
		return
	}

	out.Header().Set("Content-Type", "application/json")
	json.NewEncoder(out).Encode(receipt.metadata())
}

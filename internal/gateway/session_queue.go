package gateway

import (
	"context"
	"crypto/rand"
	"encoding/json"
	"errors"
	"net/http"
	"strings"
	"time"

	"github.com/heucuva/llmgw/internal/apikey"
)

type DetachedQueuePolicy struct {
	MaxWaiting  int `json:"max_waiting"`
	MaxPerOwner int `json:"max_per_owner"`
}

// Entry contains listener key metadata, never the bearer token. A hold
// discards that authority and invalidates any previous review.
type pendingTurn struct {
	User          string        `json:"user"`
	DraftRevision string        `json:"draft_revision,omitempty"`
	Revision      string        `json:"revision"`
	Order         uint64        `json:"order,omitempty"`
	Entry         *apikey.Entry `json:"entry,omitempty"`
}

func (session *storedSession) validPending(turns map[string]bool) bool {
	pending, receipt := session.Pending, session.Receipt
	if pending == nil {
		return receipt == nil || receipt.State != taskQueued && receipt.State != taskHeld
	}

	if receipt == nil || turns[receipt.ID] || session.Conversation.Parent != "" || session.Conversation.Archived ||
		strings.TrimSpace(pending.User) == "" || !apikey.ValidName(pending.Revision) ||
		pending.DraftRevision != "" && !apikey.ValidName(pending.DraftRevision) {
		return false
	}

	if receipt.State == taskHeld {
		return pending.Entry == nil && pending.Order == 0
	}

	entry := pending.Entry
	return receipt.State == taskQueued && pending.Order > 0 && entry != nil &&
		entry.Username == session.Username && apikey.ValidName(entry.ID) && apikey.ValidName(entry.Name)
}

func (session *storedSession) holdTurn(now time.Time) {
	session.Pending.Order = 0
	session.Pending.Entry = nil
	session.Pending.Revision = rand.Text()
	session.Receipt.finish(taskHeld, now)
}

func (index sessionIndex) holdPending(now time.Time) bool {
	changed := false
	for _, session := range index.Sessions {
		if session.Pending != nil {
			session.holdTurn(now)
			changed = true
		}
	}

	return changed
}

func (index sessionIndex) nextQueued() *storedSession {
	var first *storedSession
	for _, session := range index.Sessions {
		pending := session.Pending
		if pending != nil && pending.Order != 0 && (first == nil || pending.Order < first.Pending.Order) {
			first = session
		}
	}

	return first
}

func (index sessionIndex) enqueue(session *storedSession, pending pendingTurn, entry apikey.Entry, limits DetachedQueuePolicy, now time.Time) error {
	var total, owned int
	var last uint64
	for _, other := range index.Sessions {
		if other.Pending == nil || other == session {
			continue
		}

		total++
		if other.Owner == session.Owner {
			owned++
		}

		last = max(last, other.Pending.Order)
	}

	if total >= limits.MaxWaiting || owned >= limits.MaxPerOwner || last+1 == 0 {
		return errDetachedLimit
	}

	pending.Order, pending.Entry, pending.Revision = last+1, &entry, rand.Text()
	session.Pending = &pending
	session.Receipt.finish(taskQueued, now)
	return nil
}

var errPendingChanged = errors.New("expected the current held turn ETag in If-Match")

func (handler *Handler) pendingSessionTurn(out http.ResponseWriter, req *http.Request) {
	if !handler.beginRequest(out, req) {
		return
	}

	defer handler.finishRequest()
	if req.ContentLength != 0 {
		writeError(out, http.StatusBadRequest, "expected an empty request body")
		return
	}

	entry, _ := req.Context().Value(identityKey{}).(apikey.Entry)
	id, turn := req.PathValue("id"), req.PathValue("turn")
	var pending pendingTurn
	var state taskState
	err := handler.withSessions(entry, func(index sessionIndex, owner string, now time.Time, policy SessionPolicy) (bool, error) {
		session := index.Sessions[id]
		if session == nil || session.Owner != owner || session.Username != entry.Username ||
			session.Pending == nil || session.Receipt.ID != turn {
			return false, errSessionMissing
		}

		pending, state = *session.Pending, session.Receipt.State
		if req.Method != http.MethodPost {
			return false, nil
		}

		match := req.Header.Values("If-Match")
		if state != taskHeld || len(match) != 1 || match[0] != `"`+pending.Revision+`"` || len(req.Header.Values("If-None-Match")) != 0 {
			return false, errPendingChanged
		}

		if err := handler.router.checkAgent(session.Conversation, entry.Username); err != nil {
			return false, err
		}

		return true, index.enqueue(session, pending, entry, *policy.DetachedQueue, now)
	})
	switch {
	case errors.Is(err, errPendingChanged):
		writeError(out, http.StatusPreconditionFailed, err.Error())
	case errors.Is(err, errDetachedLimit):
		writeError(out, http.StatusTooManyRequests, err.Error())
	case err != nil:
		sessionError(out, err)
	case req.Method == http.MethodPost:
		handler.queue.reschedule()
		out.Header().Set("Location", "/v1/sessions/"+id+"/turns/"+turn)
		writeAcceptedTurn(out, turn, taskQueued)
	default:
		out.Header().Set("Content-Type", "application/json")
		out.Header().Set("ETag", `"`+pending.Revision+`"`)
		json.NewEncoder(out).Encode(map[string]string{"id": turn, "user": pending.User, "state": taskNames[state]})
	}
}

func (handler *Handler) runTurnQueue(ctx context.Context) {
	defer close(handler.queue.done)
	var retry <-chan time.Time
	for {
		select {
		case <-ctx.Done():
			return
		case <-handler.queue.wake:
		case <-retry:
		}

		retry = nil
		err := handler.dispatchQueued(ctx)
		var limited *agentLimitError
		switch {
		case errors.As(err, &limited):
			retry = time.After(limited.delay)

		case err != nil:
			if logger := handler.router.options.Logger; logger != nil {
				logger.Print("detached queue unavailable; retrying in one minute")
			}

			select {
			case <-ctx.Done():
				return

			case <-time.After(time.Minute):
				handler.queue.reschedule()
			}
		}
	}
}

func (handler *Handler) dispatchQueued(ctx context.Context) error {
	handler.mu.Lock()
	if handler.closing || handler.drained != nil || handler.detached >= handler.config.Sessions.MaxDetached {
		handler.mu.Unlock()
		return nil
	}

	// Drain must wait for the preflight transaction even before a detached
	// slot has been claimed. Never hold the handler mutex across store I/O.
	handler.active++
	policy, store := *handler.config.Sessions, handler.router.options.Assistant
	handler.mu.Unlock()
	defer handler.finishRequest()

	var first *storedSession
	err := policy.access(store, func(index sessionIndex, _ time.Time) (bool, error) {
		first = index.nextQueued()
		return false, nil
	})
	if err != nil || first == nil {
		return err
	}

	id, entry := first.Conversation.ID, *first.Pending.Entry
	var flight *sessionFlight
	var chat conversation
	var turn sessionTurn
	dispatch := func(owner string) error {
		return policy.access(store, func(index sessionIndex, now time.Time) (bool, error) {
			session := index.Sessions[id]
			if session == nil || session.Pending == nil || session.Pending.Revision != first.Pending.Revision {
				return false, nil
			}

			chat = session.Conversation
			if owner == "" || session.Owner != owner || entry.Expired(now) || handler.router.checkAgent(chat, entry.Username) != nil {
				session.holdTurn(now)
				return true, nil
			}

			turn = sessionTurn{ID: session.Receipt.ID, User: session.Pending.User}
			var claimErr error
			flight, claimErr = handler.claimSessionTurn(ctx, entry, chat, turn.ID, session.Pending.DraftRevision, true, false)
			if claimErr != nil {
				return false, claimErr
			}

			flight.owner = owner
			session.Pending = nil
			session.Receipt.finish(taskRunning, now)
			return true, nil
		})
	}
	verified := false
	err = handler.router.options.Keys.WithOwner(entry, func(owner string) error {
		verified = true
		return dispatch(owner)
	})
	if !verified {
		// A failed key check can only hold the matching submission.
		if logger := handler.router.options.Logger; logger != nil {
			logger.Print("detached queue could not verify the submitting key; holding for owner review")
		}

		err = dispatch("")
	}

	if err != nil {
		if flight != nil {
			handler.releaseSessionTurn(id, flight)
		}

		if errors.Is(err, errDetachedLimit) {
			// Another send took the last slot before our first store read.
			// Releasing it wakes the queue.
			return nil
		}

		var limited *agentLimitError
		if errors.As(err, &limited) {
			limited.delay = min(limited.delay, time.Until(chat.Expires))
			if !entry.Expires.IsZero() {
				limited.delay = min(limited.delay, time.Until(entry.Expires))
			}
		}

		return err
	}

	if flight != nil {
		go handler.runDetached(flight, entry, chat, turn)
	}

	handler.queue.reschedule()
	return nil
}

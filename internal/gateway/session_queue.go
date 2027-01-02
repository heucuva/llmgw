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
	MaxWaiting   int `json:"max_waiting"`
	MaxPerOwner  int `json:"max_per_owner"`
	MaxFollowups int `json:"max_followups,omitempty"`
}

// Entry contains listener key metadata, never the bearer token. A hold
// discards that authority and invalidates any previous review.
type pendingTurn struct {
	Device        string        `json:"device,omitempty"`
	Enrollment    string        `json:"enrollment,omitempty"`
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
	session.Pending.hold()
	session.Receipt.finish(taskHeld, now)
}

func (pending *pendingTurn) hold() {
	pending.Device, pending.Enrollment = "", ""
	pending.Entry, pending.Order, pending.Revision = nil, 0, rand.Text()
}

func (index sessionIndex) holdPending(now time.Time) bool {
	changed := false
	for _, session := range index.Sessions {
		if len(session.Followups) > 0 {
			session.holdFollowups()
			changed = true
		}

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
		pending := session.queueHead()
		if pending != nil && pending.Order != 0 && (first == nil || pending.Order < first.queueHead().Order) {
			first = session
		}
	}

	return first
}

func (index sessionIndex) enqueue(ctx context.Context, session *storedSession, pending pendingTurn, entry apikey.Entry, limits DetachedQueuePolicy, now time.Time) error {
	if err := index.reserveWaiting(ctx, session, &pending, entry, limits); err != nil {
		return err
	}

	session.Pending = &pending
	session.Receipt.finish(taskQueued, now)
	return nil
}

func (index sessionIndex) reserveWaiting(ctx context.Context, session *storedSession, pending *pendingTurn, entry apikey.Entry, limits DetachedQueuePolicy) error {
	var total, owned int
	var last uint64
	for _, other := range index.Sessions {
		for i := range other.Followups {
			item := &other.Followups[i].Pending
			if item == pending {
				continue
			}

			total++
			if other.Owner == session.Owner {
				owned++
			}

			last = max(last, item.Order)
		}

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
	if device, ok := ctx.Value(pairedKey{}).(pairedDevice); ok {
		pending.Device, pending.Enrollment = device.ID, device.enrollment()
	}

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
	err := handler.withSessionContext(req.Context(), entry, func(index sessionIndex, owner string, now time.Time, policy SessionPolicy) (bool, error) {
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

		return true, index.enqueue(req.Context(), session, pending, entry, *policy.DetachedQueue, now)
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

	head := first.queueHead()
	id, entry := first.Conversation.ID, *head.Entry
	var flight *sessionFlight
	var chat conversation
	var turn sessionTurn
	dispatch := func(owner string) error {
		return policy.access(store, func(index sessionIndex, now time.Time) (bool, error) {
			session := index.Sessions[id]
			if session == nil || session.queueHead() == nil || session.queueHead().Revision != head.Revision {
				return false, nil
			}

			handler.mu.Lock()
			busy := handler.turns[id] != nil || handler.closing || handler.drained != nil
			handler.mu.Unlock()
			if busy {
				return false, errDetachedLimit
			}

			chat = session.Conversation
			claimCtx := ctx
			authorized := owner != "" && session.Owner == owner && !entry.Expired(now)
			if head.Device != "" || head.Enrollment != "" {
				device, hub := index.Devices[head.Device], handler.config.control
				authorized = authorized && device != nil && hub != nil && device.Owner == owner &&
					device.Key.ID == entry.ID && device.Key.Username == entry.Username &&
					device.enrollment() == head.Enrollment && hub.permitted(*device)
				if authorized {
					claimCtx = context.WithValue(ctx, pairedKey{}, *device)
				}
			}

			if !authorized || handler.router.checkAgent(chat, entry.Username) != nil {
				if session.Pending != nil {
					session.holdTurn(now)
				} else {
					session.holdFollowups()
				}

				return true, nil
			}

			turn.User = head.User
			if session.Pending != nil {
				turn.ID = session.Receipt.ID
			} else {
				turn.ID = session.Followups[0].ID
			}

			var claimErr error
			flight, claimErr = handler.claimSessionTurn(claimCtx, entry, chat, turn.ID, head.DraftRevision, true, false)
			if claimErr != nil {
				return false, claimErr
			}

			flight.owner = owner
			if session.Pending != nil {
				session.Pending = nil
				session.Receipt.finish(taskRunning, now)
			} else {
				item := session.Followups[0]
				flight.noteDigest = item.digest()
				if item.Live {
					flight.live = newLiveTurn(entry.ID, int(policy.LiveReplayBytes))
				}

				session.Followups = session.Followups[1:]
				session.Receipt = newSessionReceipt(turn.ID, now)
			}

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

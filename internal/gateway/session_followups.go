package gateway

import (
	"crypto/rand"
	"encoding/json"
	"errors"
	"net/http"
	"slices"
	"strings"
	"time"

	"github.com/heucuva/llmgw/internal/apikey"
)

const (
	modeSteer = "steer"
	modeQueue = "queue"
	modeStop  = "stop_and_send"
	modeFork  = "fork"
)

type sessionFollowup struct {
	ID      string      `json:"id"`
	After   string      `json:"after"`
	Mode    string      `json:"mode"`
	Live    bool        `json:"live,omitempty"`
	Pending pendingTurn `json:"pending"`
}

func (f sessionFollowup) digest() string {
	return workDigest([]any{"followup", f.Mode, f.After, f.Live, f.ID, f.Pending.User})
}

func (f sessionFollowup) valid() bool {
	return (f.Mode == modeSteer || f.Mode == modeQueue || f.Mode == modeStop || f.Mode == modeFork) &&
		apikey.ValidName(f.ID) && apikey.ValidName(f.After) && f.ID != f.After && strings.TrimSpace(f.Pending.User) != ""
}

func (s *storedSession) validFollowups(turns map[string]bool) bool {
	if len(s.Followups) == 0 {
		return true
	}

	if s.Pending != nil || s.Conversation.Parent != "" || s.Conversation.Archived {
		return false
	}

	seen := make(map[string]bool)
	for _, item := range s.Followups {
		p := item.Pending
		if !item.valid() || turns[item.ID] || seen[item.ID] || s.Receipt != nil && s.Receipt.ID == item.ID ||
			!apikey.ValidName(p.Revision) || p.DraftRevision != "" || (p.Entry == nil) != (p.Order == 0) ||
			p.Entry != nil && (p.Entry.Username != s.Username || !apikey.ValidName(p.Entry.ID) || !apikey.ValidName(p.Entry.Name)) {
			return false
		}

		seen[item.ID] = true
	}

	return true
}

func (s *storedSession) waiting() bool {
	return s.Pending != nil || len(s.Followups) > 0
}

func (s *storedSession) queueHead() *pendingTurn {
	if len(s.Followups) != 0 && (s.Receipt == nil || s.Receipt.State != taskRunning) {
		return &s.Followups[0].Pending
	}

	return s.Pending
}

func (s *storedSession) replacing(id string) bool {
	return len(s.Followups) > 0 && s.Followups[0].Mode == modeStop && s.Followups[0].After == id && s.Followups[0].Pending.Entry != nil
}

func (s *storedSession) holdFollowups() {
	for i := range s.Followups {
		p := &s.Followups[i].Pending
		p.Entry, p.Order, p.Revision = nil, 0, rand.Text()
	}
}

func (s *storedSession) insertFollowup(item sessionFollowup) {
	pos := len(s.Followups)
	switch item.Mode {
	case modeSteer:
		for pos > 0 && s.Followups[pos-1].Mode == modeQueue {
			pos--
		}
	case modeStop:
		s.holdFollowups()
		pos = 0
	}

	s.Followups = slices.Insert(s.Followups, pos, item)
}

func (handler *Handler) sessionFollowups(out http.ResponseWriter, req *http.Request) {
	if !handler.beginRequest(out, req) {
		return
	}

	defer handler.finishRequest()
	entry, _ := req.Context().Value(identityKey{}).(apikey.Entry)
	id, target := req.PathValue("id"), req.PathValue("turn")
	read := req.Method == http.MethodGet || req.Method == http.MethodHead
	send := !read && target == ""
	var item sessionFollowup
	if send {
		var input struct {
			ID    string `json:"id"`
			User  string `json:"user"`
			After string `json:"after"`
			Mode  string `json:"mode"`
			Live  bool   `json:"live"`
		}
		if !readNativeSession(out, req, &input, int64(handler.Runtime().RequestBytes)) {
			return
		}

		if input.Mode == "" {
			input.Mode = modeSteer
		}

		item = sessionFollowup{input.ID, input.After, input.Mode, input.Live, pendingTurn{User: input.User}}
		if !item.valid() {
			writeError(out, http.StatusBadRequest, "expected a distinct id, running turn in after, user and valid mode")
			return
		}
	} else if req.ContentLength != 0 {
		writeError(out, http.StatusBadRequest, "expected an empty body")
		return
	}

	var cancel *sessionFlight
	var rows []map[string]any
	var revision string
	destination := id
	state := taskQueued
	err := handler.withSessions(entry, func(index sessionIndex, owner string, now time.Time, p SessionPolicy) (bool, error) {
		s := index.Sessions[id]
		if s == nil || s.Owner != owner || s.Username != entry.Username || s.Conversation.Parent != "" {
			return false, errSessionMissing
		}

		chat := s.Conversation
		revision = chat.Revision
		if read {
			rows = make([]map[string]any, 0, len(s.Followups))
			for _, f := range s.Followups {
				rows = append(rows, map[string]any{"id": f.ID, "mode": f.Mode, "after": f.After, "user": f.Pending.User,
					"live": f.Live, "revision": f.Pending.Revision, "held": f.Pending.Entry == nil})
			}

			return false, nil
		}

		if !send {
			i := slices.IndexFunc(s.Followups, func(f sessionFollowup) bool { return f.ID == target })
			if i < 0 {
				return false, errSessionMissing
			}

			item = s.Followups[i]
			if tags := req.Header.Values("If-Match"); len(tags) != 1 || tags[0] != `"`+item.Pending.Revision+`"` {
				return false, errPendingChanged
			}

			if req.Method == http.MethodDelete {
				s.Followups = slices.Delete(s.Followups, i, i+1)
				return true, nil
			}

			if i != 0 || item.Pending.Entry != nil || s.Receipt != nil && s.Receipt.State == taskRunning {
				return false, errTurnConflict
			}
		}

		if item.Live && (p.LiveReplayBytes == 0 || !handler.router.permissions.allows(entry.Username, scopeSessionLive)) {
			return false, errWorkDenied
		}

		if err := handler.router.checkAgent(chat, entry.Username); err != nil {
			return false, err
		}

		if !send {
			return true, index.reserveWaiting(s, &s.Followups[0].Pending, entry, *p.DetachedQueue)
		}

		digest := item.digest()
		fork := workDigest([]string{id, item.After, item.ID})
		if item.Mode == modeFork {
			for key, branch := range index.Sessions {
				if branch.Owner == owner && branch.Username == entry.Username && branch.ForkRequest == fork {
					destination, s = key, branch
					break
				}
			}
		}

		for _, f := range s.Followups {
			if f.ID == item.ID {
				if f.digest() != digest {
					return false, errTurnConflict
				}

				if f.Pending.Entry == nil {
					state = taskHeld
				}

				return false, nil
			}
		}

		for _, saved := range s.Conversation.Turns {
			if saved.ID == item.ID {
				if s.NoteDigests[item.ID] != digest {
					return false, errTurnConflict
				}

				state = taskCompleted
				return false, nil
			}
		}

		if s.Receipt != nil && s.Receipt.ID == item.ID && s.Receipt.State == taskRunning {
			handler.mu.Lock()
			flight := handler.turns[destination]
			handler.mu.Unlock()
			if flight != nil && s.runningTask(flight) && flight.noteDigest == digest {
				state = taskRunning
				return false, nil
			}

			return false, errTurnConflict
		}

		if destination != id {
			return false, errTurnConflict
		}

		if !sessionMatch(req, chat) {
			return false, errSessionChanged
		}

		handler.mu.Lock()
		flight := handler.turns[id]
		handler.mu.Unlock()
		if chat.Archived || flight == nil || !flight.detached || flight.id != item.After || flight.ctx.Err() != nil ||
			!s.runningTask(flight) || s.replacing(flight.id) {
			return false, errTurnConflict
		}

		if item.Mode == modeFork {
			chat.ID, chat.Created, chat.Archived, chat.Pinned = rand.Text(), now, false, false
			chat.Turns = slices.Clone(chat.Turns)
			for i := range chat.Turns {
				chat.Turns[i].Cursor = rand.Text()
			}

			chat.touch(now, p)
			destination = chat.ID
			s = &storedSession{Conversation: chat, Owner: owner, Username: entry.Username, ContextStart: s.ContextStart, ForkRequest: fork}
			index.Sessions[destination] = s
		}

		if len(s.Followups) >= p.DetachedQueue.MaxFollowups {
			return false, errDetachedLimit
		}

		if err := index.reserveWaiting(s, &item.Pending, entry, *p.DetachedQueue); err != nil {
			return false, err
		}

		s.insertFollowup(item)
		if item.Mode == modeStop {
			cancel = flight
		}

		return true, nil
	})
	switch {
	case errors.Is(err, errDetachedLimit):
		writeError(out, http.StatusTooManyRequests, err.Error())
	case errors.Is(err, errPendingChanged):
		writeError(out, http.StatusPreconditionFailed, err.Error())
	case errors.Is(err, errWorkDenied):
		writeError(out, http.StatusForbidden, "live attachment unavailable")
	case err != nil:
		sessionError(out, err)
	case read:
		out.Header().Set("Content-Type", "application/json")
		out.Header().Set("ETag", `"`+revision+`"`)
		json.NewEncoder(out).Encode(map[string]any{"data": rows})
	default:
		if cancel != nil {
			cancel.cancel()
		}

		handler.queue.reschedule()
		if req.Method == http.MethodDelete {
			out.WriteHeader(http.StatusNoContent)
			return
		}

		out.Header().Set("Location", "/v1/sessions/"+destination+"/turns/"+item.ID)
		writeAcceptedTurn(out, item.ID, state)
	}
}

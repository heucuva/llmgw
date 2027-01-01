package gateway

import (
	"encoding/json"
	jsonv2 "encoding/json/v2"
	"io"
	"net/http"
	"slices"
	"strings"
	"time"

	"github.com/heucuva/llmgw/internal/apikey"
)

const workEventRoute = "POST /v1/work/events/{source}/{id}"

func (handler *Handler) registerWork(register func(string, string, http.HandlerFunc)) {
	write := handler.router.permissions.require(scopeWorkWrite, handler.serveWork)
	register("GET /v1/work", scopeWorkRead, handler.serveWork)
	register("GET /v1/work/inbox", scopeWorkRead, handler.serveWork)
	register("GET /v1/sessions/{session}/work/inbox", scopeWorkRead, handler.router.permissions.require(scopeSessionRead, handler.serveWork))
	register("GET /v1/work/items/{id}", scopeWorkRead, handler.serveWork)
	register("GET /v1/work/items/{id}/history", scopeWorkRead, handler.serveWork)
	register("POST /v1/work/tasks", scopeWorkRead, write)
	register("POST /v1/work/jobs", scopeWorkRead, handler.router.permissions.require(scopeWorkSchedule, write))
	register("POST /v1/work/items/{id}/{action}", scopeWorkRead, write)
	register("DELETE /v1/work/items/{id}", scopeWorkRead, write)
	register(workEventRoute, scopeWorkEvents, handler.serveWork)
}

func workError(out http.ResponseWriter, err error) {
	switch err {
	case errWorkInput, errWorkClock:
		writeError(out, http.StatusBadRequest, err.Error())
	case errWorkDenied:
		writeError(out, http.StatusForbidden, err.Error())
	case errWorkMissing:
		writeError(out, http.StatusNotFound, err.Error())
	case errWorkChanged:
		writeError(out, http.StatusPreconditionFailed, err.Error())
	case errWorkState:
		writeError(out, http.StatusConflict, err.Error())
	case errWorkFull:
		writeError(out, http.StatusInsufficientStorage, err.Error())
	default:
		sessionError(out, err)
	}
}

type workRequest struct {
	workSpec
	Trigger  *workTrigger `json:"trigger,omitempty"`
	Parent   string       `json:"parent,omitempty"`
	After    string       `json:"after,omitempty"`
	Side     bool         `json:"side,omitempty"`
	Hold     bool         `json:"hold,omitempty"`
	Proposal *int         `json:"proposal,omitempty"`
}

func (board workBoard) authorized(item *workItem, config Config) bool {
	path := board.chain(item)
	if len(path) > config.Sessions.Work.MaxDepth+1 {
		return false
	}

	for i, ancestor := range path {
		if !ancestor.owned(item.Owner, item.Entry.Username) || !config.allowsWork(ancestor) {
			return false
		}

		if i > 0 && ancestor.Job == nil {
			for _, child := range path[:i] {
				if !slices.Contains(config.Agents[ancestor.Agent].Delegates, child.Agent) {
					return false
				}
			}
		}
	}

	return true
}

func (index sessionIndex) createWork(config Config, input workRequest, owner string, entry apikey.Entry, now time.Time) (*workItem, error) {
	board, p := index.Work, config.Sessions.Work
	item := newWorkItem(input.workSpec, entry, owner, now)
	item.Parent, item.After, item.Side = input.Parent, input.After, input.Side
	lane := item.Lane
	if strings.TrimSpace(item.Goal) == "" || memorySecret(item.Goal) || item.Notify != "" && item.Webhook != "" ||
		item.AllowExternal && item.Webhook == "" || item.Side && item.Parent == "" || input.Proposal != nil && input.Parent == "" {
		return nil, errWorkInput
	}

	if input.Trigger != nil {
		if input.Parent != "" || input.After != "" || input.Trigger.Condition == "session_idle" && item.Session == "" {
			return nil, errWorkInput
		}

		due, err := input.Trigger.first(now)
		if err != nil || !due.IsZero() && !due.Before(item.Deadline) {
			return nil, errWorkClock
		}

		item.Job = &workJob{Trigger: *input.Trigger, Next: due}
		item.touch(workActive, now)
		lane = ""
	}

	if item.After != "" {
		dependency := board[item.After]
		if !dependency.owned(owner, entry.Username) || dependency.Job != nil || dependency.Parent != item.Parent || dependency.JobID != "" {
			return nil, errWorkMissing
		}
	}

	if item.Parent != "" {
		parent := board[item.Parent]
		if !parent.owned(owner, entry.Username) || parent.Job != nil || parent.JobID != "" || parent.Closed || parent.State == workCanceled ||
			parent.State == workFailed || parent.State == workInterrupted || !parent.Deadline.After(now) {
			return nil, errWorkState
		}

		if item.Notify != "" || item.Webhook != "" || item.Session != "" && item.Session != parent.Session {
			return nil, errWorkDenied
		}

		item.Session = parent.Session
		for _, ancestor := range board.chain(parent) {
			if ancestor.Closed || ancestor.State == workInterrupted || ancestor.State == workCanceled || ancestor.State == workFailed {
				return nil, errWorkState
			}
		}

		if parent.Deadline.Before(item.Deadline) {
			item.Deadline = parent.Deadline
		}

		children := 0
		for _, other := range board {
			if other.Parent == parent.ID {
				children++
			}
		}

		if children >= p.MaxChildren {
			return nil, errWorkFull
		}

		if proposal := input.Proposal; proposal != nil {
			if *proposal < 0 || *proposal >= len(parent.Proposals) ||
				parent.Proposals[*proposal] != (workProposal{Agent: item.Agent, Lane: item.Lane, Goal: item.Goal}) {
				return nil, errWorkChanged
			}

			parent.Proposals = slices.Delete(parent.Proposals, *proposal, *proposal+1)
			parent.touch(parent.State, now)
		}
	}

	item.Binding = config.workBinding(item)
	if !board.authorized(item, config) || !index.workSession(item) {
		return nil, errWorkDenied
	}

	if !board.room(owner, lane, p) {
		return nil, errWorkFull
	}

	if input.Hold {
		item.touch(workHeld, now)
	}

	board[item.ID] = item
	return item, nil
}

func (board workBoard) cancelTree(root *workItem, now time.Time) []string {
	var canceled []string
	for _, item := range board {
		if !slices.Contains(board.chain(item), root) {
			continue
		}

		canceled = append(canceled, item.ID)
		item.Closed = true
		item.touch(item.State, now)
		if item.Delivery == "pending" || item.Delivery == "held" || item.Delivery == "sending" {
			item.Delivery = "canceled"
			if item.Lease != "" {
				item.Delivery = "uncertain"
			}

			item.Lease, item.LeaseUntil = "", time.Time{}
			item.touch(item.State, now)
		}

		board.finish(item, workCanceled, "", now)
	}

	return canceled
}

func (index sessionIndex) controlWork(item *workItem, action string, data []byte, entry apikey.Entry, now time.Time, config Config) ([]string, error) {
	board := index.Work
	if action != "steer" && len(data) != 0 {
		return nil, errWorkInput
	}

	switch action {
	case "cancel":
		return board.cancelTree(item, now), nil
	case "ack":
		if !item.terminal() || item.Acknowledged || item.Delivery == "pending" || item.Delivery == "sending" || item.Delivery == "held" {
			return nil, errWorkState
		}

		item.Acknowledged = true
	case "purge":
		if !item.terminal() || !item.Acknowledged || item.Lease != "" || item.Delivery == "pending" || item.Delivery == "held" {
			return nil, errWorkState
		}

		for _, other := range board {
			if other.ancestor() == item.ID || other.After == item.ID {
				return nil, errWorkState
			}
		}

		if parent := board[item.Parent]; parent != nil && !parent.terminal() && !item.Side {
			return nil, errWorkState
		}

		delete(board, item.ID)
		return nil, nil
	case "pause", "yield":
		if item.State != workQueued && item.State != workWaiting && item.State != workActive {
			return nil, errWorkState
		}

		item.State = workHeld
	case "steer":
		var change struct {
			Goal string `json:"goal"`
		}
		if jsonv2.Unmarshal(data, &change, jsonv2.RejectUnknownMembers(true)) != nil || strings.TrimSpace(change.Goal) == "" || memorySecret(change.Goal) {
			return nil, errWorkInput
		}

		if item.State != workHeld || item.JobID != "" {
			return nil, errWorkState
		}

		item.Goal = change.Goal
	case "wait", "resume":
		if item.State != workHeld && item.Delivery != "held" || !now.Before(item.Deadline) {
			return nil, errWorkState
		}

		if action == "wait" && (item.Job != nil || item.terminal()) {
			return nil, errWorkState
		}

		item.Entry = entry
		if !board.authorized(item, config) || !index.workSession(item) {
			return nil, errWorkDenied
		}

		item.Alert = ""
		switch {
		case item.Delivery == "held":
			item.Delivery = "pending"
		case item.Job != nil:
			item.State = workActive
		case action == "wait" || item.WaitChildren:
			item.WaitChildren = true
			item.State = workWaiting
		default:
			item.State = workQueued
		}
	default:
		return nil, errWorkInput
	}

	item.touch(item.State, now)
	return nil, nil
}

type workProgress struct {
	workCard
	Agent   string    `json:"agent"`
	Lane    string    `json:"lane"`
	Blocked bool      `json:"blocked,omitempty"`
	Next    time.Time `json:"next,omitzero"`
}

func (board workBoard) listWork(owner, user, history, session string, inbox bool) []workProgress {
	cards := make([]workProgress, 0)
	for _, item := range board {
		if !item.owned(owner, user) || history != "" && item.ancestor() != history || session != "" && item.Session != session {
			continue
		}

		if inbox && (item.Acknowledged || item.Quiet || !item.terminal() && item.Alert == "") {
			continue
		}

		card := workProgress{workCard: item.workCard, Agent: item.Agent, Lane: item.Lane}
		if item.Job != nil {
			card.Next = item.Job.Next
		} else if !item.terminal() {
			card.Blocked = !board.ready(item)
		}

		cards = append(cards, card)
	}

	slices.SortFunc(cards, func(a, b workProgress) int {
		if order := b.Updated.Compare(a.Updated); order != 0 {
			return order
		}
		return strings.Compare(a.ID, b.ID)
	})
	return cards
}

func (handler *Handler) serveWork(out http.ResponseWriter, req *http.Request) {
	if !handler.beginRequest(out, req) {
		return
	}

	defer handler.finishRequest()
	handler.mu.Lock()
	config := handler.config
	handler.mu.Unlock()
	if !directNativeRequest(req, config.Listen) || req.URL.ForceQuery || req.Context().Value(webChatKey{}) != nil {
		workError(out, errWorkDenied)
		return
	}

	entry, _ := req.Context().Value(identityKey{}).(apikey.Entry)
	id := req.PathValue("id")
	data, err := io.ReadAll(http.MaxBytesReader(out, req.Body, int64(handler.Runtime().RequestBytes)))
	defer clear(data)
	if err != nil {
		writeError(out, http.StatusRequestEntityTooLarge, "work request too large")
		return
	}

	out.Header().Set("Content-Type", "application/json")
	if req.Pattern == workEventRoute {
		duplicate, err := handler.acceptWorkEvent(entry, id, req.PathValue("source"), data, config)
		if err != nil {
			workError(out, err)
			return
		}

		handler.board.reschedule()
		json.NewEncoder(out).Encode(map[string]bool{"duplicate": duplicate})
		return
	}

	var input workRequest
	create := req.Method == http.MethodPost && id == ""
	if create && (jsonv2.Unmarshal(data, &input, jsonv2.RejectUnknownMembers(true)) != nil || (input.Trigger != nil) != (req.Pattern == "POST /v1/work/jobs")) ||
		req.Method != http.MethodPost && len(data) != 0 {
		workError(out, errWorkInput)
		return
	}

	var canceled []string
	var protected *workItem
	var result any
	var tag, location string
	status := http.StatusOK
	err = handler.withSessions(entry, func(index sessionIndex, owner string, now time.Time, policy SessionPolicy) (bool, error) {
		if create {
			item, err := index.createWork(config, input, owner, entry, now)
			if err != nil {
				return false, err
			}

			result, tag, location, status = item.workDetail, item.Revision, "/v1/work/items/"+item.ID, http.StatusCreated
			return true, nil
		}

		item := index.Work[id]
		if id != "" && !item.owned(owner, entry.Username) {
			return false, errWorkMissing
		}

		if req.Method == http.MethodGet || req.Method == http.MethodHead {
			if id == "" || strings.HasSuffix(req.Pattern, "/history") {
				session := req.PathValue("session")
				if session != "" {
					s := index.Sessions[session]
					if s == nil || s.Owner != owner || s.Username != entry.Username {
						return false, errSessionMissing
					}
				}

				result = map[string]any{"data": index.Work.listWork(owner, entry.Username, id, session, strings.HasSuffix(req.Pattern, "/inbox"))}
			} else {
				result, tag = item.workDetail, item.Revision
			}

			return false, nil
		}

		match := req.Header.Values("If-Match")
		if len(match) != 1 || match[0] != `"`+item.Revision+`"` || len(req.Header.Values("If-None-Match")) != 0 {
			return false, errWorkChanged
		}

		action := req.PathValue("action")
		if req.Method == http.MethodDelete {
			action = "purge"
		} else if action == "purge" {
			return false, errWorkInput
		}

		if item.Delivery == "held" && (action == "review" || action == "resume") && handler.identity.reviewer(actionWebhook, item.Webhook) != "" {
			protected = item
			return false, nil
		}

		var err error
		canceled, err = index.controlWork(item, action, data, entry, now, config)
		if action == "purge" {
			status = http.StatusNoContent
		} else {
			result, tag = item.workDetail, item.Revision
		}

		return true, err
	})
	if err != nil {
		if err == errWorkDenied && create && input.Webhook != "" && config.Sessions.Work.Webhooks[input.Webhook].URL != "" {
			if auditErr := handler.recordDenial(entry, actionWebhook, input.Webhook); auditErr != nil {
				sessionError(out, auditErr)
				return
			}
		}

		workError(out, err)
		return
	}

	if protected != nil {
		var input struct {
			Approval string `json:"approval"`
		}
		review := req.PathValue("action") == "review"
		if review && len(data) != 0 || !review && (len(data) == 0 || jsonv2.Unmarshal(data, &input, jsonv2.RejectUnknownMembers(true)) != nil || input.Approval == "") {
			workError(out, errWorkDenied)
			return
		}

		ticket, err := handler.checkAction(entry, config.webhookAction(protected), review, input.Approval, protected, !review)
		if err != nil {
			workError(out, err)
			return
		}

		if review {
			out.WriteHeader(http.StatusAccepted)
			json.NewEncoder(out).Encode(ticket)
			return
		}

		result, tag = protected.workDetail, protected.Revision
	}

	if create || req.Method == http.MethodPost || req.Method == http.MethodDelete {
		handler.board.cancelIDs(canceled)
		handler.board.reschedule()
	}

	if location != "" {
		out.Header().Set("Location", location)
	}

	if tag != "" {
		out.Header().Set("ETag", `"`+tag+`"`)
	}

	out.WriteHeader(status)
	if result != nil {
		json.NewEncoder(out).Encode(result)
	}
}

package gateway

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"net/http"
	"slices"
	"strings"
	"time"

	"github.com/heucuva/llmgw/internal/apikey"
)

type DailyRequest struct {
	Session       string `json:"session,omitempty"`
	Revision      string `json:"revision,omitempty"`
	DraftRevision string `json:"draft_revision,omitempty"`
	Turn          string `json:"turn,omitempty"`
	User          string `json:"user,omitempty"`
	Title         string `json:"title,omitempty"`
	Agent         string `json:"agent,omitempty"`
	AgentRevision string `json:"agent_revision,omitempty"`
	Project       string `json:"project,omitempty"`
	After         string `json:"after,omitempty"`
	Mode          string `json:"mode,omitempty"`
	Resume        bool   `json:"resume,omitempty"`
	Effort        string `json:"effort,omitempty"`
	Attachment    string `json:"attachment,omitempty"`
	FileRevision  string `json:"file_revision,omitempty"`
	AllowFile     bool   `json:"allow_file,omitempty"`
	Recipient     string `json:"recipient,omitempty"`
	Approval      string `json:"approval,omitempty"`
	Decision      string `json:"decision,omitempty"`
	Query         string `json:"query,omitempty"`
}

type dailyKey struct{}

func (h *Handler) dailyMethods(can func(...string) bool) []string {
	p := h.config.Sessions
	if p.Daily == nil || !can(scopeSessionRead, scopeDaily) {
		return nil
	}
	names := []string{"capabilities", "sessions.list", "sessions.get", "sessions.activity", "draft.get", "usage.session"}
	if len(h.router.agents) > 0 {
		names = append(names, "agents.list")
	}
	if can(scopeSessionWrite) {
		names = append(names, "sessions.create", "sessions.fork", "draft.save", "draft.delete", "sessions.stop")
		if can(scopeChat) {
			names = append(names, "sessions.send")
		}
		if can(scopeChat, scopeSessionDetach, scopeSessionQueue, scopeSessionSteer) && p.DetachedQueue != nil && p.DetachedQueue.MaxFollowups > 0 {
			names = append(names, "sessions.steer")
		}
		if can(scopeSessionShare) && p.Sharing != nil {
			names = append(names, "sessions.share", "sessions.unshare", "sessions.shares")
		}
	}
	if p.Sharing != nil {
		names = append(names, "sessions.shared")
	}
	if can(scopeSessionLive, scopeSessionDetach) && p.LiveReplayBytes > 0 && p.MaxDetached > 0 {
		names = append(names, "sessions.resume")
	}
	if p.Attachments != nil && can(scopeAttachmentRead) {
		names = append(names, "attachments.list", "attachments.get")
	}
	if p.Reminders != nil && can(scopeReminderRead) {
		names = append(names, "notifications.list")
	}
	if p.Work != nil && can(scopeWorkRead) {
		names = append(names, "jobs.list")
	}
	if access := h.config.ListenerAccess; can(scopePair) && access != nil && access.Identity != nil && len(access.Identity.Registrations) > 0 {
		names = append(names, "channels.list")
	}
	if h.shares != nil && can(scopeApprove) {
		names = append(names, "approvals.list", "approvals.decide")
	}
	return names
}

func (h *Handler) dailyRequest(out http.ResponseWriter, r *http.Request) {
	out.Header().Set("Cache-Control", "no-store")
	if r.Context().Value(webChatKey{}) == nil && !h.nativeSession(r) {
		writeError(out, 403, "direct client required")
		return
	}
	if !h.beginRequest(out, r) {
		return
	}
	defer h.finishRequest()
	entry, _ := r.Context().Value(identityKey{}).(apikey.Entry)
	can := func(scopes ...string) bool {
		for _, s := range scopes {
			if !h.router.permissions.allows(entry.Username, s) {
				return false
			}
		}
		return true
	}
	var in DailyRequest
	if !readNativeSession(out, r, &in, int64(h.Runtime().RequestBytes)) {
		return
	}
	result, err := h.daily(r.Context(), entry, can, r.PathValue("action"), in)
	if err != nil {
		var status *dailyError
		switch {
		case errors.As(err, &status):
			writeError(out, int(*status), err.Error())
		case errors.Is(err, errDevice):
			writeError(out, 403, "daily action denied")
		default:
			sessionError(out, err)
		}
		return
	}
	controlJSON(out, result)
}

type dailyError int

func (e dailyError) Error() string {
	return fmt.Sprintf("daily action: HTTP %d %s", e, http.StatusText(int(e)))
}

func (h *Handler) daily(ctx context.Context, entry apikey.Entry, can func(...string) bool, action string, in DailyRequest) (any, error) {
	methods := h.dailyMethods(can)
	if len(methods) == 0 {
		return nil, errDevice
	}
	if action == "capabilities" {
		return map[string]any{"methods": methods, "policy": h.config.Sessions.Daily, "owner": workDigest([]string{entry.Username, entry.ID}), "route_files": can(scopeFileRoute, scopeAttachmentRead, scopeChat, scopeSessionWrite)}, nil
	}
	if !slices.Contains(methods, action) {
		return nil, errDevice
	}
	if in.Session != "" && !apikey.ValidName(in.Session) || in.Revision != "" && !apikey.ValidName(in.Revision) ||
		in.Approval != "" && !apikey.ValidName(in.Approval) ||
		(strings.HasPrefix(action, "sessions.") && !slices.Contains([]string{"sessions.create", "sessions.list", "sessions.shared"}, action) ||
			strings.HasPrefix(action, "draft.") || action == "usage.session") && in.Session == "" {
		return nil, errDevice
	}
	if action == "agents.list" {
		agents := map[string]any{}
		for name, a := range h.router.agents {
			if a.allows(entry.Username) {
				agents[name] = map[string]any{"revision": a.revision(), "projects": slices.Sorted(maps.Keys(a.Projects)), "template": a.Template}
			}
		}
		return agents, nil
	}
	if action == "approvals.list" {
		h.shares.mu.Lock()
		defer h.shares.mu.Unlock()
		var rows []shareApproval
		for _, approval := range h.shares.items {
			if approval.Requester != entry.Username && approval.State == "pending" && time.Now().Before(approval.Expires) {
				rows = append(rows, approval)
			}
		}
		return rows, nil
	}
	switch action {
	case "channels.list", "sessions.list", "sessions.activity", "sessions.resume", "usage.session", "jobs.list", "notifications.list", "attachments.list", "attachments.get":
		var result any
		err := h.withSessionContext(ctx, entry, func(index sessionIndex, owner string, now time.Time, p SessionPolicy) (bool, error) {
			switch action {
			case "channels.list":
				rows := map[string]any{}
				for name, reg := range h.config.ListenerAccess.Identity.Registrations {
					if reg.User == entry.Username {
						link := index.Links[name]
						rows[name] = map[string]any{"channel": reg.Sender.Channel, "paired": link.Owner == owner && link.Username == entry.Username && link.Binding == workDigest(reg)}
					}
				}
				result = rows
			case "sessions.list":
				result = index.list(owner, entry.Username, strings.ToLower(strings.TrimSpace(in.Query)))
			case "jobs.list":
				result = index.Work.listWork(owner, entry.Username, "", in.Session, false)
			case "notifications.list":
				result = index.listReminders(owner, entry.Username, now, true, *p.Reminders)
			case "attachments.list":
				result = index.listAttachments(owner, entry.Username)
			case "attachments.get":
				a := index.Attachments[in.Attachment]
				if a.Owner != owner || a.Username != entry.Username {
					return false, errSessionMissing
				}
				result = a.File
			default:
				s := index.Sessions[in.Session]
				if s == nil || s.Owner != owner || s.Username != entry.Username {
					return false, errSessionMissing
				}
				status := map[string]any{"task": h.taskReceipt(s, now).metadata(), "revision": s.Conversation.Revision, "turns": len(s.Conversation.Turns), "pending": len(s.Followups)}
				if p.AllowThreadLinks && can(scopeSessionLink, scopePair) {
					status["thread"] = s.Thread
				}
				var input, output, promptTokens, completionTokens, measured int
				for _, turn := range s.Conversation.Turns {
					input += len(turn.User)
					output += len(turn.Assistant)
					if turn.InputTokens+turn.OutputTokens > 0 {
						promptTokens += turn.InputTokens
						completionTokens += turn.OutputTokens
						measured++
					}
				}
				status["user_bytes"], status["assistant_bytes"] = input, output
				status["input_tokens"], status["output_tokens"], status["measured_turns"] = promptTokens, completionTokens, measured
				h.mu.Lock()
				f := h.turns[in.Session]
				if f != nil {
					status["active"] = f.id
					if action == "sessions.resume" && f.live != nil && f.live.key == entry.ID && in.Turn == f.id {
						live := f.live
						live.mu.Lock()
						var text strings.Builder
						for _, item := range live.events {
							text.WriteString(item.text)
						}
						status["provisional"], status["gap"] = text.String(), live.previous != ""
						live.mu.Unlock()
					}
				}
				h.mu.Unlock()
				result = status
			}
			return false, nil
		})
		return result, err
	}
	method := "POST"
	var body any
	var next http.HandlerFunc
	switch action {
	case "sessions.create", "sessions.fork":
		if action == "sessions.create" && in.Session != "" || action == "sessions.fork" && in.Session == "" {
			return nil, errDevice
		}
		patch := sessionPatch{Title: &in.Title}
		if in.Agent != "" {
			patch.Agent, patch.AgentRevision = &in.Agent, &in.AgentRevision
			if in.Project != "" {
				patch.Project = &in.Project
			}
		}
		body, next = patch, h.serveSession
	case "sessions.get":
		if in.Session == "" {
			return nil, errSessionMissing
		}
		method, next = "GET", h.serveSession
	case "sessions.send", "sessions.steer":
		if in.Resume && !slices.Contains(methods, "sessions.resume") || in.Attachment != "" && (!in.AllowFile || !can(scopeFileRoute) || !slices.Contains(methods, "attachments.get")) {
			return nil, errDevice
		}
		if !slices.Contains([]string{"", "low", "medium", "high"}, in.Effort) {
			return nil, errDevice
		}
		if action == "sessions.steer" && (in.Attachment != "" || in.Effort != "") {
			return nil, errDevice
		}
		if h.router.permissions[entry.Username].admit(time.Now()) > 0 {
			code := dailyError(429)
			return nil, &code
		}
		if action == "sessions.send" {
			body = map[string]any{"id": in.Turn, "user": in.User, "draft_revision": in.DraftRevision, "detach": in.Resume, "live": in.Resume}
			next = h.serveSessionTurn
		} else {
			body = map[string]any{"id": in.Turn, "user": in.User, "after": in.After, "mode": in.Mode, "live": in.Resume}
			next = h.sessionFollowups
		}
	case "sessions.stop":
		method, next = "DELETE", h.sessionTurnStatus
	case "draft.get":
		method, next = "GET", h.sessionDraft
	case "draft.save":
		method, next, body = "PUT", h.sessionDraft, map[string]string{"user": in.User}
	case "draft.delete":
		method, next = "DELETE", h.sessionDraft
	case "sessions.shares":
		method, next = "GET", h.shareSession
	case "sessions.share", "sessions.unshare":
		if !apikey.ValidName(in.Recipient) {
			return nil, errDevice
		}
		next = h.shareSession
		if action == "sessions.unshare" {
			method = "DELETE"
		}
	case "sessions.shared":
		method, next = "GET", h.readSnapshot
	case "approvals.decide":
		next, body = h.reviewShare, map[string]string{"decision": in.Decision}
	default:
		return nil, errDevice
	}
	var payload []byte
	if body != nil {
		payload = planJSON(body)
	}
	req, err := http.NewRequestWithContext(context.WithValue(ctx, dailyKey{}, in), method, "/v1/daily", bytes.NewReader(payload))
	if err != nil {
		return nil, err
	}
	req.SetPathValue("id", in.Session)
	if action == "sessions.stop" {
		if !apikey.ValidName(in.Turn) {
			return nil, errDevice
		}
		req.SetPathValue("turn", in.Turn)
	}
	req.SetPathValue("recipient", in.Recipient)
	req.SetPathValue("grant", in.Approval)
	if action == "approvals.decide" {
		req.SetPathValue("id", in.Approval)
	}
	if in.Approval != "" {
		req.Header.Set(approvalHeader, in.Approval)
	}
	if in.Revision != "" {
		req.Header.Set("If-Match", `"`+in.Revision+`"`)
	} else if action == "draft.save" {
		req.Header.Set("If-None-Match", "*")
	}
	reply := sessionReply{header: make(http.Header), limit: int(h.Runtime().ReplyBytes)}
	next(&reply, req)
	if reply.status < 200 || reply.status >= 300 {
		code := dailyError(reply.status)
		return nil, &code
	}
	if reply.status == 204 {
		return map[string]bool{"done": true}, nil
	}
	if !json.Valid(reply.body.Bytes()) {
		return nil, errDevice
	}
	if action == "sessions.steer" {
		var result map[string]json.RawMessage
		if err := json.Unmarshal(reply.body.Bytes(), &result); err != nil {
			return nil, err
		}
		result["location"] = planJSON(reply.Header().Get("Location"))
		return result, nil
	}
	if action == "sessions.send" && reply.status == http.StatusOK {
		var result map[string]json.RawMessage
		if err := json.Unmarshal(reply.body.Bytes(), &result); err != nil {
			return nil, err
		}
		result["revision"] = planJSON(strings.Trim(reply.Header().Get("ETag"), `"`))
		return result, nil
	}
	return json.RawMessage(reply.body.Bytes()), nil
}

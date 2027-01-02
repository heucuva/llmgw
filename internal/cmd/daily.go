package cmd

import (
	"context"
	"crypto/rand"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"time"

	"github.com/heucuva/llmgw/internal/gateway"
)

type dailyRemote struct {
	options controlOptions
	account deviceAccount
}

func (chat *conversation) dailyCall(ctx context.Context, action string, in gateway.DailyRequest, out any) error {
	ctx, cancel := context.WithTimeout(ctx, time.Duration(chat.settings.RequestTimeout))
	defer cancel()
	if chat.paired == nil {
		return chat.privateAction(ctx, "daily/"+action, in, out)
	}

	request, err := requestFrame(rand.Text(), action, in)
	if err != nil || int64(len(request.Params)) > int64(chat.settings.RequestBytes) {
		return errors.New("invalid or oversized daily request")
	}
	remote := chat.paired
	conn, _, err := remote.options.connect(ctx, remote.account, "")
	if err != nil {
		return err
	}
	defer conn.CloseNow()

	data, err := remoteCall(ctx, conn, request)
	if err != nil {
		return fmt.Errorf("request %s: %w", request.ID, err)
	}
	defer clear(data)
	if int64(len(data)) > int64(chat.settings.ReplyBytes) {
		return errors.New("oversized daily reply")
	}
	return json.Unmarshal(data, out)
}

func (chat *conversation) dailySession(ctx context.Context, method, path string, input any, tag string, result any) (string, error) {
	session, op, _ := strings.Cut(strings.TrimPrefix(path, "/"), "/")
	in := gateway.DailyRequest{Session: session, Revision: strings.Trim(tag, `"`)}
	if tag == "*" {
		in.Revision = ""
	}
	var fields struct {
		ID, User, Query string
		Draft           string `json:"draft_revision"`
		Detach          bool
	}
	data, err := json.Marshal(input)
	if err != nil || json.Unmarshal(data, &fields) != nil {
		return "", errors.New("invalid session parameters")
	}
	action := "sessions.get"
	switch {
	case path == "" && method == http.MethodPost:
		action = "sessions.create"
	case path == "" || path == "/search" && method == http.MethodPost:
		in.Session, in.Query, action = "", fields.Query, "sessions.list"
	case op == "turns":
		action = "sessions.send"
		in.Turn, in.User, in.DraftRevision, in.Resume, in.Effort = fields.ID, fields.User, fields.Draft, fields.Detach, chat.effort
	case op == "draft":
		in.User = fields.User
		action = map[string]string{"PUT": "draft.save", "GET": "draft.get", "DELETE": "draft.delete"}[method]
	case op == "task":
		action = "sessions.activity"
	case strings.HasPrefix(op, "turns/") && method == http.MethodDelete:
		action = "sessions.stop"
		in.Turn = strings.TrimPrefix(op, "turns/")
	case method != http.MethodGet || op != "":
		return "", errors.New("unsupported paired operation")
	}

	var raw json.RawMessage
	if err := chat.dailyCall(ctx, action, in, &raw); err != nil {
		return "", err
	}
	var reply struct {
		Revision string
		Task     json.RawMessage
	}
	if action == "sessions.list" {
		return "", json.Unmarshal(append(append([]byte(`{"data":`), raw...), '}'), result)
	}
	if err := json.Unmarshal(raw, &reply); err != nil {
		return "", err
	}
	if op == "task" {
		raw = reply.Task
	}
	if result != nil {
		if err := json.Unmarshal(raw, result); err != nil {
			return "", err
		}
	}
	return `"` + reply.Revision + `"`, nil
}

func (chat *conversation) dailyCommand(ctx context.Context, text string) error {
	cmd, arg, _ := strings.Cut(strings.TrimPrefix(text, "/"), " ")
	arg = strings.TrimSpace(arg)
	first, rest, _ := strings.Cut(arg, " ")
	session := chat.session
	in := gateway.DailyRequest{Session: session.ID, Revision: session.Revision}
	action := map[string]string{
		"agents": "agents.list", "activity": "sessions.activity", "usage": "usage.session", "jobs": "jobs.list",
		"notifications": "notifications.list", "approvals": "approvals.list", "shares": "sessions.shares",
		"files": "attachments.list", "file": "attachments.get", "shared": "sessions.shared", "unshare": "sessions.unshare",
		"share": "sessions.share", "approve": "approvals.decide", "deny": "approvals.decide", "resume": "sessions.resume",
	}[cmd]
	switch cmd {
	case "reasoning":
		switch arg {
		case "default":
			chat.effort = ""
		case "low", "medium", "high":
			chat.effort = arg
		default:
			return errors.New("expected default, low, medium or high")
		}
		return nil
	case "agent", "side":
		if first == "" {
			return errors.New("provide an agent or a side question")
		}
		action = "sessions.fork"
		in.Title = "Side question"
		if cmd == "agent" {
			var agents map[string]struct{ Revision string }
			if err := chat.dailyCall(ctx, "agents.list", gateway.DailyRequest{}, &agents); err != nil {
				return err
			}
			if agents[first].Revision == "" {
				return errors.New("agent unavailable")
			}
			action = "sessions.create"
			in = gateway.DailyRequest{Agent: first, AgentRevision: agents[first].Revision, Project: rest}
		}
		var branch cliSession
		if err := chat.dailyCall(ctx, action, in, &branch); err != nil {
			return err
		}
		if err := chat.selectSession(ctx, branch.ID); err != nil {
			return err
		}
		if cmd == "side" {
			return chat.sendSessionTurn(ctx, arg, "")
		}
		return nil
	case "live", "attach", "steer", "queue", "stop_and_send", "fork":
		action = "sessions.send"
		in.User, in.Turn, in.Effort = arg, rand.Text(), chat.effort
		switch cmd {
		case "live":
			in.Resume = true
		case "attach":
			in.Attachment, in.AllowFile = first, true
			in.FileRevision, in.User, _ = strings.Cut(rest, " ")
			if in.FileRevision == "" {
				return errors.New("provide attachment ID and reviewed revision")
			}
		default:
			action = "sessions.steer"
			in.After, in.Mode, in.User, in.Effort = first, cmd, rest, ""
		}
		if strings.TrimSpace(in.User) == "" {
			return errors.New("provide a message")
		}
		fmt.Fprintln(chat.status, "Turn:", in.Turn)
	case "shared":
		in.Approval = first
	case "file":
		in.Attachment = first
	case "share", "unshare":
		in.Recipient, in.Approval = first, rest
	case "approve", "deny":
		in.Approval, in.Decision = first, cmd
	case "resume":
		in.Turn = first
	}

	if action == "" {
		return errors.New("unknown session command; type /help for session commands")
	}
	var result json.RawMessage
	if err := chat.dailyCall(ctx, action, in, &result); err != nil {
		return err
	}
	if cmd == "attach" || cmd == "resume" {
		if err := chat.selectSession(ctx, session.ID); err != nil {
			return err
		}
		for _, turn := range chat.session.Turns {
			if turn.ID == in.Turn {
				_, err := fmt.Fprintln(chat.out, cleanText(turn.Assistant))
				return err
			}
		}
	}
	_, err := fmt.Fprintln(chat.out, cleanText(string(result)))
	return err
}

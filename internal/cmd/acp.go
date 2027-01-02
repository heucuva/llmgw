package cmd

import (
	"bufio"
	"bytes"
	"context"
	"crypto/rand"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"

	"github.com/heucuva/llmgw/internal/gateway"
	"github.com/spf13/cobra"
)

func (application *app) acp() *cobra.Command {
	var target gateway.CodingTarget
	cmd := &cobra.Command{
		Use: "acp", Short: "Serve ACP over stdio for one configured coding workspace", Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			if !cmd.Flags().Changed("api-key-env") && !cmd.Flags().Changed("api-key-file") {
				return errors.New("acp requires --api-key-file or --api-key-env; stdin is reserved for ACP")
			}

			cfg, err := gateway.Load(application.path)
			if err != nil {
				return err
			}
			if cfg.Sessions == nil || cfg.Sessions.Coding == nil {
				return errors.New("coding runtimes not configured")
			}
			cwd := cfg.Sessions.Coding.Runtimes[target.Runtime].Workspaces[target.Workspace]
			if cwd == "" {
				return errors.New("unknown coding runtime or workspace")
			}

			chat, err := directChatClient(cmd, cfg.Listen, cfg.Runtime)
			if err != nil {
				return err
			}
			defer chat.client.CloseIdleConnections()
			bridge := acpBridge{target: target, cwd: cwd, chat: chat, out: json.NewEncoder(cmd.OutOrStdout())}
			return bridge.serve(cmd.Context(), cmd.InOrStdin())
		},
	}
	cmd.Flags().StringVar(&target.Runtime, "runtime", "", "Registered coding runtime")
	cmd.Flags().StringVar(&target.Workspace, "workspace", "", "Registered workspace name")
	cmd.MarkFlagRequired("runtime")
	cmd.MarkFlagRequired("workspace")
	clientTokenFlags(cmd)
	return cmd
}

type acpBridge struct {
	target gateway.CodingTarget
	cwd    string
	chat   *conversation
	out    *json.Encoder
	ready  bool
	bound  map[string]bool
	active *acpTurn
}

type acpTurn struct {
	request                 json.RawMessage
	session, task, progress string
	review, question        string
}

type acpMessage struct {
	JSONRPC string          `json:"jsonrpc"`
	ID      json.RawMessage `json:"id,omitempty"`
	Method  string          `json:"method,omitempty"`
	Params  struct {
		Version    int                           `json:"protocolVersion"`
		Session    string                        `json:"sessionId"`
		CWD        string                        `json:"cwd"`
		MCP        []json.RawMessage             `json:"mcpServers"`
		Additional []string                      `json:"additionalDirectories"`
		Prompt     []struct{ Type, Text string } `json:"prompt"`
	} `json:"params"`
	Result struct {
		Outcome struct{ Outcome, OptionID string } `json:"outcome"`
	} `json:"result"`
}

func (b *acpBridge) api(ctx context.Context, action string, in gateway.CodingRequest, result any) error {
	data, err := json.Marshal(in)
	if err != nil || len(data) > int(b.chat.settings.RequestBytes) {
		return errors.New("invalid coding request")
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, b.chat.baseURL+"/coding/"+action, bytes.NewReader(data))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/json")
	res, err := b.chat.send(req)
	if err != nil {
		return err
	}
	defer res.Body.Close()
	if res.StatusCode != http.StatusOK {
		return fmt.Errorf("coding request rejected: HTTP %d", res.StatusCode)
	}
	limit := int64(b.chat.settings.ReplyBytes)
	body, err := io.ReadAll(io.LimitReader(res.Body, limit+1))
	if err != nil || int64(len(body)) > limit || json.Unmarshal(body, result) != nil {
		return errors.New("invalid coding reply")
	}
	return nil
}

func (b *acpBridge) fail(id json.RawMessage, code int, message string) error {
	if len(id) == 0 {
		return nil
	}
	return b.out.Encode(map[string]any{"jsonrpc": "2.0", "id": id, "error": map[string]any{"code": code, "message": message}})
}

func (b *acpBridge) reply(id json.RawMessage, result any) error {
	return b.out.Encode(map[string]any{"jsonrpc": "2.0", "id": id, "result": result})
}

func (b *acpBridge) chunk(session, kind, text string) error {
	if text == "" {
		return nil
	}
	update := map[string]any{"sessionUpdate": kind + "_message_chunk", "content": map[string]string{"type": "text", "text": text}}
	return b.out.Encode(map[string]any{"jsonrpc": "2.0", "method": "session/update", "params": map[string]any{"sessionId": session, "update": update}})
}

func (b *acpBridge) serve(ctx context.Context, input io.Reader) error {
	b.bound = make(map[string]bool)
	in := make(chan []byte)
	done := make(chan struct{})
	defer close(done)
	scanner := bufio.NewScanner(input)
	scanner.Buffer(nil, int(b.chat.settings.RequestBytes))
	go func() {
		defer close(in)
		for scanner.Scan() {
			select {
			case in <- bytes.Clone(scanner.Bytes()):
			case <-done:
				return
			}
		}
	}()

	tick := time.NewTicker(100 * time.Millisecond)
	defer tick.Stop()
	defer func() {
		if b.active != nil {
			cancelCtx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
			defer cancel()
			b.api(cancelCtx, "cancel", gateway.CodingRequest{ID: b.active.session, Task: b.active.task}, &struct{}{})
		}
	}()
	for {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case line, ok := <-in:
			if !ok {
				return scanner.Err()
			}
			var msg acpMessage
			if json.Unmarshal(line, &msg) != nil || msg.JSONRPC != "2.0" {
				if err := b.fail(json.RawMessage("null"), -32600, "Invalid ACP request"); err != nil {
					return err
				}
				continue
			}
			if err := b.handle(ctx, msg); err != nil {
				return err
			}
		case <-tick.C:
			if b.active != nil {
				if err := b.poll(ctx); err != nil {
					return err
				}
			}
		}
	}
}

func (b *acpBridge) handle(ctx context.Context, msg acpMessage) error {
	id, p := msg.ID, msg.Params
	invalid := func() error { return b.fail(id, -32602, "Invalid or unsupported ACP parameters") }
	if msg.Method == "" {
		a := b.active
		var question string
		if a != nil && a.question != "" && json.Unmarshal(id, &question) == nil && question == a.question {
			approve := msg.Result.Outcome.Outcome == "selected" && msg.Result.Outcome.OptionID == "once"
			a.question = ""
			return b.api(ctx, "decide", gateway.CodingRequest{ID: a.session, Task: a.task, Review: a.review, Approved: approve}, &struct{}{})
		}
		return nil
	}
	if msg.Method == "initialize" && !b.ready && p.Version >= 1 {
		b.ready = true
		return b.reply(id, map[string]any{"protocolVersion": 1, "agentInfo": map[string]string{"name": "llmgw", "version": "1"},
			"agentCapabilities": map[string]any{"loadSession": true, "sessionCapabilities": map[string]any{"list": struct{}{}}}})
	}
	if !b.ready || len(p.MCP)+len(p.Additional) > 0 || p.CWD != "" && p.CWD != b.cwd || len(id) == 0 && msg.Method != "session/cancel" {
		return invalid()
	}

	in := gateway.CodingRequest{CodingTarget: b.target, ID: p.Session}
	var v gateway.CodingView
	switch msg.Method {
	case "session/new", "session/load":
		if p.CWD != b.cwd || (msg.Method == "session/new") != (in.ID == "") {
			return invalid()
		}
		action := "new"
		if in.ID != "" {
			action = "get"
		}
		if b.api(ctx, action, in, &v) != nil || v.CodingTarget != b.target || v.ReadOnly || v.Unavailable {
			return b.fail(id, -32000, "Session unavailable")
		}
		b.bound[v.ID] = true
		if action == "new" {
			return b.reply(id, map[string]string{"sessionId": v.ID})
		}
		for _, task := range v.Tasks {
			if err := b.chunk(v.ID, "user", task.Prompt); err != nil {
				return err
			}
			if err := b.chunk(v.ID, "agent", task.Answer); err != nil {
				return err
			}
		}
		return b.reply(id, struct{}{})
	case "session/list":
		var list struct{ Sessions []gateway.CodingView }
		if b.api(ctx, "list", in, &list) != nil {
			return b.fail(id, -32000, "Catalog unavailable")
		}
		items := make([]map[string]string, 0)
		for _, session := range list.Sessions {
			if session.CodingTarget == b.target && !session.ReadOnly && !session.Unavailable {
				items = append(items, map[string]string{"sessionId": session.ID, "cwd": b.cwd, "title": session.Thread})
			}
		}
		return b.reply(id, map[string]any{"sessions": items})
	case "session/prompt":
		if !b.bound[in.ID] || b.active != nil || len(p.Prompt) == 0 {
			return invalid()
		}
		var text strings.Builder
		for _, part := range p.Prompt {
			if part.Type != "text" {
				return invalid()
			}
			text.WriteString(part.Text)
		}
		in.Prompt, in.MessageID = text.String(), rand.Text()
		if b.api(ctx, "send", in, &v) != nil || len(v.Tasks) == 0 {
			return b.fail(id, -32000, "Prompt unavailable")
		}
		b.active = &acpTurn{request: id, session: in.ID, task: v.Tasks[len(v.Tasks)-1].ID}
		return nil
	case "session/cancel":
		if b.active != nil && b.active.session == in.ID {
			in.Task = b.active.task
			return b.api(ctx, "cancel", in, &struct{}{})
		}
		return nil
	default:
		return b.fail(id, -32601, "Unsupported ACP method")
	}
}

func (b *acpBridge) poll(ctx context.Context) error {
	a := b.active
	var v gateway.CodingView
	if err := b.api(ctx, "get", gateway.CodingRequest{ID: a.session}, &v); err != nil {
		return err
	}
	for _, task := range v.Tasks {
		if task.ID != a.task {
			continue
		}
		text := v.Progress
		if task.State != "running" {
			text = task.Answer
		}
		if extra, ok := strings.CutPrefix(text, a.progress); ok {
			if err := b.chunk(a.session, "agent", extra); err != nil {
				return err
			}
			a.progress = text
		} else if task.State == "completed" {
			if err := b.chunk(a.session, "agent", "\n"+text); err != nil {
				return err
			}
		}
		switch task.State {
		case "running":
			if p := v.Permission; p != nil && p.Review != a.review {
				a.question, a.review = rand.Text(), p.Review
				call := map[string]any{"toolCallId": a.question, "kind": p.Kind, "title": p.Kind + ": " + string(p.Details), "rawInput": p.Details}
				opts := []map[string]string{{"optionId": "once", "kind": "allow_once", "name": "Allow once"}, {"optionId": "deny", "kind": "reject_once", "name": "Deny"}}
				return b.out.Encode(map[string]any{"jsonrpc": "2.0", "id": a.question, "method": "session/request_permission", "params": map[string]any{"sessionId": a.session, "toolCall": call, "options": opts}})
			}
			return nil
		case "completed":
			b.active = nil
			return b.reply(a.request, map[string]string{"stopReason": "end_turn"})
		case "canceled":
			b.active = nil
			return b.reply(a.request, map[string]string{"stopReason": "cancelled"})
		default:
			b.active = nil
			return b.fail(a.request, -32000, "Runtime failed or was interrupted; inspect the session before resuming")
		}
	}
	return errors.New("active coding task missing")
}

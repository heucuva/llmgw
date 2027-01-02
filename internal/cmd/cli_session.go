package cmd

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"net/http"
	"os"
	"strings"
	"time"

	"charm.land/lipgloss/v2"
	"github.com/heucuva/llmgw/internal/apikey"
	"github.com/heucuva/llmgw/internal/gateway"
	"github.com/heucuva/llmgw/internal/units"
	"github.com/spf13/cobra"
	"golang.org/x/term"
)

var sessionCommands = [][]string{
	{"/sessions", "list owned sessions"},
	{"/search TEXT", "find sessions by title or committed text"},
	{"/switch ID", "open another session"},
	{"/new", "create a private session"},
	{"/refresh", "reload the selected session"},
	{"/history", "show committed messages"},
	{"/read", "open the last reply in the full-screen reader"},
	{"/draft", "review the current private draft"},
	{"/draft-save TEXT", "create or replace a reviewed draft"},
	{"/draft-send", "submit the reviewed draft"},
	{"/draft-delete", "delete the reviewed draft"},
	{"/detach TEXT", "start a turn that continues after disconnect"},
	{"/task", "show the latest detached task"},
	{"/cancel ID", "cancel the selected session's active turn"},
	{"/agents", "authorized agents, templates and projects"},
	{"/agent NAME [PROJECT]", "create and switch to an agent conversation"},
	{"/side TEXT", "fork a separate conversation and ask there"},
	{"/reasoning LEVEL", "default, low, medium or high for subsequent sends"},
	{"/activity /usage /jobs", "thread, current task, usage or related work"},
	{"/live TEXT", "explicit resumable turn; never automatically resubmitted"},
	{"/resume ID", "check provisional or committed text"},
	{"/steer ID TEXT", "follow up; also /queue, /stop_and_send or /fork"},
	{"/files /file ID", "list or review private text attachments"},
	{"/attach ID REV TEXT", "allow routing that revision with one message"},
	{"/notifications /approvals", "private inbox or pending decisions"},
	{"/approve ID /deny ID", "decide a pending request"},
	{"/share USER [APPROVAL]", "request or apply reviewed sharing"},
	{"/shares /shared ID /unshare USER", "manage or read snapshot grants"},
	{"/help", "session commands"},
	{"/exit", "quit"},
}

type cliSession struct {
	draft    *cliDraft
	ID       string
	Title    string
	Revision string
	Agent    string
	Parent   string
	Archived bool
	Turns    []cliTurn
}

type cliTurn struct {
	Suggestions []string `json:"skill_suggestions,omitempty"`
	ID          string
	User        string
	Assistant   string
}

type cliDraft struct {
	User     string
	Revision string
}

type cliTask struct {
	ID    string
	State string
}

type sessionCLIOptions struct {
	device       controlOptions
	selected     string
	listen       string
	timeout      time.Duration
	requestBytes int64
	replyBytes   int64
}

func (options *sessionCLIOptions) flags(cmd *cobra.Command) {
	options.device.flags(cmd)
	defaults := gateway.DefaultConfig()
	settings := defaults.Runtime.WithDefaults()
	flags := cmd.Flags()
	flags.StringVar(&options.selected, "session", "", "Open an owned session ID or create one with 'new' on a running listener")
	flags.StringVar(&options.listen, "listen", defaults.Listen, "Numeric loopback IP:port for --session (no profile or private gateway)")
	flags.DurationVar(&options.timeout, "session-timeout", time.Duration(settings.RequestTimeout), "Time limit for each session request")
	flags.Int64Var(&options.requestBytes, "session-request-bytes", int64(settings.RequestBytes), "Maximum session request size in bytes")
	flags.Int64Var(&options.replyBytes, "session-reply-bytes", int64(settings.ReplyBytes), "Maximum session response size in bytes")
}

func (options sessionCLIOptions) run(cmd *cobra.Command, args []string) error {
	for _, name := range []string{"config", "admin-key-file", "admin-browser", "admin-passphrase", "provider-passphrase", "assistant-passphrase",
		"passphrase", "classifier-npu", "npu-bin", "responses", "show-route"} {
		if cmd.Flags().Changed(name) {
			return fmt.Errorf("--%s cannot be used with --session", name)
		}
	}

	if !apikey.ValidName(options.selected) {
		return errors.New("--session requires an ID or new")
	}

	if options.timeout <= 0 || min(options.requestBytes, options.replyBytes) <= 0 || max(options.requestBytes, options.replyBytes) >= math.MaxInt {
		return errors.New("expected a positive session timeout and positive byte limits within the address space")
	}

	settings := gateway.Runtime{RequestTimeout: units.Duration(options.timeout), RequestBytes: units.ByteSize(options.requestBytes), ReplyBytes: units.ByteSize(options.replyBytes)}
	var chat *conversation
	if options.device.identity != "" {
		if cmd.Flags().Changed("listen") || cmd.Flags().Changed("api-key-file") || cmd.Flags().Changed("api-key-env") {
			return errors.New("paired chat does not accept listener credentials or --listen")
		}
		account, err := options.device.account(cmd, nil)
		if err != nil {
			return err
		}
		defer clear(account.Seed)
		if account.Role != "client" {
			return errors.New("paired chat requires a client identity")
		}
		chat = &conversation{settings: settings, out: cmd.OutOrStdout(), status: cmd.ErrOrStderr(), paired: &dailyRemote{options.device, account}}
	} else {
		if options.device.pass != "" || options.device.ca != "" {
			return errors.New("use --identity with --unlock-file or --ca")
		}
		local, err := directChatClient(cmd, options.listen, settings)
		if err != nil {
			return err
		}
		chat = local
		defer chat.client.CloseIdleConnections()
	}
	input := cmd.InOrStdin()
	file, terminal := input.(*os.File)
	interactive := len(args) == 0 && terminal && term.IsTerminal(int(file.Fd()))
	prompt := strings.Join(args, " ")
	if !interactive && len(args) == 0 {
		data, err := io.ReadAll(io.LimitReader(input, int64(chat.settings.RequestBytes)+1))
		defer clear(data)
		if err != nil || int64(len(data)) > int64(chat.settings.RequestBytes) {
			return errors.New("cannot read session prompt within request limit")
		}

		prompt = string(data)
	}

	if !interactive && (strings.TrimSpace(prompt) == "" || strings.HasPrefix(strings.TrimSpace(prompt), "/")) {
		return errors.New("expected a nonempty session prompt, not a slash command")
	}

	if err := chat.selectSession(cmd.Context(), options.selected); err != nil {
		return err
	}

	if interactive {
		return chat.interactive(cmd, file)
	}

	return chat.ask(cmd.Context(), prompt)
}

func (chat *conversation) sessionRequest(ctx context.Context, method, path string, input any, tag string, status int, result any) (string, error) {
	if chat.paired != nil || chat.effort != "" && strings.HasSuffix(path, "/turns") && status == http.StatusOK {
		return chat.dailySession(ctx, method, path, input, tag, result)
	}
	var data []byte
	if input != nil {
		var err error
		data, err = json.Marshal(input)
		if err != nil || int64(len(data)) > int64(chat.settings.RequestBytes) {
			return "", errors.New("invalid or oversized session request")
		}

		defer clear(data)
	}

	req, err := http.NewRequestWithContext(ctx, method, chat.baseURL+"/sessions"+path, bytes.NewReader(data))
	if err != nil {
		return "", err
	}

	if input != nil {
		req.Header.Set("Content-Type", "application/json")
	}

	if tag == "*" {
		req.Header.Set("If-None-Match", tag)
	} else if tag != "" {
		req.Header.Set("If-Match", tag)
	}

	response, err := chat.send(req)
	if err != nil {
		return "", err
	}

	defer response.Body.Close()
	if response.StatusCode == http.StatusPreconditionFailed {
		return "", errors.New("session or draft changed; use /refresh or reopen the session and review any draft with /draft")
	}

	if response.StatusCode != status {
		return "", fmt.Errorf("session request: HTTP %d %s",
			response.StatusCode,
			http.StatusText(response.StatusCode))
	}

	if status == http.StatusNoContent {
		return "", nil
	}

	limit := int64(chat.settings.ReplyBytes)
	body, err := io.ReadAll(io.LimitReader(response.Body, limit+1))
	defer clear(body)
	if err != nil || int64(len(body)) > limit || json.Unmarshal(body, result) != nil {
		return "", errors.New("invalid or oversized session response")
	}

	return response.Header.Get("ETag"), nil
}

func (chat *conversation) selectSession(ctx context.Context, id string) error {
	if !apikey.ValidName(id) {
		return errors.New("expected a session ID")
	}

	var session cliSession
	var tag string
	var err error
	if id == "new" {
		tag, err = chat.sessionRequest(ctx, http.MethodPost, "", struct{}{}, "", http.StatusCreated, &session)
	} else {
		tag, err = chat.sessionRequest(ctx, http.MethodGet, "/"+id, nil, "", http.StatusOK, &session)
	}

	if err != nil {
		return err
	}

	if !apikey.ValidName(session.ID) || id != "new" && id != session.ID || !apikey.ValidName(session.Revision) || tag != `"`+session.Revision+`"` {
		return errors.New("inconsistent session identity or revision")
	}

	chat.session, chat.history = &session, nil
	for _, turn := range session.Turns {
		chat.history = append(chat.history, message{Role: "user", Content: cleanText(turn.User)})
	}

	chat.api = "session " + session.ID
	if session.Agent != "" {
		chat.api += "   agent:" + cleanText(session.Agent)
	}

	fmt.Fprintln(chat.status, chat.api)
	return nil
}

func (chat *conversation) sendSessionTurn(ctx context.Context, prompt, draftRevision string) error {
	session := chat.session
	if session.Parent != "" || session.Archived {
		return errors.New("selected session is read-only")
	}

	id := rand.Text()
	input := map[string]string{"id": id, "user": prompt}
	if draftRevision != "" {
		input["draft_revision"] = draftRevision
	}

	var turn cliTurn
	clearStatus := chat.waiting()
	tag, err := chat.sessionRequest(ctx, http.MethodPost, "/"+session.ID+"/turns", input, `"`+session.Revision+`"`, http.StatusOK, &turn)
	clearStatus()
	if err != nil {
		return err
	}

	revision := strings.Trim(tag, `"`)
	if !apikey.ValidName(revision) || tag != `"`+revision+`"` || turn.ID != id || turn.User != prompt || strings.TrimSpace(turn.Assistant) == "" {
		return errors.New("invalid session turn; refresh before sending again")
	}

	session.Revision = revision
	session.Turns = append(session.Turns, turn)
	if draftRevision != "" {
		session.draft = nil
	}

	chat.history = append(chat.history, message{Role: "user", Content: cleanText(prompt)})
	if err := chat.showAnswer(ctx, turn.Assistant, false); err != nil {
		return err
	}
	if len(turn.Suggestions) != 0 {
		fmt.Fprintln(chat.status, "Suggested skills (not attached):", cleanText(strings.Join(turn.Suggestions, ", ")))
	}
	return nil
}

func (chat *conversation) editDraft(ctx context.Context, method, text string) error {
	session := chat.session
	path := "/" + session.ID + "/draft"
	var input any
	var tag string
	if method != http.MethodGet {
		if session.draft != nil {
			tag = `"` + session.draft.Revision + `"`
		} else if method == http.MethodDelete {
			return errors.New("review the draft with /draft first")
		} else {
			tag = "*"
		}
	}

	if method == http.MethodDelete {
		if _, err := chat.sessionRequest(ctx, method, path, nil, tag, http.StatusNoContent, nil); err != nil {
			return err
		}

		session.draft = nil
		_, err := fmt.Fprintln(chat.status, "Draft deleted")
		return err
	}

	if method == http.MethodPut {
		input = map[string]string{"user": text}
	}

	session.draft = nil
	var draft cliDraft
	current, err := chat.sessionRequest(ctx, method, path, input, tag, http.StatusOK, &draft)
	if err != nil {
		return err
	}

	if !apikey.ValidName(draft.Revision) || current != `"`+draft.Revision+`"` || strings.TrimSpace(draft.User) == "" ||
		method == http.MethodPut && draft.User != text {
		return errors.New("invalid draft response")
	}

	if _, err := fmt.Fprintln(chat.status, "draft >", cleanText(draft.User)); err != nil {
		return err
	}

	session.draft = &draft
	return nil
}

func (chat *conversation) listSessions(ctx context.Context, query string) error {
	method, path := http.MethodGet, ""
	var input any
	if query != "" {
		method, path = http.MethodPost, "/search"
		input = map[string]string{"query": query}
	}

	var list struct{ Data []cliSession }
	if _, err := chat.sessionRequest(ctx, method, path, input, "", http.StatusOK, &list); err != nil {
		return err
	}

	for _, item := range list.Data {
		fmt.Fprintln(chat.status, cleanText(item.ID), cleanText(item.Title))
	}

	return nil
}

func (chat *conversation) sessionTask(ctx context.Context, prompt string) error {
	session := chat.session
	var task cliTask
	if prompt == "" {
		if _, err := chat.sessionRequest(ctx, http.MethodGet, "/"+session.ID+"/task", nil, "", http.StatusOK, &task); err != nil {
			return err
		}
	} else {
		if session.Archived || session.Parent != "" {
			return errors.New("selected session is read-only")
		}

		id := rand.Text()
		input := map[string]any{"id": id, "user": prompt, "detach": true}
		if _, err := chat.sessionRequest(ctx, http.MethodPost, "/"+session.ID+"/turns", input, `"`+session.Revision+`"`, http.StatusAccepted, &task); err != nil {
			return err
		}

		if task.ID != id || task.State != "running" {
			return errors.New("unexpected detached receipt; check /task before submitting again")
		}
	}

	if !apikey.ValidName(task.ID) || !apikey.ValidName(task.State) {
		return errors.New("invalid session task receipt")
	}

	_, err := fmt.Fprintln(chat.status, "task", task.ID, task.State)
	return err
}

func (chat *conversation) sessionCommand(ctx context.Context, text string, width int) (bool, error) {
	switch text {
	case "/exit", "/quit":
		return true, nil
	case "/help":
		return false, chat.writeHelp(width)
	case "/new":
		return false, chat.selectSession(ctx, "new")
	case "/refresh":
		return false, chat.selectSession(ctx, chat.session.ID)
	case "/history":
		for _, turn := range chat.session.Turns {
			if chat.markdownTerminal() {
				lipgloss.Fprintln(chat.status, "you >\n"+renderMarkdown(turn.User, width))
				lipgloss.Fprintln(chat.status, "assistant >\n"+renderMarkdown(turn.Assistant, width))
				continue
			}

			fmt.Fprintln(chat.status, "you >", cleanText(turn.User))
			fmt.Fprintln(chat.status, "assistant >", cleanText(turn.Assistant))
		}

		return false, nil
	case "/sessions":
		return false, chat.listSessions(ctx, "")
	case "/task":
		return false, chat.sessionTask(ctx, "")
	case "/draft":
		return false, chat.editDraft(ctx, http.MethodGet, "")
	case "/draft-delete":
		return false, chat.editDraft(ctx, http.MethodDelete, "")
	case "/draft-send":
		draft := chat.session.draft
		if draft == nil {
			return false, errors.New("review the draft with /draft first")
		}

		return false, chat.sendSessionTurn(ctx, draft.User, draft.Revision)
	}

	if query, ok := strings.CutPrefix(text, "/search "); ok {
		return false, chat.listSessions(ctx, strings.TrimSpace(query))
	}

	if draft, ok := strings.CutPrefix(text, "/draft-save "); ok {
		return false, chat.editDraft(ctx, http.MethodPut, draft)
	}

	if prompt, ok := strings.CutPrefix(text, "/detach "); ok {
		return false, chat.sessionTask(ctx, prompt)
	}

	if id, ok := strings.CutPrefix(text, "/cancel "); ok {
		id = strings.TrimSpace(id)
		if !apikey.ValidName(id) {
			return false, errors.New("expected a turn ID")
		}

		path := "/" + chat.session.ID + "/turns/" + id
		if _, err := chat.sessionRequest(ctx, http.MethodDelete, path, nil, "", http.StatusNoContent, nil); err != nil {
			return false, err
		}

		_, err := fmt.Fprintln(chat.status, "Cancellation requested for", id)
		return false, err
	}

	if id, ok := strings.CutPrefix(text, "/switch "); ok {
		return false, chat.selectSession(ctx, strings.TrimSpace(id))
	}

	return false, chat.dailyCommand(ctx, text)
}

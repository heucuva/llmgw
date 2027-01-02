package cmd

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"

	tea "charm.land/bubbletea/v2"
	"github.com/awnumar/memguard"
	"github.com/charmbracelet/x/ansi"
	"github.com/heucuva/llmgw/internal/apikey"
	"github.com/heucuva/llmgw/internal/gateway"
	"github.com/heucuva/llmgw/internal/units"
	"github.com/heucuva/llmgw/internal/workflow/setup"
	"github.com/spf13/cobra"
)

func TestTerminalSetup(t *testing.T) {
	if newTerminalUI(strings.NewReader(""), io.Discard) != nil {
		t.Fatal("redirected streams should use plain prompts")
	}

	question := setup.Prompt{Title: "Save configuration?", Default: "no", ChoiceButtons: []setup.Choice{
		{Value: "yes", Label: "Yes", Description: "Choose the file format before saving."},
		{Value: "no", Label: "No", Description: "Exit without saving"},
	}}
	enter := tea.KeyPressMsg{Code: tea.KeyEnter}
	prompt := newTerminalPrompt("Setup", "review", question)
	prompt.Update(tea.WindowSizeMsg{Width: 34, Height: 15})
	view := ansi.Strip(prompt.View().Content)
	if !strings.Contains(view, "> 2. No") || !strings.Contains(view, "Exit without saving") {
		t.Fatalf("missing safe default: %q", view)
	}

	prompt.Update(tea.PasteMsg{Content: "  \n"})
	prompt.Update(enter)
	if !prompt.submitted || prompt.answer != "no" || !strings.HasSuffix(prompt.View().Content, "\n") {
		t.Fatal("Enter must not approve saving by default")
	}

	for _, event := range []tea.Msg{
		tea.KeyPressMsg{Code: tea.KeyUp},
		tea.KeyPressMsg{Code: tea.KeyTab},
		tea.KeyPressMsg{Code: '1', Text: "1"},
		tea.PasteMsg{Content: "YES"},
	} {
		prompt := newTerminalPrompt("Setup", "review", question)
		prompt.Update(event)
		if prompt.submitted {
			t.Fatal("selection submitted before confirmation")
		}

		prompt.Update(enter)
		if !prompt.submitted || prompt.answer != "yes" {
			t.Fatalf("selection failed for %v", event)
		}
	}

	prompt = newTerminalPrompt("Setup", "review", question)
	prompt.Update(tea.PasteMsg{Content: "not an answer"})
	prompt.Update(enter)
	prompt.Update(tea.KeyPressMsg{Code: tea.KeyEsc})
	if prompt.submitted || !prompt.canceled {
		t.Fatal("invalid selection or cancellation accepted an answer")
	}

	prompt = newTerminalPrompt("Setup", "models", setup.Prompt{Default: "current"})
	prompt.Update(tea.KeyPressMsg{Code: tea.KeyTab})
	prompt.Update(tea.KeyPressMsg{Code: '2', Text: "2"})
	prompt.Update(enter)
	if prompt.answer != "current2" {
		t.Fatalf("default edit: %q", prompt.answer)
	}

	for _, event := range []tea.Msg{
		tea.KeyPressMsg{Code: 'c', Mod: tea.ModCtrl},
		tea.KeyPressMsg{Code: 'd', Mod: tea.ModCtrl},
		tea.PasteMsg{Content: "/cancel"},
	} {
		prompt := newTerminalPrompt("Setup", "review", question)
		prompt.Update(event)
		if !prompt.canceled {
			prompt.Update(enter)
		}

		if prompt.submitted || !prompt.canceled {
			t.Fatalf("did not cancel: %v", event)
		}
	}
}

func TestTerminalMultiline(t *testing.T) {
	const value = "pools:\n  - name: standard\n    capacity: 2"
	enter := tea.KeyPressMsg{Code: tea.KeyEnter}
	for _, block := range []bool{false, true} {
		prompt := newTerminalPrompt("Setup", "pools", setup.Prompt{Multiline: true})
		prompt.resize(30, 12)
		if block {
			prompt.Update(tea.PasteMsg{Content: "---"})
			prompt.Update(enter)
		}

		prompt.Update(tea.PasteMsg{Content: value})
		if block {
			prompt.Update(enter)
			prompt.Update(tea.PasteMsg{Content: "..."})
		}

		prompt.Update(enter)
		if prompt.answer != value || strings.Contains(prompt.View().Content, "standard") {
			t.Fatalf("invalid multiline answer or transcript, block=%t: %q", block, prompt.answer)
		}
	}

	prompt := newTerminalPrompt("Setup", "pools", setup.Prompt{Multiline: true})
	prompt.Update(tea.PasteMsg{Content: "---\n...\n"})
	prompt.Update(enter)
	if !prompt.submitted || prompt.answer != "" {
		t.Fatalf("empty block should preserve existing settings: %q", prompt.answer)
	}
}

func TestTerminalChat(t *testing.T) {
	const earlier = "earlier\nmessage"
	chat := conversation{history: []message{{Role: "user", Content: earlier}, {Role: "assistant", Content: "reply"}}}
	prompt := chat.prompt([]string{"/help", "/new", "/setup"})
	prompt.resize(44, 18)
	prompt.Update(tea.PasteMsg{Content: "draft"})
	prompt.Update(tea.KeyPressMsg{Code: tea.KeyUp})
	if prompt.editor.Value() != earlier {
		t.Fatal("history did not skip the assistant reply")
	}

	prompt.Update(tea.KeyPressMsg{Code: tea.KeyUp})
	prompt.Update(tea.KeyPressMsg{Code: tea.KeyDown})
	if prompt.editor.Value() != earlier || prompt.editor.Line() != 1 {
		t.Fatal("arrows inside a multiline prompt should move the cursor")
	}

	prompt.Update(tea.KeyPressMsg{Code: tea.KeyDown})
	prompt.Update(tea.KeyPressMsg{Code: tea.KeyEnter, Mod: tea.ModAlt})
	long := strings.Repeat("next line\n", 120) + "last line"
	prompt.Update(tea.PasteMsg{Content: long})
	prompt.Update(tea.WindowSizeMsg{Width: 28, Height: 15})
	prompt.Update(tea.KeyPressMsg{Code: tea.KeyEnter})
	if prompt.answer != "draft\n"+long {
		t.Fatal("resizing, history, or paste changed the draft")
	}

	prompt = chat.prompt([]string{"/help", "/setup"})
	prompt.Update(tea.PasteMsg{Content: "/"})
	prompt.Update(tea.KeyPressMsg{Code: tea.KeyDown})
	prompt.Update(tea.KeyPressMsg{Code: tea.KeyTab})
	if prompt.submitted || prompt.editor.Value() != "/setup" {
		t.Fatal("Tab must complete without running a slash command")
	}
}

func TestTerminalMarkdown(t *testing.T) {
	const source = "# Setup\n\n- [x] **ready**\n- [ ] ~~later~~\n\n> See [guide](https://example.org/guide)\n\n" +
		"| Model | Mode |\n| --- | ---: |\n| 中 | local |\n\n```go\n  fmt.Println(42)\n```\n\n&#27;[31m"
	plain := ansi.Strip(renderMarkdown(source, 52))
	for _, part := range []string{"Setup\n──", "[x] ready", "[ ] later", "│ See guide[1]", "Model │", "中", "  fmt.Println(42)", "[1] https://example.org/guide"} {
		if !strings.Contains(plain, part) {
			t.Fatalf("missing %q in rendered Markdown: %q", part, plain)
		}
	}

	if strings.Contains(plain, "**") || !strings.Contains(plain, "[31m") {
		t.Fatalf("raw markup or decoded terminal control in %q", plain)
	}

	links := ansi.Strip(renderMarkdown("[x](file:///test) [docs](https://example.org/?a=1&amp;b=2)", 60))
	if !strings.Contains(links, "x docs[1]") || !strings.HasSuffix(links, "[1] https://example.org/?a=1&b=2") {
		t.Fatalf("unexpected numbered links: %q", links)
	}

	narrow := ansi.Strip(renderMarkdown(source, 12))
	if !strings.Contains(narrow, "Model: 中") {
		t.Fatalf("narrow terminal lost table cells: %q", narrow)
	}

	for _, line := range strings.Split(narrow, "\n") {
		if ansi.StringWidth(line) > 12 {
			t.Fatalf("line exceeds terminal width: %q", line)
		}
	}

	var out strings.Builder
	chat := conversation{out: &out}
	stream := `data: {"choices":[{"delta":{"content":"**bo"}}]}` + "\n\n" +
		`data: {"choices":[{"delta":{"content":"ld**"}}]}` + "\n\ndata: [DONE]\n\n"
	reply, err := chat.streamAnswer(strings.NewReader(stream), 1024)
	if err != nil || reply != "**bold**" || out.String() != "**bold**\n" {
		t.Fatal("redirected Markdown changed", err, out.String())
	}

	chat.history = []message{{Role: "assistant", Content: reply}}
	prompt := chat.prompt([]string{"/read"})
	prompt.resize(48, 15)
	prompt.Update(tea.PasteMsg{Content: "**question**"})
	prompt.Update(tea.KeyPressMsg{Code: tea.KeyEnter})
	if prompt.answer != "**question**" || !strings.Contains(ansi.Strip(prompt.View().Content), "> question") {
		t.Fatal("submitting a Markdown prompt should format only the displayed copy")
	}

	if chat.lastReply() != reply {
		t.Fatal("last answer should be the original Markdown")
	}

	chat.session = &cliSession{Turns: []cliTurn{{Assistant: "first"}, {Assistant: "*saved*"}}}
	if chat.lastReply() != "*saved*" {
		t.Fatal("reader did not select the current session's latest answer")
	}

	if _, err := chat.handleLine(newRoot(), "/read", 48); err == nil || out.String() != "**bold**\n" {
		t.Fatal("reader should not write to redirected output")
	}
}

func TestDoctorChatReader(t *testing.T) {
	screen := &doctorScreen{allowed: true, talking: true, page: "Chat", width: 42, height: 10}
	screenLine(t, screen, "/read")
	if screen.reader != nil {
		t.Fatal("opened a reader without a reply")
	}

	screen.autoRead = true
	screen.dialog = []string{"You   **question**"}
	screen.Update(doctorAnswerMsg{answer: "# Start\n\n" + strings.Repeat("next\n\n", 12) + "[end](https://example.org)"})
	if screen.reader == nil || !screen.View().AltScreen || !strings.Contains(screen.View().Content, "Start") {
		t.Fatal("long reply did not automatically open at the beginning")
	}

	screen.Update(tea.KeyPressMsg{Code: tea.KeyPgDown})
	if screen.reader.offset == 0 {
		t.Fatal("Page Down did not advance the reader")
	}

	screen.Update(tea.WindowSizeMsg{Width: 36, Height: 11})
	screen.Update(tea.KeyPressMsg{Code: tea.KeyEnd})
	if !strings.Contains(screen.View().Content, "https://example.org") {
		t.Fatal("end did not reach numbered references after resize")
	}

	if _, cmd := screen.Update(tea.KeyPressMsg{Code: 'q', Text: "q"}); cmd != nil || screen.reader != nil || !screen.talking {
		t.Fatal("closing the reader should leave doctor chat active")
	}

	screenLine(t, screen, "/read")
	if screen.reader == nil || screen.reader.offset != 0 {
		t.Fatal("/read did not reopen the last reply at the beginning")
	}

	screen.Update(tea.KeyPressMsg{Code: tea.KeyEsc})
	screen.Update(doctorAnswerMsg{answer: "**short**"})
	if screen.reader != nil || !strings.Contains(ansi.Strip(screen.View().Content), "short") || strings.Contains(screen.View().Content, "**short**") {
		t.Fatal("short reply should be formatted in the chat transcript")
	}
}

func TestGatewayProbe(t *testing.T) {
	other := httptest.NewServer(http.HandlerFunc(func(out http.ResponseWriter, req *http.Request) {
		out.Header().Set(gateway.ConfigHeader, "different")
	}))
	defer other.Close()

	chat := conversation{baseURL: other.URL + "/v1", client: chatClient}
	if attached, err := chat.matchingGateway(t.Context(), "expected"); attached || err == nil {
		t.Fatal("a different profile must prevent both attachment and fallback")
	}

	chat.client = &http.Client{Transport: &http.Transport{
		DialContext: func(context.Context, string, string) (net.Conn, error) {
			return nil, &net.OpError{Op: "dial", Err: errors.ErrUnsupported}
		},
	}}
	if attached, err := chat.matchingGateway(t.Context(), "expected"); attached || !errors.Is(err, errors.ErrUnsupported) {
		t.Fatalf("unexpected fallback on dial error: %v", err)
	}
}

func TestChatHelp(t *testing.T) {
	const (
		newChat = "/new   clear conversation"
		help    = "/help  commands"
		exit    = "/exit  quit"
		wide    = newChat + "    " + help + "    " + exit + "\n"
	)
	var status strings.Builder
	chat := conversation{status: &status}
	for _, test := range []struct {
		width int
		want  string
	}{
		{0, wide},
		{len(wide) - 1, wide},
		{len(wide) - 2, newChat + "    " + help + "\n" + exit + "\n"},
		{32, newChat + "\n" + help + "    " + exit + "\n"},
		{25, newChat + "\n" + help + "\n" + exit + "\n"},
		{12, "/new clear\nconversation\n/help\ncommands\n" + exit + "\n"},
	} {
		status.Reset()
		if err := chat.writeHelp(test.width); err != nil {
			t.Fatal(err)
		}

		if got := status.String(); got != test.want {
			t.Errorf("chat help at width %d: %q, want %q",
				test.width,
				got,
				test.want)
		}
	}
}

func TestGatewayHelp(t *testing.T) {
	root := newRoot()
	root.AddCommand(&cobra.Command{Use: "hidden", Hidden: true, Run: func(*cobra.Command, []string) {}})
	var status strings.Builder
	chat := conversation{status: &status}
	for _, width := range []int{120, 32} {
		status.Reset()
		if err := chat.writeFullHelp(width, root); err != nil {
			t.Fatal(err)
		}

		for line := range strings.Lines(status.String()) {
			if len(strings.TrimSuffix(line, "\n")) > width {
				t.Errorf("gateway help exceeds terminal width: %q", line)
			}
		}

		help := strings.Join(strings.Fields(status.String()), " ")
		if !strings.HasPrefix(help, "/new clear conversation /help commands /exit quit Gateway commands") {
			t.Error("expected chat shortcuts before gateway commands")
		}

		for _, name := range []string{
			"/cli --help", "/npu --help", "/serve --help", "/setup --pull", "/status", "Ollama",
			"/keys assign", "/keys create", "/keys delete", "/keys init", "/keys list", "/keys rekey",
			"/keys remove-slot", "/keys rotate", "/keys upgrade", "/keys version",
		} {
			if !strings.Contains(help, name) {
				t.Errorf("gateway help missing %q", name)
			}
		}

		if strings.Contains(help, "hidden") {
			t.Error("gateway help listed a hidden command")
		}
	}
}

func TestCacheCommand(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(out http.ResponseWriter, req *http.Request) {
		if req.Header.Get("Authorization") != "Bearer fixture" {
			t.Error("cache request missing listener authentication")
		}

		switch req.URL.Path {
		case "/v1/cache":
			io.WriteString(out, `[{"username":"alice","key":"editor","items":[{"label":"doc-1234","state":"consumed","details":true}],"ranges":[{"ref":"abc1","path":"/example.go","start":9,"end":10},{"ref":"abc2"}]}]`)
		case "/v1/cache/doc-1234":
			if req.URL.Query().Get("view") == "contents" {
				io.WriteString(out, `{"text":"Planner\n\n[user]\nprivate\u001b question\n"}`)
				return
			}

			io.WriteString(out, `{"kind":"Tool handoff","api":"responses","messages":5}`)
		case "/v1/cache/abc1":
			io.WriteString(out, `{"ref":"abc1","text":"cached\u001b text"}`)
		default:
			t.Errorf("unexpected cache request %s", req.URL.Path)
		}
	}))
	defer server.Close()

	var out strings.Builder
	chat := conversation{baseURL: server.URL + "/v1", client: chatClient, status: &out, token: memguard.NewEnclave([]byte("fixture"))}
	root := newRoot()
	for command, want := range map[string]string{
		"/cache": "/example.go", "/files --json": `"username":"alice"`, "/cache --view abc1": "cached text",
		"/cache --documents": "consumed", "/cache --documents --json": `"label":"doc-1234"`,
		"/cache --view doc-12": "5 planner messages", "/cache --view doc-1234 --json": `"kind":"Tool handoff"`,
		"/cache --contents doc-12": "[user]\nprivate question", "/cache --contents doc-1234 --json": `"text":"Planner\n`,
		"/files --contents abc1": "cached text", "/cache --contents abc1 --json": `"text":"cached\u001b text"`,
	} {
		out.Reset()
		if _, err := chat.handleLine(root, command, 80); err != nil || !strings.Contains(out.String(), want) || len(chat.history) != 0 {
			t.Fatalf("%s: %s (%v)", command, out.String(), err)
		}
	}

	for _, args := range []string{"--view abc", "--view missing", "--contents abc", "--contents missing", "--contents abc1 --view doc-12", "--contents doc-12 --documents"} {
		if _, err := chat.handleLine(root, "/cache "+args, 80); err == nil {
			t.Fatalf("invalid cache arguments were accepted: %s", args)
		}
	}
}

func TestStatusCapacity(t *testing.T) {
	status := gateway.Status{CapacityStats: gateway.CapacityStats{
		GatewayBusy: 7, CapacityRecoveries: 2,
		QueueStats: gateway.QueueStats{QueueFull: 3, QueueTimeout: 4, QueueDisabled: 5, PoolInactive: 6},
	}, Models: []gateway.ModelStatus{
		{Name: "cooling", Capacity: 1}, {Name: "ready", Capacity: 2, Available: 2},
		{Name: "open", Active: 4, Capacity: units.UnlimitedSlots, Available: units.UnlimitedSlots},
	},
		Pools: []gateway.PoolStatus{{Name: "standard", Active: 2, Available: 3, Queued: 1,
			QueueStats: gateway.QueueStats{QueueFull: 1, QueueTimeout: 0, QueueDisabled: 3, PoolInactive: 4},
		}}}
	var out strings.Builder
	if err := writeStatus(&out, status); err != nil {
		t.Fatal(err)
	}

	text := strings.Join(strings.Fields(out.String()), " ")
	for _, want := range []string{
		"Capacity: 7 busy responses | 2 planner recoveries",
		"Reservations blocked: 3 full | 4 timed out | 5 queue disabled | 6 inactive",
		"cooling 0/0 0",
		"ready 0/2 2",
		"open 4/unlimited unlimited",
		"POOL ACTIVE AVAILABLE QUEUED FULL TIMEOUT DISABLED INACTIVE standard 2 3 1 1 0 3 4",
	} {
		if !strings.Contains(text, want) {
			t.Fatalf("missing %q in %s", want, text)
		}
	}
}

func TestCostCommands(t *testing.T) {
	path := filepath.Join(t.TempDir(), "costs.yaml")
	root := newRoot()
	root.SetOut(io.Discard)
	root.SetArgs([]string{"-c", path, "setup", "--costs", `{"enabled":true,"monthly_budget":100,"per_million":{"local":{"input":2.5,"output":8}}}`})
	if err := root.ExecuteContext(t.Context()); err != nil {
		t.Fatal(err)
	}

	config, err := gateway.Load(path)
	if err != nil || !config.Costs.Enabled || config.Costs.MonthlyBudget != 100 || config.Costs.PerMillion["local"].Input == nil {
		t.Fatalf("setup costs: %+v, %v", config.Costs, err)
	}

	const snapshot = `{"history":[{"time":60}],"costs":{"currency":"USD","since":60,"monthly_budget":100,"estimated":0.00035,"calls":2,"tokens":40,"unpriced_tokens":5,"missing_usage":1,"models":[
		{"name":"local","calls":1,"tokens":40,"unpriced_tokens":5,"estimated":0.00035,"lines":[{"item":"cached_input","tokens":5,"unpriced_tokens":5},{"item":"output","tokens":35,"estimated":0.00035}]},
		{"name":"classifier","calls":1,"missing_usage":1},{"name":"sol","calls":0,"tokens":0,"estimated":0,"lines":null}]}}`
	server := httptest.NewServer(http.HandlerFunc(func(out http.ResponseWriter, req *http.Request) {
		if req.URL.Path != "/v1/status" {
			t.Errorf("unexpected cost request: %s", req.URL.Path)
		}

		io.WriteString(out, snapshot)
	}))
	defer server.Close()
	var out strings.Builder
	chat := conversation{baseURL: server.URL + "/v1", client: chatClient, inMemory: true, status: &out}
	for _, test := range []struct {
		command, want, exclude string
		defaultCosts           bool
	}{
		{"/status", "Estimated cost (USD) since 1970-01-01 00:01 UTC: 0.00035 / 100.00 monthly budget", "LINE ITEM", false},
		{"/status --costs", "local cached input 5 5 unpriced local output 35 0 0.00035", "REASONING", false},
		{"/status --costs --json", `"unpriced_tokens":5`, `"history"`, false},
		{"/status", "classifier 1 1 0 0 unavailable sol 0 0 0 0 0.00", "REASONING", true},
		{"/status --costs=false", "Gateway up", "LINE ITEM", true},
	} {
		chat.settings.StatusCosts = new(test.defaultCosts)
		out.Reset()
		if _, err := chat.handleLine(root, test.command, 80); err != nil {
			t.Fatal(err)
		}

		text := strings.Join(strings.Fields(out.String()), " ")
		if !strings.Contains(text, test.want) || strings.Contains(text, test.exclude) || len(chat.history) != 0 {
			t.Fatalf("unexpected %s: %s", test.command, text)
		}
	}
}

func TestClientTokenEnv(t *testing.T) {
	const name = "LLMGW_TEST_LISTENER_TOKEN"
	for _, test := range []struct {
		name, variable, value, wantError string
	}{
		{"valid", name, " test-token\n", ""},
		{"empty_name", "", "test-token", "requires an environment variable name"},
		{"empty_value", name, "  ", "unset or empty"},
		{"invalid_value", name, "test-token other", "expected one listener API key"},
	} {
		t.Run(test.name, func(t *testing.T) {
			t.Setenv(name, test.value)
			cmd := (&app{}).status()
			if err := cmd.ParseFlags([]string{"--watch", "5s", "--api-key-env", test.variable}); err != nil {
				t.Fatal(err)
			}

			token, err := clientToken(cmd)
			if test.wantError != "" {
				if err == nil || !strings.Contains(err.Error(), test.wantError) || strings.Contains(err.Error(), "test-token") {
					t.Fatal("expected a safe listener token error")
				}

				return
			}

			if err != nil {
				t.Fatal(err)
			}

			secret, err := token.Open()
			if err != nil {
				t.Fatal(err)
			}
			defer secret.Destroy()
			if string(secret.Bytes()) != "test-token" {
				t.Fatal("incorrect listener token")
			}
		})
	}
}

func TestClientTokenFlagsExclusive(t *testing.T) {
	for _, command := range []string{"status", "cli", "cache"} {
		root := newRoot()
		root.SetArgs([]string{command, "--api-key-env", "LLMGW_TEST_LISTENER_TOKEN", "--api-key-file", "unused"})
		root.SetOut(io.Discard)
		root.SetErr(io.Discard)
		if err := root.ExecuteContext(t.Context()); err == nil || !strings.Contains(err.Error(), "api-key-env") || !strings.Contains(err.Error(), "api-key-file") {
			t.Errorf("%s did not reject conflicting token sources: %v", command, err)
		}
	}
}

func TestStatusCommand(t *testing.T) {
	config := gateway.DefaultConfig()
	config.Runtime.StatusJSON = new(true)
	handler, err := gateway.New(config)
	if err != nil {
		t.Fatal(err)
	}
	defer handler.Close()
	server := httptest.NewServer(handler)
	defer server.Close()
	config.Listen = server.Listener.Addr().String()
	path := filepath.Join(t.TempDir(), "profile.json")
	if err := config.Save(path); err != nil {
		t.Fatal(err)
	}

	var out strings.Builder
	root := newRoot()
	root.SetOut(&out)
	root.SetArgs([]string{"-c", path, "status"})
	if err := root.ExecuteContext(t.Context()); err != nil || !strings.Contains(out.String(), `"completed":0`) || !strings.Contains(out.String(), `"reasoning_stops":0`) {
		t.Fatalf("status: %v %s", err, out.String())
	}

	for _, key := range []string{"gateway_busy", "capacity_recoveries", "queue_full", "queue_timeout", "queue_disabled", "pool_inactive"} {
		if !strings.Contains(out.String(), `"`+key+`":0`) {
			t.Errorf("missing status field %s", key)
		}
	}

	out.Reset()
	chat := conversation{baseURL: server.URL + "/v1", client: chatClient, inMemory: true, status: &out}
	if _, err := chat.handleLine(root, "/status", 80); err != nil || !strings.Contains(out.String(), "QUEUED") || !strings.Contains(out.String(), "REASONING WARN/STOP") || len(chat.history) != 0 {
		t.Fatalf("chat status: %v %s", err, out.String())
	}

	if !strings.Contains(out.String(), "0 busy responses | 0 planner recoveries") || !strings.Contains(out.String(), "TIMEOUT") {
		t.Fatalf("chat status omitted capacity counters: %s", out.String())
	}

	config = gateway.DefaultConfig()
	config.Model(gateway.DefaultName).Capacity++
	if err := config.Save(path); err != nil {
		t.Fatal(err)
	}

	gateway.WatchProfile(handler, path, nil, nil).Check()
	out.Reset()
	if _, err := chat.handleLine(root, "/status", 80); err != nil || !strings.Contains(out.String(), "awaiting reload: models") || !strings.Contains(out.String(), "serve terminal") {
		t.Fatalf("no pending profile notice: %v %s", err, out.String())
	}
}

func TestManagedWorkerReload(t *testing.T) {
	config := gateway.DefaultConfig()
	var started, stopped []string
	managed := managedWorkers{ctx: t.Context(), startOllama: func(ctx context.Context, config gateway.Config) (func(), error) {
		host := ollamaHost(config.Runtime)
		started = append(started, host)
		return func() { stopped = append(stopped, host) }, nil
	}}
	prepare := func(commit bool) {
		t.Helper()
		_, finish, err := managed.prepare(config)
		if err != nil {
			t.Fatal(err)
		}

		finish(commit)
	}
	prepare(true)
	config.Model(gateway.DefaultName).Capacity++
	prepare(true)
	if len(started) != 1 || len(stopped) != 0 {
		t.Fatal("pool change interrupted the managed worker")
	}

	config.Runtime.OllamaPort = config.Runtime.WithDefaults().OllamaPort + 1
	for index := range config.Models {
		config.Models[index].BaseURL = "http://" + ollamaHost(config.Runtime) + "/v1"
	}

	prepare(false)
	if len(started) != 2 || len(stopped) != 1 || stopped[0] != started[1] {
		t.Fatal("rollback did not close only the staged service")
	}

	prepare(true)
	if len(stopped) != 2 || stopped[1] != started[0] {
		t.Fatal("commit did not retire the original service")
	}

	managed.close()
	if len(stopped) != 3 || stopped[2] != started[2] {
		t.Fatal("shutdown did not close the final service")
	}
}

func TestSlashCommandsStayLocal(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(out http.ResponseWriter, req *http.Request) {
		t.Error("slash command reached the chat endpoint")
	}))
	defer server.Close()
	root := newRoot()
	root.SetContext(t.Context())
	chat := conversation{baseURL: server.URL, client: chatClient, api: gateway.ChatAPI, status: io.Discard}
	for _, line := range []string{"/", "  /typo private argument", "/help unexpected", "/keys list 'open", "/cli nested", "/npu xdna1 model --serve"} {
		if exit, err := chat.handleLine(root, line, 80); exit || err == nil {
			t.Errorf("expected local command error for %q", line)
		}
	}

	for _, line := range []string{"/help", "/help keys create", "/keys list --help", "/setup --help", "/serve --help"} {
		if exit, err := chat.handleLine(root, line, 80); exit || err != nil {
			t.Fatalf("%s failed: %v",
				line,
				err)
		}
	}

	if err := chat.ask(t.Context(), "  /keys list"); err == nil {
		t.Error("one-shot slash command was treated as a prompt")
	}

	if len(chat.history) != 0 {
		t.Error("slash commands entered chat history")
	}
}

func TestSessionCLI(t *testing.T) {
	var calls atomic.Int32
	started, canceled := make(chan struct{}), make(chan struct{})
	worker := httptest.NewServer(http.HandlerFunc(func(out http.ResponseWriter, req *http.Request) {
		if strings.HasPrefix(req.URL.Path, "/classify/") {
			io.WriteString(out, `{"choices":[{"message":{"content":"{\"workload\":\"simple\"}"}}]}`)
			return
		}

		var request struct{ Messages []message }
		if json.NewDecoder(req.Body).Decode(&request) != nil || req.Header.Get("Authorization") != "" {
			t.Error("unexpected session worker request")
		}

		if calls.Add(1) == 2 && (len(request.Messages) != 3 || request.Messages[0].Content != "first message" ||
			request.Messages[1].Content != "answer" || request.Messages[2].Content != "second message") {
			t.Error("session history missing or duplicated")
		}

		if len(request.Messages) > 0 && request.Messages[len(request.Messages)-1].Content == "background" {
			close(started)
			<-req.Context().Done()
			close(canceled)
			return
		}

		io.WriteString(out, `{"choices":[{"message":{"role":"assistant","content":"answer"},"finish_reason":"stop"}]}`)
	}))
	defer worker.Close()
	config, options, key := sessionClientFixture(t, worker.URL)
	handler, err := gateway.NewWithOptions(config, options)
	if err != nil {
		t.Fatal(err)
	}

	defer handler.Close()
	server := httptest.NewServer(handler)
	defer server.Close()
	config.Listen = server.Listener.Addr().String()
	const variable = "LLMGW_TEST_SESSION_CLI"
	t.Setenv(variable, string(key))
	invoke := func(id, input string, args ...string) string {
		t.Helper()
		application := new(app)
		root := application.root()
		root.SetArgs(append([]string{"cli", "--listen", config.Listen, "--session", id, "--api-key-env", variable}, args...))
		var out, status strings.Builder
		root.SetIn(strings.NewReader(input))
		root.SetOut(&out)
		root.SetErr(&status)
		if err := root.ExecuteContext(t.Context()); err != nil || out.String() != "answer\n" || application.path != "" {
			t.Fatalf("session CLI did not run independently: %v", err)
		}

		selected := strings.TrimPrefix(strings.TrimSpace(status.String()), "session ")
		if !apikey.ValidName(selected) || id != "new" && id != selected {
			t.Fatal("missing or changed session ID on stderr")
		}

		return selected
	}
	id := invoke("new", "", "first", "message")
	chat := newConversation(config)
	chat.token = memguard.NewEnclave([]byte(string(key)))
	var out, status strings.Builder
	chat.status, chat.out = &status, &out
	if err := chat.selectSession(t.Context(), id); err != nil {
		t.Fatal(err)
	}

	invoke(id, "second message", "--session-timeout", "10s", "--session-request-bytes", "4096", "--session-reply-bytes", "8192")
	root := newRoot()
	root.SetContext(t.Context())
	if _, err := chat.handleLine(root, "stale", 80); err == nil || !strings.Contains(err.Error(), "/refresh") || calls.Load() != 2 || out.Len() != 0 {
		t.Fatal("stale interactive client sent or retried work")
	}

	run := func(line string) string {
		t.Helper()
		status.Reset()
		if exit, err := chat.handleLine(root, line, 80); err != nil || exit {
			t.Fatalf("%s: %v",
				line,
				err)
		}

		return status.String()
	}
	run("/refresh")
	if !strings.Contains(run("/history"), "second message") || len(chat.history) != 2 || !strings.Contains(run("/sessions"), id) {
		t.Fatal("refresh or owned session list did not match saved history")
	}

	run("/new")
	if chat.session.ID == id || len(chat.history) != 0 || run("/history") != "" {
		t.Fatal("new session inherited earlier messages")
	}

	run("/switch " + id)
	if chat.session.ID != id || len(chat.history) != 2 || strings.Contains(run("/help"), "/setup") {
		t.Fatal("session switch or command filtering failed")
	}

	for _, line := range []string{"/setup", "/keys list", "/status", "/cache", "/workflows list", "/switch ../keys", "/switch missing"} {
		if _, err := chat.handleLine(root, line, 80); err == nil || chat.session.ID != id || calls.Load() != 2 {
			t.Fatalf("unexpected session command effect: %s", line)
		}
	}

	if !strings.Contains(run("/search second"), id) || run("/search absent") != "" {
		t.Fatal("session search did not filter committed history")
	}

	run("/draft-save original")
	other := newConversation(config)
	other.token, other.status, other.out = chat.token, io.Discard, io.Discard
	if err := other.selectSession(t.Context(), id); err != nil {
		t.Fatal(err)
	}

	for _, line := range []string{"/draft-send", "/draft-delete", "/draft-save unreviewed"} {
		if _, err := other.handleLine(root, line, 80); err == nil {
			t.Fatalf("accepted %s without reviewing the existing draft", line)
		}
	}

	for _, line := range []string{"/draft", "/draft-save newer"} {
		if _, err := other.handleLine(root, line, 80); err != nil {
			t.Fatal(err)
		}
	}

	if _, err := chat.handleLine(root, "/draft-send", 80); err == nil || calls.Load() != 2 || !strings.Contains(run("/draft"), "newer") {
		t.Fatal("stale draft sent or concurrent draft lost")
	}

	run("/draft-send")
	if calls.Load() != 3 || !strings.Contains(run("/history"), "newer") || chat.session.draft != nil {
		t.Fatal("reviewed draft not submitted exactly once")
	}

	run("/draft-save discard")
	run("/draft-delete")
	if _, err := chat.handleLine(root, "/draft", 80); err == nil || calls.Load() != 3 {
		t.Fatal("deleted draft remained or triggered inference")
	}

	receipt := strings.Fields(run("/detach background"))
	if len(receipt) != 3 || receipt[0] != "task" || receipt[2] != "running" {
		t.Fatal("missing detached receipt")
	}

	<-started
	if err := other.selectSession(t.Context(), id); err != nil {
		t.Fatal(err)
	}

	var resumed strings.Builder
	other.status = &resumed
	if _, err := other.handleLine(root, "/task", 80); err != nil || !strings.Contains(resumed.String(), receipt[1]) {
		t.Fatal("second terminal could not find the detached turn")
	}

	if _, err := other.handleLine(root, "/cancel "+receipt[1], 80); err != nil {
		t.Fatal(err)
	}

	<-canceled
	run("/refresh")
	if strings.Contains(run("/history"), "background") || calls.Load() != 4 {
		t.Fatal("canceled terminal turn committed or was retried")
	}
}

func TestSessionCLIConnection(t *testing.T) {
	const variable = "LLMGW_TEST_SESSION_ENDPOINT"
	t.Setenv(variable, "synthetic-listener-key")
	var requests atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(out http.ResponseWriter, req *http.Request) {
		requests.Add(1)
		if req.URL.Path != "/v1/sessions/owned" {
			t.Error("unexpected probe, command or redirect")
		}

		http.Redirect(out, req, "/private", http.StatusTemporaryRedirect)
	}))
	defer server.Close()
	address := server.Listener.Addr().String()
	for _, args := range [][]string{
		{"--listen", "192.0.2.1:443", "--session", "new"}, {"--listen", "localhost:8080", "--session", "new"},
		{"--listen", address, "--session", "new", "--session-timeout", "0s"},
		{"--listen", address, "--session", "new", "--session-request-bytes", "-1"},
		{"--listen", address, "--session", "new", "--session-reply-bytes", "0"},
		{"--listen", address, "--session", "../keys"}, {"--listen", address, "--session", "new", "--config", "unused"},
		{"--listen", address, "--session", "new", "--passphrase"}, {"--listen", address}, {"--listen", address, "--session", "owned"},
	} {
		root := newRoot()
		root.SetArgs(append([]string{"cli", "--api-key-env", variable, "test"}, args...))
		root.SetIn(strings.NewReader(""))
		root.SetOut(io.Discard)
		root.SetErr(io.Discard)
		if err := root.ExecuteContext(t.Context()); err == nil || strings.Contains(err.Error(), "synthetic-listener-key") {
			t.Fatalf("unexpected connection result for %v", args)
		}
	}

	if requests.Load() != 1 {
		t.Fatal("unexpected listener request count")
	}
}

func TestChatManagement(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "active profile.yaml")
	config := gateway.DefaultConfig()
	config.APIKeys = &apikey.Config{Vault: filepath.Join(dir, "keys"), UnlockFile: filepath.Join(dir, "unlock")}
	if err := config.Save(path); err != nil {
		t.Fatal(err)
	}

	root := newRoot()
	if err := root.PersistentFlags().Set("config", path); err != nil {
		t.Fatal(err)
	}

	cmd, _, err := root.Find([]string{"cli"})
	if err != nil {
		t.Fatal(err)
	}

	cmd.SetContext(t.Context())
	var status, out strings.Builder
	chat := conversation{status: &status, out: &out, history: []message{{Role: "user", Content: "prior"}}}
	run := func(line string) string {
		t.Helper()
		status.Reset()
		if exit, err := chat.handleLine(cmd, line, 80); exit || err != nil {
			t.Fatalf("%s failed: %v",
				line,
				err)
		}

		return status.String()
	}

	if !hasAgentStages(run("/workflows show agent --definition")) {
		t.Fatal("missing built-in workflow definition")
	}

	run("/workflows disable agent")
	if !strings.Contains(run("/workflows list"), "disabled") {
		t.Fatal("workflow command did not update the active profile")
	}

	run("/workflows enable agent")
	run("/keys init")
	if !strings.HasPrefix(run("/keys create laptop --user alice --duration forever"), "llmgw_") {
		t.Fatal("expected a local token")
	}

	if strings.Contains(run("/keys list --user bob"), "laptop") || !strings.Contains(run("  /keys list"), "laptop") {
		t.Fatal("unexpected key filtering across commands")
	}

	if _, err := chat.handleLine(cmd, "/keys list -c other.yaml", 80); err == nil || !strings.Contains(err.Error(), "active profile") {
		t.Fatal("expected a profile override error")
	}

	copyPath := filepath.Join(dir, "copy with spaces.json")
	run("/setup --output '" + copyPath + "'")
	if _, err := gateway.Load(copyPath); err != nil {
		t.Fatal(err)
	}

	if out.Len() != 0 || len(chat.history) != 1 || chat.history[0].Content != "prior" {
		t.Error("local commands affected model output or conversation history")
	}
}

func TestInMemoryPull(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("LOCALAPPDATA", dir)
	t.Setenv("PATH", dir)
	previous := http.DefaultTransport
	t.Cleanup(func() { http.DefaultTransport = previous })
	http.DefaultTransport = &http.Transport{
		DialContext: func(context.Context, string, string) (net.Conn, error) {
			return nil, connectionRefused
		},
	}

	root := newRoot()
	root.SetContext(t.Context())
	if err := root.PersistentFlags().Set("config", filepath.Join(dir, "profile.json")); err != nil {
		t.Fatal(err)
	}

	chat := conversation{inMemory: true, status: io.Discard}
	if err := chat.runCommand(root, "/setup --pull"); err == nil || !strings.Contains(err.Error(), "start Ollama separately") {
		t.Fatalf("expected an existing Ollama requirement: %v", err)
	}
}

func TestChat(t *testing.T) {
	for _, api := range []string{gateway.ChatAPI, gateway.ResponsesAPI} {
		t.Run(api, func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(func(out http.ResponseWriter, req *http.Request) {
				var body struct{ Messages, Input []message }
				if err := json.NewDecoder(req.Body).Decode(&body); err != nil {
					t.Error(err)
				}

				messages := body.Messages
				if api == gateway.ResponsesAPI {
					messages = body.Input
				}

				if len(messages) == 0 || (messages[len(messages)-1].Content == "second" && (len(messages) != 3 || messages[1].Content != "hello")) {
					t.Errorf("history: %v", messages)
				}

				out.Header().Set(gateway.WorkloadHeader, "standard")
				out.Header().Set(gateway.PoolHeader, "standard")
				out.Header().Set(gateway.EndpointHeader, "local")
				if len(messages) > 1 {
					out.Header().Set(gateway.CategoryHeader, "programming")
					out.Header().Set(gateway.WorkflowHeader, "direct")
				}

				if api == gateway.ChatAPI {
					fmt.Fprint(out, "data: {\"choices\":[{\"delta\":{\"content\":\"hello\"}}]}\n\ndata: [DONE]\n\n")
				} else {
					fmt.Fprint(out, "data: {\"type\":\"response.output_text.delta\",\"delta\":\"hello\"}\n\ndata: {\"type\":\"response.completed\"}\n\n")
				}
			}))
			defer server.Close()
			var out, status strings.Builder
			chat := conversation{baseURL: server.URL, client: chatClient, api: api, out: &out, status: &status, showRoute: true}
			root := newRoot()
			root.SetContext(t.Context())
			for _, prompt := range []string{"first", "second"} {
				if exit, err := chat.handleLine(root, prompt, 80); exit || err != nil {
					t.Fatal(err)
				}
			}

			if out.String() != "hello\nhello\n" {
				t.Errorf("output: %q", out.String())
			}

			if status.String() != "assistant [standard -> local]\nassistant [standard (programming, direct) -> local]\n" {
				t.Errorf("route: %q", status.String())
			}

			out.Reset()
			status.Reset()
			chat.ui = &terminalUI{}
			if err := chat.ask(t.Context(), "interactive"); err != nil {
				t.Fatal(err)
			}

			if out.String() != "hello\n" || !strings.Contains(ansi.Strip(status.String()), "assistant [standard (programming, direct) -> local]") {
				t.Fatalf("interactive streams: output %q, status %q", out.String(), status.String())
			}
		})
	}

	if err := readStream(strings.NewReader("data: {}\n\n"), io.Discard, 1024); err != io.ErrUnexpectedEOF {
		t.Errorf("truncated stream: %v", err)
	}
}

func TestChatLocalWorkflow(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(out http.ResponseWriter, req *http.Request) {
		out.Header().Set(gateway.WorkflowHeader, "list-workflows")
		fmt.Fprint(out, "data: {\"choices\":[{\"delta\":{\"content\":\"workflows\"}}]}\n\ndata: [DONE]\n\n")
	}))
	defer server.Close()

	var status strings.Builder
	chat := conversation{baseURL: server.URL, client: chatClient, api: gateway.ChatAPI, out: io.Discard, status: &status, showRoute: true}
	if err := chat.ask(t.Context(), "list"); err != nil || status.String() != "assistant [list-workflows]\n" {
		t.Fatalf("local workflow route %q: %v", status.String(), err)
	}
}

func TestChatFinishReason(t *testing.T) {
	for _, reason := range []string{"stop", "length", "content_filter"} {
		t.Run(reason, func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(func(out http.ResponseWriter, req *http.Request) {
				fmt.Fprintf(out, `data: {"choices":[{"delta":{"content":"reply"},"finish_reason":%q}]}`+"\n\ndata: [DONE]\n\n", reason)
			}))
			defer server.Close()

			var out strings.Builder
			chat := conversation{baseURL: server.URL, client: chatClient, api: gateway.ChatAPI, out: &out}
			prior := message{Role: "assistant", Content: "prior"}
			chat.history = []message{prior}
			err := chat.ask(t.Context(), "question")
			if reason == "stop" {
				if err != nil || out.String() != "reply\n" || len(chat.history) != 3 {
					t.Fatalf("expected a completed turn: %v", err)
				}

				return
			}

			if err == nil || !strings.Contains(err.Error(), reason) {
				t.Fatalf("expected an incomplete reply error, got %v", err)
			}

			if out.String() != "reply" || len(chat.history) != 1 || chat.history[0] != prior {
				t.Fatal("partial output must be visible but not added to conversation history")
			}
		})
	}
}

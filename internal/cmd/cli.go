package cmd

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"strings"
	"unicode"

	"github.com/awnumar/memguard"
	"github.com/heucuva/llmgw/internal/gateway"
	"github.com/kballard/go-shellquote"
	"github.com/mattn/go-runewidth"
	"github.com/olekukonko/tablewriter"
	"github.com/olekukonko/tablewriter/renderer"
	"github.com/olekukonko/tablewriter/tw"
	"github.com/spf13/cobra"
	sse "github.com/tmaxmax/go-sse"
	"golang.org/x/term"
)

type message struct {
	Role    string `json:"role"`
	Content string `json:"content"`
}

type conversation struct {
	paired    *dailyRemote
	effort    string
	session   *cliSession
	settings  gateway.Runtime
	baseURL   string
	client    *http.Client
	inMemory  bool
	token     *memguard.Enclave
	api       string
	history   []message
	out       io.Writer
	status    io.Writer
	showRoute bool
	showSetup bool
	ui        *terminalUI
}

func (application *app) cli() *cobra.Command {
	var responses, showRoute bool
	var session sessionCLIOptions
	cmd := &cobra.Command{
		Use:   "cli [prompt...]",
		Short: "Chat interactively, send a prompt or read one from stdin",
		RunE: func(cmd *cobra.Command, args []string) error {
			if cmd.Flags().Changed("session") {
				return session.run(cmd, args)
			}

			for _, name := range []string{"listen", "session-timeout", "session-request-bytes", "session-reply-bytes", "identity", "unlock-file", "ca"} {
				if cmd.Flags().Changed(name) {
					return fmt.Errorf("--%s requires --session", name)
				}
			}

			return application.run(cmd, func(chat *conversation) error {
				chat.api = gateway.ChatAPI
				chat.out = cmd.OutOrStdout()
				chat.status = cmd.ErrOrStderr()
				chat.showRoute = showRoute || !cmd.Flags().Changed("show-route") && *chat.settings.CLIShowRoute
				if responses || !cmd.Flags().Changed("responses") && *chat.settings.CLIResponses {
					chat.api = gateway.ResponsesAPI
				}

				if len(args) > 0 {
					return chat.ask(cmd.Context(), strings.Join(args, " "))
				}

				input := cmd.InOrStdin()
				if file, ok := input.(*os.File); ok && term.IsTerminal(int(file.Fd())) {
					return chat.interactive(cmd, file)
				}

				data, err := io.ReadAll(input)
				if err != nil {
					return err
				}

				return chat.ask(cmd.Context(), string(data))
			})
		},
	}
	classifierFlags(cmd)
	clientTokenFlags(cmd)
	session.flags(cmd)
	cmd.Flags().Bool("passphrase", false, "Prompt for the vault passphrase when hosting a gateway")
	cmd.Flags().BoolVar(&responses, "responses", false, "use the stateless Responses API instead of Chat Completions")
	cmd.Flags().BoolVar(&showRoute, "show-route", false, "print classification, category, pool and selected worker to stderr")
	return cmd
}

func clientTokenFlags(cmd *cobra.Command) {
	cmd.Flags().String("api-key-file", "", "Read the listener token from a private text file instead of prompting")
	cmd.Flags().String("api-key-env", "", "Read the listener token from the named environment variable instead of prompting")
	cmd.MarkFlagsMutuallyExclusive("api-key-file", "api-key-env")
}

func clientToken(cmd *cobra.Command) (*memguard.Enclave, error) {
	return readToken(cmd, "api-key", "Listener API key")
}

func readToken(cmd *cobra.Command, flag, label string) (*memguard.Enclave, error) {
	path, err := cmd.Flags().GetString(flag + "-file")
	if err != nil {
		return nil, err
	}

	var value []byte
	switch {
	case cmd.Flags().Changed(flag + "-env"):
		name, err := cmd.Flags().GetString(flag + "-env")
		if err != nil {
			return nil, err
		}

		if strings.TrimSpace(name) == "" {
			return nil, fmt.Errorf("--%s-env requires an environment variable name", flag)
		}

		secret, ok := os.LookupEnv(name)
		if !ok || strings.TrimSpace(secret) == "" {
			return nil, fmt.Errorf("the environment variable specified by --%s-env is unset or empty", flag)
		}

		value = []byte(secret)
	case path != "":
		value, err = os.ReadFile(path)
	default:
		input, ok := cmd.InOrStdin().(*os.File)
		if !ok || !term.IsTerminal(int(input.Fd())) {
			return nil, fmt.Errorf("use --%[1]s-file or --%[1]s-env when piping a prompt", flag)
		}

		cmd.PrintErr(label + ": ")
		value, err = term.ReadPassword(int(input.Fd()))
		cmd.PrintErrln()
	}

	defer clear(value)
	if err != nil {
		return nil, err
	}

	token := bytes.TrimSpace(value)
	if len(token) == 0 || bytes.ContainsAny(token, " \n\t\r") {
		return nil, errors.New("expected one " + strings.ToLower(label[:1]) + label[1:])
	}

	return memguard.NewEnclave(token), nil
}

func (chat *conversation) send(req *http.Request) (*http.Response, error) {
	if chat.token != nil {
		secret, err := chat.token.Open()
		if err != nil {
			return nil, err
		}

		req.Header.Set("Authorization", "Bearer "+string(secret.Bytes()))
		secret.Destroy()
	}

	return chat.client.Do(req)
}

func (chat *conversation) writeHelp(width int) error {
	if chat.session != nil {
		return chat.writeHelpTable(width, "Session commands:", sessionCommands)
	}

	entries := [][]string{
		{"/new", "clear conversation"},
		{"/help", "commands"},
		{"/exit", "quit"},
	}
	if chat.markdownTerminal() {
		entries = append(entries, []string{"/read", "read last reply"})
	}

	return chat.writeHelpTable(width, "", entries)
}

func (chat *conversation) writeFullHelp(width int, root *cobra.Command) error {
	if err := chat.writeHelp(width); err != nil {
		return err
	}

	var entries [][]string
	var collect func(*cobra.Command)
	collect = func(parent *cobra.Command) {
		for _, command := range parent.Commands() {
			if !command.IsAvailableCommand() {
				continue
			}

			name := strings.TrimPrefix(command.CommandPath(), root.Name()+" ")
			group, _, _ := strings.Cut(name, " ")
			if !chatManagementCommand(group) {
				name += " --help"
			}

			entries = append(entries, []string{"/" + name, command.Short})
			if name == "setup" {
				if pull := command.Flags().Lookup("pull"); pull != nil && !pull.Hidden {
					entries = append(entries, []string{"/setup --pull", pull.Usage})
				}
			}

			collect(command)
		}
	}
	collect(root)

	const heading = "Gateway commands (local; /help COMMAND for details):"
	return chat.writeHelpTable(width, heading, entries)
}

func (chat *conversation) writeHelpTable(width int, heading string, entries [][]string) error {
	const columnGap = "    "
	if width <= 0 {
		width = chat.settings.WithDefaults().HelpWidth
	}

	var help strings.Builder
	if heading != "" {
		fmt.Fprintln(&help, heading)
	}

	table := tablewriter.NewTable(&help,
		tablewriter.WithRenderer(renderer.NewBlueprint(tw.Rendition{
			Borders:  tw.BorderNone,
			Settings: tw.Settings{Separators: tw.SeparatorsNone},
		})),
		tablewriter.WithRowAlignment(tw.AlignLeft))
	if err := table.Bulk(entries); err != nil {
		return err
	}

	if err := table.Render(); err != nil {
		return err
	}

	var rows []string
	appendText := func(text, gap string) {
		if last := len(rows) - 1; last >= 0 && gap != "" {
			joined := rows[last] + gap + text
			if runewidth.StringWidth(joined) <= width {
				rows[last] = joined
				return
			}
		}

		rows = append(rows, strings.Split(runewidth.Wrap(text, width), "\n")...)
	}

	gap := columnGap
	if heading != "" {
		rows = append(rows, "")
		gap = ""
	}

	for line := range strings.Lines(help.String()) {
		entry := strings.TrimSpace(line)
		if runewidth.StringWidth(entry) <= width {
			appendText(entry, gap)
			continue
		}

		for index, word := range strings.Fields(entry) {
			if index == 0 {
				appendText(word, gap)
			} else {
				appendText(word, " ")
			}
		}
	}

	_, err := fmt.Fprintln(chat.status, strings.Join(rows, "\n"))
	return err
}

func (chat *conversation) interactive(cmd *cobra.Command, input *os.File) error {
	ctx := cmd.Context()
	chat.ui = newTerminalUI(input, chat.status)
	chat.showRoute = true
	commands := []string{"/help", "/new", "/read", "/exit"}
	if chat.session != nil {
		commands = nil
		for _, command := range sessionCommands {
			name, _, _ := strings.Cut(command[0], " ")
			commands = append(commands, name)
		}
	} else {
		for _, command := range cmd.Root().Commands() {
			if command.IsAvailableCommand() && chatManagementCommand(command.Name()) {
				commands = append(commands, "/"+command.Name())
			}
		}
	}

	plain := bufio.NewReader(input)
	if chat.ui == nil {
		fmt.Fprintln(chat.status, "llmgw  | ", chat.baseURL, " | ", chat.api)
		if err := chat.writeHelp(0); err != nil {
			return err
		}
	}

	for ctx.Err() == nil {
		fmt.Fprintln(chat.status)
		var line string
		var err error
		var width int
		if chat.ui != nil {
			prompt := chat.prompt(commands)
			line, err = chat.ui.read(ctx, prompt)
			width = prompt.width
		} else {
			fmt.Fprint(chat.status, "you > ")
			line, err = plain.ReadString('\n')
			line = strings.TrimRight(line, "\r\n")
		}

		if errors.Is(err, io.EOF) {
			return nil
		}

		if err != nil {
			return err
		}

		exit, err := chat.handleLine(cmd, line, width)
		if exit {
			return nil
		}

		if err != nil {
			fmt.Fprintln(chat.status, "error:", cleanText(err.Error()))
		}
	}

	return nil
}

func (chat *conversation) handleLine(cmd *cobra.Command, line string, width int) (bool, error) {
	text := strings.TrimSpace(line)
	if text == "/read" {
		return false, chat.readLast(cmd.Context())
	}

	if chat.session != nil && strings.HasPrefix(text, "/") {
		return chat.sessionCommand(cmd.Context(), text, width)
	}

	switch text {
	case "":
		return false, nil
	case "/exit", "/quit":
		return true, nil
	case "/help":
		return false, chat.writeFullHelp(width, cmd.Root())
	case "/new", "/clear":
		chat.history = nil
		_, err := fmt.Fprintln(chat.status, "New conversation")
		return false, err
	}

	if strings.HasPrefix(text, "/") {
		return false, chat.runCommand(cmd, text)
	}

	return false, chat.ask(cmd.Context(), line)
}

func chatManagementCommand(name string) bool {
	return name == "keys" || name == "setup" || name == "status" || name == "cache" || name == "files" || name == "workflows"
}

func (chat *conversation) runCommand(cmd *cobra.Command, text string) error {
	switch text {
	case "/workflows unhide setup", "/workflows hide setup":
		chat.showSetup = text == "/workflows unhide setup"
		if chat.showSetup {
			fmt.Fprintln(chat.status, "setup (disabled) - use /setup to run once")
		} else {
			fmt.Fprintln(chat.status, "Setup hidden")
		}

		return nil
	}

	args, err := shellquote.Split(text)
	if err != nil {
		return fmt.Errorf("invalid command: %w", err)
	}

	args[0] = strings.TrimPrefix(args[0], "/")
	application := &app{reuseOllamaOnly: chat.inMemory, chat: chat}
	root := application.root()
	root.SetIn(cmd.InOrStdin())
	root.SetOut(chat.status)
	root.SetErr(chat.status)

	if !chatManagementCommand(args[0]) {
		if args[0] == "help" {
			args = args[1:]
		} else if last := args[len(args)-1]; last == "--help" || last == "-h" {
			args = args[:len(args)-1]
		}

		root.InitDefaultCompletionCmd()
		topic, rest, err := root.Find(args)
		if err != nil || topic == root || !topic.IsAvailableCommand() || len(rest) != 0 {
			return errors.New("unknown or shell-only command; type /help for commands")
		}

		topic.InitDefaultHelpFlag()
		return topic.Help()
	}

	path, err := cmd.Root().PersistentFlags().GetString("config")
	if err != nil {
		return err
	}

	prepare := root.PersistentPreRunE
	root.PersistentPreRunE = func(selected *cobra.Command, args []string) error {
		if selected.Flags().Changed("config") {
			return errors.New("chat commands use the active profile; omit --config")
		}

		if err := selected.Flags().Set("config", path); err != nil {
			return err
		}

		return prepare(selected, args)
	}
	root.SetArgs(args)
	return root.ExecuteContext(cmd.Context())
}

func (chat *conversation) ask(ctx context.Context, prompt string) error {
	return chat.askWithNotes(ctx, prompt, false)
}

func (chat *conversation) askWithNotes(ctx context.Context, prompt string, useNotes bool) error {
	text := strings.TrimSpace(prompt)
	if text == "" {
		return errors.New("empty prompt")
	}

	if strings.HasPrefix(text, "/") {
		return errors.New("slash commands require interactive chat")
	}

	if chat.session != nil {
		return chat.sendSessionTurn(ctx, prompt, "")
	}

	messages := append(chat.history, message{Role: "user", Content: prompt})
	key := "messages"
	if chat.api == gateway.ResponsesAPI {
		key = "input"
	}

	payload, err := json.Marshal(map[string]any{"model": gateway.ModelID, "stream": true, key: messages})
	if err != nil {
		return err
	}

	req, err := http.NewRequestWithContext(ctx, http.MethodPost, chat.baseURL+"/"+chat.api, bytes.NewReader(payload))
	if err != nil {
		return err
	}

	req.Header.Set("Content-Type", "application/json")
	if useNotes {
		req.Header.Set(gateway.DoctorNotesHeader, "once")
	}

	clearStatus := chat.waiting()
	response, err := chat.send(req)
	clearStatus()
	if err != nil {
		return err
	}

	if response.StatusCode != http.StatusOK {
		defer response.Body.Close()
		var failure struct{ Error struct{ Message string } }
		json.NewDecoder(io.LimitReader(response.Body, int64(chat.settings.WithDefaults().EventBytes))).Decode(&failure)
		return fmt.Errorf("%s: %s",
			response.Status,
			cleanText(failure.Error.Message))
	}

	if chat.showRoute {
		workload := cleanText(response.Header.Get(gateway.WorkloadHeader))
		route := workload
		category := cleanText(response.Header.Get(gateway.CategoryHeader))
		workflow := cleanText(response.Header.Get(gateway.WorkflowHeader))
		switch {
		case workload == "":
			route = workflow
		case category != "" && workflow != "":
			route += " (" + category + ", " + workflow + ")"
		case category != "" || workflow != "":
			route += " (" + category + workflow + ")"
		}

		if pool := cleanText(response.Header.Get(gateway.PoolHeader)); pool != "" && pool != workload {
			route += " -> " + pool
		}

		chat.writeRoute(route, cleanText(response.Header.Get(gateway.EndpointHeader)))
	}

	answer, err := chat.streamAnswer(response.Body, int(chat.settings.WithDefaults().EventBytes))
	response.Body.Close()
	if err != nil {
		return err
	}

	chat.history = append(messages, message{Role: "assistant", Content: answer})
	if chat.markdownTerminal() {
		return chat.showAnswer(ctx, answer, false)
	}

	return nil
}

func cleanText(text string) string {
	return strings.Map(func(char rune) rune {
		if char != '\n' && char != '\t' && unicode.IsControl(char) {
			return -1
		}

		return char
	}, text)
}

func readStream(body io.Reader, out io.Writer, limit int) error {
	for event, err := range sse.Read(bufio.NewReader(body), &sse.ReadConfig{MaxEventSize: limit}) {
		if err != nil {
			return err
		}

		if event.Data == "[DONE]" {
			return nil
		}

		var chunk struct {
			Type    string
			Delta   json.RawMessage
			Error   json.RawMessage
			Choices []struct {
				Delta        struct{ Content string }
				FinishReason string `json:"finish_reason"`
			}
		}

		if err := json.Unmarshal([]byte(event.Data), &chunk); err != nil {
			return fmt.Errorf("invalid stream event: %w", err)
		}

		if len(chunk.Error) > 0 && string(chunk.Error) != "null" {
			return fmt.Errorf("upstream error: %s", cleanText(string(chunk.Error)))
		}

		var text, finishReason string
		switch chunk.Type {
		case "response.completed":
			return nil
		case "response.failed", "response.incomplete", "error":
			return fmt.Errorf("stream ended with %s", chunk.Type)
		case "response.output_text.delta", "response.refusal.delta":
			if err := json.Unmarshal(chunk.Delta, &text); err != nil {
				return err
			}
		default:
			if len(chunk.Choices) > 0 {
				text = chunk.Choices[0].Delta.Content
				finishReason = chunk.Choices[0].FinishReason
			}
		}

		if _, err := io.WriteString(out, cleanText(text)); err != nil {
			return err
		}

		switch finishReason {
		case "length":
			return errors.New("incomplete reply: output token limit reached (finish_reason=length)")
		case "content_filter":
			return errors.New("incomplete reply: provider filtered the output (finish_reason=content_filter)")
		}
	}

	return io.ErrUnexpectedEOF
}

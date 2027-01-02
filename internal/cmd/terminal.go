package cmd

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"io"
	"math"
	"os"
	"strings"

	"charm.land/bubbles/v2/textarea"
	tea "charm.land/bubbletea/v2"
	"charm.land/lipgloss/v2"
	"github.com/charmbracelet/x/ansi"
	"github.com/heucuva/llmgw/internal/workflow/setup"
	"golang.org/x/term"
)

var (
	terminalAccent = lipgloss.NewStyle().Bold(true).Foreground(lipgloss.Color("6"))
	terminalTitle  = lipgloss.NewStyle().Bold(true)
	terminalMuted  = lipgloss.NewStyle().Faint(true)
)

type terminalUI struct {
	input, output *os.File
}

func newTerminalUI(input io.Reader, output io.Writer) *terminalUI {
	in, inputFile := input.(*os.File)
	out, outputFile := output.(*os.File)
	if !inputFile || !outputFile || !term.IsTerminal(int(in.Fd())) || !term.IsTerminal(int(out.Fd())) || os.Getenv("TERM") == "dumb" {
		return nil
	}

	return &terminalUI{input: in, output: out}
}

func (ui *terminalUI) read(ctx context.Context, prompt *terminalPrompt) (string, error) {
	if width, height, err := term.GetSize(int(ui.output.Fd())); err == nil {
		prompt.resize(width, height)
	}

	program := tea.NewProgram(prompt,
		tea.WithContext(ctx),
		tea.WithInput(ui.input),
		tea.WithOutput(ui.output))
	_, err := program.Run()
	if ctx.Err() != nil {
		return "", ctx.Err()
	}

	if errors.Is(err, tea.ErrInterrupted) || err == nil && !prompt.submitted {
		return "", io.EOF
	}

	return prompt.answer, err
}

func newConfirmationPrompt(mode, detail, action string) *terminalPrompt {
	return newTerminalPrompt(mode, detail, setup.Prompt{
		Title: action, Default: "no",
		ChoiceButtons: []setup.Choice{
			{Value: "no", Label: "No", Description: "Leave this unchanged and continue."},
			{Value: "yes", Label: "Yes", Description: "Apply this change now."},
		},
	})
}

func (ui *terminalUI) confirm(ctx context.Context, mode, detail, action string, input *bufio.Scanner, out io.Writer) (bool, error) {
	if ui != nil {
		answer, err := ui.read(ctx, newConfirmationPrompt(mode, detail, action))
		return answer == "yes", err
	}

	if _, err := fmt.Fprintf(out, "%s [y/N] ", cleanText(action)); err != nil {
		return false, err
	}

	if !input.Scan() {
		if err := input.Err(); err != nil {
			return false, err
		}

		return false, io.EOF
	}

	switch strings.ToLower(strings.TrimSpace(input.Text())) {
	case "yes", "y":
		return true, nil
	case "/cancel":
		return false, io.EOF
	default:
		return false, nil
	}
}

type terminalPrompt struct {
	mode, detail string
	question     setup.Prompt
	editor       textarea.Model
	width        int
	selected     int
	filter       string
	block        bool
	commands     []string
	history      []message
	position     int
	draft        string
	answer       string
	submitted    bool
	canceled     bool
}

func newTerminalPrompt(mode, detail string, question setup.Prompt) *terminalPrompt {
	editor := textarea.New()
	editor.Prompt = "  > "
	editor.ShowLineNumbers = false
	editor.CharLimit = 0
	editor.MaxWidth = 0
	editor.MaxContentHeight = math.MaxInt
	editor.DynamicHeight = true
	editor.Placeholder = cleanText(question.Default)
	styles := editor.Styles()
	styles.Focused.Prompt = terminalAccent
	styles.Focused.CursorLine = lipgloss.NewStyle()
	styles.Focused.Placeholder = terminalMuted
	styles.Cursor.Blink = false
	editor.SetStyles(styles)
	editor.Focus()

	prompt := &terminalPrompt{mode: mode, detail: detail, question: question, editor: editor}
	if len(question.ChoiceButtons) > 0 {
		prompt.selectChoice("")
	}

	return prompt
}

func (prompt *terminalPrompt) resize(width, height int) {
	prompt.width = max(1, width-1)
	prompt.editor.MaxHeight = max(1, height/3)
	prompt.editor.SetWidth(prompt.width)
	prompt.editor.SetHeight(min(prompt.editor.MaxHeight, max(1, prompt.editor.Height())))
}

func (chat *conversation) prompt(commands []string) *terminalPrompt {
	detail := chat.baseURL + "   " + chat.api
	if chat.inMemory {
		detail = "in-memory   " + chat.api
	}

	prompt := newTerminalPrompt("Chat", detail, setup.Prompt{})
	prompt.commands = commands
	prompt.history = chat.history
	prompt.position = len(chat.history)
	prompt.editor.Placeholder = "Message llmgw or type / for commands"
	return prompt
}

func (chat *conversation) waiting() func() {
	if chat.ui == nil {
		return func() {}
	}

	const text = "  ... Waiting for gateway"
	lipgloss.Fprint(chat.status, terminalMuted.Render(text))
	return func() {
		fmt.Fprint(chat.status, "\r", strings.Repeat(" ", len(text)), "\r")
	}
}

func (chat *conversation) writeRoute(route, endpoint string) {
	if endpoint != "" {
		route += " -> " + endpoint
	}

	path := "[" + route + "]"
	if chat.ui == nil {
		fmt.Fprintln(chat.status, "assistant", path)
		return
	}

	lipgloss.Fprintln(chat.status, terminalAccent.Render("  assistant"), terminalMuted.Render(path))
}

func (prompt *terminalPrompt) suggestions() []string {
	if len(prompt.commands) == 0 || prompt.editor.Length() == 0 {
		return nil
	}

	var matches []string
	value := prompt.editor.Value()
	for _, command := range prompt.commands {
		if strings.HasPrefix(command, value) && command != value {
			matches = append(matches, command)
		}
	}

	return matches
}

func (prompt *terminalPrompt) Init() tea.Cmd {
	return nil
}

func (prompt *terminalPrompt) submit(answer string) (tea.Model, tea.Cmd) {
	prompt.answer, prompt.submitted = answer, true
	return prompt, tea.Quit
}

func (prompt *terminalPrompt) Update(msg tea.Msg) (tea.Model, tea.Cmd) {
	switch event := msg.(type) {
	case tea.WindowSizeMsg:
		prompt.resize(event.Width, event.Height)
		return prompt, nil
	case tea.PasteMsg:
		if len(prompt.question.ChoiceButtons) > 0 {
			prompt.selectChoice(strings.TrimSpace(event.Content))
			return prompt, nil
		}

	case tea.KeyPressMsg:
		key := event.String()
		switch key {
		case "ctrl+c", "ctrl+d", "esc":
			prompt.canceled = true
			return prompt, tea.Quit
		}

		if len(prompt.question.ChoiceButtons) > 0 {
			return prompt.choose(event)
		}

		if matches := prompt.suggestions(); len(matches) != 0 {
			switch key {
			case "up", "down":
				step := 1
				if key == "up" {
					step = -1
				}

				prompt.selected = (prompt.selected + len(matches) + step) % len(matches)
				return prompt, nil
			case "tab", "enter":
				prompt.editor.SetValue(matches[prompt.selected%len(matches)])
				prompt.selected = 0
				return prompt, nil
			}

			prompt.selected = 0
		}

		switch key {
		case "enter":
			if prompt.question.Multiline {
				return prompt.acceptBlock()
			}

			return prompt.submit(prompt.editor.Value())
		case "alt+enter", "shift+enter", "ctrl+j":
			msg = tea.KeyPressMsg{Code: tea.KeyEnter}
		case "tab":
			if prompt.editor.Value() == "" {
				prompt.editor.SetValue(prompt.question.Default)
				return prompt, nil
			}
		case "up", "down":
			line := prompt.editor.LineInfo()
			first := prompt.editor.Line() == 0 && line.RowOffset == 0
			last := prompt.editor.Line() == prompt.editor.LineCount()-1 && line.RowOffset == line.Height-1
			if len(prompt.history) > 0 && (key == "up" && first || key == "down" && last) {
				prompt.recall(key == "up")
				return prompt, nil
			}
		}
	}

	var cmd tea.Cmd
	prompt.editor, cmd = prompt.editor.Update(msg)
	return prompt, cmd
}

func (prompt *terminalPrompt) acceptBlock() (tea.Model, tea.Cmd) {
	value := prompt.editor.Value()
	first, _, multiline := strings.Cut(value, "\n")
	if first == "---" || !multiline && (first == "pools:" || strings.HasPrefix(first, "- ")) {
		prompt.block = true
	}

	if !prompt.block {
		return prompt.submit(value)
	}

	value = strings.TrimRight(value, "\n")
	if strings.HasSuffix(value, "\n/cancel") {
		prompt.canceled = true
		return prompt, tea.Quit
	}

	content, complete := strings.CutSuffix(value, "\n...")
	if !complete {
		prompt.editor.InsertString("\n")
		return prompt, nil
	}

	if first == "---" {
		_, content, _ = strings.Cut(content, "\n")
	}

	return prompt.submit(content)
}

func (prompt *terminalPrompt) choose(event tea.KeyPressMsg) (tea.Model, tea.Cmd) {
	choices := prompt.question.ChoiceButtons
	switch event.String() {
	case "up", "shift+tab":
		prompt.selected = (max(0, prompt.selected) + len(choices) - 1) % len(choices)
		prompt.filter = ""
	case "down", "tab":
		prompt.selected = (prompt.selected + 1) % len(choices)
		prompt.filter = ""
	case "enter":
		if prompt.filter == "/cancel" {
			prompt.canceled = true
			return prompt, tea.Quit
		}

		if prompt.selected >= 0 {
			return prompt.submit(choices[prompt.selected].Value)
		}
	case "backspace":
		prompt.selectChoice("")
	default:
		if event.Text != "" {
			prompt.selectChoice(prompt.filter + event.Text)
		}
	}

	return prompt, nil
}

func (prompt *terminalPrompt) selectChoice(value string) {
	prompt.filter = strings.ToLower(value)
	prompt.selected = -1
	match := prompt.filter
	if match == "" {
		match = prompt.question.Default
		prompt.selected = 0
	}

	for index, choice := range prompt.question.ChoiceButtons {
		if value == fmt.Sprint(index+1) || strings.EqualFold(choice.Value, match) {
			prompt.selected = index
			return
		}

		if prompt.selected < 0 && (strings.HasPrefix(strings.ToLower(choice.Value), match) || strings.HasPrefix(strings.ToLower(choice.Label), match)) {
			prompt.selected = index
		}
	}
}

func (prompt *terminalPrompt) recall(older bool) {
	if prompt.position == len(prompt.history) {
		prompt.draft = prompt.editor.Value()
	}

	delta := 1
	if older {
		delta = -1
	}

	for index := prompt.position + delta; index >= 0 && index <= len(prompt.history); index += delta {
		if index == len(prompt.history) {
			prompt.position = index
			prompt.editor.SetValue(prompt.draft)
			return
		}

		if prompt.history[index].Role == "user" {
			prompt.position = index
			prompt.editor.SetValue(prompt.history[index].Content)
			return
		}
	}
}

func (prompt *terminalPrompt) View() tea.View {
	if prompt.canceled || prompt.width == 0 {
		return tea.NewView("")
	}

	question := prompt.question
	if prompt.submitted {
		if len(prompt.commands) > 0 {
			answer := cleanText(prompt.answer)
			if !strings.HasPrefix(strings.TrimSpace(answer), "/") {
				answer = renderMarkdown(answer, max(1, prompt.width-4))
			}

			line := terminalAccent.Render("  > ") + answer
			return tea.NewView(ansi.Wrap(line, prompt.width, "") + "\n")
		}

		value := cleanText(prompt.answer)
		switch {
		case len(question.ChoiceButtons) != 0:
			value = cleanText(question.ChoiceButtons[prompt.selected].Label)
		case question.Multiline && value != "":
			value = "Edited"
		case value == "" && question.Default != "":
			value = cleanText(question.Default)
		case value == "":
			value = "Unchanged"
		}

		label, _, _ := strings.Cut(question.Title, "\n")
		line := terminalAccent.Render("  + ") + terminalMuted.Render(cleanText(label)) + "  " + terminalTitle.Render(value)
		return tea.NewView(ansi.Truncate(line, prompt.width, "...") + "\n")
	}

	var view strings.Builder
	heading := terminalAccent.Render("llmgw") + terminalMuted.Render(" / ") + terminalTitle.Render(prompt.mode)
	if prompt.detail != "" {
		heading += terminalMuted.Render("   " + cleanText(prompt.detail))
	}

	fmt.Fprintln(&view, ansi.Truncate(heading, prompt.width, "..."))
	if question.Title != "" {
		fmt.Fprintln(&view, terminalTitle.Render(ansi.Wrap(cleanText(question.Title), prompt.width, "")))
	}

	if choices := question.ChoiceButtons; len(choices) > 0 {
		for index, choice := range choices {
			line := fmt.Sprintf("%d. %s", index+1, cleanText(choice.Label))
			if index == prompt.selected {
				line = terminalAccent.Render("  > " + line)
			} else {
				line = "    " + line
			}

			fmt.Fprintln(&view, ansi.Truncate(line, prompt.width, "..."))
		}

		description := "No match. Backspace to reset."
		if prompt.selected >= 0 {
			description = cleanText(choices[prompt.selected].Description)
		} else if prompt.filter == "/cancel" {
			description = "Enter to cancel."
		}

		fmt.Fprintln(&view, ansi.Wrap(description, prompt.width, ""))
		hint := fmt.Sprintf("Up/Down or 1-%d   Enter: select   Esc: cancel", len(choices))
		view.WriteString(terminalMuted.Render(ansi.Wrap(hint, prompt.width, "")))
	} else {
		rule := terminalMuted.Render(strings.Repeat("\u2500", prompt.width))
		fmt.Fprintln(&view, rule)
		fmt.Fprintln(&view, prompt.editor.View())
		fmt.Fprintln(&view, rule)
		hint := "Enter: accept   Esc: cancel"
		switch {
		case len(prompt.commands) > 0:
			hint = "Enter: send   Alt+Enter: newline   /read: reader   /help: commands   /exit: quit"
			if matches := prompt.suggestions(); len(matches) > 0 {
				index := prompt.selected % len(matches)
				items := append(matches[index:], matches[:index]...)
				items[0] = terminalAccent.Render(items[0])
				fmt.Fprintln(&view, ansi.Truncate(strings.Join(items, "   "), prompt.width, "..."))
				hint = "Up/Down: select   Tab: complete"
			}
		case prompt.block:
			hint = "End with ... on its own line   Esc: cancel"
		case question.Multiline:
			hint = "Enter: accept   Alt+Enter: newline   Esc: cancel"
		case question.Default != "" && prompt.editor.Length() == 0:
			hint = "Enter: keep   Tab: edit   Esc: cancel"
		}

		view.WriteString(terminalMuted.Render(ansi.Wrap(hint, prompt.width, "")))
	}

	return tea.NewView(view.String())
}

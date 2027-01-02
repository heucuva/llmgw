package cmd

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"strings"

	tea "charm.land/bubbletea/v2"
	"charm.land/lipgloss/v2"
	"github.com/charmbracelet/x/ansi"
	"golang.org/x/term"
)

type markdownReader struct {
	source                string
	lines                 []string
	width, height, offset int
}

func newMarkdownReader(source string, width, height int) *markdownReader {
	reader := &markdownReader{source: source}
	reader.resize(width, height)
	return reader
}

func (reader *markdownReader) resize(width, height int) {
	width = max(1, width-1)
	if reader.width != width {
		reader.width = width
		reader.lines = strings.Split(renderMarkdown(reader.source, width), "\n")
	}

	reader.height = max(1, height-2)
	reader.offset = min(reader.offset, reader.last())
}

func (reader *markdownReader) last() int {
	return max(0, len(reader.lines)-reader.height)
}

func (reader *markdownReader) Init() tea.Cmd { return nil }

func (reader *markdownReader) Update(msg tea.Msg) (tea.Model, tea.Cmd) {
	switch event := msg.(type) {
	case tea.WindowSizeMsg:
		reader.resize(event.Width, event.Height)

	case tea.KeyPressMsg:
		switch event.String() {
		case "esc", "q", "ctrl+c", "ctrl+d":
			return reader, tea.Quit
		case "up", "k":
			reader.offset--
		case "down", "j":
			reader.offset++
		case "pgup", "b":
			reader.offset -= max(1, reader.height-1)
		case "pgdown", "space", " ":
			reader.offset += max(1, reader.height-1)
		case "home", "g":
			reader.offset = 0
		case "end", "G":
			reader.offset = reader.last()
		}

		reader.offset = min(reader.last(), max(0, reader.offset))
	}

	return reader, nil
}

func (reader *markdownReader) View() tea.View {
	end := min(reader.offset+reader.height, len(reader.lines))
	title := fmt.Sprintf("llmgw / Reply   %d-%d of %d", reader.offset+1, end, len(reader.lines))
	header := terminalAccent.Render(ansi.Truncate(title, reader.width, ""))
	footer := terminalMuted.Render(ansi.Truncate("q: chat   Up/Down   PgUp/PgDn   Home/End", reader.width, ""))
	content := strings.Join(reader.lines[reader.offset:end], "\n")
	padding := strings.Repeat("\n", max(1, reader.height-(end-reader.offset)+1))
	view := tea.NewView(header + "\n" + content + padding + footer)
	view.AltScreen = true
	return view
}

func (chat *conversation) markdownTerminal() bool {
	output, ok := chat.out.(*os.File)
	return chat.ui != nil && chat.ui.output != nil && ok && term.IsTerminal(int(output.Fd()))
}

func (chat *conversation) lastReply() string {
	if session := chat.session; session != nil {
		if n := len(session.Turns); n > 0 {
			return session.Turns[n-1].Assistant
		}

		return ""
	}

	if n := len(chat.history); n != 0 && chat.history[n-1].Role == "assistant" {
		return chat.history[n-1].Content
	}

	return ""
}

func (chat *conversation) readLast(ctx context.Context) error {
	if !chat.markdownTerminal() {
		return errors.New("/read requires an interactive terminal")
	}

	answer := chat.lastReply()
	if answer == "" {
		return errors.New("no reply to read yet")
	}

	return chat.showAnswer(ctx, answer, true)
}

func (chat *conversation) showAnswer(ctx context.Context, answer string, reopen bool) error {
	if !chat.markdownTerminal() {
		_, err := fmt.Fprintln(chat.out, cleanText(answer))
		return err
	}

	width, height, err := term.GetSize(int(chat.ui.output.Fd()))
	if err != nil {
		return err
	}

	reader := newMarkdownReader(answer, width, height)
	if !reopen {
		if _, err := lipgloss.Fprintln(chat.out, strings.Join(reader.lines, "\n")); err != nil {
			return err
		}

		if reader.last() == 0 {
			return nil
		}
	}

	program := tea.NewProgram(reader,
		tea.WithContext(ctx),
		tea.WithInput(chat.ui.input),
		tea.WithOutput(chat.ui.output))
	_, err = program.Run()
	return err
}

// Streaming can split a Markdown construct at any byte. Keep a rolling
// preview until the full reply can be laid out without changing scrollback.
type streamPreview struct {
	out   io.Writer
	width int
	tail  string
}

func (preview *streamPreview) Write(data []byte) (int, error) {
	line := preview.tail + strings.ReplaceAll(strings.ReplaceAll(string(data), "\n", " "), "\t", " ")
	preview.tail = ansi.TruncateLeft(line, max(0, ansi.StringWidth(line)-preview.width), "")
	_, err := fmt.Fprint(preview.out, "\r", ansi.EraseEntireLine, ansi.Truncate(preview.tail, preview.width, ""))
	return len(data), err
}

func (chat *conversation) streamAnswer(body io.Reader, limit int) (string, error) {
	var answer strings.Builder
	writer := chat.out
	render := chat.markdownTerminal()
	if render {
		width, _, err := term.GetSize(int(chat.ui.output.Fd()))
		if err != nil {
			return "", err
		}

		writer = &streamPreview{out: chat.out, width: max(1, width-1)}
	}

	err := readStream(body, io.MultiWriter(writer, &answer), limit)
	if render {
		_, clearErr := fmt.Fprint(chat.out, "\r", ansi.EraseEntireLine)
		if err != nil {
			fmt.Fprintln(chat.out, answer.String())
		} else if clearErr != nil {
			return "", clearErr
		}
	} else if err == nil {
		_, err = fmt.Fprintln(chat.out)
	}

	return answer.String(), err
}

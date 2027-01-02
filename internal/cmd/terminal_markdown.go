package cmd

import (
	"fmt"
	"net/url"
	"strconv"
	"strings"

	"charm.land/lipgloss/v2"
	"github.com/charmbracelet/x/ansi"
	"github.com/yuin/goldmark"
	"github.com/yuin/goldmark/ast"
	"github.com/yuin/goldmark/extension"
	gfm "github.com/yuin/goldmark/extension/ast"
	"github.com/yuin/goldmark/text"
	"github.com/yuin/goldmark/util"
)

var chatMarkdown = goldmark.New(goldmark.WithExtensions(extension.GFM))

type terminalMarkdown struct {
	source []byte
	links  []string
}

func renderMarkdown(value string, width int) string {
	width = max(1, width)
	md := terminalMarkdown{source: []byte(cleanText(strings.ReplaceAll(value, "\r\n", "\n")))}
	root := chatMarkdown.Parser().Parse(text.NewReader(md.source))
	content := md.blocks(root, width)
	if len(md.links) == 0 {
		return content
	}

	var references strings.Builder
	references.WriteString(terminalTitle.Render("References"))
	for i, link := range md.links {
		fmt.Fprintf(&references, "\n[%d] %s", i+1, link)
	}

	return content + "\n\n" + ansi.Hardwrap(references.String(), width, true)
}

func (md *terminalMarkdown) link(label, target string) string {
	target = string(util.ResolveEntityNames(util.ResolveNumericReferences(util.UnescapePunctuations([]byte(target)))))
	if cleanText(target) != target {
		return label
	}

	dest, err := url.Parse(target)
	if err != nil || !((dest.Scheme == "http" || dest.Scheme == "https") && dest.Host != "" || dest.Scheme == "mailto") {
		return label
	}

	md.links = append(md.links, target)
	return lipgloss.NewStyle().Underline(true).Render(label) + terminalAccent.Render(fmt.Sprintf("[%d]", len(md.links)))
}

func (md *terminalMarkdown) inline(parent ast.Node) string {
	var out strings.Builder
	for child := parent.FirstChild(); child != nil; child = child.NextSibling() {
		switch node := child.(type) {
		case *ast.Text:
			value := node.Value(md.source)
			if !node.IsRaw() {
				value = util.ResolveEntityNames(util.ResolveNumericReferences(util.UnescapePunctuations(value)))
			}

			// Entity expansion can introduce terminal control characters.
			out.WriteString(cleanText(string(value)))
			if node.HardLineBreak() {
				out.WriteByte('\n')
			} else if node.SoftLineBreak() {
				out.WriteByte(' ')
			}

		case *ast.String:
			out.WriteString(cleanText(string(node.Value)))

		case *ast.Emphasis:
			out.WriteString(lipgloss.NewStyle().Bold(node.Level == 2).Italic(node.Level == 1).Render(md.inline(node)))

		case *gfm.Strikethrough:
			out.WriteString(lipgloss.NewStyle().Strikethrough(true).Render(md.inline(node)))

		case *ast.CodeSpan:
			out.WriteString(terminalAccent.Render(string(node.Text(md.source))))

		case *ast.Link:
			out.WriteString(md.link(md.inline(node), string(node.Destination)))

		case *ast.Image:
			out.WriteString(md.link("[Image: "+md.inline(node)+"]", string(node.Destination)))

		case *ast.AutoLink:
			target := string(node.URL(md.source))
			if node.AutoLinkType == ast.AutoLinkEmail && !strings.HasPrefix(target, "mailto:") {
				target = "mailto:" + target
			}

			out.WriteString(md.link(string(node.Label(md.source)), target))

		case *gfm.TaskCheckBox:
			if node.IsChecked {
				out.WriteString("[x] ")
			} else {
				out.WriteString("[ ] ")
			}

		case *ast.RawHTML:
			out.WriteString(string(node.Segments.Value(md.source)))

		default:
			out.WriteString(md.inline(child))
		}
	}

	return strings.ReplaceAll(out.String(), "\t", "    ")
}

func (md *terminalMarkdown) blocks(parent ast.Node, width int) string {
	var blocks []string
	for child := parent.FirstChild(); child != nil; child = child.NextSibling() {
		var value string
		switch node := child.(type) {
		case *ast.Heading:
			value = terminalTitle.Render(ansi.Wrap(md.inline(node), width, ""))
			if node.Level <= 2 {
				value += "\n" + terminalMuted.Render(strings.Repeat("─", min(width, ansi.StringWidth(value))))
			}

		case *ast.ThematicBreak:
			value = terminalMuted.Render(strings.Repeat("─", width))

		case *ast.FencedCodeBlock, *ast.CodeBlock:
			code := strings.TrimSuffix(string(child.Lines().Value(md.source)), "\n")
			code = strings.ReplaceAll(code, "\t", "    ")
			if fence, ok := child.(*ast.FencedCodeBlock); ok && len(fence.Language(md.source)) > 0 {
				value = terminalAccent.Render(ansi.Wrap(string(fence.Language(md.source)), width, "")) + "\n"
			}

			value += indentMarkdown(ansi.Hardwrap(code, max(1, width-2), true), "  ", "  ")

		case *ast.Blockquote:
			value = indentMarkdown(md.blocks(node, max(1, width-2)), "│ ", "│ ")

		case *ast.List:
			var items []string
			number := node.Start
			for item := node.FirstChild(); item != nil; item = item.NextSibling() {
				marker := "• "
				if node.IsOrdered() {
					marker = strconv.Itoa(number) + ". "
					number++
				}

				size := ansi.StringWidth(marker)
				items = append(items, indentMarkdown(md.blocks(item, max(1, width-size)), marker, strings.Repeat(" ", size)))
			}

			value = strings.Join(items, "\n")

		case *gfm.Table:
			value = md.table(node, width)

		case *ast.HTMLBlock:
			value = ansi.Wrap(strings.TrimSuffix(string(node.Text(md.source)), "\n"), width, "")

		default:
			value = ansi.Wrap(md.inline(child), width, "")
		}

		blocks = append(blocks, value)
	}

	return ansi.Hardwrap(strings.Join(blocks, "\n\n"), width, true)
}

func indentMarkdown(value, first, rest string) string {
	return first + strings.ReplaceAll(value, "\n", "\n"+rest)
}

func (md *terminalMarkdown) table(table *gfm.Table, width int) string {
	var rows [][]string
	widths := make([]int, len(table.Alignments))
	for row := table.FirstChild(); row != nil; row = row.NextSibling() {
		var cells []string
		for cell := row.FirstChild(); cell != nil; cell = cell.NextSibling() {
			value := strings.ReplaceAll(md.inline(cell), "\n", " ")
			widths[len(cells)] = max(widths[len(cells)], ansi.StringWidth(value))
			cells = append(cells, value)
		}

		rows = append(rows, cells)
	}

	total := 3 * (len(widths) - 1)
	for _, size := range widths {
		total += size
	}

	var lines []string
	if total > width {
		// Stacked records keep long cells readable on narrow terminals.
		for _, cells := range rows[1:] {
			for i, value := range cells {
				lines = append(lines, ansi.Wrap(terminalTitle.Render(rows[0][i]+": ")+value, width, ""))
			}

			lines = append(lines, "")
		}

		if len(lines) > 0 {
			return strings.TrimSuffix(strings.Join(lines, "\n"), "\n")
		}
	}

	for index, cells := range rows {
		for i, value := range cells {
			padding := widths[i] - ansi.StringWidth(value)
			left := 0
			switch table.Alignments[i] {
			case gfm.AlignRight:
				left = padding
			case gfm.AlignCenter:
				left = padding / 2
			}

			cells[i] = strings.Repeat(" ", left) + value + strings.Repeat(" ", padding-left)
		}

		line := strings.Join(cells, " │ ")
		if index == 0 {
			lines = append(lines, terminalTitle.Render(line), terminalMuted.Render(strings.Repeat("─", total)))
		} else {
			lines = append(lines, line)
		}
	}

	return strings.Join(lines, "\n")
}

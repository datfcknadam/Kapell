package main

import (
	"regexp"
	"strings"

	"github.com/charmbracelet/x/ansi"
)

var inlineMarkdown = regexp.MustCompile("\x60[^\x60]+\x60|\\*\\*[^*]+\\*\\*")

// Render the common Markdown constructs emitted by coding agents. Preserve
// code, URLs and unknown syntax as text, with no terminal escape injection.
func (m *conversation) markdown(text string) string {
	lines := strings.Split(safeText(text), "\n")
	t := m.theme
	inCode := false
	var out []string
	for i := 0; i < len(lines); i++ {
		line := lines[i]
		trimmed := strings.TrimSpace(line)
		if strings.HasPrefix(trimmed, "\x60\x60\x60") || strings.HasPrefix(trimmed, "~~~") {
			if inCode {
				out = append(out, t.muted.Render("  ──"))
			} else {
				label := strings.TrimSpace(trimmed[3:])
				if label == "" {
					label = "code"
				}
				out = append(out, t.muted.Render("  ── "+label))
			}
			inCode = !inCode
			continue
		}
		if inCode {
			out = append(out, t.text.Render("  "+strings.ReplaceAll(line, "\t", "    ")))
			continue
		}
		if cells, ok := tableCells(line); ok && i+1 < len(lines) && tableRule(lines[i+1], len(cells)) {
			table := [][]string{cells}
			i++
			for i+1 < len(lines) {
				row, ok := tableCells(lines[i+1])
				if !ok || len(row) != len(cells) {
					break
				}
				table = append(table, row)
				i++
			}
			out = append(out, m.markdownTable(table)...)
			continue
		}
		if strings.HasPrefix(trimmed, "#") {
			if head := strings.TrimLeft(trimmed, "#"); strings.HasPrefix(head, " ") {
				out = append(out, t.heading.Render(strings.TrimSpace(head)))
				continue
			}
		}
		if strings.HasPrefix(trimmed, "- ") || strings.HasPrefix(trimmed, "* ") {
			line = strings.Replace(line, trimmed[:2], "• ", 1)
		}
		out = append(out, inlineMarkdown.ReplaceAllStringFunc(line, func(s string) string {
			if s[0] == '\x60' {
				return t.accent.Render(s[1 : len(s)-1])
			}
			return t.text.Bold(true).Render(s[2 : len(s)-2])
		}))
	}
	return strings.Join(out, "\n")
}

func tableCells(line string) ([]string, bool) {
	line = strings.TrimSpace(line)
	if !strings.Contains(line, "|") {
		return nil, false
	}
	cells := strings.Split(strings.Trim(line, "|"), "|")
	if len(cells) < 2 {
		return nil, false
	}
	for i := range cells {
		cells[i] = strings.TrimSpace(cells[i])
	}
	return cells, true
}

func tableRule(line string, count int) bool {
	cells, ok := tableCells(line)
	if !ok || len(cells) != count {
		return false
	}
	for _, cell := range cells {
		cell = strings.Trim(cell, ":")
		if len(cell) < 3 || strings.Trim(cell, "-") != "" {
			return false
		}
	}
	return true
}

func (m *conversation) markdownTable(table [][]string) []string {
	widths := make([]int, len(table[0]))
	for _, row := range table {
		for i, cell := range row {
			widths[i] = max(widths[i], ansi.StringWidth(cell))
		}
	}
	total := 3 * (len(widths) - 1)
	for _, width := range widths {
		total += width
	}
	// A wide table retains full values in labeled, stacked rows.
	if total > m.historyTextWidth()-2 {
		var lines []string
		for _, row := range table[1:] {
			for i, cell := range row {
				lines = append(lines, m.theme.heading.Render(table[0][i])+"  "+cell)
			}
			lines = append(lines, "")
		}
		if len(lines) > 0 {
			return lines
		}
	}
	var lines []string
	for i, row := range table {
		var cells []string
		for j, cell := range row {
			cells = append(cells, cell+strings.Repeat(" ", widths[j]-ansi.StringWidth(cell)))
		}
		line := strings.Join(cells, " │ ")
		if i == 0 {
			line = m.theme.heading.Render(line)
		}
		lines = append(lines, line)
	}
	return lines
}

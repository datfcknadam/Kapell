package main

import (
	"image"
	"strings"

	"github.com/atotto/clipboard"
	tea "github.com/charmbracelet/bubbletea"
	"github.com/charmbracelet/x/ansi"
	"github.com/rivo/uniseg"
)

type screenSelection struct {
	rows       []string
	start, end image.Point
	dragging   bool
}

type clipboardResult struct{ err error }

func (s *screenSelection) limits() (image.Point, image.Point) {
	first, last := s.start, s.end
	if first.Y > last.Y || first.Y == last.Y && first.X > last.X {
		first, last = last, first
	}
	return first, last
}

// Mouse coordinates address terminal cells. Expand a selection boundary
// through a wide Unicode character to keep the whole grapheme.
func selectionColumn(line string, column int, end bool) int {
	g := uniseg.NewGraphemes(ansi.Strip(line))
	pos := 0
	for g.Next() {
		next := pos + g.Width()
		if column < next {
			if end && column > pos {
				return next
			}
			return pos
		}
		pos = next
	}
	return pos
}

func (s *screenSelection) columns(y int, first, last image.Point) (int, int) {
	line := s.rows[y]
	left, right := 0, ansi.StringWidth(line)
	if y == first.Y {
		left = selectionColumn(line, first.X, false)
	}
	if y == last.Y {
		right = selectionColumn(line, last.X+1, true)
	}
	return left, right
}

func (s *screenSelection) text() string {
	if s.start == s.end {
		return ""
	}
	first, last := s.limits()
	lines := make([]string, 0, last.Y-first.Y+1)
	for y := first.Y; y <= last.Y; y++ {
		left, right := s.columns(y, first, last)
		lines = append(lines, strings.TrimRight(ansi.Strip(ansi.Cut(s.rows[y], left, right)), " "))
	}
	return strings.Join(lines, "\n")
}

func (s *screenSelection) render() string {
	if s.start == s.end {
		return strings.Join(s.rows, "\n")
	}
	first, last := s.limits()
	lines := append([]string(nil), s.rows...)
	for y := first.Y; y <= last.Y; y++ {
		left, right := s.columns(y, first, last)
		if left >= right {
			continue
		}
		line := lines[y]
		lines[y] = ansi.Truncate(line, left, "") + "\x1b[7m" +
			ansi.Strip(ansi.Cut(line, left, right)) + "\x1b[0m" +
			ansi.TruncateLeft(line, right, "")
	}
	return strings.Join(lines, "\n")
}

func (m *conversation) selectScreen(msg tea.MouseMsg) (bool, tea.Cmd) {
	if tea.MouseEvent(msg).IsWheel() {
		m.selection = nil
		return false, nil
	}
	if msg.Button == tea.MouseButtonLeft && msg.Action == tea.MouseActionPress {
		rows := strings.Split(m.screen(), "\n")
		point := image.Pt(max(0, msg.X), max(0, min(len(rows)-1, msg.Y)))
		m.selection = &screenSelection{rows: rows, start: point, end: point, dragging: true}
		return true, nil
	}
	s := m.selection
	if s == nil || !s.dragging {
		return false, nil
	}
	if msg.Action == tea.MouseActionMotion || msg.Action == tea.MouseActionRelease {
		s.end = image.Pt(max(0, msg.X), max(0, min(len(s.rows)-1, msg.Y)))
		if msg.Action == tea.MouseActionRelease {
			s.dragging = false
			text := s.text()
			if strings.TrimSpace(text) == "" {
				m.selection = nil
				return true, nil
			}
			return true, func() tea.Msg { return clipboardResult{clipboard.WriteAll(text)} }
		}
	}
	return true, nil
}

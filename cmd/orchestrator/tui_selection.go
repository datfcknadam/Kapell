package main

import (
	"image"
	"strings"
	"time"

	"github.com/atotto/clipboard"
	tea "github.com/charmbracelet/bubbletea"
	"github.com/charmbracelet/x/ansi"
	"github.com/rivo/uniseg"
)

type screenSelection struct {
	rows              []string
	start, end, mouse image.Point
	dragging, history bool
	stripGuide, stale bool
	scrolling         bool
}

const historyTop = 3

type selectionScroll struct{ selection *screenSelection }

func nextSelectionScroll(s *screenSelection) tea.Cmd {
	return tea.Tick(75*time.Millisecond, func(time.Time) tea.Msg { return selectionScroll{s} })
}

type clipboardResult struct{ err error }

func pasteFromClipboard() tea.Msg {
	value, err := clipboard.ReadAll()
	if err != nil {
		return clipboardResult{err}
	}
	return tea.KeyMsg{Type: tea.KeyRunes, Paste: true, Runes: []rune(value)}
}

func (m *conversation) clearComposer() {
	m.editor.Reset()
	m.draftSelected = false
	m.pasted = false
	m.historySearch, m.historyIndex = false, -1
	m.choice, m.menuClosed = 0, true
	if m.updates == nil {
		m.notice = ""
	}
	m.contentDirty = true
}

// Whole-draft editing also covers text outside the visible textarea rows.
func (m *conversation) draftEditKey(msg tea.KeyMsg) (bool, tea.Cmd) {
	if m.paletteOpen || m.panel != "" {
		m.draftSelected = false
		return false, nil
	}
	key := msg.String()
	if !msg.Paste {
		switch key {
		case "ctrl+a":
			m.draftSelected = m.editor.Value() != ""
			return true, nil
		case "ctrl+u":
			m.clearComposer()
			return true, nil
		}
	}
	if !m.draftSelected {
		return false, nil
	}
	if !msg.Paste {
		switch key {
		case "ctrl+c":
			value := m.editor.Value()
			return true, func() tea.Msg { return clipboardResult{clipboard.WriteAll(value)} }
		case "backspace", "ctrl+h", "delete", "ctrl+d", "ctrl+w", "alt+backspace", "alt+delete", "alt+d":
			m.clearComposer()
			return true, nil
		case "esc":
			m.draftSelected = false
			return true, nil
		case "ctrl+l", "pgup", "pgdown", "ctrl+up", "ctrl+down", "ctrl+home", "ctrl+end":
			return false, nil
		case "left", "right":
			m.draftSelected = false
			edge := '<'
			if key == "right" {
				edge = '>'
			}
			var cmd tea.Cmd
			m.editor, cmd = m.editor.Update(tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune{edge}, Alt: true})
			return true, cmd
		}
	}
	if msg.Paste && 1+strings.Count(string(msg.Runes), "\n") > 10000 {
		m.notice = "Paste exceeds the editor limit of 10,000 lines. Existing draft preserved."
		m.contentDirty = true
		return true, nil
	}
	if msg.Paste || msg.Type == tea.KeyRunes && !msg.Alt || msg.Type == tea.KeySpace || key == "alt+enter" || key == "ctrl+j" {
		m.clearComposer()
	}
	m.draftSelected = false
	return false, nil
}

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
		if s.stripGuide {
			plain := ansi.Strip(s.rows[y])
			if plain == "│" || strings.HasPrefix(plain, "│ ") {
				left = min(right, max(left, 2))
			}
		}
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
		lines[y] = s.highlight(lines[y], y, first, last)
	}
	return strings.Join(lines, "\n")
}

func (s *screenSelection) highlight(line string, row int, first, last image.Point) string {
	left, right := s.columns(row, first, last)
	if left >= right {
		return line
	}
	return ansi.Truncate(line, left, "") + "\x1b[7m" +
		ansi.Strip(ansi.Cut(line, left, right)) + "\x1b[0m" + ansi.TruncateLeft(line, right, "")
}

func (m *conversation) historyPoint(s *screenSelection, point image.Point) image.Point {
	row := m.history.YOffset + max(0, min(m.history.Height-1, point.Y-historyTop))
	return image.Pt(max(0, point.X), min(len(s.rows)-1, row))
}

func (m *conversation) renderHistorySelection(screen string, s *screenSelection) string {
	if s.stale || s.start == s.end {
		return screen
	}
	rows := strings.Split(screen, "\n")
	first, last := s.limits()
	for i := 0; i < m.history.Height && historyTop+i < len(rows); i++ {
		row := m.history.YOffset + i
		if row >= first.Y && row <= last.Y {
			rows[historyTop+i] = s.highlight(rows[historyTop+i], row, first, last)
		}
	}
	return strings.Join(rows, "\n")
}

// Completed selections keep their copied text if live output later changes
// the same rows. Only the highlight becomes stale.
func (s *screenSelection) checkHistory(rows []string) {
	if !s.history || s.stale {
		return
	}
	first, last := s.limits()
	if last.Y >= len(rows) {
		s.stale = true
		return
	}
	for row := first.Y; row <= last.Y; row++ {
		if s.rows[row] != rows[row] {
			s.stale = true
			return
		}
	}
}

func (m *conversation) extendHistorySelection() {
	if s := m.selection; s != nil && s.history && s.dragging {
		s.end = m.historyPoint(s, s.mouse)
	}
}

func (m *conversation) draggingHistory() bool {
	return m.selection != nil && m.selection.history && m.selection.dragging
}

func historyScrollKey(key string) bool {
	switch key {
	case "pgup", "pgdown", "ctrl+up", "ctrl+down", "ctrl+home", "ctrl+end":
		return true
	}
	return false
}

func (m *conversation) scrollSelection(s *screenSelection) tea.Cmd {
	if s == nil || s != m.selection || !s.dragging || !s.history {
		return nil
	}
	s.scrolling = false
	offset := m.history.YOffset
	switch {
	case s.mouse.Y < historyTop:
		m.history.ScrollUp(1)
	case s.mouse.Y >= historyTop+m.history.Height:
		m.history.ScrollDown(1)
	default:
		return nil
	}
	m.extendHistorySelection()
	if m.history.YOffset == offset {
		return nil
	}
	m.conversationFollowing = false
	s.scrolling = true
	return nextSelectionScroll(s)
}

func copySelection(text string) tea.Cmd {
	if strings.TrimSpace(text) == "" {
		return nil
	}
	return func() tea.Msg { return clipboardResult{clipboard.WriteAll(text)} }
}

func (m *conversation) selectScreen(msg tea.MouseMsg) (bool, tea.Cmd) {
	if tea.MouseEvent(msg).IsWheel() {
		if m.selection != nil && m.selection.history {
			m.selection.mouse = image.Pt(msg.X, msg.Y)
		} else {
			m.selection = nil
		}
		return false, nil
	}
	if msg.Button == tea.MouseButtonLeft && msg.Action == tea.MouseActionPress {
		if m.focusedGroup != nil {
			m.leaveOperationGroups()
			m.layout()
		}
		if m.settings == nil && m.approval == nil && msg.Y >= historyTop && msg.Y < historyTop+m.history.Height && len(m.historyRows) > 0 {
			s := &screenSelection{rows: m.historyRows, dragging: true, history: true, stripGuide: m.panel == "", mouse: image.Pt(msg.X, msg.Y)}
			s.start = m.historyPoint(s, s.mouse)
			s.end = s.start
			m.selection = s
			if m.panel == "" {
				m.conversationFollowing = false
			}
			return true, nil
		}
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
		if s.history {
			s.mouse = image.Pt(msg.X, msg.Y)
			m.extendHistorySelection()
		} else {
			s.end = image.Pt(max(0, msg.X), max(0, min(len(s.rows)-1, msg.Y)))
		}
		if msg.Action == tea.MouseActionRelease {
			s.dragging = false
			text := s.text()
			if strings.TrimSpace(text) == "" {
				m.selection = nil
				return true, nil
			}
			return true, copySelection(text)
		}
		if s.history && !s.scrolling {
			return true, m.scrollSelection(s)
		}
	}
	return true, nil
}

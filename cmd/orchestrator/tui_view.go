package main

import (
	"crypto/sha256"
	"fmt"
	"path/filepath"
	"strings"
	"time"

	"github.com/charmbracelet/x/ansi"
	"kapell/internal/domain"
)

func draftKey(project string) [32]byte { return sha256.Sum256([]byte(project)) }

func profileLabel(cfg domain.Config) string {
	mode := string(cfg.Execution)
	if mode == "" {
		mode = "auto"
	}
	if cfg.Routing.Policy != "" {
		return cfg.Routing.Policy + " · " + mode
	}
	return mode
}

func (m *conversation) openPanel(name string) {
	m.leaveOperationGroups()
	m.selection = nil
	m.draftSelected = false
	if m.panel == "" {
		m.conversationOffset = m.history.YOffset
	}
	m.panel = name
	m.contentDirty = true
	m.history.YOffset = 0
}

func (m *conversation) closePanel() {
	if m.panel != "" {
		m.history.YOffset = m.conversationOffset
		m.panel = ""
		m.contentDirty = true
	}
	m.recoveryConfirm = -1
	m.settings = nil
}

func (m *conversation) paletteVisible() bool {
	if m.settings != nil || m.approval != nil {
		return false
	}
	value := m.editor.Value()
	return m.paletteOpen || (!m.pasted && !m.menuClosed && strings.HasPrefix(value, "/") && !strings.ContainsAny(value, " \t\n"))
}

func (m *conversation) paletteLines(width int) []string {
	if !m.paletteVisible() {
		return nil
	}
	matches := m.matches()
	if len(matches) == 0 {
		return []string{m.theme.warning.Render("  No matching commands"), m.theme.muted.Render("  Esc close")}
	}
	var lines []string
	start := max(0, min(m.choice, len(matches)-1)-3)
	for i, idx := range matches[start:min(start+4, len(matches))] {
		entry := palette[idx]
		marker, style := "  ", m.theme.text
		if i+start == m.choice {
			marker, style = "❯ ", m.theme.heading
		}
		lines = append(lines, style.Render(ansi.Truncate(fmt.Sprintf("%s%-12s  %s", marker, entry.name, entry.explanation), width, "…")))
	}
	lines = append(lines, m.theme.muted.Render("  ↑↓ Navigate · Tab complete · Esc close"))
	return lines
}

func (m *conversation) layout() {
	width := max(4, m.width-2)
	resized := false
	if before := m.editor.Width(); before != width {
		m.editor.SetWidth(width)
		resized = m.editor.Width() != before
	}
	editorLimit := min(8, max(1, m.height/4))
	rows := 0
	for _, line := range strings.Split(m.editor.Model.Value(), "\n") {
		rows += max(1, (ansi.StringWidth(line)+max(1, width-3)-1)/max(1, width-3))
		if rows >= editorLimit {
			break
		}
	}
	height := min(editorLimit, max(1, rows))
	if m.settings != nil {
		height = 0
	}
	if m.approval != nil {
		height = m.approval.layout(width, m.height)
	}
	if height > 0 && m.approval == nil && m.editor.Height() != height {
		m.editor.SetHeight(height)
		resized = true
	}
	if resized && m.editor.Value() != "" {
		_ = m.editor.View()
		m.editor, _ = m.editor.Update(nil)
	}
	// Header, activity, composer and footer use the same row count here and in View.
	offset := m.history.YOffset
	oldGroupRow := m.focusedGroupRow()
	m.history.Width = width
	m.history.Height = max(1, m.height-1-height-len(m.paletteLines(width))-len(m.chrome(width)))
	if m.contentDirty && !m.draggingHistory() {
		content := ansi.Wrap(strings.TrimRight(m.content(), "\n"), width, "")
		m.historyRows = strings.Split(content, "\n")
		m.history.SetContent(content)
		if m.selection != nil {
			m.selection.checkHistory(m.historyRows)
		}
		m.contentDirty = false
	}
	if m.panel == "" && m.focusedGroup != nil {
		if row := m.focusedGroupRow(); row >= 0 {
			if oldGroupRow >= 0 {
				offset += row - oldGroupRow
			}
			// Keep the preceding context visible when bringing a group into
			// view, so a group just below its stage header keeps that header.
			m.history.SetYOffset(max(row-m.history.Height+1, min(offset, max(0, row-1))))
			return
		}
		m.focusedGroup = nil
	}
	if m.panel == "" && m.conversationFollowing {
		m.history.GotoBottom()
	} else {
		m.history.SetYOffset(offset)
	}
}

// chrome returns all fixed-height rows besides the editor and command palette.
func (m *conversation) chrome(width int) []string {
	t := m.theme
	line := func(s string) string { return ansi.Truncate(strings.ReplaceAll(safeText(s), "\n", " "), width, "…") }
	pair := func(left, right string) string {
		right = ansi.Truncate(right, width, "…")
		left = ansi.Truncate(left, max(1, width-ansi.StringWidth(right)-2), "…")
		return left + strings.Repeat(" ", max(1, width-ansi.StringWidth(left)-ansi.StringWidth(right))) + right
	}
	project := filepath.Base(m.project)
	titleText := "Kapell"
	sourceRevision := ""
	for _, w := range m.workspaces {
		if w.path == m.project {
			titleText += " · " + w.label()
			sourceRevision = w.revision
			break
		}
	}
	title := pair(t.heading.Render(line(titleText)), t.muted.Render(version))
	connection := m.connection
	if q, ok := m.quotas["codex"]; ok && len(q.Windows) > 0 && time.Since(q.ObservedAt) <= quotaTTL {
		connection = "Codex connected"
	}
	profile := m.profile
	if m.task.ID != "" && m.panel != "/config" && m.task.Config.Execution != "" {
		profile = profileLabel(m.task.Config)
	}
	if m.task.Revision != "" {
		project += " · task " + shortRevision(m.task.Revision)
		if sourceRevision != "" && sourceRevision != m.task.Revision {
			project += " (pinned)"
		}
	}
	subtitle := pair(t.text.Render(line(project+" · "+profile)), t.muted.Render(line(connection)))
	divider := t.divider.Render(strings.Repeat("─", width))
	activity, detail := m.liveActivity()
	style := t.accent
	if m.updates == nil {
		style = t.muted
		switch m.task.State {
		case "completed":
			style = t.success
			if m.task.VerificationUnavailable() {
				style = t.warning
			}
		case "failed", "cancelled":
			style = t.failure
		case "waiting_for_user", "waiting_for_budget", "waiting_for_quota":
			style = t.warning
		}
	}
	if m.verifying {
		activity, detail = "Running local verification", "Partial result remains pending"
		if m.reviewing {
			activity, detail = "Recording task result", "Retained changes remain available"
		}
	}
	if m.notice != "" && m.updates != nil && !m.cancelling && m.notice != "Understanding request" {
		detail = m.notice + " · " + detail
	}
	footer := "Enter send · Ctrl+A select all · Ctrl+U clear · Alt+Enter newline · / commands"
	if m.historySearch {
		footer = "Prompt history · Ctrl+R older · Enter send · Esc close"
	}
	if m.updates != nil {
		footer = "Enter waits for current task · Ctrl+A all · Ctrl+U clear · Ctrl+C interrupt"
	}
	if len(m.operationGroups) > 0 && m.panel == "" && !m.paletteOpen && !m.historySearch {
		footer = "Enter send · Ctrl+G operations · Ctrl+A select all · / commands"
		if m.updates != nil {
			footer = "Enter waits for current task · Ctrl+G operations · Ctrl+C interrupt"
		}
	}
	if m.panel == "/recovery" {
		footer = "↑↓ Navigate · Enter select · Esc history · /limits edit task limits"
	}
	if m.panel == "/escalate" {
		footer = "↑↓ Navigate · Enter select · Esc history · /limits edit task limits"
	}
	if m.panel != "" && m.panel != "/recovery" && m.panel != "/escalate" {
		footer = "Esc conversation · Wheel / PgUp / PgDn scroll · Ctrl+P commands"
	}
	if m.panel == "/workspace" {
		footer = "↑↓ Select worktree · Enter open · Esc return"
	}
	if m.settings != nil {
		footer = "↑↓ Select · Enter edit · Ctrl+S save · Esc discard"
		if m.settings.editing {
			footer = "Enter apply value · Esc cancel edit"
			if len(m.settings.fields[m.settings.selected].choices()) > 0 {
				footer = "↑↓ Select value · Enter apply · Esc cancel"
			}
		}
		if m.settings.yamlEditor != nil {
			footer = "Edit YAML · Ctrl+S validate and save · Esc discard YAML edits"
		}
	}
	if !m.history.AtBottom() && m.panel == "" {
		footer = fmt.Sprintf("History %d%% · Wheel / PgDn newer · Ctrl+End latest", int(m.history.ScrollPercent()*100))
		if len(m.operationGroups) > 0 && !m.paletteOpen {
			footer = fmt.Sprintf("History %d%% · Ctrl+G operations · Ctrl+End latest", int(m.history.ScrollPercent()*100))
		}
	}
	if m.focusedGroup != nil && m.panel == "" {
		footer = "Operations · ↑↓ select · Enter expand/collapse · Esc input"
	}
	if m.draftSelected && m.panel == "" && !m.paletteOpen {
		footer = "Draft selected · Backspace/Delete clear · Ctrl+C copy · Esc deselect"
	}
	if m.approval != nil {
		activity, detail = "Waiting for your permission", m.approval.request.Kind+" · "+m.approval.request.Provider
		style = t.warning
		footer = "↑↓ Choose · Enter confirm · Esc deny · PgUp/PgDn details"
	}
	resources := m.resourceBar(width)
	resourceStyle := t.text
	if strings.Contains(resources, " WARN") || strings.Contains(resources, " LOW") {
		resourceStyle = t.warning
	}
	return []string{title, subtitle, divider, divider, style.Bold(true).Render(line(activity)), t.muted.Render(line(detail)), divider,
		t.muted.Render(line(footer)), divider, resourceStyle.Render(line(resources)), t.muted.Render(line(m.budgetBar() + " · " + m.tokenBar()))}
}

func (m *conversation) View() string {
	if m.selection != nil && m.selection.dragging && !m.selection.history {
		return m.selection.render()
	}
	screen := m.screen()
	if s := m.selection; s != nil {
		if s.history {
			return m.renderHistorySelection(screen, s)
		}
		if screen == strings.Join(s.rows, "\n") {
			return s.render()
		}
	}
	return screen
}

func (m *conversation) screen() string {
	width := max(4, m.width-2)
	fixed := m.chrome(width)
	rows := append([]string{}, fixed[:historyTop]...)
	rows = append(rows, m.history.View())
	rows = append(rows, fixed[3:7]...)
	if m.approval != nil {
		rows = append(rows, m.approvalView(width))
	} else if m.settings == nil {
		editor := m.editor
		if m.focusedGroup != nil {
			editor.Blur()
		}
		view := editor.View()
		if m.draftSelected {
			selected := strings.Split(ansi.Strip(view), "\n")
			for i, line := range selected {
				selected[i] = "\x1b[7m" + line + "\x1b[0m"
			}
			view = strings.Join(selected, "\n")
		}
		rows = append(rows, view)
	}
	rows = append(rows, m.paletteLines(width)...)
	rows = append(rows, fixed[7:]...)
	return strings.Join(rows, "\n")
}

func (m *conversation) content() string {
	t := m.task
	var b strings.Builder
	if m.sessions != nil {
		fmt.Fprintln(&b, "Saved conversations · ↑/↓ select · Enter open · Esc close")
		if len(m.sessions) == 0 {
			return b.String() + "\nNo saved conversations in this project."
		}
		start := max(0, m.cursor-m.history.Height+3)
		for i, s := range m.sessions[start:] {
			marker := "  "
			if start+i == m.cursor {
				marker = "› "
			}
			fmt.Fprintf(&b, "%s%s · %s\n", marker, ansi.Truncate(strings.ReplaceAll(safeText(s.Handoff.Objective), "\n", " "), 60, "…"), taskActivity(s))
		}
		return b.String()
	}
	switch m.panel {
	case "/help":
		fmt.Fprintln(&b, "Enter send (continues the current conversation) · Ctrl+J / Alt+Enter newline\nLarge pastes appear as [N chars] · Backspace/Delete removes an entire paste\nCtrl+A select entire draft · Backspace/Delete clear selection · Ctrl+U clear draft\nCtrl+C copy selected draft, otherwise stop or exit · Ctrl+R search prompts\nCtrl+G operation groups · ↑/↓ select · Enter expand/collapse · Esc input\nDrag to select and copy text · Wheel / PageUp/PageDown scroll\nCtrl+Up/Down line · Ctrl+Home/End first/latest\nCtrl+L redraw · Esc close\n/ or Ctrl+P commands · ↑/↓ select · Tab complete · Enter confirm")
		for _, c := range palette {
			fmt.Fprintf(&b, "%s  %s\n", c.name, c.explanation)
		}
	case "/diff", "/verification":
		return safeText(m.details)
	case "/recovery":
		return m.recoveryContent()
	case "/escalate":
		return m.nativeHandoffContent()
	case "/config", "/limits":
		return m.settingsContent()
	case "/workspace":
		return m.workspaceContent()
	case "/checks":
		for i, step := range t.Config.Workflow {
			if result, ok := t.Results[i]; ok && !result.Skipped && step.Role == "tester" {
				fmt.Fprintln(&b, safeText(result.Text))
			}
		}
		if b.Len() == 0 {
			return "Checks not run"
		}
	case "/route":
		fmt.Fprintln(&b, safeText(routeSummary(t)))
		if len(t.Turns) > 0 {
			turn := t.Turns[len(t.Turns)-1]
			fmt.Fprintln(&b, safeText(turn.Reason))
			if turn.Classification != nil {
				fmt.Fprintf(&b, "Classification · %s · %s · %s\n", turn.Classification.Source, turn.Classification.Profile.Intent, turn.Classification.Reason)
				if turn.Classification.Profile.Action != "" {
					fmt.Fprintf(&b, "Action · %s", turn.Classification.Profile.Action)
					if target := turn.Classification.Profile.TargetTurn; target > 0 {
						fmt.Fprintf(&b, " · turn %d", target)
					}
					if resolved := turn.Classification.ResolvedAction; resolved != "" && resolved != turn.Classification.Profile.Action {
						fmt.Fprintf(&b, " → %s", resolved)
					}
					fmt.Fprintln(&b)
				}
			}
			if turn.Eligibility != nil && !turn.Eligibility.Eligible {
				fmt.Fprintln(&b, "Native eligibility · "+safeText(strings.Join(turn.Eligibility.Reasons, "; ")))
			}
		}
		for _, a := range t.Attempts {
			fmt.Fprintf(&b, "%s · %s · %s · effort %s · %s\n", a.Provider, a.Transport, a.Model, a.Effort, a.Status)
		}
		for _, e := range t.Escalations {
			fmt.Fprintln(&b, "Route escalated · "+safeText(e.Reason))
		}
	case "/usage":
		return safeText(m.usage())
	case "/request":
		for i := len(t.Turns) - 1; i >= 0; i-- {
			fmt.Fprintf(&b, "%s\n\n", safeText(t.Turns[i].Objective))
		}
		if b.Len() == 0 {
			return safeText(t.Handoff.Objective)
		}
	case "/activity":
		fmt.Fprintln(&b, m.theme.heading.Render("Recorded operations"))
		for _, e := range t.Events {
			fmt.Fprintf(&b, "%s  %s\n", e.At.Format("15:04:05"), safeText(e.Message))
			if e.Text != "" {
				fmt.Fprintln(&b, safeText(e.Text))
			}
		}
	default:
		return m.conversationContent()
	}
	return b.String()
}

func (m *conversation) currentAttempt() *domain.Attempt {
	for i := len(m.task.Attempts) - 1; i >= 0; i-- {
		a := &m.task.Attempts[i]
		if a.Status == "running" {
			return a
		}
	}
	if len(m.task.Attempts) > 0 {
		return &m.task.Attempts[len(m.task.Attempts)-1]
	}
	return nil
}

func (m *conversation) liveActivity() (string, string) {
	if m.updates == nil {
		if m.hasInterruptedWrite() {
			detail := "Enter to continue · /resume for recovery"
			if m.notice != "" {
				detail = m.notice + " · Enter to continue"
			}
			return "! Execution interrupted", detail
		}
		if m.notice != "" && m.notice != "workflow completed" {
			if m.task.ID == "" {
				return "Ready", m.notice
			}
			return taskActivity(m.task), m.notice
		}
		return taskActivity(m.task), ""
	}
	now := maxTime(m.now, m.started)
	at := m.started
	state, operation := "● Working", "Waiting for runtime"
	if a := m.currentAttempt(); a != nil && a.Status == "running" {
		if a.Step >= 0 && a.Step < len(m.task.Config.Workflow) {
			state += " · " + roleLabel(m.task.Config.Workflow[a.Step].Role)
		}
		state += " · " + a.Provider
		model, effort := attemptModel(*a)
		if model != "" && m.width >= 100 {
			state += " · " + strings.TrimSpace(model+" "+effort)
		}
		at = maxTime(at, maxTime(a.Started, a.LastProviderEvent))
		operation = "Waiting for provider response"
		if a.Activity != nil && a.Activity.Operation != "" && (a.ToolActive || a.Activity.Kind == "item.started") {
			operation = a.Activity.Operation
			if len(a.Activity.Files) > 0 {
				operation += " · " + a.Activity.Files[len(a.Activity.Files)-1]
			}
		} else if a.ToolActive {
			operation = "Waiting for tool"
		} else if m.stream != "" {
			operation = "Responding"
		}
	} else if m.task.ID != "" && len(m.task.Events) > 0 {
		at = maxTime(at, m.task.Events[len(m.task.Events)-1].At)
		operation = safeText(m.task.Events[len(m.task.Events)-1].Message)
	} else {
		operation = "Preparing request"
	}
	age := max(0, now.Sub(maxTime(at, m.lastText)))
	if age >= m.quietAfter {
		if a := m.currentAttempt(); a != nil && a.Status == "running" && a.ToolActive {
			operation = "No recent activity · " + operation
		} else {
			operation = "No recent activity · Waiting for provider response"
		}
	}
	if m.cancelling {
		operation = "Cancellation requested"
	}
	tools, reads, commands := 0, 0, 0
	files := map[string]bool{}
	for _, a := range m.task.Attempts {
		tools += a.ToolCalls
		for _, path := range a.RuntimeFiles {
			files[path] = true
		}
	}
	for _, event := range m.task.Events {
		if strings.Contains(event.Message, "item.completed · Reading ") {
			reads++
		}
		if strings.Contains(event.Message, "item.completed · Shell command") {
			commands++
		}
	}
	metrics := fmt.Sprintf("Elapsed %s · Last event %s ago", now.Sub(m.started).Truncate(time.Second), age.Truncate(time.Second))
	if tools > 0 {
		metrics += fmt.Sprintf(" · Tools %d", tools)
	}
	if len(files) > 0 {
		metrics += fmt.Sprintf(" · Files reported %d", len(files))
	}
	if reads > 0 {
		metrics += fmt.Sprintf(" · Reads %d", reads)
	}
	if commands > 0 {
		metrics += fmt.Sprintf(" · Shell commands %d", commands)
	}
	return state + " · " + operation, metrics
}

func maxTime(a, b time.Time) time.Time {
	if b.After(a) {
		return b
	}
	return a
}

func routeSummary(t domain.Task) string {
	if len(t.Turns) == 0 {
		return "Route pending"
	}
	turn := t.Turns[len(t.Turns)-1]
	route := fmt.Sprintf("%s · Complexity %d · %s", turn.Kind, t.Complexity, turn.Mode)
	if turn.Mode == domain.ExecutionNative && t.Native != nil && t.Native.Escalated {
		route += " → Codex"
	}
	if len(t.Attempts) > 0 {
		route += " · " + t.Attempts[len(t.Attempts)-1].Provider
	}
	return route
}

func usageValue(n *int64) string {
	if n == nil {
		return "unknown"
	}
	return fmt.Sprint(*n)
}

func taskActivity(t domain.Task) string {
	switch t.State {
	case "":
		return "Ready"
	case "pending":
		return "Understanding request"
	case "waiting_for_user":
		return "Ready · previous turn incomplete"
	case "waiting_for_budget":
		return "Ready · request budget reached"
	case "waiting_for_quota":
		return "Ready · provider limit reached"
	case "completed":
		return "Completed"
	case "cancelled":
		return "Ready · Cancelled"
	case "failed":
		return "Ready · previous request failed"
	case "classifying":
		return "Understanding request"
	case "planning":
		return "Planning response"
	case "implementing", "fixing":
		return "Write stage"
	case "reviewing":
		return "Reviewing changes"
	case "testing":
		return "Running tests"
	}
	if len(t.Attempts) > 0 {
		i := t.Attempts[len(t.Attempts)-1].Step
		if i >= 0 && i < len(t.Config.Workflow) {
			switch t.Config.Workflow[i].Role {
			case "planner":
				return "Planning changes"
			case "implementer":
				return "Write stage"
			case "reviewer":
				return "Reviewing changes"
			case "tester":
				return "Running tests"
			}
		}
	}
	return "Working on request"
}

func friendly(message string) string {
	switch s := strings.ToLower(message); {
	case strings.Contains(s, "auth login") || strings.Contains(s, "not authenticated"):
		return "ChatGPT is not connected. For saved work, sign in with kapell auth login chatgpt, then send a message or use /resume."
	case strings.Contains(s, "quota") || strings.Contains(s, "rate limit"):
		return "The provider limit was reached. " + safeText(message)
	case strings.Contains(s, "deadline") || strings.Contains(s, "timeout"):
		return "The operation timed out. " + safeText(message)
	case strings.Contains(s, "network") || strings.Contains(s, "dial tcp"):
		return "Connection failed. " + safeText(message)
	case strings.Contains(s, "not a git repository"):
		return "The repository operation failed. Check the project directory and try again."
	default:
		return safeText(message)
	}
}

package main

import (
	"fmt"
	"strings"

	tea "github.com/charmbracelet/bubbletea"
	"kapell/internal/workflow"
)

func (m *conversation) nativeHandoffPending() bool {
	n := m.task.Native
	return m.task.State == "waiting_for_user" && n != nil && !n.Escalated && n.Escalation != ""
}

func (m *conversation) openNativeHandoff() {
	if m.updates != nil || m.verifying || !m.nativeHandoffPending() {
		m.notice = "No native handoff awaits authorization."
		return
	}
	m.recoveryChoice = 0
	m.openPanel("/escalate")
}

var nativeHandoffActions = []string{
	"Inspect retained changes",
	"Authorize Codex handoff",
	"Keep task paused",
	"Cancel task",
}

func (m *conversation) nativeHandoffContent() string {
	var out strings.Builder
	fmt.Fprintln(&out, m.theme.warning.Bold(true).Render("Native → Codex · authorization required"))
	if n := m.task.Native; n != nil {
		fmt.Fprintln(&out, safeText(n.Escalation))
		fmt.Fprintf(&out, "Task worktree: %s\n", safeText(m.task.Worktree))
		if len(n.Modified) > 0 {
			fmt.Fprintln(&out, "Modified: "+safeText(strings.Join(n.Modified, ", ")))
		}
	}
	used, _ := workflow.CurrentResourceCounts(&m.task)
	fmt.Fprintf(&out, "Provider turns used: %d / %d\n", used, m.task.Config.Resources.MaxTurns)
	fmt.Fprintln(&out, "Handoff uses the same worktree, task ID, remaining budget and previous diagnostics.")
	fmt.Fprintln(&out)
	for i, action := range nativeHandoffActions {
		marker, style := "  ", m.theme.text
		if i == m.recoveryChoice {
			marker, style = "❯ ", m.theme.heading
		}
		fmt.Fprintln(&out, style.Render(marker+action))
	}
	return out.String()
}

func (m *conversation) nativeHandoffKey(key string) tea.Cmd {
	m.contentDirty = true
	switch key {
	case "up":
		m.recoveryChoice = max(0, m.recoveryChoice-1)
	case "down":
		m.recoveryChoice = min(len(nativeHandoffActions)-1, m.recoveryChoice+1)
	case "enter":
		switch m.recoveryChoice {
		case 0:
			return m.command("/diff")
		case 1:
			return m.startWithOptions("", true, workflow.Options{NativeEscalate: true}, false)
		case 2:
			m.closePanel()
		case 3:
			return m.startWithOptions("", true, workflow.Options{}, true)
		}
	}
	return nil
}

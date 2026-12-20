package main

import (
	"fmt"
	"strings"
	"time"

	tea "github.com/charmbracelet/bubbletea"
	"kapell/internal/workflow"
)

var recoveryActions = []struct{ label, consequence string }{
	{"Inspect changes", "View the retained worktree and return with /resume."},
	{"Run verification", "Run configured local checks on the retained worktree. Acceptance remains pending."},
	{"Accept partial result", "Skip the interrupted write and continue the saved workflow through validation."},
	{"Retry interrupted stage", "Run the write stage again on the current worktree. Existing partial edits may be modified."},
	{"Cancel task", "Mark the task cancelled and retain the worktree for inspection."},
}

type recoveryVerification struct{ text string }

func (m *conversation) hasInterruptedWrite() bool {
	if m.task.Terminal() {
		return false
	}
	start := 0
	if n := len(m.task.Turns); n > 0 {
		start = m.task.Turns[n-1].Start
	}
	for _, a := range m.task.Attempts {
		if _, recorded := m.task.Results[a.Step]; m.task.Automatic && recorded {
			continue
		}
		if a.Step >= start && a.Status == "interrupted_write" {
			return true
		}
	}
	return false
}

func (m *conversation) showRecovery() {
	if m.updates == nil && m.hasInterruptedWrite() {
		m.recoveryChoice, m.recoveryConfirm = 0, -1
		m.openPanel("/recovery")
	} else if m.nativeHandoffPending() {
		m.openNativeHandoff()
	}
}

func (m *conversation) recoveryContent() string {
	t := m.theme
	var b strings.Builder
	fmt.Fprintln(&b, t.warning.Bold(true).Render("! Execution interrupted"))
	fmt.Fprintln(&b, "A write stage stopped before completion. Review the retained workspace.")
	for i := len(m.task.Attempts) - 1; i >= 0; i-- {
		a := m.task.Attempts[i]
		if a.Status == "interrupted_write" && a.Failure != "" {
			fmt.Fprintln(&b, t.warning.Render(safeText(a.Failure)+" · "+(time.Duration(a.DurationMS)*time.Millisecond).Truncate(time.Second).String()))
			break
		}
	}
	if m.notice != "" && !strings.Contains(m.notice, "--accept-interrupted") {
		fmt.Fprintln(&b, m.theme.warning.Render(safeText(m.notice)))
	}
	if m.recoveryConfirm >= 0 {
		action := recoveryActions[m.recoveryConfirm]
		fmt.Fprintln(&b)
		fmt.Fprintln(&b, t.heading.Render(action.label))
		fmt.Fprintln(&b, action.consequence)
		fmt.Fprintln(&b, "Enter confirm · Esc return to conversation")
		return b.String()
	}
	for i, action := range recoveryActions {
		marker, style := "  ", t.text
		if i == m.recoveryChoice {
			marker, style = "❯ ", t.heading
		}
		fmt.Fprintln(&b, style.Render(marker+action.label))
	}
	fmt.Fprintln(&b, t.muted.Render(recoveryActions[m.recoveryChoice].consequence))
	return b.String()
}

func (m *conversation) recoveryKey(key string) tea.Cmd {
	if m.verifying || m.updates != nil {
		return nil
	}
	m.contentDirty = true
	if m.recoveryConfirm >= 0 {
		if key != "enter" {
			return nil
		}
		selected := m.recoveryConfirm
		m.recoveryConfirm = -1
		switch selected {
		case 2:
			return m.startWithOptions("", true, workflow.Options{AcceptInterrupted: true}, false)
		case 3:
			return m.startWithOptions("", true, workflow.Options{RetryInterrupted: true}, false)
		case 4:
			return m.startWithOptions("", true, workflow.Options{}, true)
		}
	}
	switch key {
	case "up":
		m.recoveryChoice = max(0, m.recoveryChoice-1)
	case "down":
		m.recoveryChoice = min(len(recoveryActions)-1, m.recoveryChoice+1)
	case "enter":
		switch m.recoveryChoice {
		case 0:
			return m.command("/diff")
		case 1:
			m.verifying = true
			e, ctx, id := m.engine, m.ctx, m.task.ID
			done := make(chan recoveryVerification, 1)
			m.work.Go(func() {
				r, err := e.VerifyPartial(ctx, id)
				if err != nil {
					done <- recoveryVerification{"Verification unavailable\n" + friendly(err.Error())}
					return
				}
				status := "✓ Local verification passed"
				if !r.Passed {
					status = "! Local verification unsuccessful"
				}
				done <- recoveryVerification{status + "\n\n" + safeText(r.Text) + "\nPartial result remains pending. /resume opens recovery."}
			})
			return func() tea.Msg { return <-done }
		default:
			m.recoveryConfirm = m.recoveryChoice
		}
	}
	return nil
}

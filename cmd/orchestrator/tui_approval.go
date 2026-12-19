package main

import (
	"context"
	"fmt"
	"strings"

	"github.com/charmbracelet/bubbles/viewport"
	tea "github.com/charmbracelet/bubbletea"
	"github.com/charmbracelet/x/ansi"
	"kapell/internal/domain"
)

type approvalPrompt struct {
	ctx     context.Context
	request domain.ApprovalRequest
	reply   chan domain.ApprovalDecision
}

type approvalCard struct {
	*approvalPrompt
	preview viewport.Model
	choice  int
}

func newApprovalCard(prompt *approvalPrompt) *approvalCard {
	card := &approvalCard{approvalPrompt: prompt, preview: viewport.New(0, 0)}
	for i, choice := range prompt.request.Choices {
		if choice == domain.Decline {
			card.choice = i
			break
		}
	}
	return card
}

func (c *approvalCard) layout(width, height int) int {
	previewWidth := max(1, width-2)
	previewHeight := max(1, min(16, height-14)-len(c.request.Choices)-2)
	if c.preview.Width != previewWidth {
		c.preview.Width = previewWidth
		c.preview.SetContent(ansi.Wrap(safeText(c.request.Details), previewWidth, ""))
	}
	previewHeight = min(previewHeight, max(1, c.preview.TotalLineCount()))
	c.preview.Height = previewHeight
	c.preview.SetYOffset(c.preview.YOffset)
	return 2 + previewHeight + len(c.request.Choices)
}

func approvalChoiceLabel(kind string, decision domain.ApprovalDecision) string {
	switch decision {
	case domain.ApproveOnce:
		if kind == "Additional permissions" {
			return "Allow these permissions for this turn"
		}
		return "Allow once"
	case domain.ApproveSession:
		return "Allow matching commands for this session"
	case domain.Decline:
		return "Deny and let the agent continue"
	case domain.CancelApproval:
		return "Cancel this task"
	default:
		return string(decision)
	}
}

func (m *conversation) approvalView(width int) string {
	c := m.approval
	t := m.theme
	var lines []string
	heading := "╭─ Permission required · " + c.request.Kind + " · " + c.request.Provider
	lines = append(lines, t.warning.Bold(true).Render(ansi.Truncate(heading, width, "…")))
	for _, line := range strings.Split(c.preview.View(), "\n") {
		lines = append(lines, t.warning.Render("│ ")+line)
	}
	for i, choice := range c.request.Choices {
		marker, style := "  ", t.text
		if i == c.choice {
			marker, style = "❯ ", t.heading
		}
		label := fmt.Sprintf("%s%d. %s", marker, i+1, approvalChoiceLabel(c.request.Kind, choice))
		lines = append(lines, t.warning.Render("│ ")+style.Render(ansi.Truncate(label, max(1, width-2), "…")))
	}
	scroll := "╰─ Review details"
	if !c.preview.AtBottom() || c.preview.YOffset > 0 {
		scroll += fmt.Sprintf(" · %d%% · PgUp/PgDn", int(c.preview.ScrollPercent()*100))
	} else {
		scroll += " · ↑↓ choose"
	}
	lines = append(lines, t.warning.Render(ansi.Truncate(scroll, width, "…")))
	return strings.Join(lines, "\n")
}

func (m *conversation) closeApproval(decision domain.ApprovalDecision) {
	c := m.approval
	m.approval = nil
	m.contentDirty = true
	if c.ctx.Err() != nil {
		m.notice = "Permission request expired"
		if decision == domain.CancelApproval && m.cancel != nil {
			m.stopRun()
		}
		return
	}
	if !c.request.Allows(decision) {
		decision = domain.Decline
	}
	c.reply <- decision
	if decision == domain.CancelApproval && m.cancel != nil {
		m.stopRun()
	}
}

func (m *conversation) approvalKey(msg tea.KeyMsg) tea.Cmd {
	if msg.Paste {
		return nil
	}
	c := m.approval
	switch key := msg.String(); key {
	case "up":
		c.choice = max(0, c.choice-1)
	case "down":
		c.choice = min(len(c.request.Choices)-1, c.choice+1)
	case "pgup", "pgdown":
		c.preview, _ = c.preview.Update(msg)
	case "ctrl+up":
		c.preview.ScrollUp(1)
	case "ctrl+down":
		c.preview.ScrollDown(1)
	case "ctrl+home":
		c.preview.GotoTop()
	case "ctrl+end":
		c.preview.GotoBottom()
	case "enter":
		m.closeApproval(c.request.Choices[c.choice])
	case "esc":
		m.closeApproval(domain.Decline)
	case "ctrl+c":
		m.closeApproval(domain.CancelApproval)
	case "ctrl+l":
		return tea.ClearScreen
	default:
		if len(key) == 1 && key[0] >= '1' && key[0] <= '4' {
			pos := int(key[0] - '1')
			if pos < len(c.request.Choices) {
				c.choice = pos
			}
		}
	}
	return nil
}

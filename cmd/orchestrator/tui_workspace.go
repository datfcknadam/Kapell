package main

import (
	"context"
	"fmt"
	"strings"
	"time"

	tea "github.com/charmbracelet/bubbletea"
	"kapell/internal/domain"
	"kapell/internal/workspace"
)

type projectWorktree struct {
	path, branch, revision string
}

func shortRevision(revision string) string {
	return revision[:min(8, len(revision))]
}

func (w projectWorktree) label() string {
	if w.revision == workspace.DirectoryRevision {
		return "Local directory"
	}
	branch := w.branch
	if branch == "" {
		branch = "detached"
	}
	return branch + "@" + shortRevision(w.revision)
}

// Task worktrees are detached. Offer attached source branches and the current
// directory (including an explicitly selected detached checkout).
func parseProjectWorktrees(output, current string) []projectWorktree {
	var result []projectWorktree
	for _, block := range strings.Split(output, "\x00\x00") {
		var w projectWorktree
		unavailable := false
		for _, field := range strings.Split(block, "\x00") {
			key, value, _ := strings.Cut(field, " ")
			switch key {
			case "worktree":
				w.path = value
			case "HEAD":
				w.revision = value
			case "branch":
				w.branch = strings.TrimPrefix(value, "refs/heads/")
			case "bare", "prunable":
				unavailable = true
			}
		}
		if !unavailable && w.path != "" && w.revision != "" && (w.branch != "" || w.path == current) {
			result = append(result, w)
		}
	}
	return result
}

func (m *conversation) refreshWorkspaces() {
	ctx, cancel := context.WithTimeout(m.ctx, 3*time.Second)
	defer cancel()
	root, revision, err := workspace.LocateProject(ctx, m.project)
	if err == nil && revision == workspace.DirectoryRevision {
		m.workspaces = []projectWorktree{{path: root, revision: revision}}
		m.workspaceChoice = 0
		m.workspaceError = ""
		m.inspectSelectedWorkspace()
		return
	}
	out, err := workspace.Git(ctx, m.project, "worktree", "list", "--porcelain", "-z")
	m.workspaceError = ""
	if err != nil {
		m.workspaceError = friendly(err.Error())
		m.workspaces = nil
		m.workspaceStatus = ""
		return
	}
	m.workspaces = parseProjectWorktrees(out, m.project)
	m.workspaceChoice = 0
	for i, w := range m.workspaces {
		if w.path == m.project {
			m.workspaceChoice = i
			break
		}
	}
	m.inspectSelectedWorkspace()
}

func (m *conversation) inspectSelectedWorkspace() {
	if len(m.workspaces) == 0 {
		return
	}
	ctx, cancel := context.WithTimeout(m.ctx, 3*time.Second)
	defer cancel()
	w := m.workspaces[m.workspaceChoice]
	if w.revision == workspace.DirectoryRevision {
		m.workspaceStatus = "Project without Git. New tasks use an isolated copy of the current directory."
		return
	}
	out, err := workspace.Git(ctx, w.path, "--no-optional-locks", "status", "--porcelain", "--untracked-files=normal")
	switch {
	case err != nil:
		m.workspaceStatus = "Working directory status unavailable."
	case out != "":
		m.workspaceStatus = "Uncommitted changes present. New tasks use committed HEAD."
	default:
		m.workspaceStatus = "Working directory clean. New tasks use committed HEAD."
	}
}

func (m *conversation) workspaceContent() string {
	var b strings.Builder
	fmt.Fprintln(&b, m.theme.heading.Render("Source project"))
	fmt.Fprintln(&b, "Current: "+safeText(m.project))
	if len(m.workspaces) == 0 {
		fmt.Fprintln(&b, "No available source branches. "+safeText(m.workspaceError))
		return b.String()
	}
	w := m.workspaces[m.workspaceChoice]
	fmt.Fprintln(&b, "Selected: "+safeText(w.path))
	fmt.Fprintln(&b, safeText(w.branch+" · "+w.revision))
	fmt.Fprintln(&b, m.workspaceStatus)
	if m.task.Worktree != "" {
		fmt.Fprintln(&b, "Task base: "+safeText(m.task.Revision))
		fmt.Fprintln(&b, "Task worktree: "+safeText(m.task.Worktree))
		fmt.Fprintln(&b, "Use /new to start from the selected source.")
	}
	fmt.Fprintln(&b)
	start := max(0, m.workspaceChoice-2)
	for i, entry := range m.workspaces[start:min(start+5, len(m.workspaces))] {
		marker := "  "
		if i+start == m.workspaceChoice {
			marker = "❯ "
		}
		label := entry.label()
		if entry.path == m.project {
			label += " (current)"
		}
		fmt.Fprintln(&b, marker+safeText(label))
	}
	fmt.Fprintln(&b, "↑↓ Select · Enter open · Esc return")
	return b.String()
}

func (m *conversation) workspaceKey(key string) tea.Cmd {
	m.contentDirty = true
	if len(m.workspaces) == 0 {
		return nil
	}
	switch key {
	case "up":
		m.workspaceChoice = max(0, m.workspaceChoice-1)
		m.inspectSelectedWorkspace()
	case "down":
		m.workspaceChoice = min(len(m.workspaces)-1, m.workspaceChoice+1)
		m.inspectSelectedWorkspace()
	case "enter":
		if m.updates != nil || m.verifying || m.draftWriting {
			m.notice = "Wait for active work and draft saving before switching worktrees."
			return nil
		}
		w := m.workspaces[m.workspaceChoice]
		root, revision, err := workspace.LocateProject(m.ctx, w.path)
		if err != nil {
			m.notice = friendly(err.Error())
			return nil
		}
		if root != w.path || revision != w.revision {
			m.refreshWorkspaces()
			m.notice = "Source HEAD changed. Review the refreshed worktree list."
			return nil
		}
		if w.path == m.project {
			m.closePanel()
			m.showRecovery()
			return nil
		}
		if err := m.saveDraft(); err != nil {
			m.notice = friendly(err.Error())
			return nil
		}
		tasks, err := m.engine.Store.List()
		if err != nil {
			m.notice = friendly(err.Error())
			return nil
		}
		m.command("/clear")
		m.project = w.path
		m.task = domain.Task{}
		for _, task := range tasks {
			if taskProject(task) == m.project {
				m.task = task
				break
			}
		}
		m.sessionAttempt, m.sessionStep = len(m.task.Attempts), len(m.task.Config.Workflow)
		m.loadDraft()
		m.draftValue = m.draftText()
		m.draftRevision = m.draftPersisted
		m.refreshWorkspaces()
		m.showRecovery()
		return m.loadChangeSummary()
	}
	return nil
}

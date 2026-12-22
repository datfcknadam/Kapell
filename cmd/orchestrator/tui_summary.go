package main

import (
	"bytes"
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	tea "github.com/charmbracelet/bubbletea"
	"kapell/internal/domain"
	"kapell/internal/workflow"
	"kapell/internal/workspace"
)

type changeSummaryResult struct {
	taskID, text string
	turns        int
}

func (m *conversation) loadChangeSummary() tea.Cmd {
	task, ctx := m.task, m.ctx
	if task.DirectWorkspace || task.Worktree == "" || !task.Terminal() && !strings.HasPrefix(task.State, "waiting_for_") {
		return nil
	}
	return func() tea.Msg {
		ctx, cancel := context.WithTimeout(ctx, 4*time.Second)
		defer cancel()
		text, err := worktreeSummary(ctx, task)
		if err != nil {
			text = "Current worktree statistics unavailable"
		}
		return changeSummaryResult{task.ID, text, len(task.Turns)}
	}
}

// Read visible worktree changes without staging files. Binary or unreadable
// additions are excluded from line totals and explicitly marked.
func worktreeSummary(ctx context.Context, t domain.Task) (string, error) {
	snap, err := workspace.Changes(ctx, t.Worktree, t.Revision, false, t.DirectoryBaseline)
	if err != nil {
		return "", err
	}
	text := fmt.Sprintf("%d changed files", len(snap.Files))
	if len(snap.Files) == 0 {
		return text, nil
	}
	args := []string{"--literal-pathspecs", "diff", "--numstat", "--no-renames", "--no-ext-diff", "--no-textconv", "-z", t.Revision, "--"}
	stats, err := workspace.Git(ctx, t.Worktree, append(args, snap.Files...)...)
	if err != nil {
		return text + " · lines N/A", nil
	}
	seen := map[string]bool{}
	added, removed := 0, 0
	partial := false
	for _, row := range strings.Split(stats, "\x00") {
		if row == "" {
			continue
		}
		fields := strings.SplitN(row, "\t", 3)
		if len(fields) != 3 {
			partial = true
			continue
		}
		seen[fields[2]] = true
		a, e1 := strconv.Atoi(fields[0])
		d, e2 := strconv.Atoi(fields[1])
		if e1 != nil || e2 != nil {
			partial = true
			continue
		}
		added += a
		removed += d
	}
	for _, name := range snap.Files {
		if seen[name] {
			continue
		}
		path := filepath.Join(t.Worktree, name)
		info, err := os.Lstat(path)
		if err != nil || !info.Mode().IsRegular() || info.Size() > 8<<20 {
			partial = true
			continue
		}
		data, err := os.ReadFile(path)
		if err != nil || bytes.ContainsRune(data, 0) {
			partial = true
			continue
		}
		added += bytes.Count(data, []byte("\n"))
		if len(data) > 0 && data[len(data)-1] != '\n' {
			added++
		}
	}
	text += fmt.Sprintf(" · +%d / -%d lines", added, removed)
	if partial {
		text += " (partial)"
	}
	for i := len(t.Config.Workflow) - 1; i >= 0; i-- {
		r, ok := t.Results[i]
		if ok && t.Config.Workflow[i].Role == "tester" && !r.Skipped && r.Fingerprint != "" {
			if r.Fingerprint != snap.Fingerprint {
				text += " · changed since verification"
			}
			break
		}
	}
	return text, nil
}

func (m *conversation) completionSummary() string {
	t := m.task
	style, label := m.theme.success, "✓ Execution completed"
	switch t.State {
	case "completed":
		if t.VerificationUnavailable() {
			style, label = m.theme.warning, "! Completed with unavailable checks"
		}
	case "failed":
		style, label = m.theme.failure, "! Execution failed"
	case "cancelled":
		style, label = m.theme.warning, "! Cancelled"
	case "waiting_for_user", "waiting_for_budget", "waiting_for_quota":
		style, label = m.theme.warning, "! Request incomplete"
	}
	var b strings.Builder
	fmt.Fprint(&b, style.Render(label))
	if !t.ExecutionStarted.IsZero() {
		fmt.Fprint(&b, m.theme.muted.Render(" · "+workflow.CurrentExecutionElapsed(&t, time.Now()).Truncate(time.Second).String()))
	}
	fmt.Fprintln(&b)
	if t.Message != "" && t.Message != "workflow completed" {
		fmt.Fprintln(&b, safeText(friendly(t.Message)))
	}
	if t.Kind == domain.KindLargestFile {
		return strings.TrimRight(b.String(), "\n")
	}
	start := 0
	if len(t.Turns) > 0 {
		start = t.Turns[len(t.Turns)-1].Start
	}
	undone := len(t.Decisions) > 0 && t.Decisions[len(t.Decisions)-1].Turn == len(t.Turns) && t.Decisions[len(t.Decisions)-1].Outcome == "undone"
	verified, changed := false, false
	for _, a := range t.Attempts {
		if a.Step >= start && a.After != "" && a.Before != a.After && a.Step < len(t.Config.Workflow) && t.Config.Workflow[a.Step].Writes() {
			changed = true
		}
	}
	for i := len(t.Config.Workflow) - 1; !undone && i >= max(0, start); i-- {
		r, ok := t.Results[i]
		if !ok || r.Skipped {
			continue
		}
		step := t.Config.Workflow[i]
		if step.Writes() {
			break
		}
		if step.Role != "tester" {
			continue
		}
		verified = true
		if r.ProjectChecks == "not_applicable" {
			break
		}
		label, style := "✓ Checks passed", m.theme.success
		if !r.Passed {
			if r.CheckFailure == "unavailable" {
				label, style = "! Checks unavailable", m.theme.warning
			} else {
				label, style = "! Checks failed", m.theme.failure
			}
		}
		fmt.Fprintln(&b, style.Render(label)+m.theme.muted.Render(" · /checks"))
		break
	}
	if undone {
		fmt.Fprintln(&b, "Changes archived")
	} else if !verified && changed {
		fmt.Fprintln(&b, m.theme.warning.Render("Checks not run for the final changes"))
	}
	if t.DirectWorkspace && changed {
		fmt.Fprintln(&b, m.theme.muted.Render("Changes saved in project · /diff"))
	} else if !t.DirectWorkspace && t.Worktree != "" {
		if m.changeSummary != "" && changed {
			fmt.Fprintln(&b, m.theme.muted.Render(m.changeSummary))
		}
		fmt.Fprintln(&b, m.theme.muted.Render("Isolated workspace · /diff"))
	}
	if n := len(t.Decisions); n > 0 && t.Decisions[n-1].Turn == len(t.Turns) && !undone {
		fmt.Fprintln(&b, m.theme.muted.Render("Result "+safeText(t.Decisions[n-1].Outcome)))
	}
	if t.State != "completed" && (!t.Terminal() || workflow.CanResumeProjectChecks(&t)) {
		fmt.Fprintln(&b, m.theme.muted.Render("/resume to continue"))
	}
	return strings.TrimRight(b.String(), "\n")
}

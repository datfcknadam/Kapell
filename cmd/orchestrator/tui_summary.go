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
	"kapell/internal/workspace"
)

type changeSummaryResult struct {
	taskID, text string
	turns        int
}

func (m *conversation) loadChangeSummary() tea.Cmd {
	task, ctx := m.task, m.ctx
	if !task.Terminal() || task.Worktree == "" {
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
	snap, err := workspace.Changes(ctx, t.Worktree, t.Revision, false)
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
	case "failed":
		style, label = m.theme.failure, "! Execution failed"
	case "cancelled":
		style, label = m.theme.warning, "! Execution cancelled"
	}
	var b strings.Builder
	fmt.Fprintln(&b, style.Bold(true).Render(label))
	if t.Message != "" && t.Message != "workflow completed" {
		fmt.Fprintln(&b, safeText(friendly(t.Message)))
	}
	if t.Kind == domain.KindLargestFile {
		fmt.Fprintln(&b, m.theme.muted.Render("Local filesystem search · 0 provider turns"))
		return b.String()
	}
	fmt.Fprintln(&b, m.theme.heading.Render("Changes"))
	if m.changeSummary != "" {
		fmt.Fprintln(&b, "  "+m.changeSummary)
	} else {
		fmt.Fprintf(&b, "  %d changed files · lines N/A\n", len(t.Handoff.ChangedFiles))
	}
	fmt.Fprintln(&b, m.theme.heading.Render("Verification"))
	undone := len(t.Decisions) > 0 && t.Decisions[len(t.Decisions)-1].Turn == len(t.Turns) && t.Decisions[len(t.Decisions)-1].Outcome == "undone"
	// Use the latest recorded tester stage for this turn, even if a prior
	// validation passed. A later write invalidates an earlier tester result.
	start := 0
	if len(t.Turns) > 0 {
		start = t.Turns[len(t.Turns)-1].Start
	}
	verified := false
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
		label, style := "✓ Checks passed", m.theme.success
		if !r.Passed {
			label, style = "! Checks failed or unavailable", m.theme.failure
		}
		fmt.Fprintln(&b, "  "+style.Render(label)+" · /checks")
		// The aggregate tester result covers every configured command and
		// the workflow's git diff check. Failed results can contain partial
		// output, so only expose the exact commands as passed on full success.
		if r.Passed && len(t.Config.Checks) > 0 {
			fmt.Fprintln(&b, "  ✓ git diff --check")
			for _, args := range t.Config.Checks {
				fmt.Fprintln(&b, "  ✓ "+safeText(strings.Join(args, " ")))
			}
		}
		verified = true
		break
	}
	if undone {
		fmt.Fprintln(&b, "  Previous checks apply to the archived worktree")
	} else if !verified {
		fmt.Fprintln(&b, "  Checks not run for the final changes")
	}
	if t.Worktree != "" {
		for _, attempt := range t.Attempts {
			if attempt.Status == "accepted" {
				fmt.Fprintln(&b, "  Partial write accepted for validation")
				break
			}
		}
		fmt.Fprintln(&b, "  Changes retained in task worktree · /diff")
	}
	if n := len(t.Decisions); n > 0 && t.Decisions[n-1].Turn == len(t.Turns) {
		fmt.Fprintln(&b, "  Result "+safeText(t.Decisions[n-1].Outcome))
		if undone {
			fmt.Fprintln(&b, "  Archived worktree: "+safeText(t.Decisions[n-1].ArchivedWorktree))
		}
	} else if t.Worktree != "" && t.State == "completed" {
		fmt.Fprintln(&b, "  Review changes with /diff · /accept · /reject · /undo")
	}
	fmt.Fprintln(&b, m.theme.heading.Render("Resources"))
	if !t.ExecutionStarted.IsZero() {
		end := taskEndedAt(t)
		fmt.Fprintln(&b, "  Duration "+end.Sub(t.ExecutionStarted).Truncate(time.Second).String())
	}
	fmt.Fprintln(&b, "  "+m.tokenBar())
	fmt.Fprintln(&b, m.theme.muted.Render("/diff · /checks · /usage · /new"))
	return b.String()
}

func taskEndedAt(t domain.Task) time.Time {
	if !t.FinishedAt.IsZero() {
		return t.FinishedAt
	}
	end := t.ExecutionStarted
	for _, a := range t.Attempts {
		end = maxTime(end, a.Started.Add(time.Duration(a.DurationMS)*time.Millisecond))
	}
	for _, event := range t.Events {
		end = maxTime(end, event.At)
	}
	return end
}

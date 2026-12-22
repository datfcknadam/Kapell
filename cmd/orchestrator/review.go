package main

import (
	"context"
	"fmt"
	"strings"
	"time"

	tea "github.com/charmbracelet/bubbletea"
	"github.com/spf13/cobra"
	"kapell/internal/domain"
	"kapell/internal/workflow"
	"kapell/internal/workspace"
)

type reviewResultMessage struct {
	task    domain.Task
	outcome string
	err     error
}

func (m *conversation) reviewResult(command string) tea.Cmd {
	if m.updates != nil || m.verifying || m.task.ID == "" || !m.task.Terminal() {
		m.notice = "Open a terminal task to review its result."
		return nil
	}
	if m.task.DirectWorkspace {
		m.notice = "Changes are saved in the project directory. See /diff."
		return nil
	}
	outcome, fingerprint := "rejected", ""
	if command == "/accept" || command == "/undo" {
		outcome = "accepted"
		if m.task.Worktree != "" {
			if m.reviewTaskID != m.task.ID || m.reviewTurn != len(m.task.Turns) || m.reviewFingerprint == "" {
				m.notice = "Inspect the finished worktree with /diff before accepting or undoing."
				return nil
			}
			fingerprint = m.reviewFingerprint
		}
	}
	m.verifying, m.reviewing = true, true
	taskID, e, parent := m.task.ID, m.engine, m.ctx
	if command == "/undo" {
		outcome = "undone"
	}
	done := make(chan reviewResultMessage, 1)
	m.work.Go(func() {
		ctx, cancel := context.WithTimeout(parent, 2*time.Minute)
		defer cancel()
		var err error
		if command == "/undo" {
			err = e.Undo(ctx, taskID, fingerprint)
		} else {
			err = e.Review(ctx, taskID, outcome, fingerprint)
		}
		if err != nil {
			done <- reviewResultMessage{err: err}
			return
		}
		task, err := e.Store.Get(taskID)
		done <- reviewResultMessage{task: task, outcome: outcome, err: err}
	})
	return func() tea.Msg { return <-done }
}

func reviewCommand(state stateCommand) *cobra.Command {
	c := &cobra.Command{Use: "review", Short: "Inspect and record the disposition of a task"}
	for _, action := range []string{"diff", "accept", "reject", "undo"} {
		args := cobra.ExactArgs(1)
		use := action + " <task-id>"
		if action == "accept" || action == "undo" {
			args = cobra.RangeArgs(1, 2)
			use += " [fingerprint]"
		}
		c.AddCommand(&cobra.Command{Use: use, Args: args, RunE: state(func(cmd *cobra.Command, args []string, e workflow.Engine) error {
			switch action {
			case "undo":
				fingerprint := ""
				if len(args) == 2 {
					fingerprint = args[1]
				}
				return e.Undo(cmd.Context(), args[0], fingerprint)
			case "accept":
				fingerprint := ""
				if len(args) == 2 {
					fingerprint = args[1]
				}
				return e.Review(cmd.Context(), args[0], "accepted", fingerprint)
			case "reject":
				return e.Review(cmd.Context(), args[0], "rejected", "")
			default:
				t, err := e.Store.Get(args[0])
				if err != nil {
					return err
				}
				snap, err := taskDiff(cmd, t)
				if err != nil {
					return err
				}
				out := cmd.OutOrStdout()
				fmt.Fprintf(out, "Worktree %q\nFingerprint %s\n", t.Worktree, snap.Fingerprint)
				for _, path := range snap.Files {
					fmt.Fprintf(out, "  %q\n", path)
				}
				for _, line := range strings.Split(snap.Diff, "\n") {
					fmt.Fprintln(out, workspace.Limit(safeText(line), 8192))
				}
				return nil
			}
		})})
	}
	return c
}

func taskDiff(cmd *cobra.Command, t domain.Task) (workspace.Snapshot, error) {
	if t.Worktree == "" {
		return workspace.Snapshot{}, fmt.Errorf("task has no worktree")
	}
	return workspace.Changes(cmd.Context(), t.Worktree, t.Revision, true, t.DirectoryBaseline)
}

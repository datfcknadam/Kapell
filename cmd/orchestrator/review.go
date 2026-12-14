package main

import (
	"fmt"
	"strings"

	"github.com/spf13/cobra"
	"kapell/internal/domain"
	"kapell/internal/workflow"
	"kapell/internal/workspace"
)

func reviewCommand(state stateCommand) *cobra.Command {
	c := &cobra.Command{Use: "review", Short: "Inspect and record the disposition of a task"}
	for _, action := range []string{"diff", "accept", "reject"} {
		args := cobra.ExactArgs(1)
		use := action + " <task-id>"
		if action == "accept" {
			args = cobra.RangeArgs(1, 2)
			use += " [fingerprint]"
		}
		c.AddCommand(&cobra.Command{Use: use, Args: args, RunE: state(func(cmd *cobra.Command, args []string, e workflow.Engine) error {
			switch action {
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
					fmt.Fprintln(out, termText(line, 8192))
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
	return workspace.Changes(cmd.Context(), t.Worktree, t.Revision, true)
}

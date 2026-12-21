package main

import (
	"github.com/spf13/cobra"
	"kapell/internal/router"
	"kapell/internal/workspace"
)

func contextCommand(policy func() string) *cobra.Command {
	root := &cobra.Command{Use: "context", Short: "Inspect local context selection"}
	var repo, previous string
	var snippets, changes bool
	explain := &cobra.Command{Use: "explain <objective>", Short: "Explain context ranking without calling a model", Args: cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			cfg, err := readAutoConfig(policy(), cmd.Flags().Changed("config"))
			if err != nil {
				return err
			}
			dir, revision, err := workspace.LocateProject(cmd.Context(), repo)
			if err != nil {
				return err
			}
			var snap workspace.Snapshot
			directory := revision == workspace.DirectoryRevision
			if !directory {
				snap, err = workspace.Changes(cmd.Context(), dir, revision, false)
				if err != nil {
					return err
				}
			}
			kind := ""
			if cfg.Routing.Classifier.Mode != "semantic" {
				kind, _ = router.Intent(args[0])
			}
			query := workspace.ContextQuery{Objective: args[0], Previous: previous, Architecture: kind == "architecture" || directory, Directory: directory, Bytes: cfg.ContextBytes / 4, MaxFiles: 12}
			if changes {
				query.Changed = snap.Files
			}
			selection, err := workspace.SelectContext(cmd.Context(), dir, query)
			if err != nil {
				return err
			}
			if !snippets {
				selection.Snippets = nil
			}
			return printJSON(cmd.OutOrStdout(), map[string]any{"worktree": dir, "revision": revision, "fingerprint": snap.Fingerprint, "snippet_budget_bytes": query.Bytes, "context": selection})
		}}
	explain.Flags().StringVar(&repo, "repo", ".", "target project directory")
	explain.Flags().StringVar(&previous, "previous", "", "previous request used for follow-up context")
	explain.Flags().BoolVar(&changes, "changes", false, "prioritize changed files for editing or review")
	explain.Flags().BoolVar(&snippets, "snippets", false, "include selected source excerpts")
	root.AddCommand(explain)
	return root
}

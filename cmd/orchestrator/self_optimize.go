package main

import (
	"github.com/spf13/cobra"
	"kapell/internal/workflow"
)

func optimizationCommand(state stateCommand, policy func() string) *cobra.Command {
	c := &cobra.Command{Use: "optimize", Short: "Learn and validate routing improvements from measured outcomes"}
	c.AddCommand(&cobra.Command{Use: "report", Short: "Inspect local training evidence without calling a model", Args: cobra.NoArgs,
		RunE: state(func(cmd *cobra.Command, _ []string, e workflow.Engine) error {
			cfg, err := readAutoConfig(policy(), cmd.Flags().Changed("config"))
			if err != nil {
				return err
			}
			report, err := e.OptimizationReport(cmd.Context(), cfg)
			if err != nil {
				return err
			}
			return printJSON(cmd.OutOrStdout(), report)
		})})
	var turns int
	var apply bool
	run := &cobra.Command{Use: "run", Short: "Request one bounded model proposal and validate it on held-out evidence", Args: cobra.NoArgs,
		RunE: state(func(cmd *cobra.Command, _ []string, e workflow.Engine) error {
			cfg, err := readAutoConfig(policy(), cmd.Flags().Changed("config"))
			if err != nil {
				return err
			}
			cycle, err := e.Optimize(cmd.Context(), cfg, turns, apply)
			if printErr := printJSON(cmd.OutOrStdout(), cycle); printErr != nil {
				return printErr
			}
			return err
		})}
	run.Flags().IntVar(&turns, "max-model-turns", 0, "authorize at most one advisor request for this cycle")
	run.Flags().BoolVar(&apply, "apply", false, "activate only a validated candidate")
	c.AddCommand(run)
	c.AddCommand(&cobra.Command{Use: "apply <evidence-id>", Short: "Activate a validated candidate under the current policy", Args: cobra.ExactArgs(1),
		RunE: state(func(cmd *cobra.Command, args []string, e workflow.Engine) error {
			cfg, err := readAutoConfig(policy(), cmd.Flags().Changed("config"))
			if err != nil {
				return err
			}
			result, err := e.ApplyOptimization(cmd.Context(), cfg, args[0])
			if err != nil {
				return err
			}
			return printJSON(cmd.OutOrStdout(), result)
		})})
	c.AddCommand(&cobra.Command{Use: "status", Short: "Show the active and previous optimization generations", Args: cobra.NoArgs,
		RunE: state(func(cmd *cobra.Command, _ []string, e workflow.Engine) error {
			status, err := e.Store.OptimizationState()
			if err != nil {
				return err
			}
			result := map[string]any{"state": status}
			if status.Active != "" {
				active, err := e.Store.OptimizationRun(status.Active)
				if err != nil {
					return err
				}
				result["active"] = active
			}
			return printJSON(cmd.OutOrStdout(), result)
		})})
	c.AddCommand(&cobra.Command{Use: "rollback", Short: "Restore the previous optimization generation without provider calls", Args: cobra.NoArgs,
		RunE: state(func(cmd *cobra.Command, _ []string, e workflow.Engine) error {
			if err := e.Store.RollbackOptimization(); err != nil {
				return err
			}
			status, err := e.Store.OptimizationState()
			if err != nil {
				return err
			}
			return printJSON(cmd.OutOrStdout(), status)
		})})
	c.AddCommand(backgroundOptimizationCommand(state, policy))
	return c
}

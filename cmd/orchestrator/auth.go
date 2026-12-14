package main

import (
	"fmt"

	"github.com/spf13/cobra"
	"kapell/internal/siwc"
)

func authCommand(client func() *siwc.Client) *cobra.Command {
	parent := &cobra.Command{Use: "auth", Short: "Manage Kapell's ChatGPT connection"}
	var opts siwc.LoginOptions
	login := &cobra.Command{Use: "login chatgpt", Short: "Continue with ChatGPT in the system browser", Args: cobra.ExactArgs(1), ValidArgs: []string{"chatgpt"},
		RunE: func(cmd *cobra.Command, args []string) error {
			if args[0] != "chatgpt" {
				return fmt.Errorf("auth login supports chatgpt")
			}
			if err := opts.Validate(); err != nil {
				return err
			}
			fmt.Fprintln(cmd.ErrOrStderr(), "Continue with ChatGPT in your system browser.")
			status, err := client().Login(cmd.Context(), opts)
			if err != nil {
				return err
			}
			if !status.PlanPermission {
				fmt.Fprintln(cmd.ErrOrStderr(), "Connected with identity only. To enable plan usage, run auth login chatgpt --consent.")
			}
			return printJSON(cmd.OutOrStdout(), status)
		},
	}
	login.Flags().StringVar(&opts.Profile, "profile", "", "reauthorize a saved profile listed by auth status")
	login.Flags().BoolVar(&opts.New, "new", false, "connect a different account or workspace")
	login.Flags().BoolVar(&opts.Consent, "consent", false, "request ChatGPT plan consent again")
	parent.AddCommand(login,
		&cobra.Command{Use: "status", Short: "Show ChatGPT connections and granted plan permission", Args: cobra.NoArgs,
			RunE: func(cmd *cobra.Command, _ []string) error {
				statuses, err := client().Status(cmd.Context())
				if err != nil {
					return err
				}
				return printJSON(cmd.OutOrStdout(), statuses)
			},
		},
		&cobra.Command{Use: "logout chatgpt", Short: "Sign out the selected ChatGPT account", Args: cobra.ExactArgs(1), ValidArgs: []string{"chatgpt"},
			RunE: func(cmd *cobra.Command, args []string) error {
				if args[0] != "chatgpt" {
					return fmt.Errorf("auth logout supports chatgpt")
				}
				if err := client().Logout(cmd.Context()); err != nil {
					return err
				}
				fmt.Fprintln(cmd.OutOrStdout(), "ChatGPT signed out")
				return nil
			},
		})
	return parent
}

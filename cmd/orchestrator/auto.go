package main

import (
	"bytes"
	"errors"
	"fmt"
	"os"

	"github.com/spf13/cobra"
	"go.yaml.in/yaml/v3"
	"kapell/configs"
	"kapell/internal/domain"
	"kapell/internal/workflow"
)

func readAutoConfig(path string, explicit bool) (domain.Config, error) {
	cfg, err := readConfig(path)
	if explicit || !errors.Is(err, os.ErrNotExist) {
		return cfg, err
	}
	err = yaml.NewDecoder(bytes.NewReader(configs.Default)).Decode(&cfg)
	return cfg, err
}

func interactiveConfig(cfg domain.Config) domain.Config {
	if cfg.Workspace == "" {
		cfg.Workspace = "local"
		if cfg.Execution == "" || cfg.Execution == domain.ExecutionAuto {
			cfg.Execution = domain.ExecutionAgent
		}
	}
	if cfg.Resources.MaxEffort == "" {
		cfg.Resources.MaxEffort = "high"
	}
	return cfg
}

func readInteractiveConfig(path string, explicit bool) (domain.Config, error) {
	cfg, err := readAutoConfig(path, explicit)
	return interactiveConfig(cfg), err
}

func autoCommand(state stateCommand, policy func() string) *cobra.Command {
	var repo, follow, mode string
	var prepare bool
	var models workflow.ModelOverride
	c := &cobra.Command{Use: "auto <objective>", Short: "Choose and execute the required development stages", Args: cobra.ExactArgs(1),
		RunE: state(func(cmd *cobra.Command, args []string, e workflow.Engine) error {
			models.Mode = domain.ExecutionMode(mode)
			models.PlanOnly = prepare
			if follow != "" {
				if prepare {
					return errors.New("--prepare requires a new task")
				}
				opt := workflow.Options{FollowUp: args[0], Models: models}
				previous, err := e.Store.Get(follow)
				if err != nil {
					return err
				}
				if previous.Worktree == "" || previous.Config.Routing.Classifier.Mode == "hybrid" {
					cfg, err := readAutoConfig(policy(), cmd.Flags().Changed("config"))
					if err != nil && previous.Worktree == "" {
						return err
					}
					if err == nil {
						if previous.Worktree == "" {
							opt.FollowUpChecks = &cfg.Checks
						}
						if previous.Config.Routing.Classifier.Mode == "hybrid" && cfg.Routing.Classifier.Mode == "semantic" {
							opt.FollowUpClassifier = &cfg.Routing.Classifier
						}
					}
				}
				return runTask(cmd, e, follow, opt)
			}
			cfg, err := readAutoConfig(policy(), cmd.Flags().Changed("config"))
			if err != nil {
				return err
			}
			t, err := e.NewAuto(cmd.Context(), repo, args[0], cfg, models)
			if err != nil {
				return err
			}
			if prepare {
				return printJSON(cmd.OutOrStdout(), summary(t))
			}
			fmt.Fprintln(cmd.ErrOrStderr(), "Task "+t.ID)
			return runTask(cmd, e, t.ID, workflow.Options{})
		})}
	c.Flags().BoolVar(&models.SinglePass, "single-pass", false, "one Native model response followed by local validation")
	c.Flags().BoolVar(&prepare, "prepare", false, "save the plan without calling a provider")
	c.Flags().StringVar(&mode, "mode", "", "execution mode: agent, auto, local, fast, native, direct, deep")
	c.Flags().StringVar(&repo, "repo", ".", "target project directory")
	c.Flags().StringVar(&follow, "continue", "", "append a turn to a completed automatic task")
	c.Flags().StringVar(&models.ChatGPT, "chatgpt-model", "", "override the ChatGPT catalog model")
	c.Flags().StringVar(&models.Codex, "codex-model", "", "override the Codex catalog model")
	return c
}

func inspectCommand(state stateCommand) *cobra.Command {
	return &cobra.Command{Use: "inspect <task-id>", Short: "Show stages, call provenance and usage", Args: cobra.ExactArgs(1),
		RunE: state(func(cmd *cobra.Command, args []string, e workflow.Engine) error {
			t, err := e.Store.Get(args[0])
			if err != nil {
				return err
			}
			type call struct {
				domain.Attempt
				Fallback   bool   `json:"fallback"`
				Provenance string `json:"provenance,omitempty"`
			}
			calls := make([]call, 0, len(t.Attempts))
			previous := make(map[int]domain.Attempt)
			for _, a := range t.Attempts {
				last, ok := previous[a.Step]
				c := call{Attempt: a, Fallback: ok && a.Status != "not_started" && (a.Provider != last.Provider || a.Model != last.Model || a.Transport != last.Transport)}
				if a.Transport == "responses" && t.Config.Providers[a.Provider].Kind == "chatgpt-plan" && a.Status == "succeeded" && a.TerminalEvent == "" {
					c.Provenance = "legacy success implies SIWC OAuth and response.completed (adapter contract)"
				}
				calls = append(calls, c)
				if a.Status != "not_started" {
					previous[a.Step] = a
				}
			}
			return printJSON(cmd.OutOrStdout(), map[string]any{"task": summary(t), "turns": t.Turns, "stages": t.Config.Workflow, "calls": calls, "results": t.Results, "observed_usage": taskMetrics(t), "self_tests": t.SelfTests, "native": t.Native})
		})}
}

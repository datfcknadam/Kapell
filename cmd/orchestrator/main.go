package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"os/signal"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
	"time"

	"github.com/spf13/cobra"
	"go.yaml.in/yaml/v3"
	"kapell/configs"
	"kapell/internal/domain"
	"kapell/internal/providers"
	"kapell/internal/siwc"
	"kapell/internal/storage"
	"kapell/internal/workflow"
)

const maxConfigBytes = 1 << 20

func main() {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	if err := command().ExecuteContext(ctx); err != nil {
		slog.Error(err.Error())
		os.Exit(1)
	}
}

func command() *cobra.Command {
	configDir, err := os.UserConfigDir()
	if err != nil {
		configDir = "."
	}
	var dir, configPath string
	root := &cobra.Command{Use: "kapell", Version: version, Short: "Run local coding workflows", SilenceUsage: true, SilenceErrors: true}
	root.PersistentFlags().StringVar(&dir, "state-dir", defaultStateDir(configDir), "directory for task state and worktrees")
	root.PersistentFlags().StringVar(&configPath, "config", "", "YAML policy file (default state-dir/config.yaml)")
	policy := func() string {
		if configPath != "" {
			return configPath
		}
		return filepath.Join(dir, "config.yaml")
	}
	state := func(fn func(*cobra.Command, []string, workflow.Engine) error) func(*cobra.Command, []string) error {
		return func(cmd *cobra.Command, args []string) error {
			path, err := filepath.Abs(dir)
			if err != nil {
				return err
			}
			store, err := storage.Open(path)
			if err != nil {
				return err
			}
			defer store.Close()
			return fn(cmd, args, workflow.Engine{Store: store, Dir: path, Log: cmd.ErrOrStderr()})
		}
	}
	root.AddCommand(&cobra.Command{Use: "init", Short: "Create a user configuration", Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			if err := os.MkdirAll(filepath.Dir(policy()), 0700); err != nil {
				return err
			}
			file, err := os.OpenFile(policy(), os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0600)
			if errors.Is(err, os.ErrExist) {
				fmt.Fprintln(cmd.OutOrStdout(), policy())
				return nil
			}
			if err != nil {
				return err
			}
			_, writeErr := file.Write(configs.Default)
			if err := errors.Join(writeErr, file.Close()); err != nil {
				return err
			}
			fmt.Fprintln(cmd.OutOrStdout(), policy())
			return nil
		}})
	var repo, runMode string
	run := &cobra.Command{Use: "run <objective>", Short: "Create and execute a task", Args: cobra.ExactArgs(1),
		RunE: state(func(cmd *cobra.Command, args []string, e workflow.Engine) error {
			explicit := cmd.Flags().Changed("config")
			cfg, err := readAutoConfig(policy(), explicit)
			if err != nil {
				return err
			}
			var task domain.Task
			if !explicit || runMode != "" || cfg.Execution != "" || cfg.Routing.NativeFirst {
				task, err = e.NewAuto(cmd.Context(), repo, args[0], cfg, workflow.ModelOverride{Mode: domain.ExecutionMode(runMode)})
			} else {
				task, err = e.New(cmd.Context(), repo, args[0], cfg)
			}
			if err != nil {
				return err
			}
			fmt.Fprintln(cmd.ErrOrStderr(), "Task "+task.ID)
			return runTask(cmd, e, task.ID, workflow.Options{})
		})}
	run.Flags().StringVar(&repo, "repo", ".", "target project directory")
	run.Flags().StringVar(&runMode, "mode", "", "execution mode: auto, local, fast, native, direct, deep")
	root.AddCommand(run)
	root.AddCommand(autoCommand(state, policy), routeCommand(policy, state), statsCommand(state))
	root.AddCommand(inspectCommand(state), reviewCommand(state), selfCommand(state, func() string { return dir }, policy))
	var askModel string
	ask := &cobra.Command{Use: "ask <prompt>", Short: "Run a text request directly through your ChatGPT plan", Args: cobra.ExactArgs(1),
		RunE: state(func(cmd *cobra.Command, args []string, e workflow.Engine) error {
			cfg, err := readAutoConfig(policy(), cmd.Flags().Changed("config"))
			if err != nil {
				return err
			}
			result, err := e.AskWithResources(cmd.Context(), args[0], askModel, cfg.Routing, cfg.Resources)
			if result.ID != "" {
				fmt.Fprintln(cmd.ErrOrStderr(), "Task "+result.ID)
			}
			if err != nil {
				return err
			}
			if result.State == "waiting_for_budget" {
				return errors.New(result.Message)
			}
			fmt.Fprintln(cmd.OutOrStdout(), result.Results[0].Text)
			return nil
		}),
	}
	ask.Flags().StringVar(&askModel, "model", "", "select a slug from the current ChatGPT catalog")
	root.AddCommand(ask)
	var opts workflow.Options
	var nextWorkflow, resourceFile string
	resume := &cobra.Command{Use: "resume <task-id>", Short: "Continue from persisted state", Args: cobra.ExactArgs(1),
		RunE: state(func(cmd *cobra.Command, args []string, e workflow.Engine) error {
			if nextWorkflow != "" {
				var cfg struct {
					Workflow []domain.Step `yaml:"workflow"`
				}
				if err := readYAML(nextWorkflow, &cfg); err != nil {
					return err
				}
				if len(cfg.Workflow) == 0 {
					return errors.New("replacement workflow is empty")
				}
				opts.Workflow = cfg.Workflow
			}
			if resourceFile != "" {
				var cfg struct {
					Resources domain.ResourceBudget `yaml:"resources"`
				}
				if err := readYAML(resourceFile, &cfg); err != nil {
					return err
				}
				opts.Resources = &cfg.Resources
			}
			return runTask(cmd, e, args[0], opts)
		})}
	resume.Flags().BoolVar(&opts.NativeEscalate, "native-escalate", false, "authorize Codex using the existing native handoff and remaining budget")
	resume.Flags().BoolVar(&opts.AcceptInterrupted, "accept-interrupted", false, "inspect and accept the current worktree for validation")
	resume.Flags().BoolVar(&opts.RetryInterrupted, "retry-interrupted", false, "inspect the worktree and authorize retrying the pending write")
	resume.Flags().Int64Var(&opts.Budget, "budget-microusd", 0, "raise the budget of a task with paid access already authorized")
	resume.Flags().StringVar(&resourceFile, "resources", "", "YAML resources overrides for the persisted task")
	resume.Flags().StringVar(&nextWorkflow, "workflow", "", "YAML replacement for unstarted workflow steps")
	root.AddCommand(resume)
	root.AddCommand(&cobra.Command{Use: "update-workflow <task-id> <file>", Short: "Queue a workflow change at the next stage boundary", Args: cobra.ExactArgs(2),
		RunE: state(func(cmd *cobra.Command, args []string, e workflow.Engine) error {
			var cfg struct {
				Workflow []domain.Step `yaml:"workflow"`
			}
			if err := readYAML(args[1], &cfg); err != nil {
				return err
			}
			if err := e.Queue(args[0], cfg.Workflow); err != nil {
				return err
			}
			fmt.Fprintln(cmd.OutOrStdout(), "Workflow update queued")
			return nil
		})})

	root.AddCommand(&cobra.Command{Use: "cancel <task-id>", Short: "Cancel a task and retain its worktree", Args: cobra.ExactArgs(1),
		RunE: state(func(cmd *cobra.Command, args []string, e workflow.Engine) error {
			t, err := e.Store.Get(args[0])
			if err != nil || t.Terminal() {
				return err
			}
			if err := e.Store.Cancel(t.ID); err != nil {
				return err
			}
			updated, err := e.Run(cmd.Context(), t.ID, workflow.Options{})
			if errors.Is(err, storage.ErrLease) {
				fmt.Fprintln(cmd.OutOrStdout(), "Cancellation requested")
				return nil
			}
			if err != nil {
				return err
			}
			return printJSON(cmd.OutOrStdout(), summary(updated))
		})})
	root.AddCommand(&cobra.Command{Use: "config", Short: "Show validated configuration", Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			cfg, err := readConfig(policy())
			if err != nil {
				return err
			}
			return yaml.NewEncoder(cmd.OutOrStdout()).Encode(cfg)
		}})
	chatGPT := func() *siwc.Client { return siwc.New(dir) }
	tui := tuiCommand(state, policy)
	root.RunE = func(cmd *cobra.Command, args []string) error {
		if len(args) != 0 || !interactiveTerminal() {
			return cmd.Help()
		}
		tui.SetContext(cmd.Context())
		return tui.RunE(tui, nil)
	}
	root.AddCommand(contextCommand(policy), authCommand(chatGPT), doctorCommand(policy), statusCommand(state), tui, chatCommand(state), usageCommand(state), catalogCommand("providers", policy, state, chatGPT), catalogCommand("models", policy, state, chatGPT))
	return root
}

type stateCommand func(func(*cobra.Command, []string, workflow.Engine) error) func(*cobra.Command, []string) error

func readYAML(path string, value any) error {
	file, err := os.Open(path)
	if err != nil {
		return err
	}
	defer file.Close()
	info, err := file.Stat()
	if err != nil {
		return err
	}
	if !info.Mode().IsRegular() || info.Size() > maxConfigBytes {
		return errors.New("configuration must be a regular file under 1 MiB")
	}
	return decodeYAML(file, value)
}

func decodeYAML(r io.Reader, value any) error {
	dec := yaml.NewDecoder(io.LimitReader(r, maxConfigBytes))
	dec.KnownFields(true)
	if err := dec.Decode(value); err != nil {
		return err
	}
	var extra any
	if err := dec.Decode(&extra); !errors.Is(err, io.EOF) {
		return errors.New("configuration must contain one YAML document")
	}
	return nil
}

func readConfig(path string) (domain.Config, error) {
	var cfg domain.Config
	if err := readYAML(path, &cfg); err != nil {
		return cfg, err
	}
	if err := cfg.Validate(); err != nil {
		return cfg, err
	}
	_, err := providers.Registry(cfg.Providers)
	return cfg, err
}

func runTask(cmd *cobra.Command, e workflow.Engine, id string, opts workflow.Options) error {
	t, err := e.Run(cmd.Context(), id, opts)
	if err != nil {
		return err
	}
	report := summary(t)
	start := 0
	if len(t.Turns) > 0 {
		start = t.Turns[len(t.Turns)-1].Start
	}
	if t.State == "completed" && t.Config.Execution == domain.ExecutionAgent {
		for i := len(t.Config.Workflow) - 1; i >= start; i-- {
			if result, ok := t.Results[i]; ok && !result.Skipped && t.Config.Workflow[i].Writes() {
				report["result"] = workflow.DisplayText(result.Text)
				break
			}
		}
	} else if t.State == "completed" && !slices.ContainsFunc(t.Config.Workflow[start:], domain.Step.Writes) {
		for i := len(t.Config.Workflow) - 1; i >= start; i-- {
			if result, ok := t.Results[i]; ok && !result.Skipped {
				report["result"] = result.Text
				break
			}
		}
	}
	if err := printJSON(cmd.OutOrStdout(), report); err != nil {
		return err
	}
	if t.State == "failed" {
		return errors.New(t.Message)
	}
	return nil
}

func printJSON(w io.Writer, value any) error {
	enc := json.NewEncoder(w)
	enc.SetIndent("", "  ")
	return enc.Encode(value)
}

func summary(t domain.Task) map[string]any {
	report := map[string]any{"id": t.ID, "state": t.State, "worktree": t.Worktree, "message": t.Message, "completed_steps": len(t.Results), "total_steps": len(t.Config.Workflow)}
	if len(t.Turns) > 0 {
		turn := t.Turns[len(t.Turns)-1]
		report["mode"], report["route_reason"] = turn.Mode, turn.Reason
	}
	if len(t.Escalations) > 0 {
		report["escalations"] = t.Escalations
	}
	report["kind"], report["changed_files"] = t.Kind, t.ChangedFileCount
	if !t.FinishedAt.IsZero() && !t.ExecutionStarted.IsZero() {
		report["elapsed_ms"] = workflow.ExecutionElapsed(&t, t.FinishedAt).Milliseconds()
	}
	if len(t.Decisions) > 0 {
		report["decisions"] = t.Decisions
	}
	return report
}

func statusCommand(state stateCommand) *cobra.Command {
	var watch bool
	cmd := &cobra.Command{Use: "status [task-id]", Short: "Show progress, results and event history", Args: cobra.MaximumNArgs(1),
		RunE: state(func(cmd *cobra.Command, args []string, e workflow.Engine) error {
			if len(args) == 0 {
				list, err := e.Store.List()
				if err != nil {
					return err
				}
				rows := make([]map[string]any, 0, len(list))
				for _, t := range list {
					rows = append(rows, summary(t))
				}
				return printJSON(cmd.OutOrStdout(), rows)
			}
			ticker := time.NewTicker(time.Second)
			defer ticker.Stop()
			events := 0
			for {
				t, err := e.Store.Get(args[0])
				if err != nil {
					return err
				}
				if !watch {
					return printJSON(cmd.OutOrStdout(), t)
				}
				for _, event := range t.Events[events:] {
					fmt.Fprintf(cmd.OutOrStdout(), "%s  %s\n", event.At.Format(time.Kitchen), event.Message)
				}
				events = len(t.Events)
				if t.Terminal() || strings.HasPrefix(t.State, "waiting_") {
					return printJSON(cmd.OutOrStdout(), summary(t))
				}
				select {
				case <-cmd.Context().Done():
					return nil
				case <-ticker.C:
				}
			}
		})}
	cmd.Flags().BoolVar(&watch, "watch", false, "stream task events until terminal or waiting state")
	return cmd
}

func chatCommand(state stateCommand) *cobra.Command {
	parent := &cobra.Command{Use: "chatgpt", Short: "Exchange messages with ChatGPT manually"}
	parent.AddCommand(&cobra.Command{Use: "prompt <task-id>", Args: cobra.ExactArgs(1),
		RunE: state(func(cmd *cobra.Command, args []string, e workflow.Engine) error {
			t, err := e.Store.Get(args[0])
			if err != nil {
				return err
			}
			if t.PendingPrompt == "" || t.Terminal() {
				return errors.New("no pending ChatGPT prompt")
			}
			_, err = fmt.Fprintln(cmd.OutOrStdout(), t.PendingPrompt)
			return err
		})})
	parent.AddCommand(&cobra.Command{Use: "reply <task-id> [file|-]", Args: cobra.RangeArgs(1, 2),
		RunE: state(func(cmd *cobra.Command, args []string, e workflow.Engine) error {
			r := cmd.InOrStdin()
			if len(args) > 1 && args[1] != "-" {
				file, err := os.Open(args[1])
				if err != nil {
					return err
				}
				defer file.Close()
				r = file
			}
			b, err := io.ReadAll(io.LimitReader(r, 32769))
			if err != nil {
				return err
			}
			reply := string(b)
			return runTask(cmd, e, args[0], workflow.Options{Reply: &reply})
		})})
	return parent
}

func catalogCommand(name string, policy func() string, state stateCommand, chatGPT func() *siwc.Client) *cobra.Command {
	parent := &cobra.Command{Use: name}
	var provider string
	show := func(cmd *cobra.Command, _ []string, e workflow.Engine) error {
		cfg, err := readConfig(policy())
		if cmd.Name() == "doctor" && errors.Is(err, os.ErrNotExist) && !cmd.Flags().Changed("config") {
			err = yaml.Unmarshal(configs.Default, &cfg)
		}
		if err != nil {
			return err
		}
		registry, err := providers.RegistryWithState(cfg.Providers, e.Dir)
		if err != nil {
			return err
		}
		names := make([]string, 0, len(registry))
		for id := range registry {
			names = append(names, id)
		}
		slices.Sort(names)
		rows := make([]map[string]any, 0, len(names))
		for _, id := range names {
			if provider != "" && provider != id {
				continue
			}
			p := registry[id]
			group := p.Capabilities().QuotaGroup
			if group == "" {
				group = id
			}
			quota, err := e.Store.Quota(group)
			if err != nil {
				return err
			}
			row := map[string]any{"provider": id, "kind": cfg.Providers[id].Kind, "capabilities": p.Capabilities(), "quota": quota, "quota_group": group}
			if name == "models" || cmd.Name() == "doctor" {
				probeTimeout := 3 * time.Second
				if cfg.Providers[id].Kind == "chatgpt-plan" {
					probeTimeout = 15 * time.Second
				}
				ctx, cancel := context.WithTimeout(cmd.Context(), probeTimeout)
				if name == "models" {
					row["models"], err = p.Models(ctx)
				} else {
					err = p.Doctor(ctx)
					if err == nil && cfg.Providers[id].Kind == "chatgpt-plan" {
						var models []domain.Model
						models, err = p.Models(ctx)
						row["model_count"] = len(models)
						if err == nil && len(models) == 0 {
							err = errors.New("no listed models for this ChatGPT account")
						}
					}
				}
				cancel()
				row["available"] = err == nil
				if err != nil {
					row["error"] = err.Error()
				}
			}
			rows = append(rows, row)
		}
		if _, configured := cfg.Providers["chatgpt-plan"]; cmd.Name() == "doctor" && !configured {
			ctx, cancel := context.WithTimeout(cmd.Context(), 15*time.Second)
			defer cancel()
			models, err := chatGPT().Models(ctx)
			row := map[string]any{"provider": "chatgpt-plan", "transport": "responses", "available": err == nil && len(models) > 0, "model_count": len(models)}
			if err != nil {
				row["error"] = err.Error()
			}
			rows = append(rows, row)
		}
		if provider != "" && len(rows) == 0 {
			return fmt.Errorf("unknown provider %q", provider)
		}
		return printJSON(cmd.OutOrStdout(), rows)
	}
	list := &cobra.Command{Use: "list", Args: cobra.NoArgs, RunE: state(show)}
	if name == "models" {
		list.Flags().StringVar(&provider, "provider", "", "list models for one provider")
		configuredList := list.RunE
		list.RunE = func(cmd *cobra.Command, args []string) error {
			if provider != "chatgpt" && provider != "chatgpt-plan" {
				return configuredList(cmd, args)
			}
			ctx, cancel := context.WithTimeout(cmd.Context(), 15*time.Second)
			defer cancel()
			models, err := chatGPT().Models(ctx)
			if err != nil {
				return err
			}
			return printJSON(cmd.OutOrStdout(), models)
		}
	}
	parent.AddCommand(list)
	if name == "providers" {
		parent.AddCommand(&cobra.Command{Use: "doctor", Args: cobra.NoArgs, RunE: state(show)})
		parent.AddCommand(&cobra.Command{Use: "reset-quota <group>", Short: "Clear an observed unknown-reset limit after verifying it recovered", Args: cobra.ExactArgs(1),
			RunE: state(func(_ *cobra.Command, args []string, e workflow.Engine) error { return e.Store.ClearQuota(args[0]) })})
	}
	return parent
}

type metrics struct {
	ContextBytes    *int64   `json:"observed_context_bytes"`
	EstimatedMicros *int64   `json:"estimated_cost_microusd,omitempty"`
	ReservedMicros  int64    `json:"reserved_microusd"`
	Attempts        int      `json:"attempts"`
	Calls           int      `json:"automated_calls"`
	ProviderTurns   int      `json:"provider_turns"`
	Repairs         int      `json:"repair_turns"`
	ModelResponses  *int64   `json:"observed_model_responses"`
	UsageUpdates    *int64   `json:"observed_usage_updates"`
	ManualHandoffs  int      `json:"manual_handoffs"`
	Succeeded       int      `json:"succeeded"`
	DurationMS      int64    `json:"duration_ms"`
	Input           *int64   `json:"observed_input_tokens"`
	Output          *int64   `json:"observed_output_tokens"`
	Uncached        *int64   `json:"observed_uncached_tokens"`
	Reasoning       *int64   `json:"observed_reasoning_tokens"`
	Cached          *int64   `json:"observed_cached_tokens"`
	CostUSD         *float64 `json:"observed_cost_usd"`
}

func (m metrics) add(a domain.Attempt, manual bool) metrics {
	if a.Status == "not_started" {
		return m
	}
	m.Attempts++
	if a.ContextBytes > 0 {
		size := int64(a.ContextBytes)
		m.ContextBytes = sum(m.ContextBytes, &size)
	}
	m.EstimatedMicros = sum(m.EstimatedMicros, a.Usage.EstimatedMicros)
	if a.Usage.EstimatedMicros == nil {
		m.ReservedMicros += a.Reservation
	}
	if manual {
		m.ManualHandoffs++
	} else {
		m.Calls++
		m.ProviderTurns++
	}
	if a.Status == "succeeded" {
		m.Succeeded++
	}
	m.DurationMS += a.DurationMS
	if a.Usage.Scope != "thread_total" {
		m.Input = sum(m.Input, a.Usage.Input)
		m.Output = sum(m.Output, a.Usage.Output)
		m.Cached = sum(m.Cached, a.Usage.Cached)
		m.Uncached = sum(m.Uncached, a.Usage.Uncached)
		m.Reasoning = sum(m.Reasoning, a.Usage.Reasoning)
	}
	m.ModelResponses = sum(m.ModelResponses, a.Usage.ModelResponses)
	m.UsageUpdates = sum(m.UsageUpdates, a.Usage.UsageUpdates)
	m.CostUSD = sum(m.CostUSD, a.Usage.CostUSD)
	return m
}

func taskMetrics(t domain.Task) (total metrics) {
	for _, turn := range t.Turns {
		if c := turn.Classification; c != nil && c.Requested {
			total = total.add(classifierAttempt(c), false)
		}
		if turn.Native != nil {
			total.Repairs += turn.Native.Repairs
		}
	}
	if t.Native != nil {
		total.Repairs += t.Native.Repairs
	}
	for _, a := range t.Attempts {
		manual := t.Config.Providers[a.Provider].Kind == "chatgpt"
		total = total.add(a, manual)
		if a.Step >= 0 && a.Step < len(t.Config.Workflow) && t.Config.Workflow[a.Step].Role == "fixer" && a.Status != "not_started" && !manual {
			total.Repairs++
		}
	}
	return total
}

func classifierAttempt(c *domain.Classification) domain.Attempt {
	a := domain.Attempt{DurationMS: c.LatencyMS, Usage: c.Usage}
	if c.Source == "llm" || c.Source == "semantic" {
		a.Status = "succeeded"
	}
	return a
}

func sum[T ~int64 | ~float64](a, b *T) *T {
	if a == nil {
		return b
	}
	if b == nil {
		return a
	}
	n := *a + *b
	return &n
}

func usageCommand(state stateCommand) *cobra.Command {
	return &cobra.Command{Use: "usage [task-id]", Short: "Show observed usage and workflow metrics", Args: cobra.MaximumNArgs(1),
		RunE: state(func(cmd *cobra.Command, args []string, e workflow.Engine) error {
			var tasks []domain.Task
			if len(args) > 0 {
				t, err := e.Store.Get(args[0])
				if err != nil {
					return err
				}
				tasks = []domain.Task{t}
			} else {
				list, err := e.Store.List()
				if err != nil {
					return err
				}
				tasks = list
			}
			var totals metrics
			byProvider, byStage, byModel := map[string]metrics{}, map[string]metrics{}, map[string]metrics{}
			switches, retries, completed := 0, 0, 0
			for _, t := range tasks {
				if t.State == "completed" {
					completed++
				}
				for _, turn := range t.Turns {
					c := turn.Classification
					if c == nil || !c.Requested {
						continue
					}
					a := classifierAttempt(c)
					model := c.Provider + "/" + c.Model
					totals = totals.add(a, false)
					byProvider[c.Provider] = byProvider[c.Provider].add(a, false)
					byModel[model] = byModel[model].add(a, false)
					byStage["classifier"] = byStage["classifier"].add(a, false)
				}
				last := map[int]domain.Attempt{}
				for _, a := range t.Attempts {
					stage := t.Config.Workflow[a.Step].Role
					model := a.Provider + "/" + a.Model
					manual := t.Config.Providers[a.Provider].Kind == "chatgpt"
					if stage == "fixer" && a.Status != "not_started" && !manual {
						totals.Repairs++
					}
					totals = totals.add(a, manual)
					byProvider[a.Provider] = byProvider[a.Provider].add(a, manual)
					byStage[stage] = byStage[stage].add(a, manual)
					byModel[model] = byModel[model].add(a, manual)
					if previous, ok := last[a.Step]; ok {
						retries++
						if previous.Provider != a.Provider || previous.Model != a.Model {
							switches++
						}
					}
					last[a.Step] = a
				}
			}
			return printJSON(cmd.OutOrStdout(), map[string]any{"completed_tasks": completed, "retries": retries, "switches": switches, "total": totals, "providers": byProvider, "models": byModel, "stages": byStage})
		})}
}

var candidateState = ""

func defaultStateDir(configDir string) string {
	if candidateState != "" {
		if home, err := os.UserHomeDir(); err == nil {
			return filepath.Join(home, candidateState)
		}
	}
	return filepath.Join(configDir, "kapell")
}

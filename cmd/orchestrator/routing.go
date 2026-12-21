package main

import (
	"slices"

	"github.com/spf13/cobra"
	"kapell/internal/domain"
	"kapell/internal/workflow"
)

func routeCommand(policy func() string, state stateCommand) *cobra.Command {
	route := &cobra.Command{Use: "route", Short: "Inspect local routing decisions"}
	var repo, mode string
	explain := &cobra.Command{Use: "explain <objective>", Args: cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			cfg, err := readAutoConfig(policy(), cmd.Flags().Changed("config"))
			if err != nil {
				return err
			}
			turn, err := workflow.ExplainRoute(cmd.Context(), repo, args[0], cfg, domain.ExecutionMode(mode))
			if err != nil {
				return err
			}
			return printJSON(cmd.OutOrStdout(), map[string]any{
				"selected_mode": turn.Mode, "reason": turn.Reason, "eligibility": turn.Eligibility, "classification": turn.Classification,
				"escalation": "explicit resume --native-escalate; requires remaining shared budget and available quota",
			})
		}}
	explain.Flags().StringVar(&repo, "repo", ".", "target project directory")
	explain.Flags().StringVar(&mode, "mode", "", "optional explicit execution mode")
	route.AddCommand(explain)
	route.AddCommand(&cobra.Command{Use: "evidence <task-id>", Short: "Inspect comparable first-pass model observations for a saved task", Args: cobra.ExactArgs(1),
		RunE: state(func(cmd *cobra.Command, args []string, e workflow.Engine) error {
			task, err := e.Store.Get(args[0])
			if err != nil {
				return err
			}
			if len(task.Attempts) == 0 {
				return printJSON(cmd.OutOrStdout(), map[string]any{"eligible": false, "reason": "no provider attempt recorded"})
			}
			a := task.Attempts[0]
			cohort, eligible := domain.SavedFirstPassCohort(&task)
			if !eligible {
				return printJSON(cmd.OutOrStdout(), map[string]any{"eligible": false, "reason": "outside comparable first-pass Fast or Direct workload", "decision": a.Reason})
			}
			history, err := e.Store.AdaptiveHistory(task.ID, cohort)
			if err != nil {
				return err
			}
			return printJSON(cmd.OutOrStdout(), map[string]any{"eligible": true, "cohort": cohort, "observations": history,
				"adaptive_enabled": task.Config.Routing.AdaptiveEnabled(), "decision": a.Reason, "history_excludes": task.ID})
		})})
	return route
}

func actualTaskUsage(t domain.Task) []*int64 {
	fields := []*int64{new(int64), new(int64), new(int64), new(int64)}
	attempted := false
	for _, a := range t.Attempts {
		if a.Status == "not_started" || t.Config.Providers[a.Provider].Kind == "chatgpt" {
			continue
		}
		attempted = true
		u := a.Usage
		if u.Scope == "thread_total" {
			u.Input, u.Uncached, u.Output = nil, nil, nil
		}
		for i, value := range []*int64{u.Input, u.Uncached, u.Output, u.ModelResponses} {
			if value == nil {
				fields[i] = nil
			} else if fields[i] != nil {
				*fields[i] += *value
			}
		}
	}
	if !attempted {
		clear(fields)
	}
	return fields
}

func median(values []int64) *float64 {
	if len(values) == 0 {
		return nil
	}
	slices.Sort(values)
	mid := len(values) / 2
	value := float64(values[mid])
	if len(values)%2 == 0 {
		value = (value + float64(values[mid-1])) / 2
	}
	return &value
}

func proportion(n, d int) *float64 {
	if d == 0 {
		return nil
	}
	value := float64(n) / float64(d)
	return &value
}

func statsCommand(state stateCommand) *cobra.Command {
	return &cobra.Command{Use: "stats", Short: "Measured task outcomes and workflow usage", Args: cobra.NoArgs,
		RunE: state(func(cmd *cobra.Command, _ []string, e workflow.Engine) error {
			tasks, err := e.Store.List()
			if err != nil {
				return err
			}
			return printJSON(cmd.OutOrStdout(), aggregateStats(tasks))
		})}
}

func aggregateStats(tasks []domain.Task) map[string]any {
	type bucket struct {
		tasks, finished, successful, reviewed, accepted, escalated int
		samples                                                    [5][]int64
	}
	modes := map[domain.ExecutionMode]*bucket{}
	reasons := map[string]int{}
	var rows []map[string]any
	native, routed := 0, 0
	keys := []string{"input", "uncached_input", "output", "model_responses", "wall_ms"}
	for _, t := range tasks {
		mode := domain.ExecutionMode("legacy")
		var turn domain.Turn
		if len(t.Turns) > 0 {
			turn = t.Turns[0]
			if turn.Mode != "" {
				mode = turn.Mode
				routed++
			}
		}
		if mode == domain.ExecutionNative {
			native++
		}
		b := modes[mode]
		if b == nil {
			b = &bucket{}
			modes[mode] = b
		}
		b.tasks++
		if t.Terminal() {
			b.finished++
		}
		if t.State == "completed" && !t.VerificationUnavailable() {
			b.successful++
		}
		decision := ""
		if len(t.Decisions) > 0 {
			last := t.Decisions[len(t.Decisions)-1]
			if last.Turn == len(t.Turns) {
				decision = last.Outcome
				b.reviewed++
				if decision == "accepted" {
					b.accepted++
				}
			}
		}
		escalations := len(t.Escalations)
		requests, repairs := 0, taskMetrics(t).Repairs
		if t.Native != nil {
			requests, repairs = t.Native.ContextRequests, repairs+t.Native.Repairs
			if t.Native.Escalated && escalations == 0 {
				escalations++
			}
		}
		if escalations > 0 {
			b.escalated++
		}
		if turn.Eligibility != nil && !turn.Eligibility.Eligible {
			for _, reason := range turn.Eligibility.Reasons {
				reasons[reason]++
			}
		}
		var duration *int64
		if !t.ExecutionStarted.IsZero() && t.FinishedAt.After(t.ExecutionStarted) {
			value := workflow.ExecutionElapsed(&t, t.FinishedAt).Milliseconds()
			duration = &value
		}
		measured := map[string]*int64{}
		for i, value := range append(actualTaskUsage(t), duration) {
			measured[keys[i]] = value
			if value != nil {
				b.samples[i] = append(b.samples[i], *value)
			}
		}
		var before, after *domain.Quota
		if len(t.Attempts) > 0 {
			before = t.Attempts[0].QuotaBefore
			after = t.Attempts[len(t.Attempts)-1].QuotaAfter
		}
		rows = append(rows, map[string]any{"task": t.ID, "mode": mode, "reason": turn.Reason, "eligibility": turn.Eligibility,
			"state": t.State, "decision": decision, "repairs": repairs, "context_requests": requests, "escalations": escalations,
			"observed": measured, "quota_before": before, "quota_after": after})
	}
	groups := map[domain.ExecutionMode]map[string]any{}
	for mode, b := range modes {
		g := map[string]any{"tasks": b.tasks, "finished": b.finished, "successful": b.successful,
			"success_rate_finished": proportion(b.successful, b.finished), "reviewed": b.reviewed,
			"acceptance_rate_reviewed": proportion(b.accepted, b.reviewed), "acceptance_rate_completed": proportion(b.accepted, b.successful),
			"escalation_rate": proportion(b.escalated, b.tasks)}
		for i, key := range keys {
			g["median_"+key] = median(b.samples[i])
			g["samples_"+key] = len(b.samples[i])
		}
		groups[mode] = g
	}
	return map[string]any{"tasks": rows, "by_mode": groups, "native_share_of_routed_tasks": proportion(native, routed),
		"routed_tasks": routed, "cohort": "initial route per task", "native_rejections": reasons}
}

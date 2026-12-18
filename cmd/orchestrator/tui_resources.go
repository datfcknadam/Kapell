package main

import (
	"context"
	"fmt"
	"maps"
	"slices"
	"strings"
	"time"

	tea "github.com/charmbracelet/bubbletea"
	"kapell/internal/domain"
	"kapell/internal/providers"
	"kapell/internal/storage"
	"kapell/internal/workflow"
)

const quotaTTL = 2 * time.Minute

type resourceUpdate struct {
	quotas  map[string]domain.Quota
	history []storage.ModelStats
}

func (m *conversation) periodicResources() tea.Cmd {
	interval := quotaTTL
	if m.resourceFailed {
		interval *= 2
	}
	if time.Since(m.resourceChecked) >= interval {
		return m.refreshResources()
	}
	return nil
}

func (m *conversation) refreshResources() tea.Cmd {
	if m.resourcePending {
		return nil
	}
	m.resourcePending = true
	ctx, e, config, id := m.ctx, m.engine, m.task.Config.Providers, m.task.ID
	policy, explicit, history := m.policy, m.explicit, m.panel == "/usage"
	return func() tea.Msg {
		if len(config) == 0 {
			cfg, _ := readAutoConfig(policy, explicit)
			config = cfg.Providers
		}
		registry, _ := providers.RegistryWithState(config, e.Dir)
		result := resourceUpdate{quotas: make(map[string]domain.Quota)}
		probe, cancel := context.WithTimeout(ctx, 4*time.Second)
		defer cancel()
		for _, name := range slices.Sorted(maps.Keys(registry)) {
			result.quotas[name] = registry[name].Quota(probe)
		}
		if history && e.Store != nil {
			result.history, _ = e.Store.History(id)
		}
		return result
	}
}

func (m *conversation) observeQuota(provider string, q *domain.Quota) {
	if q == nil || q.ObservedAt.IsZero() {
		return
	}
	if m.quotas == nil {
		m.quotas = make(map[string]domain.Quota)
	}
	if !q.ObservedAt.Before(m.quotas[provider].ObservedAt) {
		m.quotas[provider] = *q
	}
}

func (m *conversation) remaining(n int, width int) string {
	n = max(0, min(100, n))
	value := fmt.Sprintf("%d%%", n)
	switch {
	case n < m.quotaLow:
		value += " LOW"
	case n < m.quotaWarning:
		value += " WARN"
	}
	if width >= 118 {
		filled := (n + 5) / 10
		value += " [" + strings.Repeat("█", filled) + strings.Repeat("░", 10-filled) + "]"
	}
	return value
}

func quotaLabel(name string, w domain.QuotaWindow) string {
	if bucket, key, extra := strings.Cut(name, "/"); extra {
		return bucket + " " + quotaLabel(key, w)
	}
	switch w.WindowMinutes {
	case 300:
		return "5h"
	case 10080:
		return "Week"
	}
	return name
}

func (m *conversation) quotaValue(q domain.Quota, w domain.QuotaWindow, width int) string {
	if w.UsedPercent == nil || q.ObservedAt.IsZero() {
		return "N/A"
	}
	value := m.remaining(100-*w.UsedPercent, width)
	if time.Since(q.ObservedAt) > quotaTTL || (!w.ResetsAt.IsZero() && !w.ResetsAt.After(time.Now())) {
		value += " stale"
	}
	return value
}

func (m *conversation) resourceBar(width int) string {
	// Codex subscription windows are independently reported. Never combine
	// observations from unrelated providers or infer windows from token usage.
	provider := "codex"
	if a := m.currentAttempt(); a != nil && len(m.quotas[a.Provider].Windows) > 0 {
		provider = a.Provider
	}
	q := m.quotas[provider]
	short, week := "N/A", "N/A"
	for _, key := range []string{"primary", "secondary"} {
		w, ok := q.Windows[key]
		if !ok {
			continue
		}
		switch w.WindowMinutes {
		case 300:
			short = m.quotaValue(q, w, width)
		case 10080:
			week = m.quotaValue(q, w, width)
		}
	}
	contextLeft := "N/A"
	if a := m.currentAttempt(); a != nil && a.Context != nil && a.Context.Window > 0 {
		contextLeft = m.remaining(int(100*max(0, a.Context.Window-a.Context.Used)/a.Context.Window), width)
		if !a.LastProviderEvent.IsZero() && time.Since(a.LastProviderEvent) > quotaTTL && a.Status == "running" {
			contextLeft += " stale"
		}
	}
	label := provider
	if provider == "codex" {
		label = "Codex"
	}
	return fmt.Sprintf("%s 5h %s · Week %s · Context %s", label, short, week, contextLeft)
}

func (m *conversation) budgetBar() string {
	left := "N/A"
	if maxTurns := m.task.Config.Resources.MaxTurns; maxTurns > 0 {
		turns, _ := workflow.ResourceCounts(&m.task)
		left = m.remaining(100*max(0, maxTurns-turns)/maxTurns, 0)
	}
	text := "Calls left " + left
	if maxSeconds := m.task.Config.Resources.MaxSeconds; maxSeconds > 0 && !m.task.ExecutionStarted.IsZero() {
		end := time.Now()
		if m.task.Terminal() {
			end = taskEndedAt(m.task)
		}
		remaining := max(0, time.Duration(maxSeconds)*time.Second-end.Sub(m.task.ExecutionStarted))
		text += " · Time left " + remaining.Truncate(time.Second).String()
	}
	return text
}

func (m *conversation) tokenBar() string {
	var total usageSum
	partial := false
	for _, turn := range m.task.Turns {
		if turn.Classification != nil {
			u := turn.Classification.Usage
			total.add(u)
			if turn.Classification.Requested && (u.Input == nil || u.Output == nil) {
				partial = true
			}
		}
	}
	for _, a := range m.task.Attempts {
		u := a.Usage
		total.add(u)
		if u.Scope == "thread_total" || u.Input == nil || u.Output == nil {
			partial = true
		}
	}
	value := func(n int64, known bool) string {
		if !known {
			return "N/A"
		}
		if n >= 1000 {
			return fmt.Sprintf("%.1fk", float64(n)/1000)
		}
		return fmt.Sprint(n)
	}
	text := fmt.Sprintf("Tokens ↑ %s ↓ %s", value(total.input, total.in), value(total.output, total.out))
	if partial && (total.in || total.out) {
		text += " · partial"
	}
	return text
}

type usageSum struct {
	input, output, cached int64
	in, out, cache        bool
}

func (s *usageSum) add(u domain.Usage) {
	if u.Scope == "thread_total" {
		return
	}
	if u.Input != nil {
		s.input += *u.Input
		s.in = true
	}
	if u.Output != nil {
		s.output += *u.Output
		s.out = true
	}
	if u.Cached != nil {
		s.cached += *u.Cached
		s.cache = true
	}
}

func (s usageSum) String() string {
	value := func(n int64, available bool) string {
		if !available {
			return "N/A"
		}
		return fmt.Sprint(n)
	}
	return fmt.Sprintf("input %s · output %s · cached %s · total %s",
		value(s.input, s.in), value(s.output, s.out), value(s.cached, s.cache), value(s.input+s.output, s.in && s.out))
}

func (m *conversation) usage() string {
	var b strings.Builder
	fmt.Fprintln(&b, "Provider quota remaining")
	if len(m.quotas) == 0 {
		fmt.Fprintln(&b, "N/A")
	}
	for _, name := range slices.Sorted(maps.Keys(m.quotas)) {
		q := m.quotas[name]
		if len(q.Windows) == 0 {
			fmt.Fprintln(&b, name+" · N/A")
			continue
		}
		for _, key := range slices.Sorted(maps.Keys(q.Windows)) {
			w := q.Windows[key]
			reset := "reset N/A"
			if !w.ResetsAt.IsZero() {
				reset = "resets " + w.ResetsAt.Local().Format(time.RFC3339)
			}
			fmt.Fprintf(&b, "%s · %s · %s · %s\n", name, quotaLabel(key, w), m.quotaValue(q, w, 0), reset)
		}
		fmt.Fprintf(&b, "  Provider-reported · %s · %s · observed %s\n", q.Scope, q.Source, q.ObservedAt.Local().Format(time.RFC3339))
	}
	fmt.Fprintln(&b, "\nModel context")
	if a := m.currentAttempt(); a != nil && a.Context != nil {
		reserve := "N/A"
		for _, model := range m.task.Config.Providers[a.Provider].Models {
			if model.ID == a.Model && model.MaxOutput > 0 {
				reserve = fmt.Sprintf("%d configured", model.MaxOutput)
				break
			}
		}
		fmt.Fprintf(&b, "%d / %d tokens · %d remaining · response reserve %s\n", a.Context.Used, a.Context.Window, max(0, a.Context.Window-a.Context.Used), reserve)
	} else {
		fmt.Fprintln(&b, "N/A · response reserve N/A")
	}
	fmt.Fprintln(&b, "\nTask budget")
	budget := m.task.Config.Resources
	if budget.MaxSeconds > 0 {
		left := time.Duration(budget.MaxSeconds) * time.Second
		if !m.task.ExecutionStarted.IsZero() {
			now := time.Now()
			if m.task.Terminal() {
				now = taskEndedAt(m.task)
			}
			left = max(0, left-now.Sub(m.task.ExecutionStarted))
		}
		fmt.Fprintf(&b, "Time %s remaining of %ds\n", left.Round(time.Second), budget.MaxSeconds)
	} else {
		fmt.Fprintln(&b, "Time N/A")
	}
	if budget.MaxTurns > 0 {
		turns, _ := workflow.ResourceCounts(&m.task)
		fmt.Fprintf(&b, "Calls %d remaining of %d\n", max(0, budget.MaxTurns-turns), budget.MaxTurns)
	} else {
		fmt.Fprintln(&b, "Calls N/A")
	}
	fmt.Fprintln(&b, "Token budget N/A")
	var classifier, execution, verification, total, session usageSum
	for _, turn := range m.task.Turns {
		if turn.Classification != nil {
			u := turn.Classification.Usage
			classifier.add(u)
			total.add(u)
			if turnIndex := turn.Start; turnIndex >= m.sessionStep {
				session.add(u)
			}
		}
	}
	for i, a := range m.task.Attempts {
		u := a.Usage
		total.add(u)
		if a.Step >= 0 && a.Step < len(m.task.Config.Workflow) {
			switch m.task.Config.Workflow[a.Step].Role {
			case "tester", "reviewer":
				verification.add(u)
			default:
				execution.add(u)
			}
		}
		if i >= m.sessionAttempt {
			session.add(u)
		}
	}
	fmt.Fprintf(&b, "\nObserved tokens · partial when usage is unavailable\nTask  %s\nSession  %s\nClassifier  %s\nExecution  %s\nVerification  %s\n", total, session, classifier, execution, verification)
	if len(m.usageHistory) > 0 {
		fmt.Fprintln(&b, "\nHistorical calls in other tasks")
	}
	for _, h := range m.usageHistory {
		fmt.Fprintf(&b, "%s · %s · %d passed / %d failed · avg %d ms\n", h.Provider, h.Model, h.Success, h.Failure, h.LatencyMS)
	}
	return b.String()
}

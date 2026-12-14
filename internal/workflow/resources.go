package workflow

import (
	"context"
	"errors"
	"fmt"
	"time"

	"kapell/internal/domain"
)

var errTaskTimeBudget = errors.New("task time budget exhausted; increase resources.max_seconds to continue")

func defaultResources() domain.ResourceBudget {
	repairs := 1
	return domain.ResourceBudget{MaxTurns: 6, MaxRepairs: &repairs, MaxSeconds: 900, MaxEffort: "medium"}
}

func executionContext(ctx context.Context, b domain.ResourceBudget, started time.Time) (context.Context, context.CancelFunc) {
	if b.MaxSeconds > 0 {
		return context.WithDeadlineCause(ctx, started.Add(time.Duration(b.MaxSeconds)*time.Second), errTaskTimeBudget)
	}
	return context.WithCancel(ctx)
}

func resourceGate(t *domain.Task, step domain.Step) string {
	b := t.Config.Resources
	if b.MaxTurns == 0 && (b.MaxRepairs == nil || step.Role != "fixer") {
		return ""
	}
	turns, repairs := resourceCounts(t)
	if b.MaxTurns > 0 && turns >= b.MaxTurns {
		return fmt.Sprintf("provider turn budget exhausted (%d); increase resources.max_turns to continue", b.MaxTurns)
	}
	if b.MaxRepairs != nil && step.Role == "fixer" && repairs >= *b.MaxRepairs {
		return fmt.Sprintf("repair budget exhausted (%d); increase resources.max_repairs to continue", *b.MaxRepairs)
	}
	return ""
}

func reportedOutsidePolicy(response domain.Response, resources domain.ResourceBudget, policy domain.RoutingPolicy, automatic bool) bool {
	model, effort := response.Model, response.Effort
	return (model != "" && (!resources.AllowsModel(model) || automatic && domain.IsAstra(model))) ||
		(resources.MaxEffort != "" && effort != "" &&
			(domain.AutomaticEffortLevel(effort) < 0 || domain.AutomaticEffortLevel(effort) > resources.Routing(policy).EffortLimit()))
}

func resourceCounts(t *domain.Task) (turns, repairs int) {
	for _, turn := range t.Turns {
		if turn.Classification != nil && turn.Classification.Requested {
			turns++
		}
	}
	for _, a := range t.Attempts {
		if a.Status == "not_started" || t.Config.Providers[a.Provider].Kind == "chatgpt" {
			continue
		}
		turns++
		if t.Config.Workflow[a.Step].Role == "fixer" {
			repairs++
		}
	}
	return
}

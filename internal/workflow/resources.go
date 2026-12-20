package workflow

import (
	"context"
	"errors"
	"fmt"
	"reflect"
	"strings"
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

// ExecutionElapsed measures cumulative execution time. BudgetStarted is the
// effective start after excluding time spent between executions.
func ExecutionElapsed(t *domain.Task, now time.Time) time.Duration {
	if !t.BudgetStarted.IsZero() {
		if !t.BudgetPaused.IsZero() {
			now = t.BudgetPaused
		}
		return max(0, now.Sub(t.BudgetStarted))
	}
	return legacyExecutionElapsed(t, now)
}

// Earlier tasks recorded wall time across completed conversation turns.
// Recover known idle intervals from the persisted workflow boundary events.
func legacyExecutionElapsed(t *domain.Task, now time.Time) time.Duration {
	if t.ExecutionStarted.IsZero() {
		return 0
	}
	if !t.FinishedAt.IsZero() {
		now = t.FinishedAt
	} else if t.Terminal() {
		now = t.ExecutionStarted
		for _, a := range t.Attempts {
			end := a.Started.Add(time.Duration(a.DurationMS) * time.Millisecond)
			if end.After(now) {
				now = end
			}
		}
		for _, ev := range t.Events {
			if ev.At.After(now) {
				now = ev.At
			}
		}
	} else if strings.HasPrefix(t.State, "waiting_for_") && t.Message != "" {
		for i := len(t.Events) - 1; i >= 0; i-- {
			if t.Events[i].Message == t.Message {
				now = t.Events[i].At
				break
			}
		}
	}
	elapsed := now.Sub(t.ExecutionStarted)
	var finished, currentStarted time.Time
	turn := 0
	for _, ev := range t.Events {
		if ev.At.After(now) {
			break
		}
		if strings.HasPrefix(ev.Message, "automatic workflow:") {
			currentStarted = ev.At
			if !finished.IsZero() && turn < len(t.Turns) {
				var classified time.Duration
				if c := t.Turns[turn].Classification; c != nil && c.Requested {
					classified = time.Duration(c.LatencyMS) * time.Millisecond
				}
				elapsed -= max(0, ev.At.Sub(finished)-classified)
				finished = time.Time{}
			}
			turn++
		} else if ev.Message == "workflow completed" {
			finished = ev.At
		}
	}
	// A legacy turn stopped at the budget gate without an execution attempt.
	// Subsequent identical budget-gate events only record idle retries.
	if t.Automatic && len(t.Turns) > 1 && t.State == "waiting_for_budget" && t.Message == errTaskTimeBudget.Error() && !currentStarted.IsZero() {
		hasWork := false
		for _, a := range t.Attempts {
			if a.Step >= turnStart(t) {
				hasWork = true
				break
			}
		}
		for step := range t.Results {
			if step >= turnStart(t) {
				hasWork = true
				break
			}
		}
		if !hasWork {
			for _, ev := range t.Events {
				if !ev.At.Before(currentStarted) && ev.Message == t.Message {
					elapsed -= max(0, now.Sub(ev.At))
					break
				}
			}
		}
	}
	return max(0, elapsed)
}

func startTimeBudget(t *domain.Task, now time.Time) {
	elapsed := ExecutionElapsed(t, now)
	t.BudgetStarted, t.BudgetPaused = now.Add(-elapsed), time.Time{}
	if t.ExecutionStarted.IsZero() {
		t.ExecutionStarted = now
	}
}

func pauseTimeBudget(t *domain.Task, now time.Time) {
	if !t.BudgetStarted.IsZero() && t.BudgetPaused.IsZero() {
		t.BudgetPaused = now
	}
}

func resourceGate(t *domain.Task, step domain.Step) string {
	b := t.Config.Resources
	if b.MaxTurns == 0 && (b.MaxRepairs == nil || step.Role != "fixer") {
		return ""
	}
	turns, repairs := CurrentResourceCounts(t)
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

// CurrentExecutionElapsed and CurrentResourceCounts enforce the budget for
// the current request while the conversation totals remain available for usage.
func CurrentExecutionElapsed(t *domain.Task, now time.Time) time.Duration {
	elapsed := ExecutionElapsed(t, now)
	if turn := currentTurn(t); turn != nil && turn.FreshBudget {
		elapsed -= turn.PriorExecution
	}
	return max(0, elapsed)
}

func CurrentResourceCounts(t *domain.Task) (turns, repairs int) {
	if turn := currentTurn(t); turn != nil && turn.FreshBudget {
		return resourceCounts(t, len(t.Turns)-1, turn.Start)
	}
	return ResourceCounts(t)
}

func ResourceCounts(t *domain.Task) (turns, repairs int) {
	return resourceCounts(t, 0, 0)
}

func resourceCounts(t *domain.Task, firstTurn, firstStep int) (turns, repairs int) {
	for _, turn := range t.Turns[firstTurn:] {
		if turn.Classification != nil && turn.Classification.Requested {
			turns++
		}
		if turn.Native != nil {
			repairs += turn.Native.Repairs
		}
	}
	if t.Native != nil {
		repairs += t.Native.Repairs
	}
	for _, a := range t.Attempts {
		if a.Step < firstStep || a.Status == "not_started" || t.Config.Providers[a.Provider].Kind == "chatgpt" {
			continue
		}
		turns++
		if t.Config.Workflow[a.Step].Role == "fixer" {
			repairs++
		}
	}
	return
}

// SetResourceBudget updates an idle task without dispatching a provider call.
func (e Engine) SetResourceBudget(id string, expected, budget domain.ResourceBudget) (domain.Task, error) {
	if err := budget.Validate(); err != nil {
		return domain.Task{}, err
	}
	owner := uuid()
	if err := e.Store.Claim(id, owner); err != nil {
		return domain.Task{}, err
	}
	defer e.Store.Release(id, owner)
	t, err := e.Store.Get(id)
	if err != nil {
		return t, err
	}
	if !reflect.DeepEqual(t.Config.Resources, expected) {
		return t, errors.New("task limits changed; reopen settings")
	}
	if !t.Automatic && t.Terminal() && t.State != "completed" {
		return t, errors.New("task has already finished")
	}
	t.Config.Resources = budget
	e.log(&t, "updated task resources")
	return t, e.Store.Save(&t, owner)
}

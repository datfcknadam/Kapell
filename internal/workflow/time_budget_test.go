package workflow

import (
	"strings"
	"testing"
	"time"

	"kapell/internal/domain"
)

func TestActiveTimeBudgetSurvivesIdleConversation(t *testing.T) {
	e, _ := setup(t)
	calls := 0
	plan := testPlanProvider{run: func(domain.Request) (domain.Response, error) { calls++; return domain.Response{Text: "OK"}, nil }}
	e.registry = func(map[string]domain.ProviderConfig, string) (map[string]domain.Provider, error) {
		return map[string]domain.Provider{chatGPTPlan: plan}, nil
	}
	cfg := domain.Config{ContextBytes: 8192, Resources: domain.ResourceBudget{MaxSeconds: 30}, Routing: domain.RoutingPolicy{Classifier: domain.ClassifierConfig{Mode: "off"}}}
	task, err := e.NewAuto(t.Context(), ".", "Reply with exactly OK", cfg, ModelOverride{})
	if err != nil {
		t.Fatal(err)
	}
	// Prepared plans and completed conversations may sit idle for hours.
	age := func(task *domain.Task) {
		t.Helper()
		task.BudgetStarted = task.BudgetStarted.Add(-5 * time.Hour)
		task.BudgetPaused = task.BudgetPaused.Add(-5 * time.Hour)
		if err := e.Store.Claim(task.ID, "test-clock"); err != nil {
			t.Fatal(err)
		}
		if err := e.Store.Save(task, "test-clock"); err != nil {
			t.Fatal(err)
		}
		if err := e.Store.Release(task.ID, "test-clock"); err != nil {
			t.Fatal(err)
		}
	}
	age(&task)
	task, err = e.Run(t.Context(), task.ID, Options{})
	if err != nil || task.State != "completed" || calls != 1 || task.BudgetPaused.IsZero() {
		t.Fatalf("prepared: state=%s calls=%d err=%v", task.State, calls, err)
	}
	spent := ExecutionElapsed(&task, time.Now())
	age(&task)
	task, err = e.Run(t.Context(), task.ID, Options{FollowUp: "Reply with exactly YES"})
	if err != nil || task.State != "completed" || calls != 2 || task.Config.Resources.MaxSeconds != 30 || ExecutionElapsed(&task, time.Now()) < spent || ExecutionElapsed(&task, time.Now()) > 30*time.Second {
		t.Fatalf("follow-up: state=%s calls=%d elapsed=%v err=%v", task.State, calls, ExecutionElapsed(&task, time.Now()), err)
	}
}

func TestLegacyTimeBudgetRecoversCompletedTurnIdleGap(t *testing.T) {
	now := time.Now()
	start := now.Add(-5 * time.Hour)
	turnStartTime := now.Add(-time.Minute)
	task := domain.Task{Automatic: true, State: "waiting_for_budget", Message: errTaskTimeBudget.Error(), ExecutionStarted: start,
		Config:   domain.Config{Resources: domain.ResourceBudget{MaxSeconds: 10800}},
		Turns:    []domain.Turn{{Start: 0, Objective: "previous", Kind: "text"}, {Start: 1, Objective: "continue", Kind: "code_editing"}},
		Attempts: []domain.Attempt{{Step: 0, Status: "succeeded"}}, Results: map[int]domain.Result{0: {Passed: true}},
		Events: []domain.Event{{At: start, Message: "automatic workflow: text"}, {At: start.Add(28 * time.Second), Message: "workflow completed"}, {At: turnStartTime, Message: "automatic workflow: code_editing"}, {At: turnStartTime.Add(time.Millisecond), Message: errTaskTimeBudget.Error()}, {At: now, Message: errTaskTimeBudget.Error()}}}
	spent := ExecutionElapsed(&task, now)
	if spent < 28*time.Second || spent > 29*time.Second {
		t.Fatalf("legacy active time=%v", spent)
	}
	startTimeBudget(&task, now)
	if !task.ExecutionStarted.Equal(start) || task.Config.Resources.MaxSeconds != 10800 || ExecutionElapsed(&task, now) != spent {
		t.Fatalf("budget migration: %+v", task)
	}
}

func TestNewRequestContinuesAfterExhaustedResources(t *testing.T) {
	e, _ := setup(t)
	calls := 0
	plan := testPlanProvider{run: func(r domain.Request) (domain.Response, error) {
		calls++
		if calls == 2 && !strings.Contains(r.Prompt, "resource") {
			t.Error("previous error missing from follow-up context")
		}
		return domain.Response{Text: "OK"}, nil
	}}
	e.registry = func(map[string]domain.ProviderConfig, string) (map[string]domain.Provider, error) {
		return map[string]domain.Provider{chatGPTPlan: plan}, nil
	}
	cfg := domain.Config{ContextBytes: 8192, Resources: domain.ResourceBudget{MaxTurns: 1, MaxSeconds: 30}, Routing: domain.RoutingPolicy{Classifier: domain.ClassifierConfig{Mode: "off"}}}
	task, err := e.NewAuto(t.Context(), ".", "Reply with exactly OK", cfg, ModelOverride{})
	if err != nil {
		t.Fatal(err)
	}
	task, err = e.Run(t.Context(), task.ID, Options{})
	if err != nil || task.State != "completed" {
		t.Fatalf("first request: %s %v", task.State, err)
	}
	task.State, task.Message = "waiting_for_budget", "resource budget exhausted"
	task.BudgetStarted = task.BudgetPaused.Add(-time.Minute)
	if err := e.Store.Claim(task.ID, "fixture"); err != nil {
		t.Fatal(err)
	}
	if err := e.Store.Save(&task, "fixture"); err != nil {
		t.Fatal(err)
	}
	if err := e.Store.Release(task.ID, "fixture"); err != nil {
		t.Fatal(err)
	}
	id := task.ID
	task, err = e.Run(t.Context(), id, Options{FollowUp: "Reply with exactly NEXT"})
	used, _ := ResourceCounts(&task)
	current, _ := CurrentResourceCounts(&task)
	if err != nil || task.ID != id || task.State != "completed" || calls != 2 || used != 2 || current != 1 || CurrentExecutionElapsed(&task, time.Now()) > 30*time.Second || ExecutionElapsed(&task, time.Now()) < time.Minute {
		t.Fatalf("follow-up: state=%s calls=%d total=%d current=%d err=%v", task.State, calls, used, current, err)
	}
}

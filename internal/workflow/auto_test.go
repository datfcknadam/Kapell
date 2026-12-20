package workflow

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"kapell/internal/domain"
)

func TestAutomaticStageSelection(t *testing.T) {
	for _, tc := range []struct {
		prompt string
		roles  []string
	}{
		{"What is a Go interface?", []string{"analyst"}},
		{"Classify this test case as pass or fail.", []string{"analyst"}},
		{"Summarize the fix in this report.", []string{"analyst"}},
		{"Explain the architecture of value.go", []string{"analyst"}},
		{"Fix Clamp in value.go.", []string{"implementer", "tester", "fixer", "tester"}},
		{"Fix the compile error in value.go.", []string{"tester", "fixer", "tester"}},
		{"Implement a multi-file change.", []string{"planner", "implementer", "tester", "fixer", "tester"}},
		{"Implement a database migration.", []string{"planner", "implementer", "tester", "reviewer", "fixer", "tester", "reviewer"}},
	} {
		_, _, steps := autoSteps(tc.prompt, ModelOverride{})
		var roles []string
		for _, step := range steps {
			roles = append(roles, step.Role)
		}
		if !slices.Equal(roles, tc.roles) {
			t.Errorf("%q: roles %v, want %v", tc.prompt, roles, tc.roles)
		}
	}
}

func TestAutomaticConversationAndHandoff(t *testing.T) {
	e, repo := setup(t)
	ctx := context.Background()
	var roles []string
	plan := &testPlanProvider{run: func(r domain.Request) (domain.Response, error) {
		roles = append(roles, r.Role)
		wantModel, wantEffort := domain.GPT62Sol, "medium"
		if r.Role == "analyst" && !strings.Contains(r.Prompt, "multi-file") {
			wantModel, wantEffort = domain.GPT6Luna, "low"
		}
		if r.Model != wantModel || r.Effort != wantEffort {
			t.Errorf("%s model and effort = %s/%s; want %s/%s", r.Role, r.Model, r.Effort, wantModel, wantEffort)
		}
		switch r.Role {
		case "analyst":

			if strings.Contains(r.Prompt, "SECOND_QUESTION") {
				if !strings.Contains(r.Prompt, "FIRST_QUESTION") || !strings.Contains(r.Prompt, "FIRST_ANSWER") {
					t.Errorf("missing conversational handoff: %q", r.Prompt)
				}
				return domain.Response{Text: "SECOND_ANSWER"}, nil
			}

			return domain.Response{Text: "FIRST_ANSWER"}, nil
		case "planner":
			if !strings.Contains(r.Prompt, "multi-file repair exercise") {
				t.Error("objective did not reach planning")
			}
			return domain.Response{Text: "BUILD_PLAN"}, nil
		case "reviewer":
			if !strings.Contains(r.Prompt, "BUILD_PLAN") || !strings.Contains(r.Prompt, "CHECK_PASSED") {
				t.Error("review has no plan or test result")
			}
			if strings.Contains(r.Prompt, "+first") {
				return domain.Response{Text: "CHANGE_TO_FINAL\nVERDICT: FAIL"}, nil
			}
			if !strings.Contains(r.Prompt, "+final") {
				t.Error("final diff missing")
			}
			return domain.Response{Text: "VERDICT: PASS"}, nil
		}
		return domain.Response{}, nil
	}}
	coder := &testPlanProvider{caps: domain.Capabilities{Filesystem: true, Commands: true, Write: true}, run: func(r domain.Request) (domain.Response, error) {
		roles = append(roles, r.Role)
		if r.Model != domain.GPT62Sol || r.Effort != "medium" {
			t.Errorf("%s model and effort = %s/%s", r.Role, r.Model, r.Effort)
		}
		want := "first"
		if r.Role == "fixer" {
			want = "final"
			if !strings.Contains(r.Prompt, "CHANGE_TO_FINAL") {
				t.Error("review feedback did not reach fixer")
			}
		} else if !strings.Contains(r.Prompt, "BUILD_PLAN") {
			t.Error("plan did not reach implementation")
		}
		return domain.Response{Text: "changed"}, os.WriteFile(filepath.Join(r.Directory, "tracked.txt"), []byte(want+"\n"), 0600)
	}}
	e.registry = func(map[string]domain.ProviderConfig, string) (map[string]domain.Provider, error) {
		return map[string]domain.Provider{chatGPTPlan: plan, "codex": coder}, nil
	}
	cfg := domain.Config{Resources: domain.ResourceBudget{MaxTurns: 8}, ContextBytes: 8192, Checks: [][]string{{"sh", "-c", "grep -Eq '^(first|final)$' tracked.txt && echo CHECK_PASSED"}}}
	task, err := e.NewAuto(ctx, repo, "What is FIRST_QUESTION?", cfg, ModelOverride{})
	if err != nil {
		t.Fatal(err)
	}
	id := task.ID
	for _, follow := range []string{"", "What about SECOND_QUESTION?", "Implement a multi-file repair exercise with independent review."} {
		task, err = e.Run(ctx, id, Options{FollowUp: follow})
		if err != nil || task.State != "completed" || task.ID != id {
			t.Fatalf("turn %q: state=%s message=%s err=%v", follow, task.State, task.Message, err)
		}
	}
	if len(task.Turns) != 3 || len(task.Attempts) != 7 || task.Worktree == "" {
		t.Fatalf("missing persisted conversation: turns=%d calls=%d worktree=%s", len(task.Turns), len(task.Attempts), task.Worktree)
	}
	if !slices.Equal(roles, []string{"analyst", "analyst", "planner", "implementer", "reviewer", "fixer", "reviewer"}) {
		t.Errorf("unexpected remote calls: %v", roles)
	}
}

func TestSharedLimitBlocksBothSubscriptionRoutes(t *testing.T) {
	e, repo := setup(t)
	ctx := t.Context()
	var requests int
	p := testPlanProvider{caps: domain.Capabilities{QuotaGroup: "chatgpt-plan-responses"}, run: func(domain.Request) (domain.Response, error) {
		requests++
		return domain.Response{}, domain.LimitError{Shared: true}
	}}
	c := testPlanProvider{caps: domain.Capabilities{QuotaGroup: "chatgpt-plan", Write: true, Filesystem: true, Commands: true}, run: func(domain.Request) (domain.Response, error) {
		requests++
		return domain.Response{}, nil
	}}
	e.registry = func(map[string]domain.ProviderConfig, string) (map[string]domain.Provider, error) {
		return map[string]domain.Provider{chatGPTPlan: p, "codex": c}, nil
	}
	cfg := domain.Config{ContextBytes: 8192, Checks: [][]string{{"true"}}}
	for _, request := range []string{"What is a worktree?", "Fix the calculation in value.go."} {
		task, err := e.NewAuto(ctx, repo, request, cfg, ModelOverride{})
		if err != nil {
			t.Fatal(err)
		}
		task, err = e.Run(ctx, task.ID, Options{})
		if err != nil || task.State != "waiting_for_quota" {
			t.Fatalf("quota did not pause task: %s %v", task.State, err)
		}
	}
	if requests != 1 {
		t.Errorf("expected only the triggering request, got %d", requests)
	}
}

func TestAskEconomyAndExplicitOverride(t *testing.T) {
	e, _ := setup(t)
	var calls []domain.Request
	p := &testPlanProvider{run: func(r domain.Request) (domain.Response, error) {
		calls = append(calls, r)
		return domain.Response{Text: "KAPELL_OK", Model: r.Model, Effort: r.Effort}, nil
	}}
	e.registry = func(map[string]domain.ProviderConfig, string) (map[string]domain.Provider, error) {
		return map[string]domain.Provider{chatGPTPlan: p}, nil
	}
	const prompt = "Reply with exactly KAPELL_OK"
	task, err := e.Ask(t.Context(), prompt, "", domain.RoutingPolicy{})
	if err != nil || len(calls) != 1 || calls[0].Model != domain.GPT6Luna || calls[0].Effort != "low" ||
		calls[0].ExplicitModel || task.State != "completed" {
		t.Fatalf("unexpected economy request: %+v %v", calls, err)
	}
	p.models = []domain.Model{{ID: "gpt-6.3-astra", CatalogOrder: 1}}
	quality := domain.RoutingPolicy{Policy: "quality", AllowPremiumModels: true, AllowPremiumFallback: true}
	_, err = e.Ask(t.Context(), prompt, "", quality)
	if err == nil || !strings.Contains(err.Error(), "no permitted ChatGPT model") || len(calls) != 1 {
		t.Fatalf("unexpected automatic fallback: %+v %v", calls, err)
	}
	_, err = e.Ask(t.Context(), prompt, "gpt-6.3-astra", quality)
	if err != nil || len(calls) != 2 || !calls[1].ExplicitModel || calls[1].Model != "gpt-6.3-astra" {
		t.Fatalf("explicit override was lost: %+v %v", calls, err)
	}
}

func TestAutomaticInterruptedWriteContinuesThroughChecksAndRepair(t *testing.T) {
	e, repo := setup(t)
	var roles []string
	coder := testPlanProvider{caps: domain.Capabilities{Filesystem: true, Commands: true, Write: true}, run: func(r domain.Request) (domain.Response, error) {
		roles = append(roles, r.Role)
		if r.Role == "implementer" {
			if err := os.WriteFile(filepath.Join(r.Directory, "tracked.txt"), []byte("partial\n"), 0600); err != nil {
				return domain.Response{}, err
			}
			return domain.Response{}, fmt.Errorf("provider connection closed")
		}
		if r.Role != "fixer" || !strings.Contains(r.Prompt, "provider connection closed") {
			t.Errorf("unexpected repair prompt: %s %s", r.Role, r.Prompt)
		}
		return domain.Response{Text: "repaired"}, os.WriteFile(filepath.Join(r.Directory, "tracked.txt"), []byte("fixed\n"), 0600)
	}}
	e.registry = func(map[string]domain.ProviderConfig, string) (map[string]domain.Provider, error) {
		return map[string]domain.Provider{"codex": coder}, nil
	}
	cfg := domain.Config{ContextBytes: 8192, Checks: [][]string{{"grep", "-qx", "fixed", "tracked.txt"}}, Routing: domain.RoutingPolicy{Classifier: domain.ClassifierConfig{Mode: "off"}}}
	task, err := e.NewAuto(t.Context(), repo, "Update tracked.txt", cfg, ModelOverride{})
	if err != nil {
		t.Fatal(err)
	}
	task, err = e.Run(t.Context(), task.ID, Options{})
	if err != nil || task.State != "completed" || !slices.Equal(roles, []string{"implementer", "fixer"}) || task.Attempts[0].Status != "interrupted_write" || task.Results[1].Passed || !task.Results[3].Passed {
		t.Fatalf("repair: state=%s roles=%v results=%+v err=%v", task.State, roles, task.Results, err)
	}
}

func TestAutomaticContinuationAfterExplicitCancellation(t *testing.T) {
	e, repo := setup(t)
	calls := 0
	plan := testPlanProvider{run: func(domain.Request) (domain.Response, error) {
		calls++
		return domain.Response{Text: "OK"}, nil
	}}
	e.registry = func(map[string]domain.ProviderConfig, string) (map[string]domain.Provider, error) {
		return map[string]domain.Provider{chatGPTPlan: plan}, nil
	}
	cfg := domain.Config{ContextBytes: 8192, Routing: domain.RoutingPolicy{Classifier: domain.ClassifierConfig{Mode: "off"}}}
	task, err := e.NewAuto(t.Context(), repo, "Reply with exactly CANCEL", cfg, ModelOverride{})
	if err != nil {
		t.Fatal(err)
	}
	if err := e.Store.Cancel(task.ID); err != nil {
		t.Fatal(err)
	}
	id := task.ID
	task, err = e.Run(t.Context(), id, Options{})
	if err != nil || task.State != "cancelled" || calls != 0 {
		t.Fatalf("cancel: state=%s calls=%d err=%v", task.State, calls, err)
	}
	budget := task.Config.Resources
	budget.MaxSeconds = 120
	task, err = e.SetResourceBudget(id, task.Config.Resources, budget)
	if err != nil || task.Config.Resources.MaxSeconds != 120 {
		t.Fatalf("edit limits after cancellation: %v", err)
	}
	task, err = e.Run(t.Context(), id, Options{FollowUp: "Reply with exactly OK"})
	if err != nil || task.ID != id || task.State != "completed" || calls != 1 || task.Turns[0].State != "cancelled" {
		t.Fatalf("continue: state=%s calls=%d err=%v", task.State, calls, err)
	}
}

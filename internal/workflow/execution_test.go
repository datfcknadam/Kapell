package workflow

import (
	"context"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"
	"time"

	"kapell/internal/domain"
	"kapell/internal/workspace"
)

const clampFix = "package fixture\n\nfunc Clamp(n int) int { return max(0, n) }\n"

func TestAdaptiveRouteMatrix(t *testing.T) {
	for _, tc := range []struct {
		name, objective         string
		mode                    domain.ExecutionMode
		roles                   []string
		steps                   int
		repair, follow, goCheck bool
	}{
		{name: "short text", objective: "Translate: fix the broken database migration.", mode: domain.ExecutionFast, roles: []string{"analyst"}, steps: 1},
		{name: "Clamp", objective: "Fix Clamp in value.go to return zero for negatives.", mode: domain.ExecutionDirect, roles: []string{"implementer"}, steps: 4, goCheck: true},
		{name: "regression test", objective: "Add a regression test in value_test.go.", mode: domain.ExecutionDirect, roles: []string{"implementer"}, steps: 4},
		{name: "components from Git", objective: "Adjust internal/orders/limit.txt and internal/billing/limit.txt.", mode: domain.ExecutionDeep, roles: []string{"planner", "implementer", "reviewer"}, steps: 7},
		{name: "migration", objective: "Implement a database migration.", mode: domain.ExecutionDeep, roles: []string{"planner", "implementer", "reviewer"}, steps: 7},
		{name: "architecture", objective: "Refactor the architecture of the API.", mode: domain.ExecutionDeep, roles: []string{"planner", "implementer", "reviewer"}, steps: 7},
		{name: "failed local test", objective: "Fix Clamp in value.go.", mode: domain.ExecutionDirect, roles: []string{"implementer", "fixer"}, steps: 4, repair: true, goCheck: true},
		{name: "continuation", objective: "What did you answer earlier?", mode: domain.ExecutionFast, roles: []string{"analyst", "analyst"}, steps: 2, follow: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			e, _ := setup(t)
			repo, err := r13Fixture(t.Context(), e.Dir)
			if err != nil {
				t.Fatal(err)
			}
			for _, name := range []string{"internal/orders/limit.txt", "internal/billing/limit.txt"} {
				path := filepath.Join(repo, name)
				if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(path, []byte("before\n"), 0600); err != nil {
					t.Fatal(err)
				}
			}
			for _, args := range [][]string{{"add", "internal"}, {"-c", "user.name=Fixture", "-c", "user.email=fixture@example.invalid", "commit", "-qm", "components"}} {
				if _, err := workspace.Git(t.Context(), repo, args...); err != nil {
					t.Fatal(err)
				}
			}
			cfg := domain.Config{ContextBytes: 8192, Checks: [][]string{{"git", "diff", "--check"}}}
			if tc.goCheck {
				cfg.Checks = [][]string{{filepath.Join(runtime.GOROOT(), "bin", "go"), "test", "./..."}}
			}
			var roles []string
			plan := testPlanProvider{run: func(r domain.Request) (domain.Response, error) {
				roles = append(roles, r.Role)
				if tc.follow && strings.Contains(r.Prompt, tc.objective) && !strings.Contains(r.Prompt, "Previous answer") {
					t.Error("continuation lost the previous answer")
				}
				return domain.Response{Text: "Previous answer\nVERDICT: PASS"}, nil
			}}
			coder := testPlanProvider{caps: domain.Capabilities{Filesystem: true, Commands: true, Write: true}, run: func(r domain.Request) (domain.Response, error) {
				roles = append(roles, r.Role)
				file, value := "value.go", clampFix
				if tc.repair && r.Role == "implementer" {
					value = "package fixture\n\nfunc Clamp(n int) int { return n + 1 }\n"
				} else if tc.name == "regression test" {
					file, value = "value_test.go", r13Test+"\nfunc TestZero(t *testing.T) {\n\tif Clamp(0) != 0 {\n\t\tt.Fatal(\"zero changed\")\n\t}\n}\n"
				}
				err := os.WriteFile(filepath.Join(r.Directory, file), []byte(value), 0600)
				return domain.Response{Text: "Updated"}, err
			}}
			e.registry = func(map[string]domain.ProviderConfig, string) (map[string]domain.Provider, error) {
				return map[string]domain.Provider{chatGPTPlan: plan, "codex": coder}, nil
			}
			objective := tc.objective
			if tc.follow {
				objective = "What is a closure?"
			}
			task, err := e.NewAuto(t.Context(), repo, objective, cfg, ModelOverride{})
			if err != nil {
				t.Fatal(err)
			}
			id := task.ID
			task, err = e.Run(t.Context(), id, Options{})
			if err == nil && tc.follow {
				task, err = e.Run(t.Context(), id, Options{FollowUp: tc.objective})
			}
			turn := currentTurn(&task)
			if err != nil || task.State != "completed" || task.ID != id || turn == nil || turn.Mode != tc.mode ||
				len(task.Config.Workflow) != tc.steps || !slices.Equal(roles, tc.roles) {
				t.Fatalf("mode=%+v state=%s message=%s steps=%d calls=%v err=%v", turn, task.State, task.Message, len(task.Config.Workflow), roles, err)
			}
			if tc.repair && (len(task.Escalations) != 1 || !strings.Contains(task.Escalations[0].Reason, "failed local check")) {
				t.Fatalf("missing objective escalation: %+v", task.Escalations)
			}
			if tc.repair && (task.Attempts[0].Model != domain.GPT6Sol || task.Attempts[1].Model != domain.GPT62Sol) {
				t.Fatalf("repair did not select the stronger permitted model: %+v", task.Attempts)
			}
			t.Logf("%s · %d scheduled stages · %d provider turns · %s", turn.Mode, tc.steps, len(roles), turn.Reason)
		})
	}
}

func TestAdaptiveBudgetPausesAndResumes(t *testing.T) {
	e, repo := setup(t)
	calls := 0
	impl := testPlanProvider{caps: domain.Capabilities{Filesystem: true, Commands: true, Write: true}, run: func(r domain.Request) (domain.Response, error) {
		calls++
		value := "invalid\n"
		if r.Role == "fixer" {
			value = "fixed\n"
		}
		return domain.Response{}, os.WriteFile(filepath.Join(r.Directory, "tracked.txt"), []byte(value), 0600)
	}}
	e.registry = func(map[string]domain.ProviderConfig, string) (map[string]domain.Provider, error) {
		return map[string]domain.Provider{"codex": impl}, nil
	}
	cfg := domain.Config{ContextBytes: 8192, Resources: domain.ResourceBudget{MaxTurns: 1}, Checks: [][]string{{"grep", "-qx", "fixed", "tracked.txt"}}}
	task, err := e.NewAuto(t.Context(), repo, "Fix tracked.txt.", cfg, ModelOverride{})
	if err != nil {
		t.Fatal(err)
	}
	task, err = e.Run(t.Context(), task.ID, Options{})
	if err != nil || task.State != "waiting_for_budget" || calls != 1 || len(task.Results) != 2 {
		t.Fatalf("budget did not preserve the first write and failed test: %s %d %v", task.State, calls, err)
	}
	task, err = e.Run(t.Context(), task.ID, Options{Resources: &domain.ResourceBudget{MaxTurns: 2}})
	if err != nil || task.State != "completed" || calls != 2 || len(task.Escalations) != 1 {
		t.Fatalf("resume: %s %d %v", task.State, calls, err)
	}
}

func TestTimeBudgetCancelsInferenceAndKeepsState(t *testing.T) {
	e, _ := setup(t)
	calls := 0
	plan := testPlanProvider{run: func(r domain.Request) (domain.Response, error) {
		calls++
		time.Sleep(1100 * time.Millisecond)
		return domain.Response{}, context.DeadlineExceeded
	}}
	e.registry = func(map[string]domain.ProviderConfig, string) (map[string]domain.Provider, error) {
		return map[string]domain.Provider{chatGPTPlan: plan}, nil
	}
	cfg := domain.Config{ContextBytes: 8192, Resources: domain.ResourceBudget{MaxSeconds: 1}}
	task, err := e.NewAuto(t.Context(), ".", "What is a closure?", cfg, ModelOverride{})
	if err != nil {
		t.Fatal(err)
	}
	task, err = e.Run(t.Context(), task.ID, Options{})
	if err != nil || task.State != "waiting_for_budget" || calls != 1 || len(task.Attempts) != 1 || task.Attempts[0].Status != "interrupted" {
		t.Fatalf("time budget not recorded: %s %+v %v", task.State, task.Attempts, err)
	}
}

func TestAdaptiveReviewOnlyAfterScopeExpansion(t *testing.T) {
	e, repo := setup(t)
	var roles []string
	coder := testPlanProvider{caps: domain.Capabilities{Filesystem: true, Commands: true, Write: true}, run: func(r domain.Request) (domain.Response, error) {
		roles = append(roles, r.Role)
		for _, path := range []string{"internal/users/change.txt", "internal/queues/change.txt"} {
			file := filepath.Join(r.Directory, path)
			if err := os.MkdirAll(filepath.Dir(file), 0700); err != nil {
				return domain.Response{}, err
			}
			if err := os.WriteFile(file, []byte("changed\n"), 0600); err != nil {
				return domain.Response{}, err
			}
		}
		return domain.Response{}, nil
	}}
	reviewer := testPlanProvider{run: func(r domain.Request) (domain.Response, error) {
		roles = append(roles, r.Role)
		if !strings.Contains(r.Prompt, "internal/users/change.txt") || !strings.Contains(r.Prompt, "internal/queues/change.txt") {
			t.Error("review did not receive the actual expanded scope")
		}
		return domain.Response{Text: "VERDICT: PASS"}, nil
	}}
	e.registry = func(map[string]domain.ProviderConfig, string) (map[string]domain.Provider, error) {
		return map[string]domain.Provider{"codex": coder, chatGPTPlan: reviewer}, nil
	}
	task, err := e.NewAuto(t.Context(), repo, "Fix the calculation in tracked.txt.", domain.Config{ContextBytes: 8192, Checks: [][]string{{"true"}}}, ModelOverride{})
	if err != nil || currentTurn(&task).Mode != domain.ExecutionDirect {
		t.Fatalf("initial mode: %v", err)
	}
	task, err = e.Run(t.Context(), task.ID, Options{})
	if err != nil || task.State != "completed" || currentTurn(&task).Mode != domain.ExecutionDeep ||
		!slices.Equal(roles, []string{"implementer", "reviewer"}) || len(task.Escalations) != 1 {
		t.Fatalf("scope escalation failed: state=%s roles=%v history=%+v err=%v", task.State, roles, task.Escalations, err)
	}
}

func TestAdaptiveResourceFilters(t *testing.T) {
	e, repo := setup(t)
	calls := 0
	plan := testPlanProvider{run: func(r domain.Request) (domain.Response, error) {
		calls++
		if r.Model != domain.GPT6Luna || r.Effort != "low" {
			t.Errorf("wrong resources: %+v", r)
		}
		return domain.Response{Text: "answer"}, nil
	}}
	e.registry = func(map[string]domain.ProviderConfig, string) (map[string]domain.Provider, error) {
		return map[string]domain.Provider{chatGPTPlan: plan}, nil
	}
	cfg := domain.Config{ContextBytes: 8192, Resources: domain.ResourceBudget{AllowedTransports: []string{"app-server"}, AllowedModels: []string{domain.GPT6Sol}}}
	if _, err := e.NewAuto(t.Context(), repo, "What is a closure?", cfg, ModelOverride{ChatGPT: "gpt-6.3-astra"}); err == nil {
		t.Fatal("automatic Astra override was allowed")
	}
	task, err := e.NewAuto(t.Context(), repo, "What is a closure?", cfg, ModelOverride{})
	if err != nil {
		t.Fatal(err)
	}
	task, err = e.Run(t.Context(), task.ID, Options{})
	if err != nil || task.State != "waiting_for_budget" || calls != 0 {
		t.Fatalf("forbidden transport was dispatched: %s %d %v", task.State, calls, err)
	}
	task, err = e.Run(t.Context(), task.ID, Options{Resources: &domain.ResourceBudget{AllowedTransports: []string{"responses"}}})
	if err != nil || task.State != "waiting_for_budget" || calls != 0 {
		t.Fatalf("forbidden model was dispatched: %s %d %v", task.State, calls, err)
	}
	task, err = e.Run(t.Context(), task.ID, Options{Resources: &domain.ResourceBudget{AllowedModels: []string{domain.GPT6Luna}, MaxEffort: "low"}})
	if err != nil || task.State != "completed" || calls != 1 {
		t.Fatalf("approved resource change was ignored: %s %d %v", task.State, calls, err)
	}
}

func TestExpiredBudgetAndParallelReservations(t *testing.T) {
	e, repo := setup(t)
	calls := 0
	p := testPlanProvider{run: func(domain.Request) (domain.Response, error) {
		calls++
		return domain.Response{Text: "answer"}, nil
	}}
	e.registry = func(map[string]domain.ProviderConfig, string) (map[string]domain.Provider, error) {
		return map[string]domain.Provider{chatGPTPlan: p}, nil
	}
	cfg := domain.Config{
		ContextBytes: 8192, Resources: domain.ResourceBudget{MaxTurns: 1, MaxSeconds: 30},
		Providers: map[string]domain.ProviderConfig{chatGPTPlan: {Kind: chatGPTPlan}},
		Workflow: []domain.Step{
			{Role: "analyst", Provider: chatGPTPlan, Parallel: "reading"},
			{Role: "planner", Provider: chatGPTPlan, Parallel: "reading"},
		},
	}
	task, err := e.New(t.Context(), repo, "Evaluate the project.", cfg)
	if err != nil {
		t.Fatal(err)
	}
	task.ExecutionStarted = time.Now().Add(-time.Minute)
	if err := e.Store.Claim(task.ID, "test"); err != nil {
		t.Fatal(err)
	}
	if err := e.Store.Save(&task, "test"); err != nil {
		t.Fatal(err)
	}
	if err := e.Store.Release(task.ID, "test"); err != nil {
		t.Fatal(err)
	}

	task, err = e.Run(t.Context(), task.ID, Options{})
	if err != nil || task.State != "waiting_for_budget" || calls != 0 {
		t.Fatalf("expired resource budget should pause before dispatch: %s %d %v", task.State, calls, err)
	}
	task, err = e.Run(t.Context(), task.ID, Options{Resources: &domain.ResourceBudget{MaxSeconds: 120}})
	if err != nil || task.State != "waiting_for_budget" || calls != 1 || len(task.Attempts) != 1 {
		t.Fatalf("parallel reservations exceeded the call budget: %s %d %v", task.State, calls, err)
	}
}

func TestStageTimeoutUsesTaskResources(t *testing.T) {
	budget := domain.ResourceBudget{MaxSeconds: 3600}
	if got := timeout(domain.Step{Role: "implementer"}, budget); got != time.Hour {
		t.Fatalf("configured one-hour task was capped at %s", got)
	}
	if got := timeout(domain.Step{Timeout: 120}, budget); got != 2*time.Minute {
		t.Fatalf("explicit stage timeout was ignored: %s", got)
	}
}

func TestDocumentationDoesNotExpandImplementationScope(t *testing.T) {
	if got := implementationComponentCount([]string{"app/src/main/res/values/strings.xml", "docs/ROADMAP.md"}); got != 1 {
		t.Fatalf("documentation counted as a second implementation component: %d", got)
	}
	if got := implementationComponentCount([]string{"internal/orders/value.go", "internal/billing/value.go", "docs/ROADMAP.md"}); got != 2 {
		t.Fatalf("real multi-component change was lost: %d", got)
	}
}

package workflow

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"kapell/internal/domain"
	"kapell/internal/workspace"
)

type classifierFixture struct {
	testPlanProvider
	runContext func(context.Context, domain.Request) (domain.Response, error)
}

func (p classifierFixture) Run(ctx context.Context, req domain.Request, _ func(domain.ProviderEvent)) (domain.Response, error) {
	return p.runContext(ctx, req)
}

const repositoryProfile = `{"intent":"repository_search","complexity":"low","scope":"single_symbol","requires_edit":false,"requires_context":true}`

func TestTaskIntelligenceIntegration(t *testing.T) {
	e, repo := setup(t)
	if err := os.WriteFile(filepath.Join(repo, "limit.go"), []byte("package sample\nfunc Clamp(n int) int { return max(71, n) }\n"), 0600); err != nil {
		t.Fatal(err)
	}
	for _, args := range [][]string{{"add", "limit.go"}, {"-c", "user.name=Fixture", "-c", "user.email=fixture@example.invalid", "commit", "-qm", "fixture"}} {
		if _, err := workspace.Git(t.Context(), repo, args...); err != nil {
			t.Fatal(err)
		}
	}
	n := int64(200)
	classified := 0
	plan := testPlanProvider{run: func(r domain.Request) (domain.Response, error) {
		switch {
		case r.Role == "classifier":
			classified++
			if r.Write || r.Directory != "" || r.Session != "" || r.PaidAuthorized || len(r.OutputSchema) == 0 ||
				r.MaxOutputTokens != 300 || r.Effort != "low" || r.Model != domain.GPT56Luna {
				t.Errorf("unexpected classifier transport request: %+v", r)
			}
			if !strings.Contains(r.Prompt, "А где он объявлен?") || !strings.Contains(r.Prompt, "Reply with exactly Clamp") ||
				strings.Contains(r.Prompt, "return max") || strings.Contains(r.Prompt, "limit.go") {
				t.Errorf("classification context missing prior turn or includes source: %q", r.Prompt)
			}
			return domain.Response{Text: repositoryProfile, Usage: domain.Usage{Input: &n}}, nil
		case strings.Contains(r.Prompt, "А где он объявлен?"):
			if !strings.Contains(r.Prompt, "limit.go") || !strings.Contains(r.Prompt, "return max(71, n)") ||
				!strings.Contains(r.Prompt, "Reply with exactly Clamp") || r.Model != domain.GPT6Luna || r.Effort != "low" || r.Write {
				t.Errorf("contextual repo read missed code, history or text policy: %q (%s/%s)", r.Prompt, r.Model, r.Effort)
			}
			return domain.Response{Text: "limit.go"}, nil
		default:
			return domain.Response{Text: "Clamp"}, nil
		}
	}}
	e.registry = func(map[string]domain.ProviderConfig, string) (map[string]domain.Provider, error) {
		return map[string]domain.Provider{chatGPTPlan: plan}, nil
	}
	cfg := domain.Config{ContextBytes: 8192, Resources: domain.ResourceBudget{MaxTurns: 3},
		Routing: domain.RoutingPolicy{Classifier: domain.ClassifierConfig{Mode: "hybrid"}}}
	task, err := e.NewAuto(t.Context(), repo, "Reply with exactly Clamp", cfg, ModelOverride{})
	if err != nil || currentTurn(&task) == nil || currentTurn(&task).Classification.Reason != "deterministic_route" {
		t.Fatalf("%v %+v", err, task.Turns)
	}
	task, err = e.Run(t.Context(), task.ID, Options{})
	if err != nil || task.State != "completed" {
		t.Fatalf("%v %s", err, task.State)
	}
	task, err = e.Run(t.Context(), task.ID, Options{FollowUp: "А где он объявлен?"})
	if err != nil || task.State != "completed" || task.Kind != repositorySearchKind || len(task.Attempts) != 2 || classified != 1 {
		t.Fatalf("%v %s %s execution=%d classifier=%d", err, task.State, task.Kind, len(task.Attempts), classified)
	}
	task, err = e.Store.Get(task.ID)
	if err != nil {
		t.Fatal(err)
	}
	record := currentTurn(&task).Classification
	turns, _ := resourceCounts(&task)
	if !record.Requested || record.Usage.Input == nil || *record.Usage.Input != 200 || turns != 3 {
		t.Fatalf("unexpected accounting: %+v turns=%d", record, turns)
	}
}

func TestTaskIntelligenceFallback(t *testing.T) {
	for _, tc := range []struct {
		name, reason string
		run          func(context.Context, domain.Request) (domain.Response, error)
		configure    func(*domain.Config, *ModelOverride)
		calls        int
	}{
		{name: "off", configure: func(c *domain.Config, _ *ModelOverride) { c.Routing.Classifier.Mode = "" }},
		{name: "timeout", reason: "timeout", calls: 1, run: func(ctx context.Context, _ domain.Request) (domain.Response, error) {
			<-ctx.Done()
			return domain.Response{}, ctx.Err()
		}, configure: func(c *domain.Config, _ *ModelOverride) { c.Routing.Classifier.Timeout = 100 * time.Millisecond }},
		{name: "invalid", reason: "invalid_profile", calls: 1, run: func(context.Context, domain.Request) (domain.Response, error) {
			return domain.Response{Text: `{"requires_edit":true,"command":"bad"}`}, nil
		}},
		{name: "unavailable", reason: "provider_unavailable", calls: 1, run: func(context.Context, domain.Request) (domain.Response, error) {
			return domain.Response{}, errors.New("password: never store raw classifier error")
		}},
		{name: "quota", reason: "quota", calls: 1, run: func(context.Context, domain.Request) (domain.Response, error) {
			return domain.Response{}, domain.LimitError{Shared: true}
		}},
		{name: "explicit", reason: "explicit_route_or_command", configure: func(_ *domain.Config, m *ModelOverride) { m.Mode = domain.ExecutionFast }},
		{name: "reserved turn", reason: "reserved_execution_turn", configure: func(c *domain.Config, _ *ModelOverride) { c.Resources.MaxTurns = 1 }},
		{name: "transport", reason: "transport_excluded", configure: func(c *domain.Config, _ *ModelOverride) { c.Resources.AllowedTransports = []string{"app-server"} }},
		{name: "model", reason: "model_policy", configure: func(c *domain.Config, _ *ModelOverride) { c.Resources.AllowedModels = []string{domain.GPT62Sol} }},
		{name: "input budget", reason: "token_budget", configure: func(c *domain.Config, _ *ModelOverride) { c.Routing.Classifier.MaxInputTokens = 50 }},
		{name: "read stays read", reason: "local_route_preserved", calls: 1, run: func(context.Context, domain.Request) (domain.Response, error) {
			return domain.Response{Text: `{"intent":"feature","complexity":"extreme","scope":"repository","requires_edit":true,"requires_context":true}`}, nil
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			e, repo := setup(t)
			calls := 0
			p := classifierFixture{testPlanProvider: testPlanProvider{caps: domain.Capabilities{QuotaGroup: "chatgpt-plan-responses"}},
				runContext: func(ctx context.Context, r domain.Request) (domain.Response, error) {
					calls++
					if tc.run == nil {
						t.Fatal("unexpected classifier call")
					}
					return tc.run(ctx, r)
				}}
			e.registry = func(map[string]domain.ProviderConfig, string) (map[string]domain.Provider, error) {
				return map[string]domain.Provider{chatGPTPlan: p}, nil
			}
			cfg := domain.Config{ContextBytes: 8192, Routing: domain.RoutingPolicy{Classifier: domain.ClassifierConfig{Mode: "llm"}}}
			var overrides ModelOverride
			if tc.configure != nil {
				tc.configure(&cfg, &overrides)
			}
			task, err := e.NewAuto(t.Context(), repo, "Что такое замыкание?", cfg, overrides)
			if err != nil || task.Kind != "text" || len(task.Config.Workflow) != 1 || calls != tc.calls {
				t.Fatalf("%v %s calls=%d", err, task.Kind, calls)
			}
			turn := currentTurn(&task)
			if tc.name == "off" {
				if turn.Classification != nil {
					t.Fatal("disabled feature wrote classification")
				}
				return
			}
			if turn.Classification == nil || turn.Classification.Reason != tc.reason || turn.Classification.Requested != (tc.calls == 1) {
				t.Fatalf("unexpected classification: %+v", turn.Classification)
			}
			if tc.name == "quota" {
				q, err := e.quota("chatgpt-plan")
				if err != nil || q.State != "exhausted" {
					t.Fatalf("shared limit not recorded: %+v %v", q, err)
				}
			}
		})
	}
}

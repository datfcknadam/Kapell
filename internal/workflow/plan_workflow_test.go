package workflow

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"kapell/internal/domain"
	"kapell/internal/providers"
)

type testPlanProvider struct {
	caps   domain.Capabilities
	models []domain.Model
	run    func(domain.Request) (domain.Response, error)
}

func (p testPlanProvider) Capabilities() domain.Capabilities { return p.caps }
func (testPlanProvider) Doctor(context.Context) error        { return nil }
func (p testPlanProvider) Models(context.Context) ([]domain.Model, error) {
	if p.models != nil {
		return p.models, nil
	}
	efforts := []string{"low", "medium", "high", "max"}
	return []domain.Model{{ID: "gpt-6.3-astra", CatalogOrder: 1, Efforts: efforts},
		{ID: "gpt-6-luna", Efforts: efforts}, {ID: "gpt-5.6-luna", Efforts: efforts},
		{ID: "gpt-6-sol", Efforts: efforts}, {ID: "gpt-6.2-sol", Efforts: efforts}}, nil
}
func (testPlanProvider) Quota(context.Context) domain.Quota { return domain.Quota{State: "unknown"} }
func (p testPlanProvider) Run(_ context.Context, r domain.Request, _ func(domain.ProviderEvent)) (domain.Response, error) {
	return p.run(r)
}

func TestApprovalDecisionPersistedBeforeProviderReceivesIt(t *testing.T) {
	for _, mode := range []string{"on-request", "never", "headless"} {
		t.Run(mode, func(t *testing.T) {
			e, repo := setup(t)
			cfg := domain.Config{ContextBytes: 8192, Providers: map[string]domain.ProviderConfig{
				"codex": {Kind: "codex", Transport: "app-server"},
			}, Workflow: []domain.Step{{Role: "implementer", Provider: "codex"}, {Role: "tester", Provider: "local"}},
				Checks: [][]string{{"grep", "-q", "edited", "tracked.txt"}}}
			if mode != "headless" {
				cfg.ApprovalPolicy = mode
			}
			task, err := e.New(t.Context(), repo, "Edit tracked.txt", cfg)
			if err != nil {
				t.Fatal(err)
			}
			if mode != "headless" {
				e.OnApproval = func(_ context.Context, request domain.ApprovalRequest) domain.ApprovalDecision {
					snapshot, err := e.Store.Get(task.ID)
					if err != nil || snapshot.Message != "Waiting for permission decision" || request.Worktree != task.Worktree {
						t.Fatal("request was not persisted before prompt", snapshot.Message, err)
					}
					return domain.ApproveOnce
				}
			}
			e.registry = func(map[string]domain.ProviderConfig, string) (map[string]domain.Provider, error) {
				return map[string]domain.Provider{"codex": testPlanProvider{
					caps: domain.Capabilities{Filesystem: true, Commands: true, Write: true},
					run: func(r domain.Request) (domain.Response, error) {
						if mode == "on-request" {
							if r.Approve == nil || r.Approve(t.Context(), domain.ApprovalRequest{
								Kind: "Command", Details: "fixture command", Choices: []domain.ApprovalDecision{domain.ApproveOnce, domain.Decline}}) != domain.ApproveOnce {
								return domain.Response{}, fmt.Errorf("approval was not delivered to provider")
							}
							snapshot, err := e.Store.Get(task.ID)
							if err != nil || !slices.ContainsFunc(snapshot.Events, func(ev domain.Event) bool {
								return strings.Contains(ev.Message, "approval decision · accept")
							}) {
								return domain.Response{}, fmt.Errorf("grant reached provider before audit was saved: %v", err)
							}
						} else if r.Approve != nil {
							return domain.Response{}, fmt.Errorf("noninteractive mode received approval handler")
						}
						return domain.Response{Text: "edited", Model: r.Model, Session: "fixture-session"}, os.WriteFile(filepath.Join(r.Directory, "tracked.txt"), []byte("edited\n"), 0600)
					},
				}}, nil
			}
			result, err := e.Run(t.Context(), task.ID, Options{})
			if err != nil || result.State != "completed" {
				t.Fatal(result.State, result.Message, err)
			}
			if mode == "on-request" && canReuseApprovalSession(&result, "codex", "fixture-session", "never") {
				t.Fatal("headless run could reuse interactive approval cache")
			}
		})
	}
}

type expiringApprovalProvider struct{ testPlanProvider }

func (expiringApprovalProvider) Run(ctx context.Context, r domain.Request, _ func(domain.ProviderEvent)) (domain.Response, error) {
	wait, cancel := context.WithTimeout(ctx, 50*time.Millisecond)
	defer cancel()
	r.Approve(wait, domain.ApprovalRequest{Kind: "Command", Details: "fixture command",
		Choices: []domain.ApprovalDecision{domain.ApproveOnce, domain.Decline}})
	return domain.Response{}, wait.Err()
}

func TestExpiredApprovalStopsBeforeAutomaticRetry(t *testing.T) {
	e, repo := setup(t)
	cfg := domain.Config{ContextBytes: 8192, Providers: map[string]domain.ProviderConfig{
		"codex": {Kind: "codex", Transport: "app-server"},
	}, Workflow: []domain.Step{{Role: "implementer", Provider: "codex"}, {Role: "tester", Provider: "local"}},
		Checks: [][]string{{"true"}}}
	e.OnApproval = func(ctx context.Context, _ domain.ApprovalRequest) domain.ApprovalDecision {
		<-ctx.Done()
		return domain.CancelApproval
	}
	e.registry = func(map[string]domain.ProviderConfig, string) (map[string]domain.Provider, error) {
		return map[string]domain.Provider{"codex": expiringApprovalProvider{
			testPlanProvider{caps: domain.Capabilities{Filesystem: true, Commands: true, Write: true}},
		}}, nil
	}
	task, err := e.New(t.Context(), repo, "Edit tracked.txt", cfg)
	if err != nil {
		t.Fatal(err)
	}
	task, err = e.Run(t.Context(), task.ID, Options{})
	if err != nil || task.State != "waiting_for_user" || len(task.Attempts) != 1 || task.Attempts[0].Status != "interrupted_write" {
		t.Fatal("expired permission did not retain the interrupted worktree", task.State, task.Attempts, err)
	}
}

func TestPlanWorkflowRepairsAndValidates(t *testing.T) {
	e, repo := setup(t)
	cfg := domain.Config{ContextBytes: 8192, Providers: map[string]domain.ProviderConfig{
		chatGPTPlan: {Kind: chatGPTPlan}, "codex": {Kind: "codex", Transport: "app-server"},
	}, Workflow: []domain.Step{
		{Role: "planner", Provider: chatGPTPlan}, {Role: "implementer", Provider: "codex"}, {Role: "tester", Provider: "local"},
		{Role: "reviewer", Provider: chatGPTPlan}, {Role: "fixer", Provider: "codex", Condition: "review_failed"},
		{Role: "reviewer", Provider: chatGPTPlan, Condition: "on_repair"}, {Role: "tester", Provider: "local", Condition: "on_repair"},
	}, Checks: [][]string{{"sh", "-c", "grep -Eq '^(initial|fixed)$' tracked.txt && echo CHECK_PASSED"}}}
	var calls []string
	e.registry = func(map[string]domain.ProviderConfig, string) (map[string]domain.Provider, error) {
		return map[string]domain.Provider{
			chatGPTPlan: testPlanProvider{run: func(r domain.Request) (domain.Response, error) {
				calls = append(calls, r.Role)
				result := domain.Response{Text: "Plan: update tracked.txt", Model: r.Model, Usage: domain.Usage{Scope: "request"}}
				if r.Role == "reviewer" {
					if !strings.Contains(r.Prompt, "CHECK_PASSED") {
						t.Error("review is missing local verification result")
					}
					if strings.Contains(r.Prompt, "+fixed") {
						result.Text = "VERDICT: PASS"
					} else if strings.Contains(r.Prompt, "+initial") {
						result.Text = "Fix initial value.\nVERDICT: FAIL"
					} else {
						t.Error("review is missing relevant diff")
					}
				}
				return result, nil
			}},
			"codex": testPlanProvider{caps: domain.Capabilities{Filesystem: true, Commands: true, Write: true}, run: func(r domain.Request) (domain.Response, error) {
				calls = append(calls, r.Role)
				value := "initial\n"
				if r.Role == "fixer" {
					if r.Session != "thread" {
						t.Error("fixer did not reuse the matching implementation thread")
					}
					value = "fixed\n"
				}
				input, cached := int64(1000), int64(800)
				return domain.Response{Text: "Updated", Session: "thread", Model: r.Model, Usage: domain.Usage{Scope: "turn", Input: &input, Cached: &cached}},
					os.WriteFile(filepath.Join(r.Directory, "tracked.txt"), []byte(value), 0600)
			}},
		}, nil
	}
	task, err := e.New(t.Context(), repo, "Edit tracked.txt", cfg)
	if err != nil {
		t.Fatal(err)
	}
	task, err = e.Run(t.Context(), task.ID, Options{})
	if err != nil || task.State != "completed" || !task.Results[2].Passed || !task.Results[6].Passed ||
		!slices.Equal(calls, []string{"planner", "implementer", "reviewer", "fixer", "reviewer"}) {
		t.Fatalf("workflow was not completed: %s %v %v", task.State, err, calls)
	}
	persisted, err := e.Store.Get(task.ID)
	if err != nil || len(persisted.Attempts) != 5 || persisted.Attempts[0].Usage.Scope != "request" ||
		!persisted.Attempts[3].SessionReused || persisted.Attempts[3].Usage.Input == nil {
		t.Fatalf("workflow usage/session not persisted: %+v %v", persisted.Attempts, err)
	}
}

func TestPlanQuotaStopsAutomaticFallback(t *testing.T) {
	e, repo := setup(t)
	cfg := domain.Config{ContextBytes: 8192, AllowPaid: true, Budget: 100,
		Providers: map[string]domain.ProviderConfig{
			chatGPTPlan: {Kind: chatGPTPlan},
			"paid":      {Kind: "openai-compatible", Endpoint: "https://example.com/v1", Models: []domain.Model{{ID: "paid", InputPrice: 1, OutputPrice: 1, MaxOutput: 500, Context: 10000}}},
		},
		Workflow: []domain.Step{{Role: "planner", Provider: "auto"}},
	}
	calls := 0
	e.registry = func(map[string]domain.ProviderConfig, string) (map[string]domain.Provider, error) {
		return map[string]domain.Provider{
			chatGPTPlan: testPlanProvider{caps: domain.Capabilities{QuotaGroup: providers.ChatGPTPlan(e.Dir).Capabilities().QuotaGroup}, run: func(domain.Request) (domain.Response, error) {
				calls++
				return domain.Response{}, domain.LimitError{}
			}},
			"paid": testPlanProvider{caps: domain.Capabilities{Paid: true}, run: func(domain.Request) (domain.Response, error) {
				t.Error("paid fallback was invoked")
				return domain.Response{}, nil
			}},
		}, nil
	}
	task, err := e.New(t.Context(), repo, "Plan a change", cfg)
	if err != nil {
		t.Fatal(err)
	}
	for range 2 {
		task, err = e.Run(t.Context(), task.ID, Options{})
		if err != nil || task.State != "waiting_for_quota" {
			t.Fatalf("%s %v", task.State, err)
		}
	}
	if calls != 1 || len(task.Attempts) != 1 || task.Attempts[0].QuotaAfter == nil || task.Attempts[0].QuotaAfter.State != "exhausted" {
		t.Fatalf("limit was retried or not recorded: %d %+v", calls, task.Attempts)
	}
}

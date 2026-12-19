package workflow

import (
	"context"
	"errors"
	"fmt"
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

const repositoryProfile = `{"intent":"repository_search","complexity":"low","scope":"single_symbol","requires_edit":false,"requires_context":true,"risk":"low","capabilities":["read"]}`

func TestClassifiedNativeAndLocalShareCheckpoint(t *testing.T) {
	e, _ := setup(t)
	repo, err := r13Fixture(t.Context(), e.Dir)
	if err != nil {
		t.Fatal(err)
	}
	var calls []domain.Request
	e.registry = func(map[string]domain.ProviderConfig, string) (map[string]domain.Provider, error) {
		return map[string]domain.Provider{
			chatGPTPlan: testPlanProvider{run: func(r domain.Request) (domain.Response, error) {
				calls = append(calls, r)
				switch {
				case r.Role == "classifier":
					return domain.Response{Text: `{"intent":"bugfix","complexity":"low","scope":"single_symbol","requires_edit":true,"requires_context":true,"risk":"medium","capabilities":["read","write","verify"]}`}, nil
				case r.Role == "analyst":
					return domain.Response{Text: "OK"}, nil
				case r.Step > 0:
					return domain.Response{Text: `{"action":"escalate","reason":"needs Codex"}`}, nil
				default:
					return domain.Response{Text: nativePatch(nativeFix)}, nil
				}
			}},
			"codex": testPlanProvider{caps: domain.Capabilities{Filesystem: true, Commands: true, Write: true}, run: func(r domain.Request) (domain.Response, error) {
				calls = append(calls, r)
				if !strings.Contains(r.Prompt, "needs Codex") || !strings.Contains(r.Prompt, "Reply with exactly OK") ||
					r.TaskID != calls[0].TaskID {
					t.Errorf("missing native checkpoint in handoff: %+v", r)
				}
				return domain.Response{Text: "done"}, os.WriteFile(filepath.Join(r.Directory, "value.go"), []byte(clampFix+"\n// Validated by Codex.\n"), 0600)
			}},
		}, nil
	}
	cfg := domain.Config{
		ContextBytes: 8192, Checks: [][]string{{"git", "diff", "--check"}},
		Routing:   domain.RoutingPolicy{NativeFirst: true, Classifier: domain.ClassifierConfig{Mode: "hybrid"}},
		Resources: domain.ResourceBudget{MaxTurns: 2},
	}
	task, err := e.NewAuto(t.Context(), repo, "Fix Clamp in value.go.", cfg, ModelOverride{})
	if err != nil || len(calls) != 1 || calls[0].TaskID != task.ID || currentTurn(&task).Mode != domain.ExecutionNative {
		t.Fatalf("native route: task=%+v calls=%d err=%v", task.Turns, len(calls), err)
	}
	task, err = e.Run(t.Context(), task.ID, Options{})
	if err != nil || task.State != "completed" || len(calls) != 2 || calls[1].TaskID != task.ID {
		t.Fatalf("native execution: state=%s calls=%d err=%v", task.State, len(calls), err)
	}
	fingerprint, id := task.FinalFingerprint, task.ID
	task, err = e.Run(t.Context(), id, Options{FollowUp: "run configured checks"})
	used, _ := ResourceCounts(&task)
	if err != nil || task.State != "completed" || task.ID != id || len(calls) != 2 || used != 2 ||
		task.Turns[0].Native == nil || currentTurn(&task).Mode != domain.ExecutionLocal ||
		task.Results[2].Fingerprint != fingerprint {
		t.Fatalf("local continuation: state=%s turns=%+v calls=%d used=%d err=%v", task.State, task.Turns, len(calls), used, err)
	}
	task, err = e.Run(t.Context(), id, Options{FollowUp: "Reply with exactly OK"})
	if err != nil || task.State != "waiting_for_budget" || len(calls) != 2 {
		t.Fatalf("fast route bypassed shared budget: state=%s calls=%d err=%v", task.State, len(calls), err)
	}
	task, err = e.Run(t.Context(), id, Options{Resources: &domain.ResourceBudget{MaxTurns: 3}})
	if err != nil || task.State != "completed" || len(calls) != 3 {
		t.Fatalf("fast resume: state=%s calls=%d err=%v", task.State, len(calls), err)
	}
	task, err = e.Run(t.Context(), id, Options{FollowUp: "Fix Clamp in value.go.", Models: ModelOverride{Mode: domain.ExecutionNative},
		Resources: &domain.ResourceBudget{MaxTurns: 5}})
	if err != nil || task.State != "waiting_for_user" || len(calls) != 4 || calls[3].Step != 4 || task.Native.Fingerprint != fingerprint {
		t.Fatalf("native continuation: state=%s calls=%d err=%v", task.State, len(calls), err)
	}
	task, err = e.Run(t.Context(), id, Options{NativeEscalate: true})
	used, _ = ResourceCounts(&task)
	if err != nil || task.State != "completed" || used != 5 || len(calls) != 5 || calls[4].Step != 6 ||
		!task.Results[0].Passed || !task.Results[7].Passed {
		t.Fatalf("authorized handoff: state=%s calls=%d used=%d err=%v", task.State, len(calls), used, err)
	}
}

func TestClassifierReservesRequiredDeepTurns(t *testing.T) {
	e, repo := setup(t)
	e.registry = func(map[string]domain.ProviderConfig, string) (map[string]domain.Provider, error) {
		t.Fatal("classifier must leave enough turns for planning, implementation and review")
		return nil, nil
	}
	cfg := domain.Config{
		ContextBytes: 8192, Checks: [][]string{{"git", "diff", "--check"}},
		Routing:   domain.RoutingPolicy{Classifier: domain.ClassifierConfig{Mode: "llm"}},
		Resources: domain.ResourceBudget{MaxTurns: 3},
	}
	task, err := e.NewAuto(t.Context(), repo, "Implement a database migration.", cfg, ModelOverride{})
	if err != nil {
		t.Fatal(err)
	}
	turn := currentTurn(&task)
	if turn.Mode != domain.ExecutionDeep || turn.Classification == nil ||
		turn.Classification.Requested || turn.Classification.Reason != "reserved_execution_turn" {
		t.Fatalf("unexpected route: %+v", turn)
	}
}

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
			if !strings.Contains(r.Prompt, "Уточни, пожалуйста.") || !strings.Contains(r.Prompt, "Reply with exactly Clamp") ||
				strings.Contains(r.Prompt, "return max") || !strings.Contains(r.Prompt, "limit.go") {
				t.Errorf("classification context missing prior turn or includes source: %q", r.Prompt)
			}
			return domain.Response{Text: repositoryProfile, Usage: domain.Usage{Input: &n}}, nil
		case strings.Contains(r.Prompt, "Уточни, пожалуйста."):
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
	task, err = e.Run(t.Context(), task.ID, Options{FollowUp: "Уточни, пожалуйста.", Models: ModelOverride{ChatGPT: domain.GPT6Luna}})
	if err != nil || task.State != "completed" || task.Kind != repositorySearchKind || len(task.Attempts) != 2 || classified != 1 {
		t.Fatalf("%v %s %s execution=%d classifier=%d", err, task.State, task.Kind, len(task.Attempts), classified)
	}
	task, err = e.Store.Get(task.ID)
	if err != nil {
		t.Fatal(err)
	}
	record := currentTurn(&task).Classification
	turns, _ := ResourceCounts(&task)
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
			return domain.Response{Text: `{"intent":"feature","complexity":"extreme","scope":"repository","requires_edit":true,"requires_context":true,"risk":"medium","capabilities":["read","write","verify"]}`}, nil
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

func TestContextEngineWorkflowHandoff(t *testing.T) {
	e, repo := setup(t)
	for i := 0; i < 110; i++ {
		if err := os.WriteFile(filepath.Join(repo, fmt.Sprintf("a%03d.go", i)), []byte("package sample\n// unrelated fixture\n"), 0600); err != nil {
			t.Fatal(err)
		}
	}
	name := "z_target.go"
	if err := os.WriteFile(filepath.Join(repo, name), []byte("package sample\n"+strings.Repeat("// padding for fixture\n", 200)+"func calculateLimit() int { return 81 }\n"), 0600); err != nil {
		t.Fatal(err)
	}
	for _, args := range [][]string{{"add", "."}, {"-c", "user.name=Fixture", "-c", "user.email=fixture@example.invalid", "commit", "-qm", "context fixture"}} {
		if _, err := workspace.Git(t.Context(), repo, args...); err != nil {
			t.Fatal(err)
		}
	}
	calls := 0
	plan := testPlanProvider{run: func(r domain.Request) (domain.Response, error) {
		calls++
		if !strings.Contains(r.Prompt, "z_target.go") || !strings.Contains(r.Prompt, "return 81") || strings.Contains(r.Prompt, "a000.go") || len(r.Prompt) > 8192 {
			t.Fatalf("wrong context delivered to Fast: %q", r.Prompt)
		}
		return domain.Response{Text: "z_target.go contains calculateLimit"}, nil
	}}
	e.registry = func(map[string]domain.ProviderConfig, string) (map[string]domain.Provider, error) {
		return map[string]domain.Provider{chatGPTPlan: plan}, nil
	}
	cfg := domain.Config{ContextBytes: 8192, Routing: domain.RoutingPolicy{Classifier: domain.ClassifierConfig{Mode: "heuristic"}}}
	task, err := e.NewAuto(t.Context(), repo, "Where is calculateLimit declared?", cfg, ModelOverride{})
	if err != nil || task.Kind != repositorySearchKind {
		t.Fatalf("contextual route: %s %v", task.Kind, err)
	}
	task, err = e.Run(t.Context(), task.ID, Options{})
	if err != nil || task.State != "completed" || calls != 1 || !strings.Contains(task.Handoff.Snippets[name], "return 81") {
		t.Fatalf("context checkpoint: state=%s calls=%d err=%v", task.State, calls, err)
	}
}

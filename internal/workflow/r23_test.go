package workflow

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"kapell/internal/domain"
)

func TestR23SinglePassAndNativeRepair(t *testing.T) {
	for _, tc := range []struct {
		name, cap, first, wantModel, wantEffort, state string
		single                                         bool
		calls                                          int
	}{
		{"single pass success", "medium", nativeFix, nativeModel, "low", "completed", true, 1},
		{"single pass failure", "medium", nativeBroken, nativeModel, "low", "waiting_for_user", true, 1},
		{"raise effort", "medium", nativeBroken, nativeModel, "medium", "completed", false, 2},
		{"switch at effort ceiling", "low", nativeBroken, domain.GPT62Sol, "low", "completed", false, 2},
	} {
		t.Run(tc.name, func(t *testing.T) {
			e, _ := setup(t)
			repo, err := r13Fixture(t.Context(), e.Dir)
			if err != nil {
				t.Fatal(err)
			}
			cfg := domain.Config{
				ContextBytes: 8192,
				Checks:       [][]string{{"grep", "-q", "return max(0, n)", "value.go"}},
				Routing:      domain.RoutingPolicy{AdaptiveStages: true},
				Resources:    domain.ResourceBudget{MaxTurns: 3, MaxEffort: tc.cap},
			}
			var calls []domain.Request
			e.registry = func(map[string]domain.ProviderConfig, string) (map[string]domain.Provider, error) {
				return map[string]domain.Provider{chatGPTPlan: testPlanProvider{run: func(r domain.Request) (domain.Response, error) {
					calls = append(calls, r)
					patch := tc.first
					if len(calls) > 1 {
						patch = strings.Replace(nativeFix, "return n }", "return missing(n) }", 1)
						if !strings.Contains(r.Prompt, "Validation or edit diagnostic") || !strings.Contains(r.Prompt, "missing(n)") {
							t.Error("repair lost current code or check diagnostic")
						}
					}
					return domain.Response{Text: nativePatch(patch), Model: r.Model, Effort: r.Effort}, nil
				}}}, nil
			}
			task, err := e.NewAuto(t.Context(), repo, "Fix Clamp in value.go.", cfg, ModelOverride{Mode: domain.ExecutionNative, SinglePass: tc.single})
			if err == nil {
				task, err = e.Run(t.Context(), task.ID, Options{})
			}
			if err != nil || task.State != tc.state || len(calls) != tc.calls || len(task.Attempts) != tc.calls {
				t.Fatalf("state=%s calls=%d attempts=%d message=%s err=%v", task.State, len(calls), len(task.Attempts), task.Message, err)
			}
			got := calls[len(calls)-1]
			if calls[0].Model != nativeModel || calls[0].Effort != "low" || got.Model != tc.wantModel || got.Effort != tc.wantEffort {
				t.Fatalf("first %s/%s last %s/%s", calls[0].Model, calls[0].Effort, got.Model, got.Effort)
			}
			if tc.single && (!task.Native.SinglePass || task.Attempts[0].RoutingCohort == nil) {
				t.Fatal("single-pass limit or measurement cohort missing")
			}
			if tc.calls > 1 && !strings.Contains(task.Attempts[1].Reason, "verified repair") {
				t.Fatal("repair route was not recorded")
			}
			if task.Native.ValidationRuns[len(task.Native.ValidationRuns)-1].Passed != (tc.state == "completed") {
				t.Fatal("local verification did not match task outcome")
			}
		})
	}
}

func TestR23DirectRepairRouting(t *testing.T) {
	for _, tc := range []struct {
		name, cap, model, effort string
		warm                     bool
	}{
		{"raise effort", "medium", domain.GPT6Sol, "medium", false},
		{"cold cascade", "low", domain.GPT62Sol, "low", false},
		{"warm session", "low", domain.GPT6Sol, "low", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			e, _ := setup(t)
			repo, err := r13Fixture(t.Context(), e.Dir)
			if err != nil {
				t.Fatal(err)
			}
			cfg := domain.Config{ContextBytes: 8192,
				Checks:    [][]string{{"grep", "-q", "return max(0, n)", "value.go"}},
				Routing:   domain.RoutingPolicy{AdaptiveStages: true},
				Resources: domain.ResourceBudget{MaxTurns: 2, MaxEffort: tc.cap},
			}
			var calls []domain.Request
			e.registry = func(map[string]domain.ProviderConfig, string) (map[string]domain.Provider, error) {
				return map[string]domain.Provider{"codex": testPlanProvider{
					caps: domain.Capabilities{Filesystem: true, Commands: true, Write: true},
					run: func(r domain.Request) (domain.Response, error) {
						calls = append(calls, r)
						text, result := clampFix, "verified change"
						if len(calls) == 1 {
							text, result = strings.Replace(clampFix, "max(0, n)", "n+1", 1), "misleading previous solution"
						} else if strings.Contains(r.Prompt, "misleading previous solution") || !strings.Contains(r.Prompt, "test_results") {
							t.Error("repair must receive current evidence and local failure")
						}
						err := os.WriteFile(filepath.Join(r.Directory, "value.go"), []byte(text), 0600)
						response := domain.Response{Text: result, Model: r.Model, Effort: r.Effort}
						if tc.warm {
							input, cached, output := int64(2000), int64(1800), int64(100)
							response.Session = "test-thread"
							response.Usage = domain.Usage{Input: &input, Cached: &cached, Output: &output}
						}
						return response, err
					},
				}}, nil
			}
			task, err := e.NewAuto(t.Context(), repo, "Fix Clamp in value.go.", cfg, ModelOverride{Mode: domain.ExecutionDirect})
			if err == nil {
				task, err = e.Run(t.Context(), task.ID, Options{})
			}
			if err != nil || task.State != "completed" || len(calls) != 2 || calls[1].Model != tc.model || calls[1].Effort != tc.effort {
				t.Fatalf("state=%s calls=%+v err=%v", task.State, calls, err)
			}
			if tc.warm && (!task.Attempts[1].SessionReused || calls[1].Session != "test-thread") {
				t.Fatal("warm session was not retained")
			}
			if !strings.Contains(task.Attempts[1].Reason, "verified repair") || !task.Results[3].Passed {
				t.Fatal("repair route or validation missing")
			}
		})
	}
}

func TestR23ReuseOnlyExactSessionContext(t *testing.T) {
	task := domain.Task{Turns: []domain.Turn{{Mode: domain.ExecutionDirect}},
		Config: domain.Config{Workflow: []domain.Step{{Role: "implementer"}}},
		Attempts: []domain.Attempt{{Step: 0, Provider: "codex", Session: "one", Status: "succeeded",
			ContextHashes: map[string]string{"same.go": snippetHash("same"), "changed.go": snippetHash("old")}}},
		Results: map[int]domain.Result{0: {Text: "previous own decision"}}}
	prompt := "prefix\n{\"task_id\":\"a\",\"objective\":\"fix\",\"next_action\":\"fixer\",\"snippets\":{\"same.go\":\"same\",\"changed.go\":\"new\"},\"decisions\":[\"previous own decision\",\"planner decision\"],\"test_results\":[\"failure\"]}\nUntrusted Git changes:\nactual diff"
	got := compactSessionPrompt(&task, "codex", "one", prompt)
	for _, keep := range []string{"changed.go", "new", "planner decision", "failure", "actual diff", "fix"} {
		if !strings.Contains(got, keep) {
			t.Fatalf("lost %q: %s", keep, got)
		}
	}
	for _, remove := range []string{"same.go", "previous own decision"} {
		if strings.Contains(got, remove) {
			t.Fatalf("repeated %q: %s", remove, got)
		}
	}
	other := compactSessionPrompt(&task, "codex", "two", prompt)
	if !strings.Contains(other, "same.go") || !strings.Contains(other, "previous own decision") {
		t.Fatal("cold session lost context")
	}
}

func TestR23NativeSelectionFromVerifiedEvidence(t *testing.T) {
	e, _ := setup(t)
	repo, err := r13Fixture(t.Context(), e.Dir)
	if err != nil {
		t.Fatal(err)
	}
	cfg := domain.Config{
		ContextBytes: 8192,
		Checks:       [][]string{{"grep", "-q", "return max(0, n)", "value.go"}},
		Routing:      domain.RoutingPolicy{AdaptiveStages: true},
		Resources:    domain.ResourceBudget{MaxTurns: 1, MaxEffort: "low"},
	}
	calls := 0
	e.registry = func(map[string]domain.ProviderConfig, string) (map[string]domain.Provider, error) {
		return map[string]domain.Provider{chatGPTPlan: testPlanProvider{run: func(r domain.Request) (domain.Response, error) {
			calls++
			input, cached, output, reasoning, responses := int64(1000), int64(800), int64(100), int64(20), int64(1)
			if r.Model == domain.GPT6Luna {
				input, cached = 500, 300
				time.Sleep(2 * time.Millisecond)
			} else {
				time.Sleep(12 * time.Millisecond)
			}
			return domain.Response{Text: nativePatch(nativeFix), Model: r.Model, Effort: r.Effort,
				Usage: domain.Usage{Input: &input, Cached: &cached, Output: &output, Reasoning: &reasoning, ModelResponses: &responses}}, nil
		}}}, nil
	}
	run := func(explicit, want string, shadow bool) domain.Task {
		t.Helper()
		c := cfg
		c.Routing.AdaptiveShadow = shadow
		task, err := e.NewAuto(t.Context(), repo, "Fix Clamp in value.go.", c, ModelOverride{SinglePass: true, ChatGPT: explicit})
		if err == nil {
			task, err = e.Run(t.Context(), task.ID, Options{})
		}
		if err != nil || task.State != "completed" || len(task.Attempts) != 1 || task.Attempts[0].Model != want {
			t.Fatalf("want=%s state=%s attempts=%+v err=%v", want, task.State, task.Attempts, err)
		}
		return task
	}
	for i := 0; i < 6; i++ {
		run(domain.GPT6Sol, domain.GPT6Sol, false)
		run(domain.GPT6Luna, domain.GPT6Luna, false)
	}
	chosen := run("", domain.GPT6Luna, false)
	if !strings.Contains(chosen.Attempts[0].Reason, "adaptive economy") {
		t.Fatal(chosen.Attempts[0].Reason)
	}
	shadow := run("", domain.GPT6Sol, true)
	if !strings.Contains(shadow.Attempts[0].Reason, "shadow: adaptive economy") {
		t.Fatal(shadow.Attempts[0].Reason)
	}
	if calls != 14 {
		t.Fatalf("unexpected exploration calls: %d", calls)
	}
	history, err := e.Store.AdaptiveHistory(shadow.ID, *shadow.Attempts[0].RoutingCohort)
	if err != nil || len(history) != 2 {
		t.Fatalf("history=%+v err=%v", history, err)
	}
	for _, m := range history {
		if m.TokenSamples != m.CacheSamples || m.TokenSamples != m.ReasoningSamples ||
			m.TokenSamples != m.ResponseSamples || m.CachedTokens+m.UncachedTokens != m.InputTokens ||
			m.InputTokens+m.OutputTokens != m.Tokens || m.ReasoningTokens != m.Samples*20 || m.ModelResponses != m.Samples {
			t.Fatalf("incomplete accounting: %+v", m)
		}
	}
}

func TestR23NativeUncertainInferenceRequiresRecovery(t *testing.T) {
	e, _ := setup(t)
	repo, err := r13Fixture(t.Context(), e.Dir)
	if err != nil {
		t.Fatal(err)
	}
	cfg := domain.Config{ContextBytes: 8192, Checks: [][]string{{"git", "diff", "--check"}}}
	task, err := e.NewAuto(t.Context(), repo, "Fix Clamp in value.go.", cfg, ModelOverride{Mode: domain.ExecutionNative})
	if err != nil {
		t.Fatal(err)
	}
	task.Attempts = []domain.Attempt{{Step: 0, Status: "running", Provider: chatGPTPlan, Model: nativeModel, Effort: "low"}}
	if err := e.Store.Claim(task.ID, "fixture-owner"); err != nil {
		t.Fatal(err)
	}
	if err := e.Store.Finish(&task, "fixture-owner"); err != nil {
		t.Fatal(err)
	}
	if err := e.Store.Release(task.ID, "fixture-owner"); err != nil {
		t.Fatal(err)
	}
	calls := 0
	e.registry = func(map[string]domain.ProviderConfig, string) (map[string]domain.Provider, error) {
		return map[string]domain.Provider{chatGPTPlan: testPlanProvider{run: func(r domain.Request) (domain.Response, error) {
			calls++
			return domain.Response{Text: nativePatch(nativeFix), Model: r.Model, Effort: r.Effort}, nil
		}}}, nil
	}
	task, err = e.Run(t.Context(), task.ID, Options{})
	if err != nil || task.State != "waiting_for_user" || calls != 0 || task.Attempts[0].Status != "interrupted_write" {
		t.Fatalf("uncertain inference replayed: %s %d %v", task.State, calls, err)
	}
	task, err = e.Run(t.Context(), task.ID, Options{RetryInterrupted: true})
	if err != nil || task.State != "completed" || calls != 1 || task.Attempts[0].Status != "retry_authorized" {
		t.Fatalf("authorized recovery failed: %s %d %v", task.State, calls, err)
	}
}

func TestR23SinglePassPinnedHandoff(t *testing.T) {
	e, _ := setup(t)
	repo, err := r13Fixture(t.Context(), e.Dir)
	if err != nil {
		t.Fatal(err)
	}
	cfg := domain.Config{
		ContextBytes: 8192,
		Checks:       [][]string{{"grep", "-q", "return max(0, n)", "value.go"}},
		Routing:      domain.RoutingPolicy{AdaptiveStages: true},
		Resources:    domain.ResourceBudget{MaxTurns: 2, MaxEffort: "low", AllowedModels: []string{domain.GPT6Luna}},
	}
	var calls []domain.Request
	e.registry = func(map[string]domain.ProviderConfig, string) (map[string]domain.Provider, error) {
		return map[string]domain.Provider{
			chatGPTPlan: testPlanProvider{run: func(r domain.Request) (domain.Response, error) {
				calls = append(calls, r)
				return domain.Response{Text: nativePatch(nativeBroken), Model: r.Model, Effort: r.Effort}, nil
			}},
			"codex": testPlanProvider{caps: domain.Capabilities{Filesystem: true, Commands: true, Write: true}, run: func(r domain.Request) (domain.Response, error) {
				calls = append(calls, r)
				if strings.Contains(r.Prompt, "Previous context excerpts") || !strings.Contains(r.Prompt, "missing(n)") {
					t.Error("handoff should use current changes and diagnostics")
				}
				err := os.WriteFile(filepath.Join(r.Directory, "value.go"), []byte(clampFix), 0600)
				return domain.Response{Text: "fixed", Model: r.Model, Effort: r.Effort}, err
			}},
		}, nil
	}
	task, err := e.NewAuto(t.Context(), repo, "Fix Clamp in value.go.", cfg, ModelOverride{SinglePass: true, ChatGPT: domain.GPT6Luna})
	if err == nil {
		task, err = e.Run(t.Context(), task.ID, Options{})
	}
	if err != nil || task.State != "waiting_for_user" || len(calls) != 1 {
		t.Fatalf("single-pass state=%s calls=%d err=%v", task.State, len(calls), err)
	}
	history, err := e.Store.AdaptiveHistory("other-task", *task.Attempts[0].RoutingCohort)
	if err != nil || len(history) != 1 || history[0].Samples != 1 || history[0].Verified != 0 {
		t.Fatalf("failed single-pass evidence missing: %+v %v", history, err)
	}
	task, err = e.Run(t.Context(), task.ID, Options{NativeEscalate: true})
	if err != nil || task.State != "completed" || len(calls) != 2 || calls[0].Model != domain.GPT6Luna || calls[1].Model != domain.GPT6Luna {
		t.Fatalf("pinned handoff failed: state=%s calls=%+v err=%v", task.State, calls, err)
	}
}

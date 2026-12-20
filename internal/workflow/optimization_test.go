package workflow

import (
	"encoding/json"
	"fmt"
	"strings"
	"testing"
	"time"

	"kapell/internal/domain"
)

const optimizationObjective = "Reply with exactly OK"

func optimizationConfig() domain.Config {
	return domain.Config{
		ContextBytes: 8192,
		Routing:      domain.RoutingPolicy{Policy: "economy", AdaptiveStages: true},
		Resources:    domain.ResourceBudget{MaxTurns: 1, MaxEffort: "low"},
	}
}

func optimizationUsage(input, cached, output int64) domain.Usage {
	return domain.Usage{Scope: "request", Input: &input, Cached: &cached, Output: &output}
}

func seedOptimizationHistory(t *testing.T, e Engine, prefix string, rejectHoldout bool, divisor int64) {
	t.Helper()
	// Alternate the arms in chronological order. Each half has six samples
	// per arm, and the actual runtime's Fast cohort has the same context band.
	for i := 0; i < 24; i++ {
		effort, usage, latency := "low", optimizationUsage(10000/divisor, 1000/divisor, 1000/divisor), int64(1000)
		if i%2 == 1 {
			effort, usage, latency = "minimal", optimizationUsage(2000/divisor, 1000/divisor, 200/divisor), 500
			if rejectHoldout && i >= 12 {
				usage = optimizationUsage(777777, 1000, 1000)
			}
		}
		task := domain.Task{
			ID: fmt.Sprintf("%s-%02d", prefix, i), Automatic: true, State: "completed", Kind: "text", Complexity: 1,
			Config: domain.Config{Providers: map[string]domain.ProviderConfig{chatGPTPlan: {Kind: chatGPTPlan}},
				Workflow: []domain.Step{{Role: "analyst", Provider: chatGPTPlan}}},
			Turns: []domain.Turn{{Mode: domain.ExecutionFast, Objective: "PRIVATE_SENTINEL"}},
			Attempts: []domain.Attempt{{Step: 0, Provider: chatGPTPlan, Transport: "responses", Model: domain.GPT6Luna,
				ReportedModel: domain.GPT6Luna, Effort: effort, ReportedEffort: effort, ContextBytes: len(optimizationObjective),
				Status: "succeeded", Usage: usage, DurationMS: latency}},
			Results:   map[int]domain.Result{0: {Passed: true, Text: "PRIVATE_RESULT"}},
			Decisions: []domain.ReviewDecision{{Turn: 1, Outcome: "accepted"}},
		}
		cohort, ok := domain.FirstPassCohort(&task, 0, len(optimizationObjective))
		if !ok {
			t.Fatal("seed cohort missing")
		}
		task.Attempts[0].RoutingCohort = &cohort
		if err := e.Store.Create(&task); err != nil {
			t.Fatal(err)
		}
	}
}

func TestSelfOptimizationValidatedProposalAndRuntime(t *testing.T) {
	e, repo := setup(t)
	cfg := optimizationConfig()
	seedOptimizationHistory(t, e, "measured", false, 1)
	report, err := e.OptimizationReport(t.Context(), cfg)
	if err != nil || !report.Ready || len(report.Opportunities) != 1 || report.Observations != 24 {
		t.Fatalf("report=%+v err=%v", report, err)
	}
	o := report.Opportunities[0]
	if o.TrainFrom.Samples != 6 || o.TrainTo.Samples != 6 || o.HoldoutFrom.Samples != 6 || o.HoldoutTo.Samples != 6 ||
		o.Rule.From.Effort != "low" || o.Rule.To.Effort != "minimal" {
		t.Fatalf("unexpected opportunity: %+v", o)
	}
	var calls []domain.Request
	e.registry = func(map[string]domain.ProviderConfig, string) (map[string]domain.Provider, error) {
		return map[string]domain.Provider{chatGPTPlan: testPlanProvider{
			models: []domain.Model{
				{ID: domain.GPT6Luna, Efforts: []string{"minimal", "low"}},
				{ID: domain.GPT56Luna, Efforts: []string{"minimal", "low"}},
			},
			run: func(r domain.Request) (domain.Response, error) {
				calls = append(calls, r)
				if strings.HasPrefix(r.Prompt, "Summarize the measured model-routing") {
					if r.MaxOutputTokens != advisorOutputLimit || r.Write || r.Session != "" ||
						strings.Contains(r.Prompt, "PRIVATE_SENTINEL") || strings.Contains(r.Prompt, "PRIVATE_RESULT") ||
						strings.Contains(r.Prompt, "holdout") {
						t.Errorf("advisor exceeded its constrained interface: %+v", r)
					}
					body, _ := json.Marshal(advisorProposal{Select: []string{o.Rule.ID}, Reason: "measured lower effort"})
					return domain.Response{Text: string(body), Model: r.Model, Effort: r.Effort, Usage: optimizationUsage(400, 0, 50)}, nil
				}
				return domain.Response{Text: "OK", Model: r.Model, Effort: r.Effort, Usage: optimizationUsage(2000, 1000, 200)}, nil
			},
		}}, nil
	}
	if _, err := e.Optimize(t.Context(), cfg, 0, true); err == nil || len(calls) != 0 {
		t.Fatal("optimizer did not require an explicit provider-turn budget")
	}
	cycle, err := e.Optimize(t.Context(), cfg, 1, true)
	if err != nil || cycle.Run == nil || cycle.Run.State != "validated" || cycle.State.Active != cycle.Run.ID ||
		len(cycle.Run.EffectiveRules) != 1 || cycle.Run.AdvisorTask == "" || len(calls) != 1 {
		t.Fatalf("cycle=%+v calls=%d err=%v", cycle, len(calls), err)
	}
	advisor, err := e.Store.Get(cycle.Run.AdvisorTask)
	if err != nil || len(advisor.Attempts) != 1 || advisor.Attempts[0].Model != domain.GPT56Luna {
		t.Fatalf("advisor was not properly recorded: %+v %v", advisor.Attempts, err)
	}
	if _, err := e.Optimize(t.Context(), cfg, 1, true); err != nil || len(calls) != 1 {
		t.Fatalf("same evidence dispatched another advisor: %d %v", len(calls), err)
	}
	run := func(c domain.Config, explicit, want string) domain.Task {
		t.Helper()
		task, err := e.NewAuto(t.Context(), repo, optimizationObjective, c, ModelOverride{ChatGPT: explicit})
		if err == nil {
			task, err = e.Run(t.Context(), task.ID, Options{})
		}
		if err != nil || task.State != "completed" || len(task.Attempts) != 1 || task.Attempts[0].Effort != want {
			t.Fatalf("task state=%s attempts=%+v err=%v", task.State, task.Attempts, err)
		}
		return task
	}
	chosen := run(cfg, "", "minimal")
	if !strings.Contains(chosen.Attempts[0].Reason, "validated optimization") {
		t.Fatal(chosen.Attempts[0].Reason)
	}
	run(cfg, domain.GPT6Luna, "low")
	shadow := cfg
	shadow.Routing.AdaptiveShadow = true
	observed := run(shadow, "", "low")
	if !strings.Contains(observed.Attempts[0].Reason, "shadow:") {
		t.Fatal(observed.Attempts[0].Reason)
	}
	// A newly rejected cohort makes the promoted rule dormant without
	// asking the advisor or scheduling exploratory calls.
	for i := 0; i < 10; i++ {
		regression := chosen
		regression.ID = fmt.Sprintf("regression-%02d", i)
		regression.Decisions = []domain.ReviewDecision{{Turn: 1, Outcome: "rejected"}}
		if err := e.Store.Create(&regression); err != nil {
			t.Fatal(err)
		}
	}
	dormant := run(cfg, "", "low")
	if !strings.Contains(dormant.Attempts[0].Reason, "dormant") {
		t.Fatal(dormant.Attempts[0].Reason)
	}
	if err := e.Store.RollbackOptimization(); err != nil {
		t.Fatal(err)
	}
	run(cfg, "", "low")
	state, err := e.Store.OptimizationState()
	if err != nil || state.Active != "" || state.Previous != cycle.Run.ID {
		t.Fatalf("rollback state=%+v err=%v", state, err)
	}
}

func TestSelfOptimizationRejectsHoldoutAndDoesNotReplay(t *testing.T) {
	e, _ := setup(t)
	cfg := optimizationConfig()
	seedOptimizationHistory(t, e, "holdout", true, 1)
	report, err := e.OptimizationReport(t.Context(), cfg)
	if err != nil || !report.Ready || len(report.Opportunities) != 1 {
		t.Fatalf("training opportunity missing: %+v %v", report, err)
	}
	id := report.Opportunities[0].Rule.ID
	calls := 0
	e.registry = func(map[string]domain.ProviderConfig, string) (map[string]domain.Provider, error) {
		return map[string]domain.Provider{chatGPTPlan: testPlanProvider{run: func(r domain.Request) (domain.Response, error) {
			calls++
			if strings.Contains(r.Prompt, "777777") {
				t.Fatal("holdout usage leaked to the advisor")
			}
			body, _ := json.Marshal(advisorProposal{Select: []string{id}, Reason: "training savings"})
			return domain.Response{Text: string(body), Model: r.Model, Effort: r.Effort, Usage: optimizationUsage(400, 0, 50)}, nil
		}}}, nil
	}
	cycle, err := e.Optimize(t.Context(), cfg, 1, true)
	if err != nil || cycle.Run == nil || cycle.Run.State != "rejected" || cycle.State.Active != "" || !strings.Contains(cycle.Run.Reason, "holdout") {
		t.Fatalf("unverified candidate was promoted: %+v %v", cycle, err)
	}
	if _, err := e.Optimize(t.Context(), cfg, 1, true); err != nil || calls != 1 {
		t.Fatalf("rejected evidence was replayed: %d %v", calls, err)
	}
}

func TestSelfOptimizationNoCallForSparseOrReservedEvidence(t *testing.T) {
	e, _ := setup(t)
	cfg := optimizationConfig()
	e.registry = func(map[string]domain.ProviderConfig, string) (map[string]domain.Provider, error) {
		t.Fatal("optimizer initialized a provider without a new qualified cycle")
		return nil, nil
	}
	cycle, err := e.Optimize(t.Context(), cfg, 1, true)
	if err != nil || cycle.Report.Ready || cycle.Run != nil {
		t.Fatalf("empty history: %+v %v", cycle, err)
	}
	seedOptimizationHistory(t, e, "reserved", false, 1)
	report, err := e.OptimizationReport(t.Context(), cfg)
	if err != nil || !report.Ready {
		t.Fatalf("ready=%t err=%v", report.Ready, err)
	}
	reserved, err := e.Store.ReserveOptimization(domain.OptimizationRun{ID: report.EvidenceID, State: "reserved", AdvisorTask: "uncertain-task"})
	if err != nil || !reserved {
		t.Fatalf("reservation=%t err=%v", reserved, err)
	}
	cycle, err = e.Optimize(t.Context(), cfg, 1, true)
	if err != nil || cycle.Run == nil || cycle.Run.State != "reserved" || cycle.Run.AdvisorTask != "uncertain-task" {
		t.Fatalf("uncertain request: %+v %v", cycle, err)
	}
}

func TestSelfOptimizationStrictProposal(t *testing.T) {
	for _, response := range []string{
		`{}`,
		`{"select":[],"reason":"ok","budget":99}`,
		`{"select":["a","b","c","d","e"],"reason":"too many"}`,
		`{"select":[],"reason":"ok"}{}`,
		`{"select":[],"reason":""}`,
	} {
		if _, err := parseAdvisorProposal(response); err == nil {
			t.Fatalf("invalid proposal accepted: %s", response)
		}
	}
	if proposal, err := parseAdvisorProposal(`{"select":[],"reason":"insufficient evidence"}`); err != nil || len(proposal.Select) != 0 {
		t.Fatalf("abstention rejected: %+v %v", proposal, err)
	}
}

func TestSelfOptimizationNativeRuntime(t *testing.T) {
	e, _ := setup(t)
	repo, err := r13Fixture(t.Context(), e.Dir)
	if err != nil {
		t.Fatal(err)
	}
	cfg := optimizationConfig()
	cfg.Checks = [][]string{{"grep", "-q", "return max(0, n)", "value.go"}}
	cfg.Resources.MaxEffort = "medium"
	calls := 0
	e.registry = func(map[string]domain.ProviderConfig, string) (map[string]domain.Provider, error) {
		return map[string]domain.Provider{chatGPTPlan: testPlanProvider{
			models: []domain.Model{{ID: nativeModel, Efforts: []string{"minimal", "low"}}, {ID: domain.GPT56Luna, Efforts: []string{"low"}}},
			run: func(r domain.Request) (domain.Response, error) {
				calls++
				if strings.HasPrefix(r.Prompt, "Summarize the measured model-routing") {
					if strings.Contains(r.Prompt, repo) {
						t.Fatal("advisor prompt leaked the repository path")
					}
					report, err := e.OptimizationReport(t.Context(), cfg)
					if err != nil || len(report.Opportunities) != 1 {
						t.Fatalf("advisor report=%+v err=%v", report, err)
					}
					body, _ := json.Marshal(advisorProposal{Select: []string{report.Opportunities[0].Rule.ID}, Reason: "verified Native effort improvement"})
					return domain.Response{Text: string(body), Model: r.Model, Effort: r.Effort, Usage: optimizationUsage(400, 0, 50)}, nil
				}
				time.Sleep(3 * time.Millisecond)
				usage := optimizationUsage(10000, 1000, 1000)
				if r.Effort == "minimal" {
					usage = optimizationUsage(2000, 1000, 200)
				}
				return domain.Response{Text: nativePatch(nativeFix), Model: r.Model, Effort: r.Effort, Usage: usage}, nil
			},
		}}, nil
	}
	const objective = "Fix Clamp in value.go."
	run := func(explicit, want string) domain.Task {
		t.Helper()
		task, err := e.NewAuto(t.Context(), repo, objective, cfg, ModelOverride{SinglePass: true, ChatGPT: explicit})
		if err == nil {
			task, err = e.Run(t.Context(), task.ID, Options{})
		}
		if err != nil || task.State != "completed" || len(task.Attempts) != 1 || task.Attempts[0].Effort != want ||
			task.Attempts[0].RoutingCohort == nil {
			t.Fatalf("native state=%s attempts=%+v err=%v", task.State, task.Attempts, err)
		}
		return task
	}
	initial := run(nativeModel, "low")
	// Seed comparable prior observations using the actual Native cohort.
	// Keep the initial real mock sample in the earlier training partition.
	for i := 0; i < 24; i++ {
		task := initial
		task.ID = fmt.Sprintf("native-evidence-%02d", i)
		task.Attempts = append([]domain.Attempt(nil), initial.Attempts...)
		a := &task.Attempts[0]
		a.DurationMS, a.Usage = 1000, optimizationUsage(10000, 1000, 1000)
		if i%2 == 1 {
			a.Effort, a.ReportedEffort = "minimal", "minimal"
			a.DurationMS, a.Usage = 500, optimizationUsage(2000, 1000, 200)
		}
		if err := e.Store.Create(&task); err != nil {
			t.Fatal(err)
		}
	}
	cycle, err := e.Optimize(t.Context(), cfg, 1, true)
	if err != nil || cycle.Run == nil || cycle.Run.State != "validated" || cycle.State.Active == "" {
		t.Fatalf("native cycle=%+v err=%v", cycle, err)
	}
	chosen := run("", "minimal")
	if !strings.Contains(chosen.Attempts[0].Reason, "validated optimization") || calls != 3 {
		t.Fatalf("native optimization was not applied: %s calls=%d", chosen.Attempts[0].Reason, calls)
	}
}

func TestSelfOptimizationCumulativeGenerationsAndRollback(t *testing.T) {
	e, _ := setup(t)
	rule1 := domain.OptimizationRule{ID: "one", Cohort: domain.ModelCohort{Kind: "text"}}
	rule2 := domain.OptimizationRule{ID: "two", Cohort: domain.ModelCohort{Kind: "debugging"}}
	replacement := domain.OptimizationRule{ID: "three", Cohort: rule1.Cohort}
	activate := func(id, previous string, proposed []domain.OptimizationRule) {
		t.Helper()
		merged, err := e.mergeOptimizationRules(previous, proposed)
		if err != nil {
			t.Fatal(err)
		}
		run := domain.OptimizationRun{ID: id, State: "reserved", ExpectedActive: previous}
		reserved, err := e.Store.ReserveOptimization(run)
		if err != nil || !reserved {
			t.Fatalf("reservation=%t err=%v", reserved, err)
		}
		run.State, run.Rules, run.EffectiveRules = "validated", proposed, merged
		if err := e.Store.SaveOptimizationRun(run); err != nil {
			t.Fatal(err)
		}
		if err := e.Store.ActivateOptimization(id); err != nil {
			t.Fatal(err)
		}
	}
	check := func(rule domain.OptimizationRule) {
		t.Helper()
		got, ok, err := e.Store.ActiveOptimizationRule(rule.Cohort)
		if err != nil || !ok || got.ID != rule.ID {
			t.Fatalf("active=%+v ok=%t err=%v", got, ok, err)
		}
	}
	activate("gen1", "", []domain.OptimizationRule{rule1})
	activate("gen2", "gen1", []domain.OptimizationRule{rule2})
	check(rule1)
	check(rule2)
	activate("gen3", "gen2", []domain.OptimizationRule{replacement})
	check(replacement)
	check(rule2)
	if err := e.Store.RollbackOptimization(); err != nil {
		t.Fatal(err)
	}
	check(rule1)
	check(rule2)
}

func TestSelfOptimizationSkipsUnprofitableAdvisor(t *testing.T) {
	e, _ := setup(t)
	seedOptimizationHistory(t, e, "tiny", false, 100)
	e.registry = func(map[string]domain.ProviderConfig, string) (map[string]domain.Provider, error) {
		t.Fatal("advisor initialized for insufficient projected savings")
		return nil, nil
	}
	cycle, err := e.Optimize(t.Context(), optimizationConfig(), 1, true)
	if err != nil || len(cycle.Report.Opportunities) == 0 || cycle.Report.Ready || cycle.Run != nil ||
		!strings.Contains(cycle.Report.Reason, "would not repay") {
		t.Fatalf("unprofitable cycle=%+v err=%v", cycle, err)
	}
}

func TestBackgroundOptimizationCycle(t *testing.T) {
	e, _ := setup(t)
	cfg := optimizationConfig()
	seedOptimizationHistory(t, e, "background", false, 1)
	report, err := e.OptimizationReport(t.Context(), cfg)
	if err != nil || !report.Ready {
		t.Fatalf("report=%+v err=%v", report, err)
	}
	calls := 0
	e.registry = func(map[string]domain.ProviderConfig, string) (map[string]domain.Provider, error) {
		return map[string]domain.Provider{chatGPTPlan: testPlanProvider{
			models: []domain.Model{{ID: domain.GPT6Luna, Efforts: []string{"minimal", "low"}}},
			run: func(r domain.Request) (domain.Response, error) {
				calls++
				body, _ := json.Marshal(advisorProposal{Select: []string{report.Opportunities[0].Rule.ID}, Reason: "measured improvement"})
				return domain.Response{Text: string(body), Model: r.Model, Effort: r.Effort, Usage: optimizationUsage(400, 0, 50)}, nil
			},
		}}, nil
	}
	check, err := e.OptimizeBackground(t.Context(), cfg, 0)
	if err != nil || !check.Ready || calls != 0 {
		t.Fatalf("local-only: %+v / %v / %d", check, err, calls)
	}
	cfg.Routing.AdaptiveShadow = true
	check, err = e.OptimizeBackground(t.Context(), cfg, 24*time.Hour)
	if err != nil || !check.Ready || calls != 0 {
		t.Fatalf("shadow: %+v / %v / %d", check, err, calls)
	}
	cfg.Routing.AdaptiveShadow = false
	check, err = e.OptimizeBackground(t.Context(), cfg, 24*time.Hour)
	if err != nil || check.RunState != "validated" || check.Active != report.EvidenceID || calls != 1 {
		t.Fatalf("cycle: %+v / %v / %d", check, err, calls)
	}
	if err := e.Store.RollbackOptimization(); err != nil {
		t.Fatal(err)
	}
	check, err = e.OptimizeBackground(t.Context(), cfg, 24*time.Hour)
	if err != nil || check.Active != "" || calls != 1 {
		t.Fatalf("replayed rollback: %+v / %v / %d", check, err, calls)
	}
	seedOptimizationHistory(t, e, "additional", false, 1)
	check, err = e.OptimizeBackground(t.Context(), cfg, 24*time.Hour)
	if err != nil || !check.Ready || check.EvidenceID == report.EvidenceID || check.Active != "" || calls != 1 {
		t.Fatalf("cooldown: %+v / %v / %d", check, err, calls)
	}
	persisted, err := e.Store.OptimizationBackgroundCheck()
	if err != nil || persisted.EvidenceID != check.EvidenceID || persisted.CheckedAt.IsZero() {
		t.Fatalf("persisted: %+v / %v", persisted, err)
	}
}

package storage

import (
	"testing"

	"kapell/internal/domain"
)

func TestAdaptiveHistoryAttribution(t *testing.T) {
	s, err := Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	passed, failed := true, false
	input, output := int64(900), int64(100)
	base := func(id string) domain.Task {
		return domain.Task{ID: id, State: "completed", Automatic: true, Repo: "/project", Kind: "debugging", Complexity: 2,
			Turns: []domain.Turn{{Mode: domain.ExecutionDirect}}, Config: domain.Config{
				Providers: map[string]domain.ProviderConfig{"codex": {Kind: "codex"}}, Workflow: []domain.Step{{Role: "implementer"}, {Role: "tester"}},
				Checks: [][]string{{"check-project"}}},
			Attempts: []domain.Attempt{{Provider: "codex", Model: domain.GPT6Sol, ReportedModel: domain.GPT6Sol, Effort: "low", ReportedEffort: "low",
				Transport: "app-server", ContextBytes: 1200, Status: "succeeded", Validation: &passed, DurationMS: 200,
				Usage: domain.Usage{Input: &input, Output: &output}}}}
	}
	create := func(id string, change func(*domain.Task)) {
		t.Helper()
		task := base(id)
		if change != nil {
			change(&task)
		}
		if err := s.Create(&task); err != nil {
			t.Fatal(err)
		}
	}
	cohortTask := base("cohort")
	cohort, ok := domain.FirstPassCohort(&cohortTask, 0, 1200)
	if !ok {
		t.Fatal("fixture cohort missing")
	}
	create("verified", nil)
	create("rejected", func(t *domain.Task) { t.Decisions = []domain.ReviewDecision{{Turn: 1, Outcome: "rejected"}} })
	create("repair", func(t *domain.Task) {
		t.Attempts[0].Validation = &failed
		t.Attempts = append(t.Attempts, domain.Attempt{Status: "succeeded", Step: 2})
	})
	create("no-progress", func(t *domain.Task) { t.State, t.Attempts[0].Status = "failed", "no_progress" })
	create("missing-tokens", func(t *domain.Task) { t.Attempts[0].Usage.Scope = "thread_total" })
	create("continued", func(t *domain.Task) {
		t.Attempts[0].RoutingCohort = &cohort
		t.State, t.Kind, t.Complexity = "pending", "text", 1
		t.Repo = "/later-project"
		t.Turns = append(t.Turns, domain.Turn{Start: 2, Mode: domain.ExecutionFast})
		t.Attempts = append(t.Attempts, domain.Attempt{Step: 2, Status: "running"})
	})
	create("excluded-current", nil)
	create("undo", func(t *domain.Task) { t.Decisions = []domain.ReviewDecision{{Turn: 1, Outcome: "undone"}} })
	create("wrong-model", func(t *domain.Task) { t.Attempts[0].ReportedModel = domain.GPT62Sol })
	create("unknown-model", func(t *domain.Task) { t.Attempts[0].ReportedModel = "" })
	create("wrong-effort", func(t *domain.Task) { t.Attempts[0].ReportedEffort = "medium" })
	create("session", func(t *domain.Task) { t.Attempts[0].SessionReused = true })
	create("network", func(t *domain.Task) {
		t.State, t.Attempts[0].Status, t.Attempts[0].FailureKind = "failed", "failed", "network"
	})
	create("unverified", func(t *domain.Task) { t.Attempts[0].Validation = nil })
	create("cancelled", func(t *domain.Task) { t.State = "cancelled"; t.Attempts[0].RoutingCohort = &cohort })
	create("different-context", func(t *domain.Task) { t.Attempts[0].ContextBytes = 5000 })
	create("different-project", func(t *domain.Task) { t.Repo = "/other" })
	create("different-checks", func(t *domain.Task) { t.Config.Checks = [][]string{{"git", "diff", "--check"}} })
	create("different-normalization", func(t *domain.Task) { t.Config.Routing.NormalizeGo = true })
	create("self-hosting", func(t *domain.Task) { t.SelfHosting = true })
	create("different-scope", func(t *domain.Task) {
		t.Turns[0].Classification = &domain.Classification{Profile: domain.TaskProfile{Scope: domain.ScopeMultiFile}}
	})
	create("approval", func(t *domain.Task) {
		i := 0
		t.Events = []domain.Event{{Attempt: &i, Message: "codex approval requested · command"}}
	})
	history, err := s.AdaptiveHistory("excluded-current", cohort)
	if err != nil || len(history) != 1 {
		t.Fatalf("history=%+v err=%v", history, err)
	}
	m := history[0]
	if m.Samples != 6 || m.Verified != 3 || m.TokenSamples != 5 || m.Tokens != 5000 || m.LatencySamples != 6 || m.LatencyMS != 1200 {
		t.Fatalf("unexpected first-pass evidence: %+v", m)
	}
}

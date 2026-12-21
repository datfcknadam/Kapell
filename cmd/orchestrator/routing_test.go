package main

import (
	"bytes"
	"encoding/json"
	"os"
	"path/filepath"
	"testing"

	"kapell/internal/domain"
	"kapell/internal/storage"
)

func TestRouteExplainDoesNotOpenState(t *testing.T) {
	state := filepath.Join(t.TempDir(), "state")
	var out bytes.Buffer
	cmd := command()
	cmd.SetOut(&out)
	cmd.SetArgs([]string{"--state-dir", state, "route", "explain", "Reply with exactly OK"})
	if err := cmd.Execute(); err != nil {
		t.Fatal(err)
	}
	var result struct {
		SelectedMode   domain.ExecutionMode   `json:"selected_mode"`
		Classification *domain.Classification `json:"classification"`
	}
	if err := json.Unmarshal(out.Bytes(), &result); err != nil || result.Classification == nil || result.Classification.Reason != "offline_preparation" || result.Classification.Requested {
		t.Fatalf("offline route: %q (%v)", out.String(), err)
	}
	if _, err := os.Stat(state); !os.IsNotExist(err) {
		t.Fatalf("route opened state: %v", err)
	}
}

func TestRouteEvidenceReadsSavedState(t *testing.T) {
	state := t.TempDir()
	store, err := storage.Open(state)
	if err != nil {
		t.Fatal(err)
	}
	for _, id := range []string{"observed", "target"} {
		task := domain.Task{ID: id, Automatic: true, State: "completed", Kind: "text", Complexity: 1,
			Turns: []domain.Turn{{Mode: domain.ExecutionFast}}, Decisions: []domain.ReviewDecision{{Turn: 1, Outcome: "accepted"}},
			Config: domain.Config{Workflow: []domain.Step{{Role: "analyst"}}, Providers: map[string]domain.ProviderConfig{"chatgpt-plan": {Kind: "chatgpt-plan"}}},
			Attempts: []domain.Attempt{{Provider: "chatgpt-plan", Model: domain.GPT6Luna, ReportedModel: domain.GPT6Luna, Effort: "low",
				Transport: "responses", Status: "succeeded", ContextBytes: 32, Reason: "recorded choice"}}}
		if err := store.Create(&task); err != nil {
			t.Fatal(err)
		}
	}
	if err := store.Close(); err != nil {
		t.Fatal(err)
	}
	var out bytes.Buffer
	cmd := command()
	cmd.SetOut(&out)
	cmd.SetArgs([]string{"--state-dir", state, "route", "evidence", "target"})
	if err := cmd.Execute(); err != nil {
		t.Fatal(err)
	}
	var result struct {
		Eligible bool                   `json:"eligible"`
		Decision string                 `json:"decision"`
		History  []domain.ModelEvidence `json:"observations"`
	}
	if err := json.Unmarshal(out.Bytes(), &result); err != nil || !result.Eligible || result.Decision != "recorded choice" ||
		len(result.History) != 1 || result.History[0].Samples != 1 || result.History[0].Verified != 1 {
		t.Fatalf("evidence: %s (%v)", out.String(), err)
	}
}

func TestUsageAggregationKeepsMissingValuesUnknown(t *testing.T) {
	a, b := int64(100), int64(300)
	tasks := []domain.Task{
		{State: "completed", Turns: []domain.Turn{{Mode: domain.ExecutionNative}}, Decisions: []domain.ReviewDecision{{Turn: 1, Outcome: "accepted"}}, Attempts: []domain.Attempt{{Usage: domain.Usage{Input: &a}}}},
		{State: "failed", Turns: []domain.Turn{{Mode: domain.ExecutionNative}}, Attempts: []domain.Attempt{{Usage: domain.Usage{Input: &b}}}},
		{State: "completed", Turns: []domain.Turn{{Mode: domain.ExecutionDirect}}, Attempts: []domain.Attempt{{Usage: domain.Usage{Input: &a}}, {Status: "failed"}}},
	}
	report := aggregateStats(tasks)
	g := report["by_mode"].(map[domain.ExecutionMode]map[string]any)
	if *g[domain.ExecutionNative]["median_input"].(*float64) != 200 ||
		*g[domain.ExecutionNative]["success_rate_finished"].(*float64) != 0.5 ||
		g[domain.ExecutionDirect]["median_input"].(*float64) != nil ||
		*report["native_share_of_routed_tasks"].(*float64) != 2.0/3 {
		t.Fatalf("incorrect measured aggregation: %+v", report)
	}
}

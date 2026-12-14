package main

import (
	"bytes"
	"encoding/json"
	"os"
	"path/filepath"
	"testing"

	"kapell/internal/domain"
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
	var result map[string]any
	if err := json.Unmarshal(out.Bytes(), &result); err != nil || result["selected_mode"] != "fast" {
		t.Fatalf("route: %q (%v)", out.String(), err)
	}
	if _, err := os.Stat(state); !os.IsNotExist(err) {
		t.Fatalf("route opened state: %v", err)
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

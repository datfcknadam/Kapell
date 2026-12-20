package router

import (
	"testing"

	"kapell/internal/domain"
)

func TestOptimizationRuleRespectsCatalogAndPolicy(t *testing.T) {
	base := Candidate{Name: "codex", Transport: "app-server", Model: domain.Model{ID: domain.GPT6Sol, Efforts: []string{"low", "medium"}}, Effort: "medium"}
	rule := domain.OptimizationRule{ID: "test", From: candidateArm(base), To: domain.ModelArm{Provider: "codex", Transport: "app-server", Model: domain.GPT6Sol, Effort: "low"}}
	from := domain.ModelEvidence{Provider: "codex", Transport: "app-server", Model: domain.GPT6Sol, Effort: "medium",
		Samples: 6, Verified: 6, TokenSamples: 6, CacheSamples: 6, LatencySamples: 6,
		Tokens: 6000, UncachedTokens: 4800, OutputTokens: 600, LatencyMS: 6000}
	to := from
	to.Effort, to.Tokens, to.UncachedTokens, to.OutputTokens, to.LatencyMS = "low", 2600, 2000, 300, 4000
	history := []domain.ModelEvidence{from, to}
	if c, _, ok := ApplyOptimization([]Candidate{base}, base, domain.RoutingPolicy{}, rule, history); !ok || c.Effort != "low" {
		t.Fatalf("qualified effort change missing: %+v", c)
	}
	for _, policy := range []domain.RoutingPolicy{
		{Policy: "quality"},
		{MaxAutomaticReasoningEffort: "minimal"},
		{ExcludedModelPatterns: []string{domain.GPT6Sol}},
		{PreferredModels: []string{domain.GPT62Sol}},
	} {
		if _, _, ok := ApplyOptimization([]Candidate{base}, base, policy, rule, history); ok {
			t.Fatalf("rule bypassed policy %+v", policy)
		}
	}
	unsupported := base
	unsupported.Model.Efforts = []string{"medium"}
	if _, _, ok := ApplyOptimization([]Candidate{unsupported}, unsupported, domain.RoutingPolicy{}, rule, history); ok {
		t.Fatal("rule bypassed catalog effort")
	}
	to.CacheSamples = 5
	if _, ok := OptimizationGain(from, to); ok {
		t.Fatal("incomplete cache evidence qualified")
	}
}

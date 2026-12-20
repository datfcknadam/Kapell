package router

import (
	"testing"

	"kapell/internal/domain"
)

func TestRepairKeepsPolicyAndContext(t *testing.T) {
	previous := domain.Attempt{Provider: "plan", Transport: "responses", Model: domain.GPT6Sol, Effort: "low"}
	ranked := []Candidate{
		{Name: "plan", Transport: "responses", Model: domain.Model{ID: domain.GPT62Sol}, Effort: "low"},
		{Name: "plan", Transport: "responses", Model: domain.Model{ID: domain.GPT6Sol}, Effort: "low"},
		{Name: "plan", Transport: "responses", Model: domain.Model{ID: "gpt-6.3-astra"}, Effort: "high"},
	}
	for _, tc := range []struct {
		cap, profile, model, effort string
		warm                        bool
	}{
		{"medium", "economy", domain.GPT6Sol, "medium", false},
		{"low", "economy", domain.GPT62Sol, "low", false},
		{"low", "economy", domain.GPT6Sol, "low", true},
		{"low", "quality", domain.GPT62Sol, "low", true},
	} {
		c, _, ok := Repair(ranked, domain.RoutingPolicy{Policy: tc.profile, MaxAutomaticReasoningEffort: tc.cap}, previous, tc.warm, 1000)
		if !ok || c.Model.ID != tc.model || c.Effort != tc.effort {
			t.Fatalf("case %+v: candidate %+v", tc, c)
		}
	}
	c, _, ok := Repair(ranked, domain.RoutingPolicy{MaxAutomaticReasoningEffort: "low", ExcludedModelPatterns: []string{domain.GPT62Sol}}, previous, false, 1000)
	if !ok || c.Model.ID != domain.GPT6Sol {
		t.Fatal("repair bypassed exclusion")
	}
}

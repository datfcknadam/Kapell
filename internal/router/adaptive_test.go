package router

import (
	"strings"
	"testing"

	"kapell/internal/domain"
)

func TestAdaptiveDecisionProfiles(t *testing.T) {
	baseline := Candidate{Name: "codex", Transport: "app-server", Model: domain.Model{ID: sol6}, Effort: "low"}
	alternative := Candidate{Name: "codex", Transport: "app-server", Model: domain.Model{ID: sol62}, Effort: "low"}
	base := domain.ModelEvidence{Provider: baseline.Name, Model: sol6, Transport: baseline.Transport, Effort: "low", Samples: 6, Verified: 6,
		TokenSamples: 6, Tokens: 6000, LatencySamples: 6, LatencyMS: 6000}
	fast := base
	fast.Model, fast.Tokens, fast.LatencyMS = sol62, 3600, 3600
	for _, tc := range []struct {
		name, policy string
		change       func(*domain.ModelEvidence, *domain.ModelEvidence, *Candidate)
		want         string
	}{
		{"economy", "economy", nil, sol62},
		{"balanced", "balanced", nil, sol62},
		{"quality stays", "quality", nil, sol6},
		{"quality improvement", "quality", func(b, _ *domain.ModelEvidence, _ *Candidate) { b.Verified = 5 }, sol62},
		{"sparse", "economy", func(_, a *domain.ModelEvidence, _ *Candidate) { a.Samples, a.Verified = 5, 5 }, sol6},
		{"unobserved baseline", "economy", func(b, _ *domain.ModelEvidence, _ *Candidate) { b.Samples, b.Verified = 0, 0 }, sol6},
		{"weaker verification", "economy", func(_, a *domain.ModelEvidence, _ *Candidate) { a.Verified = 5 }, sol6},
		{"missing usage", "economy", func(_, a *domain.ModelEvidence, _ *Candidate) { a.TokenSamples = 5 }, sol6},
		{"missing latency", "economy", func(_, a *domain.ModelEvidence, _ *Candidate) { a.LatencySamples = 5 }, sol6},
		{"economy latency regression", "economy", func(_, a *domain.ModelEvidence, _ *Candidate) { a.LatencyMS = 9000 }, sol6},
		{"effort mismatch", "economy", func(_, a *domain.ModelEvidence, _ *Candidate) { a.Effort = "medium" }, sol6},
		{"different runtime", "economy", func(_, a *domain.ModelEvidence, c *Candidate) { a.Transport, c.Transport = "exec", "exec" }, sol6},
		{"premium", "economy", func(_, _ *domain.ModelEvidence, c *Candidate) { c.premiumFallback = true }, sol6},
		{"paid", "economy", func(_, _ *domain.ModelEvidence, c *Candidate) { c.Caps.Paid = true }, sol6},
		{"small saving", "economy", func(_, a *domain.ModelEvidence, _ *Candidate) { a.Tokens = 5400 }, sol6},
		{"balanced latency regression", "balanced", func(_, a *domain.ModelEvidence, _ *Candidate) { a.LatencyMS = 9000 }, sol6},
		{"uncertain vs large baseline", "economy", func(b, _ *domain.ModelEvidence, _ *Candidate) {
			b.Samples, b.Verified, b.TokenSamples, b.Tokens = 600, 600, 600, 600000
		}, sol6},
	} {
		t.Run(tc.name, func(t *testing.T) {
			b, a, candidate := base, fast, alternative
			if tc.change != nil {
				tc.change(&b, &a, &candidate)
			}
			chosen, reason := Adapt([]Candidate{baseline, candidate}, domain.RoutingPolicy{Policy: tc.policy}, []domain.ModelEvidence{b, a})
			if chosen.Model.ID != tc.want || !strings.Contains(reason, "adaptive") {
				t.Fatalf("chosen=%s reason=%q, want %s", chosen.Model.ID, reason, tc.want)
			}
		})
	}
}

func TestR23AdaptiveRejectsCostComponentRegression(t *testing.T) {
	baseline := Candidate{Name: "codex", Transport: "app-server", Model: domain.Model{ID: sol6}, Effort: "low"}
	alternative := Candidate{Name: "codex", Transport: "app-server", Model: domain.Model{ID: sol62}, Effort: "low"}
	base := domain.ModelEvidence{Provider: "codex", Model: sol6, Transport: "app-server", Effort: "low",
		Samples: 6, Verified: 6, TokenSamples: 6, Tokens: 6000, CacheSamples: 6, UncachedTokens: 600, OutputTokens: 600,
		LatencySamples: 6, LatencyMS: 6000}
	alt := base
	alt.Model, alt.Tokens, alt.LatencyMS = sol62, 3600, 3600
	policy := domain.RoutingPolicy{AdaptiveStages: true}
	for _, tc := range []struct {
		uncached, output int64
		want             string
	}{
		{700, 600, sol6},
		{400, 700, sol6},
		{400, 500, sol62},
	} {
		alt.UncachedTokens, alt.OutputTokens = tc.uncached, tc.output
		chosen, _ := Adapt([]Candidate{baseline, alternative}, policy, []domain.ModelEvidence{base, alt})
		if chosen.Model.ID != tc.want {
			t.Fatalf("case %+v: %s", tc, chosen.Model.ID)
		}
	}
}

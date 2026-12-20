package router

import (
	"fmt"
	"slices"

	"kapell/internal/domain"
)

func candidateArm(c Candidate) domain.ModelArm {
	return domain.ModelArm{Provider: c.Name, Transport: c.Transport, Model: c.Model.ID, Effort: c.Effort}
}

func measuredCandidate(m domain.ModelEvidence) Candidate {
	return Candidate{Name: m.Provider, Transport: m.Transport, Model: domain.Model{ID: m.Model}, Effort: m.Effort}
}

func OptimizationMeasured(m domain.ModelEvidence) bool {
	return m.Samples >= minComparableSamples && m.TokenSamples == m.Samples &&
		m.CacheSamples == m.Samples && m.LatencySamples == m.Samples
}

// OptimizationGain estimates uncached input plus output savings on a measured
// cohort, using the existing conservative economy selection thresholds.
func OptimizationGain(from, to domain.ModelEvidence) (int64, bool) {
	if from.Arm() == to.Arm() || from.Provider != to.Provider || from.Transport != to.Transport ||
		!subscription(from.Transport) || from.Verified == 0 || to.Verified == 0 ||
		domain.IsAstra(from.Model) || domain.IsAstra(to.Model) ||
		!domain.NamedModel(from.Model) || !domain.NamedModel(to.Model) ||
		domain.AutomaticEffortLevel(from.Effort) < 0 || domain.AutomaticEffortLevel(to.Effort) < 0 ||
		!OptimizationMeasured(from) || !OptimizationMeasured(to) {
		return 0, false
	}
	base, alternative := measuredCandidate(from), measuredCandidate(to)
	selected, _ := Adapt([]Candidate{base, alternative}, domain.RoutingPolicy{Policy: "economy", AdaptiveStages: true}, []domain.ModelEvidence{from, to})
	if candidateArm(selected) != to.Arm() {
		return 0, false
	}
	// A model advisor must repay its fresh inference overhead. No
	// conversion of cached tokens to subscription quota is assumed.
	gain := float64(from.UncachedTokens) + float64(from.OutputTokens) -
		(float64(to.UncachedTokens)+float64(to.OutputTokens))*float64(from.Verified)/float64(to.Verified)
	return int64(gain), gain >= 1
}

// OptimizationArmAllowed screens measured alternatives against current resource
// policy. Actual model capabilities and context are checked at dispatch.
func OptimizationArmAllowed(cohort domain.ModelCohort, arm domain.ModelArm, policy domain.RoutingPolicy, resources domain.ResourceBudget) bool {
	policy = resources.Routing(policy)
	level := domain.AutomaticEffortLevel(arm.Effort)
	if !policy.AdaptiveEnabled() || policy.Profile() == "quality" || level < 0 || level > policy.EffortLimit() ||
		!resources.AllowsModel(arm.Model) || !resources.AllowsTransport(arm.Transport) ||
		domain.IsAstra(arm.Model) || policy.Excluded(arm.Model) || !slices.Contains(policy.Preferred(), arm.Model) {
		return false
	}
	if cohort.Mode == domain.ExecutionNative {
		return policy.AdaptiveStages && arm.Transport == "responses"
	}
	return slices.Contains(modelOrder(policy, Kind(cohort.Role, cohort.Kind), cohort.Complexity), arm.Model)
}

// ApplyOptimization substitutes a promoted, still qualified arm for the
// existing selection. Changed policy, catalog, effort support or history makes
// the rule dormant. Explicit decisions never invoke this function.
func ApplyOptimization(ranked []Candidate, chosen Candidate, policy domain.RoutingPolicy, rule domain.OptimizationRule, history []domain.ModelEvidence) (Candidate, string, bool) {
	if candidateArm(chosen) != rule.From || chosen.Caps.Paid || chosen.premiumFallback || !policy.AdaptiveEnabled() || policy.Profile() == "quality" ||
		domain.IsAstra(rule.To.Model) || policy.Excluded(rule.To.Model) || !slices.Contains(policy.Preferred(), rule.To.Model) {
		return chosen, "", false
	}
	level := domain.AutomaticEffortLevel(rule.To.Effort)
	if level < 0 || level > policy.EffortLimit() {
		return chosen, "", false
	}
	for _, c := range ranked {
		if c.Name != rule.To.Provider || c.Transport != rule.To.Transport || c.Model.ID != rule.To.Model ||
			c.Caps.Paid || c.premiumFallback {
			continue
		}
		if !slices.Contains(c.Model.Efforts, rule.To.Effort) && !(c.Transport == "responses" && len(c.Model.Efforts) == 0) {
			continue
		}
		c.Effort = rule.To.Effort
		if _, ok := OptimizationGain(evidenceFor(chosen, history), evidenceFor(c, history)); ok {
			return c, fmt.Sprintf("validated optimization %s: %s/%s to %s/%s", rule.ID, chosen.Model.ID, chosen.Effort, c.Model.ID, c.Effort), true
		}
	}
	return chosen, "", false
}

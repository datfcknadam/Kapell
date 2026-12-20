package router

import (
	"fmt"
	"slices"

	"kapell/internal/domain"
)

// Repair selects among catalog-confirmed candidates already admitted by the
// task policy. Prefer changing effort on the same model: another model has to
// reconstruct the state and may lose the existing prompt cache.
func Repair(ranked []Candidate, policy domain.RoutingPolicy, previous domain.Attempt, warmContext bool, handoffBytes int) (Candidate, string, bool) {
	level := domain.AutomaticEffortLevel(previous.Effort)
	if level < 0 {
		return Candidate{}, "", false
	}
	eligible := func(c Candidate) bool {
		return c.Name == previous.Provider && c.Transport == previous.Transport &&
			subscription(c.Transport) && !c.Caps.Paid && !c.premiumFallback &&
			!domain.IsAstra(c.Model.ID) && !policy.Excluded(c.Model.ID)
	}
	var same *Candidate
	for _, c := range ranked {
		if !eligible(c) || c.Model.ID != previous.Model {
			continue
		}
		for next := level + 1; next <= policy.EffortLimit(); next++ {
			if slices.Contains(c.Model.Efforts, domain.AutomaticEffortAt(next)) || (c.Transport == "responses" && len(c.Model.Efforts) == 0) {
				c.Effort = domain.AutomaticEffortAt(next)
				return c, fmt.Sprintf("verified repair: retain %s, raise effort %s to %s", c.Model.ID, previous.Effort, c.Effort), true
			}
		}
		if level <= policy.EffortLimit() && (slices.Contains(c.Model.Efforts, previous.Effort) || len(c.Model.Efforts) == 0 && c.Transport == "responses") {
			c.Effort = previous.Effort
			same = &c
		}
	}
	// Economy/balanced can reuse the validated session or stable prompt
	// prefix at the effort ceiling. A previous cache hit is evidence of
	// potential reuse, not a guarantee of the next provider cache hit.
	if same != nil && warmContext && policy.Profile() != "quality" {
		return *same, fmt.Sprintf("verified repair: retain %s to preserve context; cold handoff %d bytes", previous.Model, handoffBytes), true
	}
	// Only the explicitly known economy tiers have a configured ordering.
	// Unknown catalog models remain eligible for ordinary first-stage routing.
	tiers := []string{domain.GPT56Luna, domain.GPT6Luna, domain.GPT6Sol, domain.GPT62Sol}
	current := slices.Index(tiers, previous.Model)
	if current >= 0 {
		for _, model := range tiers[current+1:] {
			for _, c := range ranked {
				if eligible(c) && c.Model.ID == model && domain.AutomaticEffortLevel(c.Effort) >= level {
					return c, fmt.Sprintf("verified repair: switch %s to %s after effort ceiling; cold handoff %d bytes", previous.Model, c.Model.ID, handoffBytes), true
				}
			}
		}
	}
	if same != nil {
		return *same, "verified repair: retain model with updated diagnostic; no permitted higher tier", true
	}
	return Candidate{}, "", false
}

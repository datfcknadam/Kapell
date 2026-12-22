package router

import (
	"slices"
	"strings"

	"kapell/internal/domain"
)

const (
	luna56 = domain.GPT56Luna
	luna6  = domain.GPT6Luna
	sol6   = domain.GPT6Sol
	sol62  = domain.GPT62Sol
)

func subscription(transport string) bool {
	return transport == "responses" || transport == "exec" || transport == "app-server"
}

func modelOrder(policy domain.RoutingPolicy, kind string, complexity int) []string {
	base := policy.Preferred()
	var preferred []string
	switch kind {
	case "classification", "summarization":
		preferred = []string{luna56, luna6}
	case "text":
		preferred = []string{luna6, luna56}
	case "planning", "code_review", "architecture", "research":
		preferred = []string{sol62, sol6}
	default:
		preferred = []string{sol6, sol62}
		if complexity >= 3 || (complexity >= 2 && policy.Profile() == "quality") {
			preferred = []string{sol62, sol6}
		}
	}
	var order []string
	for _, id := range preferred {
		if slices.Contains(base, id) {
			order = append(order, id)
		}
	}
	for _, id := range base {
		if !slices.Contains([]string{luna56, luna6, sol6, sol62}, id) {
			order = append(order, id)
		}
	}
	return order
}

// Select applies policy before ranking. Subscription catalogs may contain a
// provider default or new tiers, so only named allow-listed models are automatic.
func Select(items []Candidate, policy domain.RoutingPolicy, explicit, kind string, writing, parallel bool, contextBytes, complexity, retry int, exactEffort ...string) []Candidate {
	order := modelOrder(policy, kind, complexity)
	filtered := make([]Candidate, 0, len(items))
	for _, c := range items {
		id := c.Model.ID
		c.premiumFallback = explicit == "" && policy.Excluded(id)
		if explicit != "" && explicit != id || domain.IsAstra(id) && explicit == "" ||
			c.premiumFallback && (!policy.AllowPremiumModels || !policy.AllowPremiumFallback || retry == 0) {
			continue
		}
		if subscription(c.Transport) {
			if !domain.NamedModel(id) || (explicit == "" && !slices.Contains(order, id)) {
				continue
			}
		}
		if subscription(c.Transport) {
			c.policyOrder = slices.Index(order, id) + 1
		}
		if len(exactEffort) > 0 && exactEffort[0] != "" {
			if !slices.Contains(c.Model.Efforts, exactEffort[0]) {
				continue
			}
			c.Effort = exactEffort[0]
		} else {
			c.Effort = policyEffort(policy, c, kind, complexity, retry)
		}
		if subscription(c.Transport) && c.Effort == "" {
			continue
		}
		filtered = append(filtered, c)
	}
	ranked := Rank(filtered, kind, writing, parallel, contextBytes, complexity)
	if kind == domain.KindAgentRequest && explicit == "" {
		slices.SortStableFunc(ranked, func(a, b Candidate) int {
			return domain.AutomaticEffortLevel(b.Effort) - domain.AutomaticEffortLevel(a.Effort)
		})
	}
	return ranked
}

func policyEffort(policy domain.RoutingPolicy, c Candidate, kind string, complexity, retry int) string {
	want := "low"
	switch kind {
	case domain.KindAgentRequest:
		if complexity >= 3 {
			want = "high"
		} else if complexity >= 2 {
			want = "medium"
		}
	case "classification", "summarization", "text":
	case "planning", "code_review", "research":
		want = "medium"
	case "architecture":
		want = "high"
	default:
		if complexity >= 3 || (complexity >= 2 && (policy.Profile() != "economy" || strings.EqualFold(c.Model.ID, sol62))) {
			want = "medium"
		}
		if complexity >= 3 && policy.Profile() == "quality" {
			want = "high"
		}
	}
	if kind == "text" || kind == "classification" || kind == "summarization" {
		retry = 0
	}
	level := min(policy.EffortLimit(), domain.AutomaticEffortLevel(want)+retry)
	for ; level >= 0; level-- {
		effort := domain.AutomaticEffortAt(level)
		if slices.Contains(c.Model.Efforts, effort) || (c.Transport == "responses" && len(c.Model.Efforts) == 0) {
			return effort
		}
	}
	return ""
}

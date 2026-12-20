package router

import (
	"fmt"
	"math"

	"kapell/internal/domain"
)

const minComparableSamples = 6

func evidenceFor(c Candidate, history []domain.ModelEvidence) domain.ModelEvidence {
	for _, m := range history {
		if m.Provider == c.Name && m.Model == c.Model.ID && m.Transport == c.Transport && m.Effort == c.Effort {
			return m
		}
	}
	return domain.ModelEvidence{}
}

// Wilson's lower bound guards against promoting a barely sampled alternative
// over a well-observed baseline. The threshold is a conservative policy, not
// a claim that the observational cohorts are randomized trials.
func reliability(m domain.ModelEvidence) float64 {
	if m.Samples == 0 {
		return 0
	}
	n, rate := float64(m.Samples), float64(m.Verified)/float64(m.Samples)
	const z = 1.96
	return (rate + z*z/(2*n) - z*math.Sqrt((rate*(1-rate)+z*z/(4*n))/n)) / (1 + z*z/n)
}

func perVerified(total, measured int64, m domain.ModelEvidence) float64 {
	if measured != m.Samples || measured == 0 || m.Verified == 0 || total <= 0 {
		return math.Inf(1)
	}
	return float64(total) / float64(m.Verified)
}

// Adapt can only reorder already eligible, non-paid models within the static
// winner's provider and transport. Classification, retry and explicit model
// decisions do not use this function. No exploration turns are scheduled.
func Adapt(ranked []Candidate, policy domain.RoutingPolicy, history []domain.ModelEvidence) (Candidate, string) {
	baseline := ranked[0]
	base := evidenceFor(baseline, history)
	if base.Samples < minComparableSamples {
		return baseline, fmt.Sprintf("adaptive: static policy (%d/%d comparable baseline observations)", base.Samples, minComparableSamples)
	}
	chosen, best, bestGain := baseline, base, 0.0
	baseRate := float64(base.Verified) / float64(base.Samples)
	baseTokens := perVerified(base.Tokens, base.TokenSamples, base)
	baseLatency := perVerified(base.LatencyMS, base.LatencySamples, base)
	for _, candidate := range ranked[1:] {
		if candidate.Name != baseline.Name || candidate.Transport != baseline.Transport || candidate.Caps.Paid || candidate.premiumFallback ||
			baseline.Caps.Paid || baseline.premiumFallback || !subscription(candidate.Transport) {
			continue
		}
		observed := evidenceFor(candidate, history)
		if observed.Samples < minComparableSamples || observed.Verified < 5 {
			continue
		}
		rate := float64(observed.Verified) / float64(observed.Samples)
		if rate < max(0.8, baseRate) || reliability(observed)+0.05 < reliability(base) {
			continue
		}
		// With complete component measurements, reject apparent total-token
		// savings that increase uncached input or output per verified task.
		// Subscription quota has no known conversion from token components.
		if policy.AdaptiveStages && policy.Profile() != "quality" && base.Verified > 0 {
			multiplier := float64(observed.Verified) / float64(base.Verified)
			if base.CacheSamples == base.Samples && observed.CacheSamples == observed.Samples &&
				float64(observed.UncachedTokens) > float64(base.UncachedTokens)*multiplier {
				continue
			}
			if base.TokenSamples == base.Samples && observed.TokenSamples == observed.Samples &&
				float64(observed.OutputTokens) > float64(base.OutputTokens)*multiplier {
				continue
			}
		}
		tokens := perVerified(observed.Tokens, observed.TokenSamples, observed)
		latency := perVerified(observed.LatencyMS, observed.LatencySamples, observed)
		gain := 0.0
		switch policy.Profile() {
		case "quality":
			if rate-baseRate >= 0.10 {
				gain = rate - baseRate
			}
		case "balanced":
			if !math.IsInf(baseTokens, 1) && !math.IsInf(baseLatency, 1) && tokens <= baseTokens*1.05 && latency <= baseLatency*1.10 {
				gain = max(1-tokens/baseTokens, 1-latency/baseLatency)
				if gain < 0.20 {
					gain = 0
				}
			}
		default:
			if base.LatencySamples != base.Samples || observed.LatencySamples != observed.Samples ||
				math.IsInf(latency, 1) || latency > baseLatency*1.10 {
				continue
			}
			if base.Verified == 0 && base.TokenSamples == base.Samples && !math.IsInf(tokens, 1) {
				gain = 1
			} else if !math.IsInf(baseTokens, 1) && tokens <= baseTokens*0.80 {
				gain = 1 - tokens/baseTokens
			}
		}
		if gain > bestGain {
			chosen, best, bestGain = candidate, observed, gain
		}
	}
	if bestGain == 0 {
		return baseline, fmt.Sprintf("adaptive: static policy (%d/%d baseline verified; no qualified improvement)", base.Verified, base.Samples)
	}
	return chosen, fmt.Sprintf("adaptive %s: %s/%s %d/%d verified, %s tokens and %s ms per verified first pass; baseline %s/%s %d/%d, %s tokens and %s ms",
		policy.Profile(), chosen.Model.ID, chosen.Effort, best.Verified, best.Samples, metric(perVerified(best.Tokens, best.TokenSamples, best)),
		metric(perVerified(best.LatencyMS, best.LatencySamples, best)), baseline.Model.ID, baseline.Effort, base.Verified, base.Samples,
		metric(baseTokens), metric(baseLatency))
}

func metric(value float64) string {
	if math.IsInf(value, 1) || math.IsNaN(value) {
		return "N/A"
	}
	return fmt.Sprintf("%.0f", value)
}

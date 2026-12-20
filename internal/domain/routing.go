package domain

import (
	"fmt"
	"path"
	"slices"
	"strings"
)

type RoutingPolicy struct {
	Adaptive                    *bool            `yaml:"adaptive,omitempty" json:"adaptive,omitempty"`
	AdaptiveStages              bool             `yaml:"adaptive_stages,omitempty" json:"adaptive_stages,omitempty"`
	AdaptiveShadow              bool             `yaml:"adaptive_shadow,omitempty" json:"adaptive_shadow,omitempty"`
	Classifier                  ClassifierConfig `yaml:"classifier,omitempty" json:"classifier,omitzero"`
	Policy                      string           `yaml:"policy,omitempty" json:"policy,omitempty"`
	AllowPremiumModels          bool             `yaml:"allow_premium_models,omitempty" json:"allow_premium_models,omitempty"`
	AllowPremiumFallback        bool             `yaml:"allow_premium_fallback,omitempty" json:"allow_premium_fallback,omitempty"`
	ExcludedModelPatterns       []string         `yaml:"excluded_model_patterns,omitempty" json:"excluded_model_patterns,omitempty"`
	PreferredModels             []string         `yaml:"preferred_models,omitempty" json:"preferred_models"`
	MaxAutomaticReasoningEffort string           `yaml:"max_automatic_reasoning_effort,omitempty" json:"max_automatic_reasoning_effort,omitempty"`
	NativeFirst                 bool             `yaml:"native_first,omitempty" json:"native_first,omitempty"`
	NormalizeGo                 bool             `yaml:"normalize_go,omitempty" json:"normalize_go,omitempty"`
}

func (p RoutingPolicy) AdaptiveEnabled() bool {
	return p.Adaptive == nil || *p.Adaptive
}

type BenchmarkPolicy struct {
	AllowPremiumModels bool `yaml:"allow_premium_models,omitempty" json:"allow_premium_models,omitempty"`
	MaxRunsPerStrategy int  `yaml:"max_runs_per_strategy,omitempty" json:"max_runs_per_strategy,omitempty"`
}

const (
	GPT56Luna = "gpt-5.6-luna"
	GPT6Luna  = "gpt-6-luna"
	GPT6Sol   = "gpt-6-sol"
	GPT62Sol  = "gpt-6.2-sol"
)

func (p RoutingPolicy) Preferred() []string {
	if p.PreferredModels != nil {
		return p.PreferredModels
	}
	return []string{GPT56Luna, GPT6Luna, GPT6Sol, GPT62Sol}
}

func IsAstra(id string) bool { return strings.Contains(strings.ToLower(id), "astra") }

func NamedModel(id string) bool {
	id = strings.ToLower(strings.TrimSpace(id))
	return id != "" && id != "default" && id != "auto"
}

var automaticEfforts = []string{"none", "minimal", "low", "medium", "high"}

func AutomaticEffortLevel(effort string) int { return slices.Index(automaticEfforts, effort) }
func AutomaticEffortAt(level int) string     { return automaticEfforts[level] }

func (p RoutingPolicy) Profile() string {
	if p.Policy == "" {
		return "economy"
	}
	return p.Policy
}

func (p RoutingPolicy) EffortLimit() int {
	if p.MaxAutomaticReasoningEffort == "" {
		return AutomaticEffortLevel("high")
	}
	return AutomaticEffortLevel(p.MaxAutomaticReasoningEffort)
}

func (p RoutingPolicy) Validate() error {
	if err := p.Classifier.Validate(); err != nil {
		return err
	}
	switch p.Profile() {
	case "economy", "balanced", "quality":
	default:
		return fmt.Errorf("unknown routing policy %q", p.Policy)
	}
	if p.EffortLimit() < 0 {
		return fmt.Errorf("invalid max_automatic_reasoning_effort %q", p.MaxAutomaticReasoningEffort)
	}
	for _, pattern := range p.ExcludedModelPatterns {
		if _, err := path.Match(pattern, ""); err != nil || pattern == "" {
			return fmt.Errorf("invalid excluded_model_patterns entry %q", pattern)
		}
	}
	for _, id := range p.PreferredModels {
		if !NamedModel(id) || IsAstra(id) {
			return fmt.Errorf("preferred_models requires a named non-Astra model, got %q", id)
		}
	}
	return nil
}

func (p BenchmarkPolicy) Runs() int {
	if p.MaxRunsPerStrategy == 0 {
		return 1
	}
	return p.MaxRunsPerStrategy
}

func (p BenchmarkPolicy) ValidateModel(r RoutingPolicy, id string) error {
	if !NamedModel(id) || IsAstra(id) || (!p.AllowPremiumModels && (r.Excluded(id) || !slices.Contains(r.Preferred(), id))) {
		return fmt.Errorf("live benchmark requires a permitted named model, got %q", id)
	}
	return nil
}

func (p RoutingPolicy) Excluded(id string) bool {
	id = strings.ToLower(id)
	for _, pattern := range p.ExcludedModelPatterns {
		if match, _ := path.Match(strings.ToLower(pattern), id); match {
			return true
		}
	}
	return false
}

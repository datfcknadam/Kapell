package domain

import "time"

// ModelArm identifies a measured provider/model/effort combination.
type ModelArm struct {
	Provider  string `json:"provider"`
	Transport string `json:"transport"`
	Model     string `json:"model"`
	Effort    string `json:"effort"`
}

func (m ModelEvidence) Arm() ModelArm {
	return ModelArm{Provider: m.Provider, Transport: m.Transport, Model: m.Model, Effort: m.Effort}
}

// OptimizationRule is an evidence-backed substitution for one exact cohort.
// It cannot authorize a provider, model, effort, transport or tool.
type OptimizationRule struct {
	ID     string      `json:"id"`
	Cohort ModelCohort `json:"cohort"`
	From   ModelArm    `json:"from"`
	To     ModelArm    `json:"to"`
}

type OptimizationRun struct {
	ID                   string             `json:"id"`
	State                string             `json:"state"`
	ExpectedActive       string             `json:"expected_active,omitempty"`
	Created              time.Time          `json:"created"`
	BackgroundReservedAt int64              `json:"background_reserved_at,omitempty"`
	Finished             time.Time          `json:"finished,omitzero"`
	AdvisorTask          string             `json:"advisor_task,omitempty"`
	AdvisorEstimate      int                `json:"advisor_estimate,omitempty"`
	AdvisorUsage         Usage              `json:"advisor_usage,omitzero"`
	ValidationSavings    int64              `json:"validation_savings,omitempty"`
	Reason               string             `json:"reason,omitempty"`
	Rules                []OptimizationRule `json:"rules,omitempty"`
	EffectiveRules       []OptimizationRule `json:"effective_rules,omitempty"`
}

type OptimizationBackgroundCheck struct {
	CheckedAt    time.Time `json:"checked_at"`
	Observations int64     `json:"observations"`
	Cohorts      int       `json:"cohorts"`
	Ready        bool      `json:"ready"`
	EvidenceID   string    `json:"evidence_id,omitempty"`
	Reason       string    `json:"reason"`
	RunID        string    `json:"run_id,omitempty"`
	RunState     string    `json:"run_state,omitempty"`
	Active       string    `json:"active,omitempty"`
}

type OptimizationState struct {
	Active   string `json:"active,omitempty"`
	Previous string `json:"previous,omitempty"`
}

type OptimizationEvidence struct {
	Cohort  ModelCohort     `json:"cohort"`
	Train   []ModelEvidence `json:"train"`
	Holdout []ModelEvidence `json:"holdout"`
}

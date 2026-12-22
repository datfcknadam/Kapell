package domain

import (
	"fmt"
	"slices"
)

const (
	KindLargestFile  = "largest_file"
	KindAgentRequest = "agent_request"
)

type ExecutionMode string

const (
	ExecutionAgent  ExecutionMode = "agent"
	ExecutionAuto   ExecutionMode = "auto"
	ExecutionLocal  ExecutionMode = "local"
	ExecutionFast   ExecutionMode = "fast"
	ExecutionNative ExecutionMode = "native"
	ExecutionDirect ExecutionMode = "direct"
	ExecutionDeep   ExecutionMode = "deep"
)

func (m ExecutionMode) Validate() error {
	switch m {
	case "", ExecutionAgent, ExecutionAuto, ExecutionLocal, ExecutionFast, ExecutionNative, ExecutionDirect, ExecutionDeep:
		return nil
	default:
		return fmt.Errorf("unknown execution mode %q", m)
	}
}

// ResourceBudget is independent of the existing paid-API cost reservation.
type ResourceBudget struct {
	MaxTurns          int      `yaml:"max_turns,omitempty" json:"max_turns,omitempty"`
	MaxRepairs        *int     `yaml:"max_repairs,omitempty" json:"max_repairs,omitempty"`
	MaxSeconds        int      `yaml:"max_seconds,omitempty" json:"max_seconds,omitempty"`
	MaxEffort         string   `yaml:"max_effort,omitempty" json:"max_effort,omitempty"`
	AllowedModels     []string `yaml:"allowed_models,omitempty" json:"allowed_models"`
	AllowedTransports []string `yaml:"allowed_transports,omitempty" json:"allowed_transports"`
}

func (b ResourceBudget) Validate() error {
	if b.MaxTurns < 0 || b.MaxSeconds < 0 || b.MaxSeconds > 7*24*3600 || (b.MaxRepairs != nil && *b.MaxRepairs < 0) {
		return fmt.Errorf("invalid task resource limits")
	}
	if b.MaxEffort != "" && AutomaticEffortLevel(b.MaxEffort) < 0 {
		return fmt.Errorf("invalid maximum reasoning effort %q", b.MaxEffort)
	}
	for _, model := range b.AllowedModels {
		if !NamedModel(model) || IsAstra(model) {
			return fmt.Errorf("resource budget requires a named non-Astra model, got %q", model)
		}
	}
	for _, transport := range b.AllowedTransports {
		if !slices.Contains([]string{"responses", "exec", "app-server", "ollama", "opencode", "api", "cli", "manual", "mock"}, transport) {
			return fmt.Errorf("unknown transport %q in task budget", transport)
		}
	}
	return nil
}

func (b ResourceBudget) With(over ResourceBudget) ResourceBudget {
	if over.MaxTurns != 0 {
		b.MaxTurns = over.MaxTurns
	}
	if over.MaxRepairs != nil {
		b.MaxRepairs = over.MaxRepairs
	}
	if over.MaxSeconds != 0 {
		b.MaxSeconds = over.MaxSeconds
	}
	if over.MaxEffort != "" {
		b.MaxEffort = over.MaxEffort
	}
	if over.AllowedModels != nil {
		b.AllowedModels = over.AllowedModels
	}
	if over.AllowedTransports != nil {
		b.AllowedTransports = over.AllowedTransports
	}
	return b
}

func (b ResourceBudget) AllowsModel(id string) bool {
	return b.AllowedModels == nil || slices.Contains(b.AllowedModels, id)
}

func (b ResourceBudget) AllowsTransport(name string) bool {
	return b.AllowedTransports == nil || slices.Contains(b.AllowedTransports, name)
}

func (b ResourceBudget) Routing(p RoutingPolicy) RoutingPolicy {
	if level := AutomaticEffortLevel(b.MaxEffort); level >= 0 && level < p.EffortLimit() {
		p.MaxAutomaticReasoningEffort = b.MaxEffort
	}
	return p
}

type Escalation struct {
	Step   int    `json:"step"`
	Reason string `json:"reason"`
}

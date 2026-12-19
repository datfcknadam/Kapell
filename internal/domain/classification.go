package domain

import (
	"fmt"
	"time"
)

type ClassifierConfig struct {
	WithContext     *bool         `yaml:"with_context,omitempty" json:"with_context,omitempty"`
	Mode            string        `yaml:"mode,omitempty" json:"mode,omitempty"`
	Model           string        `yaml:"model,omitempty" json:"model,omitempty"`
	MaxInputTokens  int           `yaml:"max_input_tokens,omitempty" json:"max_input_tokens,omitempty"`
	MaxOutputTokens int           `yaml:"max_output_tokens,omitempty" json:"max_output_tokens,omitempty"`
	Timeout         time.Duration `yaml:"timeout,omitempty" json:"timeout,omitempty"`
}

func (c ClassifierConfig) Validate() error {
	switch c.Mode {
	case "", "off", "heuristic", "llm", "hybrid":
	default:
		return fmt.Errorf("invalid routing.classifier.mode %q", c.Mode)
	}
	if c.Model != "" && c.Model != "auto" && (!NamedModel(c.Model) || IsAstra(c.Model)) {
		return fmt.Errorf("routing.classifier.model must be auto or a named non-Astra model")
	}
	if c.MaxInputTokens < 0 || c.MaxInputTokens > 8192 ||
		c.MaxOutputTokens < 0 || (c.MaxOutputTokens != 0 && c.MaxOutputTokens < 16) || c.MaxOutputTokens > 2048 ||
		c.Timeout < 0 || c.Timeout > 30*time.Second {
		return fmt.Errorf("invalid routing.classifier limits")
	}
	return nil
}

func (c ClassifierConfig) WithDefaults() ClassifierConfig {
	if c.WithContext == nil {
		enabled := true
		c.WithContext = &enabled
	}
	if c.MaxInputTokens == 0 {
		c.MaxInputTokens = 1500
	}
	if c.MaxOutputTokens == 0 {
		c.MaxOutputTokens = 300
	}
	if c.Timeout == 0 {
		c.Timeout = 5 * time.Second
	}
	return c
}

type Intent string
type Complexity string
type Scope string

const (
	IntentConversation     Intent = "conversation"
	IntentExplanation      Intent = "explanation"
	IntentRepositorySearch Intent = "repository_search"
	IntentCodeAnalysis     Intent = "code_analysis"
	IntentBugfix           Intent = "bugfix"
	IntentFeature          Intent = "feature"
	IntentRefactoring      Intent = "refactoring"
	IntentArchitecture     Intent = "architecture"
	IntentTesting          Intent = "testing"
	IntentDocumentation    Intent = "documentation"
	IntentOperations       Intent = "operations"
	IntentUnknown          Intent = "unknown"

	ComplexityTrivial Complexity = "trivial"
	ComplexityLow     Complexity = "low"
	ComplexityMedium  Complexity = "medium"
	ComplexityHigh    Complexity = "high"
	ComplexityExtreme Complexity = "extreme"
	ComplexityUnknown Complexity = "unknown"

	ScopeNone        Scope = "none"
	ScopeSymbol      Scope = "single_symbol"
	ScopeFile        Scope = "single_file"
	ScopeMultiFile   Scope = "multi_file"
	ScopeMultiModule Scope = "multi_module"
	ScopeRepository  Scope = "repository"
	ScopeUnknown     Scope = "unknown"
)

type TaskProfile struct {
	Intent          Intent     `json:"intent"`
	Complexity      Complexity `json:"complexity"`
	Scope           Scope      `json:"scope"`
	RequiresEdit    bool       `json:"requires_edit"`
	RequiresContext bool       `json:"requires_context"`
	Risk            string     `json:"risk,omitempty"`
	Capabilities    []string   `json:"capabilities"`
}

type Classification struct {
	Source        string      `json:"source"`
	Profile       TaskProfile `json:"profile"`
	Reason        string      `json:"reason,omitempty"`
	Requested     bool        `json:"requested,omitempty"`
	Provider      string      `json:"provider,omitempty"`
	Model         string      `json:"model,omitempty"`
	Effort        string      `json:"effort,omitempty"`
	TerminalEvent string      `json:"terminal_event,omitempty"`
	LatencyMS     int64       `json:"latency_ms"`
	Usage         Usage       `json:"usage,omitzero"`
}

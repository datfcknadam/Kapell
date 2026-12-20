package domain

import "errors"

type NativeConfig struct {
	Diagnostics struct {
		SaveResponseBody bool `yaml:"save_response_body" json:"save_response_body"`
	} `yaml:"diagnostics" json:"diagnostics"`
	Enabled *bool `yaml:"enabled,omitempty" json:"enabled,omitempty"`
	Context struct {
		Target int `yaml:"target_input_tokens" json:"target_input_tokens"`
		Max    int `yaml:"max_input_tokens" json:"max_input_tokens"`
		Files  int `yaml:"max_files" json:"max_files"`
	} `yaml:"context" json:"context"`
	Execution struct {
		Turns   int  `yaml:"max_turns" json:"max_turns"`
		Repairs *int `yaml:"max_repairs,omitempty" json:"max_repairs,omitempty"`
		Files   int  `yaml:"max_changed_files" json:"max_changed_files"`
	} `yaml:"execution" json:"execution"`
	Routing struct {
		Policy     string `yaml:"policy" json:"policy"`
		AllowAstra bool   `yaml:"allow_astra" json:"allow_astra"`
	} `yaml:"routing" json:"routing"`
}

func (c NativeConfig) Defaults() NativeConfig {
	if c.Context.Max == 0 {
		c.Context.Max = 12000
	}
	if c.Context.Target == 0 {
		c.Context.Target = min(4000, c.Context.Max)
	}
	if c.Context.Files == 0 {
		c.Context.Files = 8
	}
	if c.Execution.Turns == 0 {
		c.Execution.Turns = 3
	}
	if c.Execution.Repairs == nil {
		count := 1
		c.Execution.Repairs = &count
	}
	if c.Execution.Files == 0 {
		c.Execution.Files = 3
	}
	return c
}

func (c NativeConfig) Validate() error {
	c = c.Defaults()
	if c.Context.Target < 1 || c.Context.Max < c.Context.Target || c.Context.Max > 12000 || c.Context.Files < 1 || c.Context.Files > 8 ||
		c.Execution.Turns < 1 || c.Execution.Turns > 3 || *c.Execution.Repairs < 0 || *c.Execution.Repairs > 1 || c.Execution.Files < 1 || c.Execution.Files > 3 ||
		c.Routing.AllowAstra || (c.Routing.Policy != "" && c.Routing.Policy != "economy") {
		return errors.New("invalid native context, execution, or routing limits")
	}
	return nil
}

type NativePromptBudget struct {
	RawBytes        int    `json:"raw_request_bytes,omitempty"`
	SerializedBytes int    `json:"serialized_request_bytes,omitempty"`
	UpperBound      int    `json:"conservative_input_upper_bound,omitempty"`
	ActualInput     *int64 `json:"actual_input_tokens,omitempty"`
	ActualOutput    *int64 `json:"actual_output_tokens,omitempty"`
	Method          string `json:"estimation_method,omitempty"`

	EstimatedPrompt int `json:"estimated_prompt_tokens"`
	InputHeadroom   int `json:"input_envelope_headroom"`
	ReservedOutput  int `json:"reserved_output_tokens"`
	Total           int `json:"estimated_total_budget"`
	Required        int `json:"estimated_required_budget"`
}

type NativeState struct {
	SharedPrefixBytes    int                     `json:"shared_prefix_bytes,omitempty"`
	SinglePass           bool                    `json:"single_pass,omitempty"`
	ModelPinned          bool                    `json:"model_pinned,omitempty"`
	Delivered            []NativeRequest         `json:"delivered_context,omitempty"`
	DeliveredFingerprint string                  `json:"delivered_fingerprint,omitempty"`
	Normalization        *Normalization          `json:"normalization,omitempty"`
	ContextRequests      int                     `json:"context_requests,omitempty"`
	RemainingTurns       *int                    `json:"remaining_provider_turns,omitempty"`
	FailureDiff          string                  `json:"failure_diff,omitempty"`
	PromptBudget         *NativePromptBudget     `json:"prompt_budget,omitempty"`
	Diagnostics          []NativeDiagnostic      `json:"diagnostics,omitempty"`
	ContextDecisions     []NativeContextDecision `json:"context_decisions,omitempty"`
	ValidationRuns       []Result                `json:"validation_runs,omitempty"`
	Fingerprint          string                  `json:"fingerprint,omitempty"`
	InitialFingerprint   string                  `json:"initial_fingerprint,omitempty"`
	Prompt               string                  `json:"prompt,omitempty"`
	Requests             []NativeRequest         `json:"requests,omitempty"`
	Seen                 []string                `json:"seen,omitempty"`
	Files                []string                `json:"context_files,omitempty"`
	Modified             []string                `json:"modified_files,omitempty"`
	Diagnosis            string                  `json:"diagnosis,omitempty"`
	Summary              string                  `json:"summary,omitempty"`
	Escalation           string                  `json:"escalation,omitempty"`
	Repairs              int                     `json:"repairs"`
	Tools                map[string]int          `json:"tools,omitempty"`
	EstimatedInput       int                     `json:"estimated_last_input_tokens,omitempty"`
	AwaitingRepair       bool                    `json:"awaiting_repair,omitempty"`
	Validate             bool                    `json:"validate,omitempty"`
	Escalated            bool                    `json:"escalated,omitempty"`
}

// ExecutionConfig applies the per-turn single-pass limit without changing the saved project policy.
func (s *NativeState) ExecutionConfig(c NativeConfig) NativeConfig {
	c = c.Defaults()
	if s.SinglePass {
		c.Execution.Turns = 1
		zero := 0
		c.Execution.Repairs = &zero
	}
	return c
}

type NativeRequest struct {
	Type   string `json:"type"`
	Path   string `json:"path,omitempty"`
	Symbol string `json:"symbol,omitempty"`
	Query  string `json:"query,omitempty"`
}

type NativeDiagnostic struct {
	Attempt    int      `json:"attempt"`
	ResponseID string   `json:"response_id,omitempty"`
	Version    int      `json:"protocol_version"`
	Parse      string   `json:"parse"`
	Action     string   `json:"action,omitempty"`
	Operations []string `json:"operations,omitempty"`
	Outcome    string   `json:"outcome"`
	Reason     string   `json:"reason,omitempty"`
	Before     string   `json:"before"`
	After      string   `json:"after,omitempty"`
	Usage      Usage    `json:"usage"`
	Body       string   `json:"body,omitempty"`
}

type NativeContextDecision struct {
	Path     string `json:"path,omitempty"`
	Symbol   string `json:"symbol,omitempty"`
	Reason   string `json:"reason"`
	Required bool   `json:"required"`
	Included bool   `json:"included"`
	Bytes    int    `json:"bytes,omitempty"`
}

type NativeEligibility struct {
	Eligible        bool                `json:"eligible"`
	Reasons         []string            `json:"rejection_reasons"`
	ContextComplete bool                `json:"context_complete"`
	Targets         []string            `json:"targets,omitempty"`
	Files           []string            `json:"files,omitempty"`
	Budget          *NativePromptBudget `json:"budget,omitempty"`
	Capabilities    []string            `json:"capabilities"`
}

type Normalization struct {
	OriginalDiff        string   `json:"original_diff"`
	NormalizedDiff      string   `json:"normalized_diff"`
	OriginalFingerprint string   `json:"original_fingerprint,omitempty"`
	Fingerprint         string   `json:"fingerprint,omitempty"`
	FormattedFiles      []string `json:"formatted_files,omitempty"`
}

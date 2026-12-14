package domain

import "errors"

type NativeConfig struct {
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

type NativeState struct {
	ValidationRuns     []Result        `json:"validation_runs,omitempty"`
	Fingerprint        string          `json:"fingerprint,omitempty"`
	InitialFingerprint string          `json:"initial_fingerprint,omitempty"`
	Prompt             string          `json:"prompt,omitempty"`
	Requests           []NativeRequest `json:"requests,omitempty"`
	Seen               []string        `json:"seen,omitempty"`
	Files              []string        `json:"context_files,omitempty"`
	Modified           []string        `json:"modified_files,omitempty"`
	Diagnosis          string          `json:"diagnosis,omitempty"`
	Summary            string          `json:"summary,omitempty"`
	Escalation         string          `json:"escalation,omitempty"`
	Repairs            int             `json:"repairs"`
	Tools              map[string]int  `json:"tools,omitempty"`
	EstimatedInput     int             `json:"estimated_last_input_tokens,omitempty"`
	AwaitingRepair     bool            `json:"awaiting_repair,omitempty"`
	Validate           bool            `json:"validate,omitempty"`
	Escalated          bool            `json:"escalated,omitempty"`
}

type NativeRequest struct {
	Type   string `json:"type"`
	Path   string `json:"path,omitempty"`
	Symbol string `json:"symbol,omitempty"`
	Query  string `json:"query,omitempty"`
}

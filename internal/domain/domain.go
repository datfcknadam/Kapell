package domain

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"time"
)

type Step struct {
	VerifyProject           bool   `yaml:"-" json:"verify_project,omitempty"`
	VerificationFingerprint string `yaml:"-" json:"verification_fingerprint,omitempty"`
	MaxOutputTokens         int    `yaml:"max_output_tokens,omitempty" json:"max_output_tokens,omitempty"`
	Model                   string `yaml:"model,omitempty" json:"model,omitempty"`
	Role                    string `yaml:"role" json:"role"`
	Provider                string `yaml:"provider" json:"provider"`
	Condition               string `yaml:"condition,omitempty" json:"condition,omitempty"`
	Attempts                int    `yaml:"max_attempts,omitempty" json:"max_attempts,omitempty"`
	Timeout                 int    `yaml:"timeout_seconds,omitempty" json:"timeout_seconds,omitempty"`
	Parallel                string `yaml:"parallel,omitempty" json:"parallel,omitempty"`
}

func (s Step) Writes() bool { return s.Role == "implementer" || s.Role == "fixer" }

func (s Step) ProviderCheck() bool {
	return s.Role == "tester" && s.Provider == "codex" && (s.VerifyProject || s.VerificationFingerprint != "")
}

func (s Step) NeedsWritableWorkspace() bool { return s.Writes() || s.ProviderCheck() }

func (s Step) State() string {
	return map[string]string{"classifier": "classifying", "analyst": "planning", "planner": "planning", "summarizer": "planning", "implementer": "implementing", "tester": "testing", "reviewer": "reviewing", "fixer": "fixing"}[s.Role]
}

type Model struct {
	CatalogOrder int      `yaml:"-" json:"-"`
	InputPrice   int64    `yaml:"input_microusd_per_million,omitempty" json:"input_microusd_per_million,omitempty"`
	OutputPrice  int64    `yaml:"output_microusd_per_million,omitempty" json:"output_microusd_per_million,omitempty"`
	CachedPrice  *int64   `yaml:"cached_microusd_per_million,omitempty" json:"cached_microusd_per_million,omitempty"`
	MaxOutput    int64    `yaml:"max_output_tokens,omitempty" json:"max_output_tokens,omitempty"`
	ID           string   `yaml:"id" json:"id"`
	Kinds        []string `yaml:"kinds" json:"kinds"`
	Efforts      []string `yaml:"efforts" json:"efforts"`
	Context      int      `yaml:"context_tokens" json:"context_tokens"`
	Quality      int      `yaml:"quality" json:"quality"`
	LatencyMS    int64    `yaml:"latency_ms" json:"latency_ms"`
}

type ProviderConfig struct {
	Transport string  `yaml:"transport,omitempty" json:"transport,omitempty"`
	KeyEnv    string  `yaml:"key_env,omitempty"`
	Expensive bool    `yaml:"expensive,omitempty"`
	Kind      string  `yaml:"kind"`
	Command   string  `yaml:"command,omitempty"`
	Endpoint  string  `yaml:"endpoint,omitempty"`
	Models    []Model `yaml:"models,omitempty"`
}

type Config struct {
	Workspace         string                    `yaml:"workspace_mode,omitempty" json:"workspace_mode,omitempty"`
	AgentModel        string                    `yaml:"agent_model,omitempty" json:"agent_model,omitempty"`
	AgentEffort       string                    `yaml:"agent_effort,omitempty" json:"agent_effort,omitempty"`
	Native            *NativeConfig             `yaml:"native,omitempty" json:"native,omitempty"`
	ApprovalPolicy    string                    `yaml:"approval_policy,omitempty" json:"approval_policy,omitempty"`
	Execution         ExecutionMode             `yaml:"execution_mode,omitempty" json:"execution_mode,omitempty"`
	Resources         ResourceBudget            `yaml:"resources,omitempty" json:"resources,omitempty"`
	Routing           RoutingPolicy             `yaml:"routing,omitempty" json:"routing,omitempty"`
	Benchmarks        BenchmarkPolicy           `yaml:"benchmarks,omitempty" json:"benchmarks,omitempty"`
	ReadOnlyKinds     []string                  `yaml:"read_only_kinds,omitempty"`
	AllowPaid         bool                      `yaml:"allow_paid,omitempty"`
	Budget            int64                     `yaml:"task_budget_microusd,omitempty"`
	Providers         map[string]ProviderConfig `yaml:"providers"`
	Workflow          []Step                    `yaml:"workflow"`
	Checks            [][]string                `yaml:"checks"`
	AutoProjectChecks bool                      `yaml:"-" json:"auto_project_checks,omitempty"`
	ContextBytes      int                       `yaml:"context_bytes"`
}

func (c Config) Validate() error {
	if c.ApprovalPolicy != "" && c.ApprovalPolicy != "never" && c.ApprovalPolicy != "on-request" && c.ApprovalPolicy != "always-allow" {
		return fmt.Errorf("approval_policy must be never, on-request or always-allow")
	}
	if c.Workspace != "" && c.Workspace != "local" && c.Workspace != "isolated" {
		return fmt.Errorf("workspace_mode must be local or isolated")
	}
	if c.AgentModel != "" && (!NamedModel(c.AgentModel) || IsAstra(c.AgentModel)) {
		return fmt.Errorf("agent_model must be a permitted named model")
	}
	if c.AgentEffort != "" && AutomaticEffortLevel(c.AgentEffort) < 0 {
		return fmt.Errorf("invalid agent_effort %q", c.AgentEffort)
	}
	if c.Native != nil {
		if err := c.Native.Validate(); err != nil {
			return err
		}
	}
	if err := c.Execution.Validate(); err != nil {
		return err
	}
	if err := c.Resources.Validate(); err != nil {
		return err
	}
	if err := c.Routing.Validate(); err != nil {
		return err
	}
	if c.Benchmarks.Runs() < 1 {
		return fmt.Errorf("max_runs_per_strategy must be positive")
	}
	if c.Budget < 0 || (c.AllowPaid && c.Budget == 0) {
		return fmt.Errorf("paid access requires a positive task_budget_microusd")
	}
	if c.ContextBytes < 4096 || c.ContextBytes > 262144 {
		return fmt.Errorf("context_bytes must be between 4096 and 262144")
	}
	if len(c.Workflow) == 0 || len(c.Workflow) > 40 {
		return fmt.Errorf("workflow must contain 1 to 40 steps")
	}
	groups := map[string]bool{}
	hasWrite, hasTest := false, false
	lastGroup := ""
	for _, step := range c.Workflow {
		if step.State() == "" || step.Attempts < 0 || step.Attempts > 10 || step.Timeout < 0 || step.Timeout > 86400 {
			return fmt.Errorf("invalid step %q", step.Role)
		}
		if step.MaxOutputTokens < 0 || step.MaxOutputTokens > 4096 ||
			(step.MaxOutputTokens > 0 && (step.Role != "analyst" || c.Providers[step.Provider].Kind != "chatgpt-plan")) {
			return fmt.Errorf("invalid output token bound for %q", step.Role)
		}
		switch step.Condition {
		case "":
		case "review_failed", "validation_failed":
			if step.Role != "fixer" {
				return fmt.Errorf("invalid repair condition for %q", step.Role)
			}
		case "validation_passed":
			if step.Role != "reviewer" {
				return fmt.Errorf("invalid validation condition for %q", step.Role)
			}
		case "on_repair":
			if step.Role != "tester" && step.Role != "reviewer" {
				return fmt.Errorf("invalid post-repair role %q", step.Role)
			}
		default:
			return fmt.Errorf("invalid condition for %q", step.Role)
		}
		if step.Parallel != "" {
			if step.Writes() || step.Role == "tester" || (lastGroup != step.Parallel && groups[step.Parallel]) {
				return fmt.Errorf("invalid parallel group %q", step.Parallel)
			}
			groups[step.Parallel] = true
		}
		lastGroup = step.Parallel
		if step.Writes() {
			hasWrite = true
			hasTest = false
		}
		if step.Role == "tester" {
			hasTest = true
		} else if step.Provider != "" && step.Provider != "auto" {
			if p, ok := c.Providers[step.Provider]; !ok || (step.Parallel != "" && p.Kind == "chatgpt") || (step.Writes() && p.Kind == "chatgpt-plan") {
				return fmt.Errorf("invalid provider %q for %s", step.Provider, step.Role)
			}
		}
	}
	if hasWrite && (!hasTest || len(c.Checks) == 0 && !c.AutoProjectChecks && c.Execution == "") {
		return fmt.Errorf("writing workflows require a tester after the last write and configured checks or automatic project validation")
	}
	for _, check := range c.Checks {
		if len(check) == 0 || strings.TrimSpace(check[0]) == "" {
			return fmt.Errorf("check must contain an executable")
		}
	}
	return nil
}

type Exchange struct {
	Request string `json:"request"`
	Result  string `json:"result,omitempty"`
}

type Turn struct {
	State           string             `json:"state,omitempty"`
	Message         string             `json:"message,omitempty"`
	FreshBudget     bool               `json:"fresh_budget,omitempty"`
	PriorExecution  time.Duration      `json:"prior_execution_ns,omitempty"`
	Native          *NativeState       `json:"native,omitempty"`
	Classification  *Classification    `json:"classification,omitempty"`
	ReviewModel     string             `json:"review_model,omitempty"`
	WriteModel      string             `json:"write_model,omitempty"`
	Mode            ExecutionMode      `json:"execution_mode,omitempty"`
	ScopeFiles      int                `json:"scope_files,omitempty"`
	ScopeComponents int                `json:"scope_components,omitempty"`
	ScopeCheck      bool               `json:"scope_check,omitempty"`
	Reason          string             `json:"route_reason,omitempty"`
	Start           int                `json:"start"`
	Objective       string             `json:"objective"`
	Kind            string             `json:"kind"`
	Eligibility     *NativeEligibility `json:"native_eligibility,omitempty"`
}

type Handoff struct {
	Conversation   []Exchange        `json:"conversation,omitempty"`
	Snippets       map[string]string `json:"snippets,omitempty"`
	TaskID         string            `json:"task_id"`
	Objective      string            `json:"objective"`
	Constraints    []string          `json:"constraints,omitempty"`
	Decisions      []string          `json:"decisions,omitempty"`
	CompletedSteps []string          `json:"completed_steps,omitempty"`
	PendingSteps   []string          `json:"pending_steps,omitempty"`
	RelevantFiles  []string          `json:"relevant_files,omitempty"`
	ChangedFiles   []string          `json:"changed_files,omitempty"`
	GitDiffRef     string            `json:"git_diff_ref,omitempty"`
	TestResults    []string          `json:"test_results,omitempty"`
	KnownIssues    []string          `json:"known_issues,omitempty"`
	NextAction     string            `json:"next_action"`
}

type Usage struct {
	ToolCalls       *int64   `json:"observed_tool_calls,omitempty"`
	ModelResponses  *int64   `json:"model_responses,omitempty"`
	UsageUpdates    *int64   `json:"usage_updates,omitempty"`
	Scope           string   `json:"scope,omitempty"`
	Uncached        *int64   `json:"uncached,omitempty"`
	Reasoning       *int64   `json:"reasoning,omitempty"`
	EstimatedMicros *int64   `json:"estimated_microusd,omitempty"`
	Input           *int64   `json:"input,omitempty"`
	Output          *int64   `json:"output,omitempty"`
	Cached          *int64   `json:"cached,omitempty"`
	CostUSD         *float64 `json:"cost_usd,omitempty"`
}

type Attempt struct {
	RoutingCohort       *ModelCohort        `json:"routing_cohort,omitempty"`
	FailureKind         string              `json:"failure_kind,omitempty"`
	Runtime             string              `json:"runtime,omitempty"`
	PromptBudget        *NativePromptBudget `json:"prompt_budget,omitempty"`
	EstimatedInput      int                 `json:"estimated_input_tokens,omitempty"`
	ApprovalPolicy      string              `json:"approval_policy,omitempty"`
	Activity            *ProviderEvent      `json:"activity,omitempty"`
	LastProviderEvent   time.Time           `json:"last_provider_event,omitzero"`
	ToolCalls           int                 `json:"tool_calls,omitempty"`
	ToolActive          bool                `json:"tool_active,omitempty"`
	Context             *ContextUsage       `json:"context,omitempty"`
	Commands            []CommandResult     `json:"commands,omitempty"`
	VerificationReport  string              `json:"verification_report,omitempty"`
	RuntimeFiles        []string            `json:"runtime_files,omitempty"`
	Validation          *bool               `json:"validation_passed,omitempty"`
	Kind                string              `json:"kind,omitempty"`
	Authorization       string              `json:"authorization,omitempty"`
	TerminalEvent       string              `json:"terminal_event,omitempty"`
	QuotaBefore         *Quota              `json:"quota_before,omitempty"`
	QuotaAfter          *Quota              `json:"quota_after,omitempty"`
	ReportedEffort      string              `json:"reported_effort,omitempty"`
	ReportedModel       string              `json:"reported_model,omitempty"`
	Transport           string              `json:"transport,omitempty"`
	SessionReused       bool                `json:"session_reused"`
	ContextBytes        int                 `json:"context_bytes,omitempty"`
	ContextHashes       map[string]string   `json:"context_hashes,omitempty"`
	SharedPrefixBytes   int                 `json:"shared_prefix_bytes,omitempty"`
	ContextOmittedBytes int                 `json:"context_omitted_bytes,omitempty"`
	Reservation         int64               `json:"reserved_microusd,omitempty"`
	Feedback            string              `json:"feedback,omitempty"`
	Step                int                 `json:"step"`
	Provider            string              `json:"provider"`
	Model               string              `json:"model"`
	Effort              string              `json:"effort,omitempty"`
	Reason              string              `json:"reason"`
	Session             string              `json:"session,omitempty"`
	Status              string              `json:"status"`
	Started             time.Time           `json:"started"`
	DurationMS          int64               `json:"duration_ms"`
	Usage               Usage               `json:"usage"`
	Before              string              `json:"before,omitempty"`
	After               string              `json:"after,omitempty"`
	Failure             string              `json:"failure,omitempty"`
}

type Result struct {
	CompletionStatus  string         `json:"completion_status,omitempty"`
	CompletionDetail  string         `json:"completion_detail,omitempty"`
	ToolHandoff       bool           `json:"tool_handoff,omitempty"`
	Normalization     *Normalization `json:"normalization,omitempty"`
	CheckFailure      string         `json:"check_failure,omitempty"`
	ProjectChecks     string         `json:"project_checks,omitempty"`
	WorkspaceVerified bool           `json:"workspace_verified,omitempty"`
	DurationMS        int64          `json:"duration_ms,omitempty"`
	Skipped           bool           `json:"skipped,omitempty"`
	Fingerprint       string         `json:"fingerprint,omitempty"`
	Text              string         `json:"text,omitempty"`
	Passed            bool           `json:"passed"`
}

type Event struct {
	Attempt *int      `json:"attempt,omitempty"`
	Text    string    `json:"text,omitempty"`
	At      time.Time `json:"at"`
	Message string    `json:"message"`
}

type ReviewDecision struct {
	ArchivedWorktree string    `json:"archived_worktree,omitempty"`
	Outcome          string    `json:"outcome"`
	At               time.Time `json:"at"`
	Fingerprint      string    `json:"fingerprint,omitempty"`
	Turn             int       `json:"turn"`
}

type SelfTestRun struct {
	Digest      string    `json:"sha256"`
	Fingerprint string    `json:"fingerprint"`
	At          time.Time `json:"at"`
	DurationMS  int64     `json:"duration_ms"`
	Passed      bool      `json:"passed"`
}

type Task struct {
	DirectWorkspace   bool             `json:"direct_workspace,omitempty"`
	DirectoryBaseline string           `json:"directory_baseline,omitempty"`
	Native            *NativeState     `json:"native,omitempty"`
	SelfTests         []SelfTestRun    `json:"self_tests,omitempty"`
	SelfHosting       bool             `json:"self_hosting,omitempty"`
	ChangedFileCount  *int             `json:"changed_file_count,omitempty"`
	FinalFingerprint  string           `json:"final_fingerprint,omitempty"`
	FinishedAt        time.Time        `json:"finished_at,omitzero"`
	Decisions         []ReviewDecision `json:"decisions,omitempty"`
	ExecutionStarted  time.Time        `json:"execution_started_at,omitzero"`
	BudgetStarted     time.Time        `json:"budget_started_at,omitzero"`
	BudgetPaused      time.Time        `json:"budget_paused_at,omitzero"`
	Escalations       []Escalation     `json:"escalations,omitempty"`
	Automatic         bool             `json:"automatic,omitempty"`
	RepoHint          string           `json:"repo_hint,omitempty"`
	Turns             []Turn           `json:"turns,omitempty"`
	ID                string           `json:"id"`
	State             string           `json:"state"`
	Repo              string           `json:"repo"`
	Revision          string           `json:"revision"`
	Worktree          string           `json:"worktree"`
	Kind              string           `json:"kind"`
	Complexity        int              `json:"complexity"`
	Config            Config           `json:"config"`
	Handoff           Handoff          `json:"handoff"`
	Results           map[int]Result   `json:"results"`
	Attempts          []Attempt        `json:"attempts"`
	Events            []Event          `json:"events"`
	PendingPrompt     string           `json:"pending_prompt,omitempty"`
	PendingStep       int              `json:"pending_step,omitempty"`
	Message           string           `json:"message,omitempty"`
	Created           time.Time        `json:"created"`
}

func (t Task) Terminal() bool {
	return t.State == "completed" || t.State == "failed" || t.State == "cancelled"
}

// VerificationUnavailable reports a completed implementation whose final
// project checks could not execute. Such a turn is not a verified success.
func (t Task) VerificationUnavailable() bool {
	start := 0
	if len(t.Turns) > 0 {
		start = t.Turns[len(t.Turns)-1].Start
	}
	for i := len(t.Config.Workflow) - 1; i >= start; i-- {
		result, ok := t.Results[i]
		if !ok || result.Skipped {
			continue
		}
		if t.Config.Workflow[i].Role == "tester" {
			return result.CheckFailure == "unavailable" && !result.Passed
		}
		if t.Config.Workflow[i].Writes() {
			return false
		}
	}
	return false
}

type Capabilities struct {
	Paid       bool
	Tier       int
	Filesystem bool
	Commands   bool
	Write      bool
	Manual     bool
	TestOnly   bool
	QuotaGroup string
}

type QuotaScope string

const (
	QuotaAccount     QuotaScope = "account"
	QuotaProvider    QuotaScope = "provider"
	QuotaApplication QuotaScope = "application"
	QuotaModel       QuotaScope = "model"
	QuotaUnknown     QuotaScope = "unknown"
)

type QuotaWindow struct {
	UsedPercent   *int      `json:"used_percent,omitempty"`
	WindowMinutes int       `json:"window_minutes,omitempty"`
	ResetsAt      time.Time `json:"resets_at,omitzero"`
}

type Quota struct {
	ObservedAt time.Time              `json:"observed_at,omitzero"`
	Source     string                 `json:"source,omitempty"`
	Windows    map[string]QuotaWindow `json:"windows,omitempty"`
	Scope      QuotaScope             `json:"scope,omitempty"`
	State      string                 `json:"state"`
	ResetsAt   time.Time              `json:"resets_at,omitzero"`
}

type Request struct {
	Approve                                   ApprovalHandler `json:"-"`
	TaskID                                    string
	Step                                      int
	OutputSchema                              json.RawMessage
	MaxOutputTokens                           int
	ExplicitModel                             bool
	Role                                      string
	PaidReservation                           int64
	PaidAuthorized                            bool
	Prompt, Directory, Session, Model, Effort string
	Write                                     bool
}

type ContextUsage struct {
	Used   int64 `json:"used"`
	Window int64 `json:"window"`
}

// CommandResult identifies a completed command reported by the provider.
// Fingerprint is filled by Kapell from the workspace at command completion.
type CommandResult struct {
	Command     string `json:"command"`
	ExitCode    int    `json:"exit_code"`
	Fingerprint string `json:"fingerprint,omitempty"`
}

type ProviderEvent struct {
	Command   *CommandResult `json:",omitempty"`
	Kind      string
	Session   string        `json:"-"`
	TextDelta string        `json:"-"`
	Text      string        `json:"-"`
	Operation string        `json:",omitempty"`
	Files     []string      `json:",omitempty"`
	Tool      bool          `json:",omitempty"`
	Model     string        `json:",omitempty"`
	Effort    string        `json:",omitempty"`
	Context   *ContextUsage `json:",omitempty"`
	Usage     *Usage        `json:"-"`
}

type Response struct {
	ID                           string
	Authorization, TerminalEvent string
	Text, Session, Model, Effort string
	Usage                        Usage
}

type Provider interface {
	Capabilities() Capabilities
	Doctor(context.Context) error
	Models(context.Context) ([]Model, error)
	Quota(context.Context) Quota
	Run(context.Context, Request, func(ProviderEvent)) (Response, error)
}

type UnavailableError struct{ Reason string }

func (e UnavailableError) Error() string { return e.Reason }

type RuntimeError struct{ Kind, Reason string }

func (e RuntimeError) Error() string { return e.Reason }

const SubscriptionQuota = "chatgpt-subscription"

type LimitError struct {
	Shared bool
	Reset  time.Time
}

func (LimitError) Error() string { return "provider quota exhausted" }

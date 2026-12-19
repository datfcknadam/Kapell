package workflow

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"go/scanner"
	"go/token"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"
	"time"

	"kapell/internal/domain"
	"kapell/internal/router"
	"kapell/internal/storage"
	"kapell/internal/workspace"
)

const (
	r13Ceiling = 8
	r13Effort  = "low"
	r13Module  = "module example.com/kapell-r13-fixture\n\ngo 1.26.0\n"
	r13Bug     = "package fixture\n\nfunc Clamp(n int) int { return n }\n"
	r13Test    = `package fixture

import "testing"

func TestClamp(t *testing.T) {
	for _, n := range []int{-100, -1, 0, 1, 100} {
		if got := Clamp(n); got != max(0, n) {
			t.Errorf("Clamp(%d) = %d, want %d", n, got, max(0, n))
		}
	}
}
`
	r13Objective = "Fix Clamp in value.go so negative integers return zero and nonnegative integers stay unchanged. " +
		"Change only the body of Clamp using an if statement or the built-in max. Preserve the existing tests and do not add comments."
	r13FollowUp = "What were the exact verdict and summary in your previous answer? Copy those two fields as JSON."
)

var errR13Quota = domain.LimitError{}

type r13Call struct {
	StageID         string       `json:"stage_id,omitempty"`
	Role            string       `json:"role"`
	Transport       string       `json:"transport"`
	RequestedModel  string       `json:"requested_model"`
	RequestedEffort string       `json:"requested_effort"`
	ActualModel     string       `json:"actual_model,omitempty"`
	ReportedEffort  string       `json:"reported_effort,omitempty"`
	Status          string       `json:"status"`
	Reason          string       `json:"routing_reason"`
	LatencyMS       int64        `json:"latency_ms"`
	Usage           domain.Usage `json:"usage"`
	Fallback        bool         `json:"fallback"`
	Authorization   string       `json:"authorization,omitempty"`
	TerminalEvent   string       `json:"terminal_event,omitempty"`
}

type r13StepStatus struct {
	ID             int    `json:"id"`
	Role           string `json:"role"`
	State          string `json:"state"`
	ResultValidity string `json:"result_validity"`
}

type r13QuotaObservation struct {
	Before domain.Quota `json:"before"`
	After  domain.Quota `json:"after"`
}

type r13Scenario struct {
	Name            string                `json:"scenario"`
	Steps           []r13StepStatus       `json:"stages,omitempty"`
	ContextVerified bool                  `json:"context_verified"`
	ReadyNext       bool                  `json:"ready_for_next_stage"`
	Observations    []r13QuotaObservation `json:"quota_observations,omitempty"`
	TaskID          string                `json:"kapell_task_id,omitempty"`
	TurnCount       int                   `json:"observed_turns"`
	State           string                `json:"state"`
	Failure         string                `json:"failure,omitempty"`
	Quality         string                `json:"quality"`
	Calls           []r13Call             `json:"calls"`
	Repairs         int                   `json:"repairs"`
	WallMS          int64                 `json:"wall_ms"`
	TestsPassed     *bool                 `json:"tests_passed,omitempty"`
	QuotaBefore     domain.Quota          `json:"codex_quota_before"`
	QuotaAfter      domain.Quota          `json:"codex_quota_after"`
	Diff            string                `json:"git_diff"`
	DiffOmitted     bool                  `json:"git_diff_omitted,omitempty"`
	reviewFailed    bool
}

type r13Validation struct {
	SourceGit     string         `json:"source_git"`
	Profile       string         `json:"routing_policy"`
	Preflight     string         `json:"preflight"`
	Origin        string         `json:"recovery_origin,omitempty"`
	Remaining     int            `json:"planned_remaining_turns"`
	Planned       int            `json:"planned_turns"`
	TurnCeiling   int            `json:"turn_ceiling"`
	Scenarios     []*r13Scenario `json:"scenarios"`
	current       *r13Scenario
	review        r13Review
	codexModel    string
	checkpointDir string
	stages        []r13StageRecord
	legacyReview  bool
	allowReview   bool
	fingerprint   string
}

type r13MeteredProvider struct {
	domain.Provider
	validation *r13Validation
	transport  string
}

func (p r13MeteredProvider) Models(ctx context.Context) ([]domain.Model, error) {
	models, err := p.Provider.Models(ctx)
	if err != nil || p.transport != "app-server" {
		return models, err
	}
	for _, model := range models {
		if model.ID == p.validation.codexModel && slices.Contains(model.Efforts, r13Effort) {
			return []domain.Model{model}, nil
		}
	}
	return nil, errors.New("R13 preflight model or low effort no longer available")
}

func (p r13MeteredProvider) Run(ctx context.Context, req domain.Request, emit func(domain.ProviderEvent)) (domain.Response, error) {
	v, s := p.validation, p.validation.current
	safeModels := (domain.RoutingPolicy{}).Preferred()
	if s == nil || v.turnsUsed() >= r13Ceiling || req.Effort != r13Effort || req.PaidAuthorized ||
		p.Capabilities().Paid || !slices.Contains(safeModels, req.Model) {
		return domain.Response{}, errors.New("R13 model, effort or turn budget guard")
	}
	if p.transport == "app-server" && req.Model != v.codexModel {
		return domain.Response{}, errors.New("R13 Codex model changed after preflight")
	}
	roleCalls := 0
	for _, call := range s.Calls {
		if call.Role == req.Role {
			roleCalls++
		}
	}
	reviewAfterRepair := s.Name == "S2" && req.Role == "reviewer" && roleCalls == 1 && s.Repairs == 1 && !v.allowReview
	reviewRetry := s.Name == "S2" && req.Role == "reviewer" && roleCalls > 0 && v.allowReview
	if roleCalls != 0 && !reviewAfterRepair && !reviewRetry {
		return domain.Response{}, errors.New("R13 repeated role guard")
	}
	if req.Role == "fixer" && (!s.reviewFailed || v.allowReview || v.legacyReview) {
		return domain.Response{}, errors.New("R13 repair requires an explicit failed review during the original run")
	}
	stageID := fmt.Sprintf("%s/%s/%d", s.Name, req.Role, roleCalls+1)
	if req.Role == "reviewer" {
		req.OutputSchema = json.RawMessage(r13ResultSchema)
		req.Prompt = strings.Replace(req.Prompt, "Last line must be VERDICT: PASS or VERDICT: FAIL. ", "", 1) +
			"\nReturn JSON with verdict PASS or FAIL and a concise, specific summary of the actual code and test evidence (at most 300 bytes)."
	}
	if s.Name == "S3" {
		_, data, ok := strings.Cut(req.Prompt, "\n")
		var handoff domain.Handoff
		if !ok || json.Unmarshal([]byte(data), &handoff) != nil ||
			!slices.ContainsFunc(handoff.Conversation, func(ex domain.Exchange) bool { return ex.Result == v.review.stored() }) {
			return domain.Response{}, errors.New("R13 continuation did not receive the stored structured review")
		}
		req.OutputSchema = json.RawMessage(r13ResultSchema)
	}
	call := r13Call{StageID: stageID, Role: req.Role, Transport: p.transport, RequestedModel: req.Model,
		RequestedEffort: req.Effort, Status: "started"}
	s.Calls = append(s.Calls, call)
	s.TurnCount = len(s.Calls)
	if req.TaskID != "" && s.TaskID != "" && s.TaskID != req.TaskID {
		return domain.Response{}, errors.New("R13 task identity changed before dispatch")
	}
	if req.TaskID != "" && s.TaskID == "" {
		s.TaskID = req.TaskID
	}
	stage := r13StageRecord{Index: req.Step, Scenario: s.Name, Stage: stageID, TaskID: s.TaskID, Model: req.Model, State: "started", Provider: chatGPTPlan}
	if p.transport == "app-server" {
		stage.Provider = "codex"
	}
	v.stages = append(v.stages, stage)
	if req.Role == "fixer" {
		s.Repairs++
	}
	if err := v.save(); err != nil {
		return domain.Response{}, fmt.Errorf("save R13 turn reservation: %w", err)
	}
	started := time.Now()
	res, err := p.Provider.Run(ctx, req, emit)
	call.LatencyMS = time.Since(started).Milliseconds()
	call.Usage = res.Usage
	if res.Authorization == "siwc-oauth" {
		call.Authorization = res.Authorization
	}
	if res.TerminalEvent == "response.completed" {
		call.TerminalEvent = res.TerminalEvent
	}
	if slices.Contains(safeModels, res.Model) {
		call.ActualModel = res.Model
	} else if res.Model != "" {
		call.ActualModel = "unexpected"
	}
	if res.Effort == "low" || res.Effort == "medium" {
		call.ReportedEffort = res.Effort
	} else if res.Effort != "" {
		call.ReportedEffort = "unexpected"
	}
	call.Fallback = res.Model != "" && res.Model != req.Model
	var limited domain.LimitError
	var unavailable domain.UnavailableError
	switch {
	case errors.As(err, &limited):
		call.Status = "quota_exhausted"
	case errors.As(err, &unavailable):
		call.Status = "unavailable"
	case err != nil:
		call.Status = "provider_error"
	case call.Fallback || res.Model == "" || res.Effort != req.Effort:
		call.Status, err = "unverified_model_or_effort", errors.New("R13 could not verify the requested model and effort")
	default:
		call.Status = "completed"
	}
	stage.State = call.Status
	if err == nil && len(req.OutputSchema) != 0 {
		stage.RawText = res.Text
		result, parseErr := r13ParseReview(res.Text)
		if parseErr != nil {
			stage.State, err = "invalid", parseErr
		} else if req.Role == "reviewer" {
			res.Text = result.stored()
			s.reviewFailed = result.Verdict == "FAIL"
		}
	}
	stage.Response = res
	if err == nil && req.Directory != "" {
		probe, stop := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
		_, rev, locateErr := workspace.Locate(probe, req.Directory)
		snapshot, snapErr := workspace.Changes(probe, req.Directory, rev, false)
		stop()
		if locateErr != nil || snapErr != nil {
			stage.State, err = "unverified_worktree", errors.New("could not checkpoint the completed write")
		} else {
			stage.Fingerprint = snapshot.Fingerprint
		}
	}
	s.Calls[len(s.Calls)-1] = call
	v.stages[len(v.stages)-1] = stage
	err = errors.Join(err, v.save())

	return res, err
}

func (v *r13Validation) scenario(ctx context.Context, codex domain.Provider, name string, run func(*r13Scenario) error) (result error) {
	s := v.lookup(name)
	if s == nil {
		s = &r13Scenario{Name: name, Quality: "not verified", Calls: []r13Call{}}
		v.Scenarios = append(v.Scenarios, s)
	}
	s.State, s.Failure, s.ReadyNext = "failed", "", false
	defer func() {
		for i := range v.stages {
			if v.stages[i].Scenario == name && v.stages[i].TaskID == "" {
				v.stages[i].TaskID = s.TaskID
			}
		}
		result = errors.Join(result, v.save())
	}()
	v.current = s
	defer func() { v.current = nil }()
	before := r13Quota(ctx, codex)
	if s.QuotaBefore.State == "" {
		s.QuotaBefore = before
	}
	if before.State == "exhausted" {
		s.Observations = append(s.Observations, r13QuotaObservation{Before: before, After: before})
		s.QuotaAfter, s.State, s.Failure = before, "quota_exhausted", "Codex quota exhausted before the scenario"
		return errR13Quota
	}
	started := time.Now()
	err := run(s)
	s.WallMS += time.Since(started).Milliseconds()
	s.QuotaAfter = r13Quota(ctx, codex)
	s.Observations = append(s.Observations, r13QuotaObservation{Before: before, After: s.QuotaAfter})
	if err == nil {
		s.ReadyNext = true
		s.State = "completed"
	} else {
		s.Failure = err.Error()
	}
	var limited domain.LimitError
	if errors.As(err, &limited) || s.QuotaAfter.State == "exhausted" ||
		slices.ContainsFunc(s.Calls, func(c r13Call) bool { return c.Status == "quota_exhausted" }) {
		s.ReadyNext = false
		s.State, s.Failure = "quota_exhausted", "An observed subscription quota is exhausted"
		return errR13Quota
	}
	return err
}

func r13Quota(ctx context.Context, provider domain.Provider) domain.Quota {
	probe, stop := context.WithTimeout(ctx, 5*time.Second)
	defer stop()
	return provider.Quota(probe)
}

func (v *r13Validation) run(ctx context.Context, e Engine, repo string, plan, codex domain.Provider, check []string) error {
	routing := domain.RoutingPolicy{Policy: "economy", MaxAutomaticReasoningEffort: r13Effort}
	cfg, err := autoPolicy(domain.Config{ContextBytes: 16000, Routing: routing, Checks: [][]string{check}})
	if err != nil {
		return err
	}
	cfg.Providers["codex"] = domain.ProviderConfig{Kind: "codex", Transport: "app-server",
		Models: []domain.Model{{ID: v.codexModel}}}
	remote := func(role, provider, condition string) domain.Step {
		return domain.Step{Role: role, Provider: provider, Condition: condition, Attempts: 1, Timeout: 150}
	}
	cfg.Workflow = []domain.Step{
		remote("planner", chatGPTPlan, ""), remote("implementer", "codex", ""), {Role: "tester", Provider: "local", Timeout: 60},
		remote("reviewer", chatGPTPlan, "validation_passed"), remote("fixer", "codex", "review_failed"),
		{Role: "tester", Provider: "local", Condition: "on_repair", Timeout: 60}, remote("reviewer", chatGPTPlan, "on_repair"),
	}
	e.registry = func(map[string]domain.ProviderConfig, string) (map[string]domain.Provider, error) {
		return map[string]domain.Provider{chatGPTPlan: r13MeteredProvider{plan, v, "responses"},
			"codex": r13MeteredProvider{codex, v, "app-server"}}, nil
	}

	if err := v.requireResumeBudget(); err != nil {
		return err
	}
	if !v.completed("S1") {
		if err := v.scenario(ctx, codex, "S1", func(s *r13Scenario) error {
			var attempt domain.Attempt
			var answer string
			if len(s.Calls) == 0 {
				task, err := e.Ask(ctx, "Reply with exactly KAPELL_OK", domain.GPT6Luna, routing)
				if task.ID != "" {
					s.TaskID = task.ID
				}
				s.addReasons(task)
				if err != nil || task.State != "completed" || len(task.Attempts) != 1 {
					return errors.New("S1 direct SIWC inference did not complete as expected")
				}
				attempt, answer = task.Attempts[0], task.Results[0].Text
			} else {
				if len(s.Calls) != 1 {
					return errors.New("unexpected number of S1 calls")
				}
				i := slices.IndexFunc(v.stages, func(stage r13StageRecord) bool {
					return stage.Scenario == "S1" && stage.State == "completed" && stage.TaskID == s.TaskID
				})
				if i < 0 {
					return errors.New("S1 was already dispatched; its outcome cannot be retried automatically")
				}
				resp := v.stages[i].Response
				attempt.Authorization, attempt.TerminalEvent, answer = resp.Authorization, resp.TerminalEvent, resp.Text
			}
			call := s.Calls[0]
			if strings.TrimSpace(answer) != "KAPELL_OK" || call.ActualModel != domain.GPT6Luna ||
				call.ReportedEffort != r13Effort || call.Fallback || call.Usage.Input == nil || call.Usage.Output == nil ||
				attempt.Authorization != "siwc-oauth" || attempt.TerminalEvent != "response.completed" {
				return errors.New("S1 could not verify SIWC model, effort, usage and completion")
			}

			s.Quality = "exact smoke response and SIWC provenance verified"
			return nil
		}); err != nil {
			return err
		}

	}

	var task domain.Task
	var implementation r13Call
	if v.completed("S2") && !v.legacyReview {
		task, err = e.Store.Get(v.lookup("S2").TaskID)
		if err != nil {
			return err
		}
	} else if err := v.scenario(ctx, codex, "S2", func(s *r13Scenario) error {
		if v.legacyReview && !v.allowReview {
			return errors.New("original review text unavailable; recovery requires approval for one review")
		}
		if s.TaskID != "" {
			task, err = e.Store.Get(s.TaskID)
		}
		if v.legacyReview && err != nil {
			task, err = v.importLegacy(ctx, e, repo, cfg)
		} else if s.TaskID == "" || err != nil && len(s.Calls) == 0 {
			var initial domain.Task
			initial, err = e.newTask(ctx, repo, "", r13Objective, uuid(), cfg)
			if err == nil {
				if s.TaskID == "" {
					s.TaskID = initial.ID
				}
				initial.ID, initial.Handoff.TaskID = s.TaskID, s.TaskID
				initial.Worktree = filepath.Join(e.Dir, "worktrees", s.TaskID)
				if err = v.save(); err == nil {
					task, err = e.createAuto(initial, "code_editing", 1)
				}
			}
		}

		if err != nil {
			return fmt.Errorf("restore R13 S2 task: %w", err)
		}
		s.TaskID = task.ID
		if err := v.save(); err != nil {
			return err
		}
		if err := v.refreshChecks(ctx, e, &task, check, v.allowReview); err != nil {
			return err
		}
		s.reviewFailed = failedRole(&task, len(task.Config.Workflow), "reviewer")
		task, err = e.Run(ctx, task.ID, Options{})
		s.addReasons(task)
		s.Diff, s.DiffOmitted = r13Diff(ctx, task.Worktree, task.Revision)
		tests := r13ChecksPassed(task)
		s.TestsPassed = &tests
		if err != nil || task.State != "completed" || !tests || s.DiffOmitted || s.Diff == "" {
			return fmt.Errorf("S2 workflow did not complete with a verified Go change (state %s, local tests %t, diff available %t)", task.State, tests, !s.DiffOmitted && s.Diff != "")
		}
		if len(s.Calls) < 3 || s.Calls[0].Role != "planner" || s.Calls[1].Role != "implementer" {
			return errors.New("S2 did not run the required plan and implementation")
		}
		implementation = s.Calls[1]
		if implementation.ActualModel != v.codexModel || implementation.ReportedEffort != r13Effort {
			return errors.New("S2 did not report the implementation model and low effort required for the baseline")
		}
		if _, err := r13FinalReview(task); err != nil {
			return err
		}
		snapshot, err := workspace.Changes(ctx, task.Worktree, task.Revision, false)
		if err != nil {
			return err
		}
		v.fingerprint, v.legacyReview = snapshot.Fingerprint, false
		s.Quality = "fixture tests and final review passed"
		return nil
	}); err != nil {
		return err
	}

	s2 := v.lookup("S2")
	implementation = s2.Calls[1]
	v.review, err = r13FinalReview(task)
	if err != nil {
		return err
	}
	if !v.completed("S3") {
		if err := v.scenario(ctx, codex, "S3", func(s *r13Scenario) error {
			before, err := workspace.Changes(ctx, task.Worktree, task.Revision, false)
			if err != nil || (v.fingerprint != "" && before.Fingerprint != v.fingerprint) {
				return errors.New("S3 worktree does not match the reviewed S2 snapshot")
			}
			var next domain.Task
			var runErr error
			if len(task.Turns) == 1 && len(s.Calls) == 0 {
				s.TaskID = task.ID
				next, runErr = e.Run(ctx, task.ID, Options{FollowUp: r13FollowUp, Models: ModelOverride{ChatGPT: domain.GPT6Luna}})
			} else if len(task.Turns) == 2 && task.State != "failed" {
				if runErr = v.refreshChecks(ctx, e, &task, check, false); runErr != nil {
					return runErr
				}
				next, runErr = e.Run(ctx, task.ID, Options{})
			} else {
				next = task
			}

			s.TaskID = next.ID
			s.addReasons(next)
			s.Diff, s.DiffOmitted = r13Diff(ctx, task.Worktree, task.Revision)
			last := len(next.Config.Workflow) - 1
			after, err := workspace.Changes(ctx, task.Worktree, task.Revision, false)
			if runErr != nil || err != nil || next.ID != task.ID || len(next.Turns) != 2 || last < 0 ||
				next.State != "completed" || len(s.Calls) != 1 || before.Fingerprint != after.Fingerprint ||
				s.Calls[0].ActualModel != domain.GPT6Luna || s.Calls[0].ReportedEffort != r13Effort ||
				!r13SameReview(next.Results[last].Text, v.review) {
				return errors.New("S3 did not verify the same task, prior review result and unchanged worktree")
			}
			s.ContextVerified = true
			s.Quality = "same task and prior review result verified; worktree fingerprint unchanged"
			return nil
		}); err != nil {
			return err
		}

	}
	if v.completed("S4") {
		return nil
	}

	return v.scenario(ctx, codex, "S4", func(s *r13Scenario) error {
		tree := filepath.Join(e.Dir, "baseline")
		if err := workspace.Prepare(ctx, repo, task.Revision, tree); err != nil {
			return errors.New("S4 could not create an equivalent baseline worktree")
		}
		p := r13MeteredProvider{codex, v, "app-server"}
		var err error
		if len(s.Calls) == 0 {
			turn, stop := context.WithTimeout(ctx, 150*time.Second)
			_, err = p.Run(turn, domain.Request{Role: "implementer", Directory: tree, Write: true,
				Model: implementation.ActualModel, Effort: implementation.ReportedEffort, Prompt: r13Objective}, func(domain.ProviderEvent) {})
			stop()
		}

		s.Diff, s.DiffOmitted = r13Diff(ctx, tree, task.Revision)
		if len(s.Calls) == 1 {
			s.Calls[0].Reason = "Direct Codex app-server with the model and effort reported by the S2 implementation."
		}
		if err != nil || len(s.Calls) != 1 || s.Calls[0].Status != "completed" || s.Calls[0].ActualModel != implementation.ActualModel ||
			s.Calls[0].ReportedEffort != implementation.ReportedEffort {
			return errors.New("S4 could not verify baseline inference on the same model and effort")
		}
		checkCtx, cancel := context.WithTimeout(ctx, 60*time.Second)
		_, checkErr := workspace.Check(checkCtx, tree, check)
		cancel()
		passed := checkErr == nil
		s.TestsPassed = &passed
		if !passed || s.DiffOmitted || s.Diff == "" {
			return errors.New("S4 baseline did not pass the identical fixture tests")
		}
		s.Quality = "identical fixture tests passed"
		return nil
	})
}

func (s *r13Scenario) addReasons(task domain.Task) {
	start, call := 0, len(s.Calls)-1
	if s.Name == "S3" && len(task.Turns) == 2 {
		start = task.Turns[1].Start
	}
	s.Steps = nil
	for i := start; i < len(task.Config.Workflow); i++ {
		step := r13StepStatus{ID: i, Role: task.Config.Workflow[i].Role, State: "not_started", ResultValidity: "unknown"}
		if result, ok := task.Results[i]; ok {
			switch {
			case result.Skipped:
				step.State, step.ResultValidity = "skipped", "not_applicable"
			case result.Passed:
				step.State, step.ResultValidity = "completed", "valid"
			default:
				step.State, step.ResultValidity = "failed", "valid"
			}
		} else {
			for _, attempt := range task.Attempts {
				if attempt.Step == i && attempt.Status != "not_started" {
					step.State = "failed"
					if strings.Contains(attempt.Failure, "structured") || strings.Contains(attempt.Failure, "review verdict") {
						step.ResultValidity = "invalid"
					}
				}
			}
		}
		s.Steps = append(s.Steps, step)
	}
	for i := len(task.Attempts) - 1; i >= 0 && call >= 0; i-- {
		attempt := task.Attempts[i]
		if attempt.Step >= start && attempt.Step < len(task.Config.Workflow) &&
			task.Config.Workflow[attempt.Step].Role == s.Calls[call].Role && attempt.Status != "not_started" {
			if s.Calls[call].Reason == "" {
				s.Calls[call].Reason = attempt.Reason
			}
			call--
		}
	}
}

func r13ChecksPassed(task domain.Task) bool {
	passed := false
	for i, step := range task.Config.Workflow {
		if r, ok := task.Results[i]; ok && !r.Skipped && step.Role == "tester" {
			passed = r.Passed
		}
	}
	return passed
}

func r13Fixture(ctx context.Context, parent string) (string, error) {
	repo := filepath.Join(parent, "fixture")
	if err := os.Mkdir(repo, 0700); err != nil {
		return "", err
	}
	for name, content := range map[string]string{"go.mod": r13Module, "value.go": r13Bug, "value_test.go": r13Test} {
		if err := os.WriteFile(filepath.Join(repo, name), []byte(content), 0600); err != nil {
			return "", err
		}
	}
	for _, args := range [][]string{{"init", "-q"}, {"add", "--", "go.mod", "value.go", "value_test.go"},
		{"-c", "user.name=Kapell Fixture", "-c", "user.email=fixture@example.invalid", "commit", "-qm", "R13 fixture"}} {
		if _, err := workspace.Git(ctx, repo, args...); err != nil {
			return "", err
		}
	}
	return repo, nil
}

// Only fixture code is exported or compiled. Never export arbitrary generated files,
// comments, strings, tool output, account data or model responses.
func r13Source(ctx context.Context, dir, revision string) ([]byte, error) {
	if dir == "" || revision == "" {
		return nil, errors.New("fixture worktree unavailable")
	}
	_, head, err := workspace.Locate(ctx, dir)
	if err != nil || head != revision {
		return nil, errors.New("fixture revision changed")
	}
	status, err := workspace.Git(ctx, dir, "status", "--porcelain", "--untracked-files=all", "--ignored")
	if err != nil || (status != " M value.go\n" && status != "M  value.go\n" && status != "") {
		return nil, errors.New("changes outside the expected fixture edit")
	}
	path := filepath.Join(dir, "value.go")
	info, err := os.Lstat(path)
	if err != nil || !info.Mode().IsRegular() || info.Size() > 4096 {
		return nil, errors.New("unexpected fixture source file")
	}
	code, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	var lex scanner.Scanner
	lex.Init(token.NewFileSet().AddFile("value.go", -1, len(code)), code, func(token.Position, string) {}, scanner.ScanComments)
	for {
		_, tok, lit := lex.Scan()
		switch tok {
		case token.EOF:
			if lex.ErrorCount != 0 {
				return nil, errors.New("invalid fixture source")
			}
			return code, nil
		case token.IDENT:
			if !slices.Contains([]string{"fixture", "Clamp", "n", "int", "max"}, lit) {
				return nil, errors.New("unexpected identifier in fixture source")
			}
		case token.INT:
			if lit != "0" {
				return nil, errors.New("unexpected literal in fixture source")
			}
		case token.PACKAGE, token.FUNC, token.IF, token.ELSE, token.RETURN,
			token.LBRACE, token.RBRACE, token.LPAREN, token.RPAREN, token.SEMICOLON, token.COMMA,
			token.LSS, token.LEQ, token.GTR, token.GEQ:
		default:
			return nil, errors.New("unexpected token in fixture source")
		}
	}
}

func r13Diff(ctx context.Context, dir, revision string) (string, bool) {
	code, err := r13Source(ctx, dir, revision)
	if err != nil {
		return "", true
	}
	// Export only the inspected synthetic fixture file with fixed diff paths.
	if string(code) == r13Bug {
		return "", false
	}
	diff, err := workspace.Git(ctx, dir, "diff", "--no-ext-diff", "--no-textconv", "--no-renames", "--src-prefix=a/", "--dst-prefix=b/", revision, "--", "value.go")
	return diff, err != nil
}

// The workflow invokes only this local test subprocess. It runs the model's
// checked fixture source against trusted module metadata and untouched tests.
func TestR13FixtureCheck(t *testing.T) {
	args := os.Args
	if len(args) < 3 || args[len(args)-3] != "kapell-r13-fixture" {
		t.Skip("only used as the R13 local check")
	}
	dir, err := os.Getwd()
	if err != nil {
		t.Fatal("fixture directory unavailable")
	}
	code, err := r13Source(t.Context(), dir, args[len(args)-2])
	if err != nil {
		t.Fatal("fixture source did not pass the isolation check")
	}
	scratch := t.TempDir()
	for name, data := range map[string][]byte{"go.mod": []byte(r13Module), "value.go": code, "value_test.go": []byte(r13Test)} {
		if err := os.WriteFile(filepath.Join(scratch, name), data, 0600); err != nil {
			t.Fatal("could not prepare independent Go checks")
		}
	}
	if _, err := workspace.Check(t.Context(), scratch, []string{args[len(args)-1], "test", "-count=1", "./..."}); err != nil {
		t.Fatal("Clamp failed the original tests")
	}
}

func (v *r13Validation) report(dir string) error {
	view := *v
	view.Scenarios = nil
	for _, name := range []string{"S1", "S2", "S3", "S4"} {
		s := v.lookup(name)
		if s == nil {
			s = &r13Scenario{Name: name, State: "not_started", Calls: []r13Call{}}
		}
		copy := *s
		if copy.State == "passed" {
			copy.State = "completed"
		}
		view.Scenarios = append(view.Scenarios, &copy)
	}
	view.Remaining, _ = v.stagesRemaining()
	data, err := json.MarshalIndent(view, "", "  ")
	if err != nil {
		return err
	}
	if err := os.WriteFile(filepath.Join(dir, "report.json"), append(data, '\n'), 0600); err != nil {
		return err
	}
	var md strings.Builder
	fmt.Fprintf(&md, "# Kapell R13 validation\n\nProfile: %s. Source Git: %s. Preflight: %s.\n\n", v.Profile, v.SourceGit, v.Preflight)
	turns := 0
	for _, s := range v.Scenarios {
		turns += len(s.Calls)
	}
	fmt.Fprintf(&md, "Observed %d provider turns. Planned %d, ceiling %d. A Codex turn can cause multiple backend requests.\n\n", turns, v.Planned, v.TurnCeiling)
	for _, s := range view.Scenarios {
		fmt.Fprintf(&md, "## %s · %s\n\n### Quality\n\n%s. Repairs: %d.\n\n", s.Name, s.State, s.Quality, s.Repairs)
		if s.TaskID != "" {
			fmt.Fprintf(&md, "Kapell task ID: %s.\n\n", s.TaskID)
		}
		if s.Failure != "" {
			fmt.Fprintf(&md, "%s.\n\n", s.Failure)
		}
		if s.TestsPassed != nil {
			fmt.Fprintf(&md, "Independent Go fixture tests passed: %t.\n\n", *s.TestsPassed)
		}
		fmt.Fprintf(&md, "Continuation context verified: %t. Ready for the next stage: %t.\n\n", s.ContextVerified, s.ReadyNext)
		for _, step := range s.Steps {
			fmt.Fprintf(&md, "- Stage %d, %s: %s (%s result).\n", step.ID, step.Role, step.State, step.ResultValidity)
		}
		if len(s.Steps) != 0 {
			md.WriteString("\n")
		}
		fmt.Fprintf(&md, "### Overhead\n\n%d turns, %d ms elapsed (excluding scenario quota reads).\n\n", len(s.Calls), s.WallMS)
		md.WriteString("| Role | Transport | Requested model / effort | Actual model / effort | Result | ms | Input | Cached | Uncached | Output | Reasoning |\n|---|---|---|---|---|---:|---:|---:|---:|---:|---:|\n")
		for _, c := range s.Calls {
			u := c.Usage
			model, effort := c.ActualModel, c.ReportedEffort
			if model == "" {
				model = "unknown"
			}
			if effort == "" {
				effort = "unknown"
			}
			fmt.Fprintf(&md, "| %s | %s | %s / %s | %s / %s | %s | %d | %s | %s | %s | %s | %s |\n",
				c.Role, c.Transport, c.RequestedModel, c.RequestedEffort, model, effort, c.Status, c.LatencyMS,
				r13Tokens(u.Input), r13Tokens(u.Cached), r13Tokens(u.Uncached), r13Tokens(u.Output), r13Tokens(u.Reasoning))
		}
		for _, c := range s.Calls {
			fmt.Fprintf(&md, "\n- %s, fallback %t. %s", c.Role, c.Fallback, c.Reason)
		}
		md.WriteString("\n\n### Quota\n\nCodex account windows are rounded observations, with provider-only scope. SIWC has no numeric quota snapshot here.\n\n")
		quota, _ := json.Marshal(map[string]any{"before": s.QuotaBefore, "after": s.QuotaAfter, "observations": s.Observations})
		fmt.Fprintf(&md, "```json\n%s\n```\n\n", quota)
		for _, name := range []string{"primary", "secondary"} {
			delta, ok := r13QuotaDelta(s.QuotaBefore.Windows[name], s.QuotaAfter.Windows[name])
			if ok {
				fmt.Fprintf(&md, "- %s used quota change: %+d percentage points.\n", name, delta)
			}
		}
		md.WriteString("\n### Fixture diff\n\n")
		switch {
		case s.DiffOmitted:
			md.WriteString("Diff withheld because the fixture checks could not validate the output.\n\n")
		case s.Diff == "":
			md.WriteString("No fixture diff recorded.\n\n")
		default:
			fmt.Fprintf(&md, "```diff\n%s```\n\n", s.Diff)
		}
	}
	if len(v.Scenarios) == 4 && v.completed("S2") && v.completed("S4") {
		workflow, baseline := v.Scenarios[1], v.Scenarios[3]
		fmt.Fprintf(&md, "## S2 compared with S4\n\nBoth passed the same fixture tests. S2 also passed review.\n\n"+
			"S2 / S4: %d / %d provider turns and %d / %d ms wall time. One pair leaves timing sensitive to cache and run order.\n\n"+
			"Quota snapshots are shown above. A single pair of rounded account observations cannot isolate the cost of each turn.\n",
			len(workflow.Calls), len(baseline.Calls), workflow.WallMS, baseline.WallMS)
		md.WriteString("\n| Observed token field | S2 | S4 |\n|---|---:|---:|\n")
		for _, column := range []struct {
			Name   string
			Tokens func(domain.Usage) *int64
		}{
			{"Input", func(u domain.Usage) *int64 { return u.Input }},
			{"Cached input", func(u domain.Usage) *int64 { return u.Cached }},
			{"Uncached input", func(u domain.Usage) *int64 { return u.Uncached }},
			{"Output", func(u domain.Usage) *int64 { return u.Output }},
			{"Reasoning", func(u domain.Usage) *int64 { return u.Reasoning }},
		} {
			fmt.Fprintf(&md, "| %s | %s | %s |\n", column.Name, r13Total(workflow.Calls, column.Tokens), r13Total(baseline.Calls, column.Tokens))
		}
	}
	fmt.Fprintf(&md, "\n## Recovery and budget\n\n%d dispatched turns. %d planned remaining turns within the original ceiling.\n", v.turnsUsed(), view.Remaining)
	if v.Origin != "" {
		fmt.Fprintf(&md, "\n%s\n", v.Origin)
	}
	return os.WriteFile(filepath.Join(dir, "report.md"), []byte(md.String()), 0600)
}

func r13QuotaDelta(before, after domain.QuotaWindow) (int, bool) {
	if before.UsedPercent == nil || after.UsedPercent == nil || before.ResetsAt.IsZero() || !before.ResetsAt.Equal(after.ResetsAt) {
		return 0, false
	}
	return *after.UsedPercent - *before.UsedPercent, true
}

func r13Total(calls []r13Call, field func(domain.Usage) *int64) string {
	var total int64
	observed := 0
	for _, call := range calls {
		if value := field(call.Usage); value != nil && call.Usage.Scope != "thread_total" {
			total += *value
			observed++
		}
	}
	if observed == 0 {
		return "unknown"
	}
	return fmt.Sprintf("%d (%d/%d turns)", total, observed, len(calls))
}

func r13Tokens(value *int64) string {
	if value == nil {
		return "unknown"
	}
	return fmt.Sprint(*value)
}

func r13Catalog(ctx context.Context, plan, codex domain.Provider, pinned ...string) (string, error) {
	registry := []struct {
		Name, Transport string
		Provider        domain.Provider
	}{{"Codex", "app-server", codex}, {"SIWC", "responses", plan}}
	routing := domain.RoutingPolicy{MaxAutomaticReasoningEffort: r13Effort}
	var selected string
	for _, row := range registry {
		probe, stop := context.WithTimeout(ctx, 15*time.Second)
		authErr := row.Provider.Doctor(probe)
		var models []domain.Model
		var err error
		if authErr == nil {
			models, err = row.Provider.Models(probe)
		}
		stop()
		if authErr != nil {
			return "", fmt.Errorf("%s authorization or access check failed", row.Name)
		}
		if err != nil {
			var limited domain.LimitError
			if errors.As(err, &limited) {
				return "", errR13Quota
			}
			return "", fmt.Errorf("%s model catalog unavailable", row.Name)
		}
		var candidates []router.Candidate
		for _, model := range models {
			candidates = append(candidates, router.Candidate{Transport: row.Transport, Model: model})
		}
		if row.Name == "Codex" {
			best := router.Select(candidates, routing, "", "code_editing", false, false, 0, 1, 0)
			for _, model := range best {
				if model.Effort == r13Effort && (len(pinned) == 0 || pinned[0] == "" || pinned[0] == model.Model.ID) {
					selected = model.Model.ID
					break
				}
			}
			if selected == "" {
				return "", errors.New("Codex catalog has no economy coding model supporting low effort")
			}
		} else {
			for _, kind := range []string{"text", "planning", "code_review"} {
				override := ""
				if kind == "text" {
					override = domain.GPT6Luna
				}
				best := router.Select(candidates, routing, override, kind, false, false, 0, 1, 0)
				if len(best) == 0 || best[0].Effort != r13Effort {
					return "", fmt.Errorf("SIWC catalog has no permitted low-effort model for %s", kind)
				}
			}
		}
	}
	return selected, nil
}

func TestR13ValidationOffline(t *testing.T) {
	const patch = "package fixture\n\nfunc Clamp(n int) int { return max(0, n) }\n"
	const contextLine = `{"summary":"Clamp preserves nonnegative inputs and the fixture tests passed.","verdict":"PASS"}`
	for _, tc := range []struct {
		name      string
		repair    bool
		quota     bool
		wantTurns int
	}{
		{"normal", false, false, 6}, {"review repair", true, false, 8}, {"quota stops after S1", false, true, 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := t.Context()
			engine, _ := setup(t)
			repo, err := r13Fixture(ctx, engine.Dir)
			if err != nil {
				t.Fatal(err)
			}
			_, revision, err := workspace.Locate(ctx, repo)
			if err != nil {
				t.Fatal(err)
			}
			exe, err := os.Executable()
			if err != nil {
				t.Fatal(err)
			}
			check := []string{exe, "-test.run=^TestR13FixtureCheck$", "--", "kapell-r13-fixture", revision, filepath.Join(runtime.GOROOT(), "bin", "go")}
			reviews, calls := 0, 0
			input, output := int64(11), int64(3)
			plan := testPlanProvider{caps: domain.Capabilities{QuotaGroup: "chatgpt-plan-responses"}, run: func(req domain.Request) (domain.Response, error) {
				calls++
				r := domain.Response{Model: req.Model, Effort: req.Effort, Authorization: "siwc-oauth", TerminalEvent: "response.completed",
					Usage: domain.Usage{Input: &input, Output: &output}}
				switch req.Role {
				case "analyst":
					if strings.Contains(req.Prompt, r13FollowUp) {
						r.Text = contextLine
					} else {
						if tc.quota {
							return domain.Response{}, domain.LimitError{Shared: true}
						}
						r.Text = "KAPELL_OK"
					}
				case "planner":
					r.Text = "PLAN_CLAMP_EDGE_CASES"
				case "reviewer":
					reviews++
					if !strings.Contains(req.Prompt, "PLAN_CLAMP_EDGE_CASES") || !strings.Contains(req.Prompt, filepath.Base(exe)+": passed") {
						t.Error("reviewer lacks the plan or local check output")
					}
					r.Text = contextLine
					if tc.repair && reviews == 1 {
						r.Text = `{"verdict":"FAIL","summary":"REPAIR_REQUESTED"}`
					}
				default:
					t.Errorf("unexpected SIWC role %q", req.Role)
				}
				return r, nil
			}}
			codex := testPlanProvider{caps: domain.Capabilities{Write: true, Filesystem: true, Commands: true, QuotaGroup: "chatgpt-plan"},
				run: func(req domain.Request) (domain.Response, error) {
					calls++
					code := patch
					if req.Role == "implementer" && !strings.HasSuffix(req.Directory, "baseline") {
						if !strings.Contains(req.Prompt, "PLAN_CLAMP_EDGE_CASES") {
							t.Error("implementation lacks the plan")
						}
						if tc.repair {
							code = strings.ReplaceAll(patch, "max(0, n)", "max(n, 0)")
						}
					}
					if req.Role == "fixer" && !strings.Contains(req.Prompt, "REPAIR_REQUESTED") {
						t.Error("repair lacks review feedback")
					}
					err := os.WriteFile(filepath.Join(req.Directory, "value.go"), []byte(code), 0600)
					return domain.Response{Text: "updated", Session: "private-fixture-thread", Model: req.Model, Effort: req.Effort,
						Usage: domain.Usage{Input: &input, Output: &output}}, err
				}}
			selected, err := r13Catalog(ctx, plan, codex)
			if err != nil || selected != domain.GPT6Sol {
				t.Fatalf("unexpected preflight result %s %v", selected, err)
			}
			v := r13Validation{Profile: "economy", Planned: 6, TurnCeiling: r13Ceiling, codexModel: selected}
			err = v.run(ctx, engine, repo, plan, codex, check)
			var limited domain.LimitError
			if (tc.quota && !errors.As(err, &limited)) || (!tc.quota && err != nil) || calls != tc.wantTurns {
				t.Fatalf("turns=%d, error=%v", calls, err)
			}
			out := t.TempDir()
			if err := v.report(out); err != nil {
				t.Fatal(err)
			}
			for _, name := range []string{"report.json", "report.md"} {
				data, err := os.ReadFile(filepath.Join(out, name))
				if err != nil || strings.Contains(string(data), "private-fixture-thread") || strings.Contains(string(data), "Clamp preserves nonnegative inputs and the fixture tests passed.") {
					t.Fatalf("%s leaked a raw session or response, or was unreadable", name)
				}
				if !tc.quota && (!strings.Contains(string(data), "diff --git a/value.go b/value.go") || !strings.Contains(string(data), "S4")) {
					t.Fatalf("%s omitted the baseline or fixture diff", name)
				}
			}
		})
	}
}

type r13TestQuota struct {
	domain.Provider
	quota func() domain.Quota
}

func (p r13TestQuota) Quota(context.Context) domain.Quota { return p.quota() }

func TestR13ResumeLegacyOffline(t *testing.T) {
	ctx := t.Context()
	e, _ := setup(t)
	out := t.TempDir()
	data, err := os.ReadFile("testdata/r13-legacy-report.json")
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(out, "report.json"), data, 0600); err != nil {
		t.Fatal(err)
	}
	v, err := r13ReadLegacy(out)
	if err != nil {
		t.Fatal(err)
	}
	if remaining, review := v.stagesRemaining(); remaining != 3 || !review || v.turnsUsed() != 4 {
		t.Fatalf("unexpected recovery plan: %d %v %d", remaining, review, v.turnsUsed())
	}
	codexText, err := os.ReadFile("testdata/r13-codex-implementation.txt")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := r13ParseReview(string(codexText)); err == nil {
		t.Fatal("Codex implementation containing a marker was incorrectly accepted as a review")
	}
	repo, err := r13Fixture(ctx, e.Dir)
	if err != nil {
		t.Fatal(err)
	}
	_, revision, err := workspace.Locate(ctx, repo)
	if err != nil {
		t.Fatal(err)
	}
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	check := []string{exe, "-test.run=^TestR13FixtureCheck$", "--", "kapell-r13-fixture", revision, filepath.Join(runtime.GOROOT(), "bin", "go")}
	v.allowReview = true
	var calls []string
	afterContinuation := 0
	paused := true
	plan := testPlanProvider{caps: domain.Capabilities{QuotaGroup: "chatgpt-plan-responses"}, run: func(req domain.Request) (domain.Response, error) {
		calls = append(calls, req.Role)
		if len(req.OutputSchema) == 0 {
			t.Error("structured output was not requested")
		}
		text := "{ \"summary\": \"The Clamp fix and unchanged tests cover negative and nonnegative input.\", \"verdict\": \"PASS\" }"
		if req.Role == "analyst" {
			afterContinuation = 1
			text = "```json\n" + text + "\n```"
		}
		return domain.Response{Text: text, Model: req.Model, Effort: req.Effort}, nil
	}}
	coder := testPlanProvider{caps: domain.Capabilities{Write: true, Filesystem: true, Commands: true}, run: func(req domain.Request) (domain.Response, error) {
		calls = append(calls, "baseline")
		if !strings.HasSuffix(req.Directory, "baseline") {
			t.Error("repeated the completed implementation")
		}
		err := os.WriteFile(filepath.Join(req.Directory, "value.go"), []byte("package fixture\nfunc Clamp(n int) int { return max(0, n) }\n"), 0600)
		return domain.Response{Text: string(codexText), Model: req.Model, Effort: req.Effort}, err
	}}
	codex := r13TestQuota{coder, func() domain.Quota {
		if paused && afterContinuation > 0 {
			afterContinuation++
			if afterContinuation > 2 {
				return domain.Quota{State: "exhausted"}
			}
		}
		return domain.Quota{State: "unknown"}
	}}
	var limit domain.LimitError
	if err := v.run(ctx, e, repo, plan, codex, check); !errors.As(err, &limit) {
		t.Fatalf("expected a pause before S4, got %v", err)
	}
	if !slices.Equal(calls, []string{"reviewer", "analyst"}) {
		t.Fatalf("unexpected recovery calls: %v", calls)
	}
	restored, err := r13Load(out)
	if err != nil {
		t.Fatal(err)
	}
	task, err := e.Store.Get(restored.lookup("S2").TaskID)
	if err != nil || len(task.Turns) != 2 || restored.lookup("S3").TaskID != task.ID || !restored.completed("S3") {
		t.Fatalf("continuation did not persist under original task ID: %v", err)
	}
	review, err := r13FinalReview(task)
	if err != nil || review.Verdict != "PASS" || strings.Contains(task.Results[3].Text, "R13_CONTEXT") {
		t.Fatalf("structured, marker-free review was not persisted: %+v %v", review, err)
	}
	if remaining, review := restored.stagesRemaining(); remaining != 1 || review || restored.turnsUsed() != 6 {
		t.Fatalf("unexpected checkpoint budget: %d %v %d", remaining, review, restored.turnsUsed())
	}
	paused = false
	if err := e.Store.Close(); err != nil {
		t.Fatal(err)
	}
	e.Store, err = storage.Open(e.Dir)
	if err != nil {
		t.Fatal(err)
	}
	defer e.Store.Close()
	if err := restored.run(ctx, e, repo, plan, codex, check); err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(calls, []string{"reviewer", "analyst", "baseline"}) || restored.turnsUsed() != 7 {
		t.Fatalf("resume repeated a paid stage or lost historical calls: %v, %d", calls, restored.turnsUsed())
	}
}

func TestR13StructuredReviewContract(t *testing.T) {
	want := r13Review{Verdict: "PASS", Summary: "The fix passes the existing tests."}
	forms := []string{
		`{ "verdict":"PASS", "summary":"The fix passes the existing tests." }`,
		"```json\n" + `{"summary":"The fix  passes the existing tests.","verdict":"PASS"}` + "\n```",
	}
	for _, text := range forms {
		if got, err := r13ParseReview(text); err != nil || got != want {
			t.Fatalf("%+v %v", got, err)
		}
	}
	for _, invalid := range []string{
		"VERDICT: PASS", `{"verdict":"PASS"}`, `{"verdict":"PASS","verdict":"FAIL","summary":"text"}`,
		`{"verdict":"PASS","summary":"text","extra":"data"}`, `{"verdict":"PASS","summary":null}`,
	} {
		if _, err := r13ParseReview(invalid); err == nil {
			t.Fatalf("accepted malformed result %q", invalid)
		}
	}
}

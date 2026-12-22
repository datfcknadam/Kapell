package workflow

import (
	"context"
	"errors"
	"fmt"
	"path/filepath"
	"strings"
	"time"

	"kapell/internal/domain"
	"kapell/internal/workspace"
)

type ModelOverride struct {
	Mode       domain.ExecutionMode
	ChatGPT    string
	Codex      string
	PlanOnly   bool
	SinglePass bool
}

// NewAuto selects only the stages needed by the current request.
func (e Engine) NewAuto(ctx context.Context, repo, objective string, cfg domain.Config, models ModelOverride) (domain.Task, error) {
	if models.SinglePass {
		if models.Mode != "" && models.Mode != domain.ExecutionNative {
			return domain.Task{}, errors.New("single-pass requires native mode")
		}
		models.Mode = domain.ExecutionNative
	}
	if models.Mode != "" {
		cfg.Execution = models.Mode
	}
	cfg, err := autoPolicy(cfg)
	if err != nil {
		return domain.Task{}, err
	}
	cfg.Resources = defaultResources().With(cfg.Resources)
	if err := cfg.Routing.Validate(); err != nil {
		return domain.Task{}, err
	}
	if err := cfg.Resources.Validate(); err != nil {
		return domain.Task{}, err
	}
	if cfg.Execution == domain.ExecutionNative || activeNativeFirst(cfg) {
		nativeCfg := domain.NativeConfig{}
		if cfg.Native != nil {
			nativeCfg = *cfg.Native
		}
		nativeCfg = nativeCfg.Defaults()
		if err := nativeCfg.Validate(); err != nil {
			return domain.Task{}, err
		}
		cfg.Native = &nativeCfg
	}
	if err := cfg.Execution.Validate(); err != nil {
		return domain.Task{}, err
	}
	if err := validObjective(objective, cfg.ContextBytes); err != nil {
		return domain.Task{}, err
	}
	started := time.Now()
	id := uuid()
	kind, complexity, record, err := e.classifyTurn(ctx, cfg, models, objective, id, repo, nil, started)
	if err != nil {
		return domain.Task{}, err
	}
	mode, _ := routeExecutionHint(objective, kind, complexity, record)
	var root, revision string
	if kind != domain.KindLargestFile && (cfg.Execution == domain.ExecutionLocal || (mode != domain.ExecutionFast && cfg.Execution != domain.ExecutionFast) || repositoryRead(kind)) {
		root, revision, err = workspace.LocateProject(ctx, repo)
		if err != nil {
			return domain.Task{}, err
		}
	}
	turn, complexity, steps, err := adaptiveTurn(ctx, root, revision, objective, cfg, models, kind, complexity, record)
	if err != nil {
		return domain.Task{}, err
	}
	turn.Classification = record
	cfg.Workflow = steps
	if root != "" {
		t, err := e.newTask(ctx, root, revision, objective, id, cfg)
		if err != nil {
			return t, err
		}
		t.Turns = []domain.Turn{turn}
		if turn.Mode == domain.ExecutionNative {
			t.Native = &domain.NativeState{SinglePass: models.SinglePass, ModelPinned: models.ChatGPT != "" || models.Codex != ""}
		}
		t.RepoHint = t.Repo
		t.ExecutionStarted = started
		return e.createAuto(t, turn.Kind, complexity)
	}
	if err := cfg.Validate(); err != nil {
		return domain.Task{}, err
	}
	if err := validObjective(objective, cfg.ContextBytes); err != nil {
		return domain.Task{}, err
	}
	repo, err = filepath.Abs(repo)
	if err != nil {
		return domain.Task{}, err
	}
	t := domain.Task{ID: id, RepoHint: repo, Config: cfg, State: "pending", Created: time.Now(),
		Results: map[int]domain.Result{}, Handoff: domain.Handoff{TaskID: id, Objective: objective}}
	t.Turns = []domain.Turn{turn}
	t.ExecutionStarted = started
	return e.createAuto(t, turn.Kind, complexity)
}

func (e Engine) createAuto(t domain.Task, kind string, complexity int) (domain.Task, error) {
	if !t.ExecutionStarted.IsZero() {
		t.BudgetStarted, t.BudgetPaused = t.ExecutionStarted, time.Now()
	}
	t.Automatic, t.Kind, t.Complexity = true, kind, complexity
	if len(t.Turns) == 0 {
		t.Turns = []domain.Turn{{Objective: t.Handoff.Objective, Kind: kind}}
	}
	e.log(&t, fmt.Sprintf("automatic workflow: %s, %s", kind, t.Turns[0].Reason))
	return t, e.Store.Create(&t)
}

func autoPolicy(cfg domain.Config) (domain.Config, error) {
	codex, ok := cfg.Providers["codex"]
	if !ok {
		codex = domain.ProviderConfig{Kind: "codex", Transport: "app-server"}
	}
	plan, ok := cfg.Providers[chatGPTPlan]
	if !ok {
		plan = domain.ProviderConfig{Kind: chatGPTPlan}
	}
	if codex.Transport == "" {
		codex.Transport = "app-server"
	}
	if codex.Kind != "codex" || plan.Kind != chatGPTPlan {
		return cfg, errors.New("automatic workflow requires Codex and ChatGPT Plan provider kinds")
	}
	cfg.Providers = map[string]domain.ProviderConfig{"codex": codex, chatGPTPlan: plan}
	cfg.AllowPaid, cfg.Budget = false, 0
	if cfg.Workspace == "local" {
		cfg.Routing.NativeFirst = false
	}
	cfg.AutoProjectChecks = len(cfg.Checks) == 0
	return cfg, nil
}

func autoSteps(objective string, models ModelOverride) (string, int, []domain.Step) {
	kind, complexity := localIntent(objective)
	mode, review := executionHint(objective, kind, complexity)
	if mode == domain.ExecutionDeep {
		complexity = max(3, complexity)
	}
	return kind, complexity, executionSteps(mode, kind, review, models)
}

func (e Engine) appendTurn(ctx context.Context, t *domain.Task, objective string, models ModelOverride, checks *[][]string, classifier *domain.ClassifierConfig) error {
	if !t.Automatic {
		return errors.New("follow-up requests require an automatic conversation")
	}
	if t.DirectWorkspace && (models.SinglePass || models.Mode == domain.ExecutionNative) {
		return errors.New("start a new isolated conversation for native execution")
	}
	if err := validObjective(objective, t.Config.ContextBytes); err != nil {
		return err
	}
	request := objective
	cfg := t.Config
	if classifier != nil {
		cfg.Routing.Classifier = *classifier
	}
	project := t.RepoHint
	if project == "" {
		project = t.Repo
	}
	var err error
	if cfg.Routing.Classifier.Mode == "semantic" {
		if path, ok := directoryReply(request); ok && t.Worktree == "" {
			project, err = resolveDirectoryReply(ctx, project, path)
		}
	} else {
		objective, project, err = clarifyProjectRequest(ctx, t, objective)
	}
	if err != nil {
		return err
	}
	if t.Worktree == "" && checks != nil {
		cfg.Checks = *checks
	}
	cfg.AutoProjectChecks = len(cfg.Checks) == 0
	if models.SinglePass {
		if models.Mode != "" && models.Mode != domain.ExecutionNative {
			return errors.New("single-pass requires native mode")
		}
		models.Mode = domain.ExecutionNative
	}
	if models.Mode != "" {
		cfg.Execution = models.Mode
	}
	if cfg.Execution == domain.ExecutionNative || activeNativeFirst(cfg) {
		nativeCfg := domain.NativeConfig{}
		if cfg.Native != nil {
			nativeCfg = *cfg.Native
		}
		nativeCfg = nativeCfg.Defaults()
		if err := nativeCfg.Validate(); err != nil {
			return err
		}
		cfg.Native = &nativeCfg
	}
	if err := cfg.Execution.Validate(); err != nil {
		return err
	}
	now := time.Now()
	priorExecution := ExecutionElapsed(t, now)
	started := now
	if domain.IsAstra(models.ChatGPT) || domain.IsAstra(models.Codex) {
		return errors.New("automatic execution excludes Astra")
	}
	root, revision := t.Repo, t.Revision
	if t.DirectWorkspace && revision != workspace.DirectoryRevision {
		var err error
		root, revision, err = workspace.Locate(ctx, t.Worktree)
		if err != nil {
			return err
		}
		if root != t.Repo {
			return errors.New("selected project root changed")
		}
	}
	var turn domain.Turn
	var steps []domain.Step
	var complexity int
	var record *domain.Classification
	var verification domain.Step
	if cfg.Routing.Classifier.Mode != "semantic" {
		verification = followUpVerification(t, request, cfg, models)
	}
	if verification.Role != "" {
		turn = domain.Turn{Kind: localChecksKind, Mode: domain.ExecutionLocal, Reason: "continue project verification from the retained workspace"}
		if verification.ProviderCheck() {
			turn.Mode, turn.WriteModel = domain.ExecutionDirect, models.Codex
		}
		objective = "Run the relevant project verification on the retained workspace and report the observed results."
		complexity, steps = 1, []domain.Step{verification}
	} else {
		kind, score, classification, err := e.classifyTurn(ctx, cfg, models, objective, t.ID, project, t, started)
		if err != nil {
			return err
		}
		record = classification
		objective = semanticObjective(objective, t, record)
		mode, _ := routeExecutionHint(objective, kind, score, record)
		if cfg.Execution != "" && cfg.Execution != domain.ExecutionAuto {
			mode = cfg.Execution
		}
		if kind != domain.KindLargestFile && (mode != domain.ExecutionFast || repositoryRead(kind)) && root == "" {
			root, revision, err = workspace.LocateProject(ctx, project)
			if err != nil {
				return err
			}
		}
		turn, complexity, steps, err = adaptiveTurn(ctx, root, revision, objective, cfg, models, kind, score, record)
		if err != nil {
			return err
		}
	}
	cfg.Workflow = steps
	if err := cfg.Validate(); err != nil {
		return err
	}
	var nextNative *domain.NativeState
	if turn.Mode == domain.ExecutionNative {
		nextNative = &domain.NativeState{SinglePass: models.SinglePass, ModelPinned: models.ChatGPT != "" || models.Codex != ""}
		if t.FinalFingerprint != "" {
			nextNative.InitialFingerprint, nextNative.Fingerprint = t.FinalFingerprint, t.FinalFingerprint
		}
	}
	if root != "" && t.Worktree == "" {
		selfHosting, err := workspace.IsKapell(ctx, root, revision)
		if err != nil {
			return err
		}
		t.SelfHosting = selfHosting
		t.Repo, t.Revision, t.Worktree = root, revision, filepath.Join(e.Dir, "worktrees", t.ID)
		e.bindWorkspace(t)
	} else if t.DirectWorkspace {
		t.Revision = revision
	}
	turn.Objective, turn.Classification = request, record
	t.RepoHint = project
	if root != "" {
		t.RepoHint = root
	}
	if verification.Role != "" {
		e.log(t, "continued project verification from the retained workspace")
	} else if request != objective {
		e.log(t, "resumed project objective after clarification")
	}
	turn.Start = len(t.Config.Workflow)
	turn.FreshBudget, turn.PriorExecution = true, priorExecution
	if previous := currentTurn(t); previous != nil {
		previous.Native = t.Native
		previous.State, previous.Message = t.State, t.Message
	}
	// The previous turn is retained as history. An uncertain provider call is
	// never replayed implicitly by a new user request.
	for i := range t.Attempts {
		a := &t.Attempts[i]
		if a.Step >= turnStart(t) && a.Status == "running" {
			a.Status = "interrupted"
			if t.Config.Workflow[a.Step].Writes() {
				a.Status = "interrupted_write"
			}
			a.FailureKind, a.Failure = "runtime_interrupted", "Previous execution ended before a terminal result was recorded"
		}
	}
	t.PendingPrompt, t.PendingStep = "", 0
	t.Native, t.Config.Native = nextNative, cfg.Native
	t.Config.Checks, t.Config.AutoProjectChecks = cfg.Checks, cfg.AutoProjectChecks
	t.Config.Routing.Classifier = cfg.Routing.Classifier
	t.Turns = append(t.Turns, turn)
	t.Config.Workflow = append(t.Config.Workflow, steps...)
	t.Kind, t.Complexity = turn.Kind, complexity
	t.Handoff.Objective = objective
	t.State, t.Message = "pending", ""
	t.FinishedAt, t.FinalFingerprint, t.ChangedFileCount = time.Time{}, "", nil
	e.log(t, fmt.Sprintf("automatic workflow: %s, complexity %d", turn.Kind, complexity))
	return nil
}

func turnStart(t *domain.Task) int {
	if len(t.Turns) == 0 {
		return 0
	}
	return t.Turns[len(t.Turns)-1].Start
}

func conversation(t *domain.Task, budget int) []domain.Exchange {
	history := make([]domain.Exchange, 0, min(len(t.Turns), 8))
	seen := make(map[domain.Exchange]bool)
	for j := len(t.Turns) - 2; j >= 0 && budget > 80 && len(history) < 8; j-- {
		turn := t.Turns[j]
		ex := domain.Exchange{Request: workspace.Limit(workspace.Clean(turn.Objective), min(800, budget/2))}
		for i := t.Turns[j+1].Start - 1; i >= turn.Start; i-- {
			r, ok := t.Results[i]
			role := t.Config.Workflow[i].Role
			if ok && !r.Skipped && (role == "implementer" || role == "fixer" || role == "analyst" || role == "reviewer" || turn.Kind == domain.KindLargestFile && role == "tester") {
				text := DisplayText(r.Text)
				if r.CompletionStatus != "" && r.CompletionStatus != "completed" {
					text = "Outstanding work: " + r.CompletionDetail + "\n" + text
				}
				ex.Result = workspace.Limit(workspace.Clean(text), min(800, budget-len(ex.Request)-64))
				break
			}
		}
		if turn.State != "" && (turn.State != "completed" || turn.Message != "workflow completed") {
			status := turn.State + " " + turn.Message
			for i := t.Turns[j+1].Start - 1; i >= turn.Start; i-- {
				if result, ok := t.Results[i]; ok && !result.Skipped && !result.Passed && t.Config.Workflow[i].Role == "tester" {
					status += "\n" + workspace.Limit(result.Text, 350)
					break
				}
			}
			ex.Result = workspace.Limit(workspace.Clean(status+"\n"+ex.Result), min(800, budget-len(ex.Request)-64))
		}
		if seen[ex] {
			continue
		}
		seen[ex] = true
		history = append(history, ex)
		budget -= len(ex.Request) + len(ex.Result) + 64
	}
	for i, j := 0, len(history)-1; i < j; i, j = i+1, j-1 {
		history[i], history[j] = history[j], history[i]
	}
	return history
}

func validObjective(objective string, contextBytes int) error {
	if strings.TrimSpace(objective) == "" {
		return errors.New("objective is empty")
	}
	if len(objective) > contextBytes/2 {
		return errors.New("objective exceeds half of context_bytes")
	}
	return nil
}

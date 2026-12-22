package workflow

import (
	"context"
	"encoding/json"
	"errors"
	"slices"
	"strings"
	"time"

	"kapell/internal/classify"
	"kapell/internal/domain"
	"kapell/internal/router"
	"kapell/internal/workspace"
)

func classificationContext(ctx context.Context, project, objective string, previous *domain.Task, enabled bool) classify.ClassificationContext {
	input := classify.ClassificationContext{Objective: objective}
	if !enabled {
		return input
	}
	if previous != nil {
		if last := currentTurn(previous); last != nil {
			input.PreviousKind = last.Kind
			if workspace.Clean(last.Objective) == last.Objective {
				input.Previous = workspace.Limit(last.Objective, 256)
			}
		}
		if check := latestWorkspaceCheck(previous, len(previous.Config.Workflow)); check >= 0 {
			result := previous.Results[check]
			input.PreviousCheck = "failed"
			if result.Passed {
				input.PreviousCheck = "passed"
			} else if result.CheckFailure == "unavailable" {
				input.PreviousCheck = "unavailable"
			}
		}
		if previous.Worktree != "" {
			project = previous.Worktree
		}
	}
	if project == "" || router.StandaloneText(objective) {
		return input
	}
	probe, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()
	root, revision, err := workspace.LocateProject(probe, project)
	if err != nil {
		return input
	}
	directory := revision == workspace.DirectoryRevision
	if directory || previous != nil && previous.Worktree != "" {
		revision = ""
	}
	selection, err := workspace.SelectContext(probe, root, workspace.ContextQuery{
		Objective: objective, Previous: input.Previous, Revision: revision, Directory: directory, MaxFiles: 4,
	})
	if err != nil {
		return input
	}
	budget := 256
	for _, candidate := range selection.Files {
		if candidate.Score >= 350 && len(candidate.Path) <= budget {
			input.ProjectFiles = append(input.ProjectFiles, candidate.Path)
			budget -= len(candidate.Path)
		}
	}
	return input
}

func (e Engine) classifyTurn(ctx context.Context, cfg domain.Config, models ModelOverride, objective, taskID, project string, previous *domain.Task, started time.Time) (kind string, complexity int, record *domain.Classification, err error) {
	if cfg.Execution == domain.ExecutionAgent {
		if kind, _ := localIntent(objective); kind == domain.KindLargestFile {
			return kind, 1, nil, nil
		}
		return generalAgentKind, 1, nil, nil
	}
	if cfg.Routing.Classifier.Mode == "semantic" {
		return e.classifySemanticTurn(ctx, cfg, models, objective, taskID, project, previous, started)
	}
	kind, complexity = localIntent(objective)
	if previous != nil && kind == "text" && (continuationReply(objective) || retryReply(objective)) {
		for i := len(previous.Turns) - 1; i >= 0; i-- {
			turn := previous.Turns[i]
			if turn.Mode == domain.ExecutionLocal {
				break
			}
			if turn.Mode == domain.ExecutionDirect || turn.Mode == domain.ExecutionDeep || turn.Mode == domain.ExecutionNative {
				state := turn.State
				if i == len(previous.Turns)-1 {
					state = previous.State
				}
				if continuationReply(objective) || state != "" && state != "completed" {
					kind = "code_editing"
				}
				break
			}
		}
	}
	settings := cfg.Routing.Classifier.WithDefaults()
	if settings.Mode == "" || settings.Mode == "off" {
		return
	}
	if kind == domain.KindLargestFile {
		record = &domain.Classification{
			Source: "heuristic", Reason: "deterministic_local_operation",
			Profile: domain.TaskProfile{Intent: domain.IntentOperations, Complexity: domain.ComplexityLow,
				Scope: domain.ScopeNone, Risk: "low", Capabilities: []string{"read", "command"}},
		}
		return
	}
	input := classificationContext(ctx, project, objective, previous, *settings.WithContext)
	baseline, _ := (classify.HeuristicClassifier{}).Classify(ctx, input)
	record = &domain.Classification{Source: "heuristic", Profile: baseline}
	applyProfile := func(profile domain.TaskProfile) {
		if kind == "text" && profile.RequiresContext && !profile.RequiresEdit && !router.ExplicitReadOnly(objective) &&
			(profile.Intent == domain.IntentTesting && (slices.Contains(profile.Capabilities, "command") || slices.Contains(profile.Capabilities, "verify")) ||
				profile.Intent == domain.IntentOperations && slices.Contains(profile.Capabilities, "verify")) {
			kind, complexity = localChecksKind, 1
			record.Reason = "classified_project_verification"
			return
		}
		if (kind == "text" || kind == repositorySearchKind) && profile.RequiresEdit && profile.RequiresContext && router.ProjectReference(objective) && !router.ExplicitReadOnly(objective) {
			kind, complexity = "code_editing", 1
			record.Reason = "classified_project_edit"
		}
		if kind == "text" && !router.StandaloneText(objective) && profile.RequiresContext &&
			(!profile.RequiresEdit && (profile.Intent == domain.IntentRepositorySearch || profile.Intent == domain.IntentCodeAnalysis ||
				profile.Intent == domain.IntentExplanation || profile.Intent == domain.IntentArchitecture) ||
				router.ProjectReference(objective) && router.ExplicitReadOnly(objective)) {
			kind, complexity = repositorySearchKind, 1
			record.Reason = "repository_context"
		} else if hint, _ := executionHint(objective, kind, complexity); hint == domain.ExecutionDirect &&
			profile.RequiresEdit && (profile.Complexity == domain.ComplexityHigh || profile.Complexity == domain.ComplexityExtreme ||
			profile.Scope == domain.ScopeMultiModule || profile.Risk == "high") {
			complexity = 3
			record.Reason = "broader_edit_scope"
		} else if record.Reason == "" {
			record.Reason = "local_route_preserved"
		}
	}
	applyProfile(baseline)
	if settings.Mode == "heuristic" {
		return
	}
	mode, review := executionHint(objective, kind, complexity)
	requiredTurns := 1
	if mode == domain.ExecutionDeep {
		requiredTurns = 2
		if review {
			requiredTurns++
		}
	}
	switch {
	case models.PlanOnly, kind == localChecksKind, strings.HasPrefix(strings.TrimSpace(objective), "/"),
		cfg.Execution != "" && cfg.Execution != domain.ExecutionAuto,
		domain.IsAstra(models.ChatGPT), domain.IsAstra(models.Codex):
		record.Reason = "explicit_route_or_command"
		return
	case settings.Mode == "hybrid" && (router.StandaloneText(objective) || baseline.RequiresContext && !baseline.RequiresEdit):
		record.Reason = "deterministic_route"
		return
	case cfg.Resources.MaxTurns > 0 && requiredTurns >= cfg.Resources.MaxTurns:
		record.Reason = "reserved_execution_turn"
		return
	case !cfg.Resources.AllowsTransport("responses"):
		record.Reason = "transport_excluded"
		return
	}

	profile, ok, err := e.inferTaskProfile(ctx, cfg, settings, taskID, started, input, record, false)
	if ok {
		record.Source, record.Profile = "llm", profile
		applyProfile(profile)
	}
	return kind, complexity, record, err
}

func (e Engine) inferTaskProfile(ctx context.Context, cfg domain.Config, settings domain.ClassifierConfig, taskID string, started time.Time, input classify.ClassificationContext, record *domain.Classification, semantic bool) (profile domain.TaskProfile, ok bool, err error) {
	start := time.Now()
	defer func() { record.LatencyMS = time.Since(start).Milliseconds() }()
	deadlineCtx, stop := executionContext(ctx, cfg.Resources, started)
	defer stop()
	probe, cancel := context.WithTimeout(deadlineCtx, settings.Timeout)
	defer cancel()

	var limit domain.LimitError
	var group string
	classifier := classify.LLMClassifier{Semantic: semantic, InputBudget: settings.MaxInputTokens, Infer: func(ctx context.Context, prompt string, schema json.RawMessage) (string, error) {
		registry, err := e.providerRegistry(map[string]domain.ProviderConfig{chatGPTPlan: cfg.Providers[chatGPTPlan]})
		if err != nil {
			return "", err
		}
		p := registry[chatGPTPlan]
		if p == nil {
			return "", domain.UnavailableError{}
		}
		caps := p.Capabilities()
		if caps.Paid || caps.Manual || caps.Write || caps.Filesystem || caps.Commands {
			return "", domain.UnavailableError{}
		}
		group = caps.QuotaGroup
		quota, err := e.quota(group)
		if err != nil {
			return "", err
		}
		if quota.State == "exhausted" {
			return "", errClassifierPaused
		}
		listed, err := p.Models(ctx)
		if err != nil {
			return "", err
		}
		policy := cfg.Resources.Routing(cfg.Routing)
		if settings.Model == "" || settings.Model == "auto" {
			policy.AllowPremiumModels, policy.AllowPremiumFallback = false, false
			if policy.EffortLimit() > domain.AutomaticEffortLevel("low") {
				policy.MaxAutomaticReasoningEffort = "low"
			}
		}
		var candidates []router.Candidate
		for _, model := range listed {
			if cfg.Resources.AllowsModel(model.ID) && !domain.IsAstra(model.ID) && !policy.Excluded(model.ID) &&
				(model.MaxOutput == 0 || int64(settings.MaxOutputTokens) <= model.MaxOutput) {
				candidates = append(candidates, router.Candidate{Name: chatGPTPlan, Transport: "responses", Caps: caps, Model: model})
			}
		}
		model := settings.Model
		if model == "auto" {
			model = ""
		}
		ranked := router.Select(candidates, policy, model, "classification", false, false, len(prompt)+len(schema), 1, 0)
		if len(ranked) == 0 {
			return "", errClassifierModel
		}
		if err := ctx.Err(); err != nil {
			return "", err
		}
		quota, err = e.quota(group)
		if err != nil {
			return "", err
		}
		if quota.State == "exhausted" {
			return "", errClassifierPaused
		}
		c := ranked[0]
		record.Requested, record.Provider, record.Model, record.Effort = true, c.Name, c.Model.ID, c.Effort
		response, err := p.Run(ctx, domain.Request{TaskID: taskID, Role: "classifier", Model: c.Model.ID,
			Effort: c.Effort, Prompt: prompt, OutputSchema: schema, MaxOutputTokens: settings.MaxOutputTokens}, func(domain.ProviderEvent) {})
		record.Usage, record.TerminalEvent = response.Usage, response.TerminalEvent
		if err != nil {
			return "", err
		}
		if response.Model != "" && response.Model != c.Model.ID ||
			response.Effort != "" && (domain.AutomaticEffortLevel(response.Effort) < 0 ||
				domain.AutomaticEffortLevel(response.Effort) > domain.AutomaticEffortLevel(c.Effort)) {
			return "", errClassifierModel
		}
		if response.Usage.Input != nil && *response.Usage.Input > int64(settings.MaxInputTokens) ||
			response.Usage.Output != nil && *response.Usage.Output > int64(settings.MaxOutputTokens) {
			return "", classify.ErrInputBudget
		}
		return response.Text, ctx.Err()
	}}
	profile, failure := classifier.Classify(probe, input)
	if ctx.Err() != nil {
		err = ctx.Err()
		return
	}
	switch {
	case errors.As(failure, &limit):
		record.Reason = "quota"
		err = e.blockQuota(group, limit)
	case errors.Is(failure, context.DeadlineExceeded), errors.Is(probe.Err(), context.DeadlineExceeded):
		record.Reason = "timeout"
	case errors.Is(failure, classify.ErrInputBudget):
		record.Reason = "token_budget"
	case errors.Is(failure, classify.ErrSensitive):
		record.Reason = "sensitive_input"
	case errors.Is(failure, classify.ErrInvalid):
		record.Reason = "invalid_profile"
	case errors.Is(failure, errClassifierPaused):
		record.Reason = "quota"
	case errors.Is(failure, errClassifierModel):
		record.Reason = "model_policy"
	case failure != nil:
		record.Reason = "provider_unavailable"
	default:
		ok = true
	}
	return
}

var (
	errClassifierPaused = errors.New("classifier quota paused")
	errClassifierModel  = errors.New("classifier model unavailable under policy")
)

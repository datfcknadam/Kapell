package workflow

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"time"

	"kapell/internal/classify"
	"kapell/internal/domain"
	"kapell/internal/router"
)

func (e Engine) classifyTurn(ctx context.Context, cfg domain.Config, models ModelOverride, objective string, previous *domain.Task, started time.Time) (kind string, complexity int, record *domain.Classification, err error) {
	kind, complexity = router.Intent(objective)
	settings := cfg.Routing.Classifier.WithDefaults()
	if settings.Mode == "" || settings.Mode == "off" {
		return
	}
	input := classify.ClassificationContext{Objective: objective}
	used := 0
	if previous != nil {
		used, _ = resourceCounts(previous)
		if last := currentTurn(previous); last != nil {
			input.Previous, input.PreviousKind = last.Objective, last.Kind
			for i := len(previous.Config.Workflow) - 1; i >= last.Start; i-- {
				result, ok := previous.Results[i]
				if ok && !result.Skipped && previous.Config.Workflow[i].Role == "tester" {
					input.PreviousCheck = "failed"
					if result.Passed {
						input.PreviousCheck = "passed"
					}
					break
				}
			}
		}
	}

	baseline, _ := (classify.HeuristicClassifier{}).Classify(ctx, input)
	record = &domain.Classification{Source: "heuristic", Profile: baseline}
	if settings.Mode == "heuristic" {
		return
	}
	switch {
	case strings.HasPrefix(strings.TrimSpace(objective), "/"),
		cfg.Execution != "" && cfg.Execution != domain.ExecutionAuto,
		models.ChatGPT != "", models.Codex != "":
		record.Reason = "explicit_route_or_command"
		return
	case settings.Mode == "hybrid" && (router.StandaloneText(objective) || baseline.RequiresContext):
		record.Reason = "deterministic_route"
		return
	case cfg.Resources.MaxTurns > 0 && used+1 >= cfg.Resources.MaxTurns:
		record.Reason = "reserved_execution_turn"
		return
	case !cfg.Resources.AllowsTransport("responses"):
		record.Reason = "transport_excluded"
		return
	}

	start := time.Now()
	defer func() { record.LatencyMS = time.Since(start).Milliseconds() }()
	deadlineCtx, stop := executionContext(ctx, cfg.Resources, started)
	defer stop()
	probe, cancel := context.WithTimeout(deadlineCtx, settings.Timeout)
	defer cancel()

	var limit domain.LimitError
	var group string
	classifier := classify.LLMClassifier{InputBudget: settings.MaxInputTokens, Infer: func(ctx context.Context, prompt string, schema json.RawMessage) (string, error) {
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
		response, err := p.Run(ctx, domain.Request{TaskID: uuid(), Role: "classifier", Model: c.Model.ID,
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
		record.Source, record.Profile = "llm", profile
		if kind == "text" && !router.StandaloneText(objective) &&
			!profile.RequiresEdit && profile.RequiresContext &&
			(profile.Intent == domain.IntentRepositorySearch || profile.Intent == domain.IntentCodeAnalysis ||
				profile.Intent == domain.IntentExplanation || profile.Intent == domain.IntentArchitecture) {
			kind, complexity = repositorySearchKind, 1
			record.Reason = "repository_context"
		} else {
			record.Reason = "local_route_preserved"
		}
	}
	return
}

var (
	errClassifierPaused = errors.New("classifier quota paused")
	errClassifierModel  = errors.New("classifier model unavailable under policy")
)

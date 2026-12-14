package workflow

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"kapell/internal/domain"
	"kapell/internal/router"
	"kapell/internal/storage"
	"kapell/internal/workspace"
)

const chatGPTPlan = "chatgpt-plan"

// Ask runs a standalone text request with no repository or coding tools.
func (e Engine) Ask(ctx context.Context, prompt, model string, policy domain.RoutingPolicy) (domain.Task, error) {
	return e.AskWithResources(ctx, prompt, model, policy, domain.ResourceBudget{})
}

func (e Engine) AskWithResources(ctx context.Context, prompt, model string, policy domain.RoutingPolicy, resources domain.ResourceBudget) (domain.Task, error) {

	var task domain.Task
	if err := policy.Validate(); err != nil {
		return task, err
	}
	if err := resources.Validate(); err != nil {
		return task, err
	}
	if !resources.AllowsTransport("responses") {
		return task, errors.New("task resources exclude SIWC Responses")
	}
	policy = resources.Routing(policy)
	started := time.Now()
	ctx, stop := executionContext(ctx, resources, started)
	defer stop()
	if strings.TrimSpace(prompt) == "" || len(prompt) > 131072 {
		return task, errors.New("text prompt must be between 1 byte and 128 KiB")
	}
	registry, err := e.providerRegistry(map[string]domain.ProviderConfig{chatGPTPlan: {Kind: chatGPTPlan}})
	if err != nil {
		return task, err
	}
	p := registry[chatGPTPlan]
	group := p.Capabilities().QuotaGroup
	before, err := e.quota(group)
	if err != nil {
		return task, err
	}
	if before.State == "exhausted" {
		return task, errors.New("ChatGPT Plan Responses is paused; see https://chatgpt.com/settings/usage")
	}
	probe, cancel := context.WithTimeout(ctx, 15*time.Second)
	models, err := p.Models(probe)
	cancel()
	if err != nil {
		var limit domain.LimitError
		if errors.As(err, &limit) {
			return task, errors.Join(err, e.blockQuota(group, limit))
		}
		return task, err
	}
	if len(models) == 0 {
		return task, errors.New("no listed models for this ChatGPT account")
	}
	override := model
	if model != "" && !slices.ContainsFunc(models, func(m domain.Model) bool { return m.ID == model }) {
		return task, fmt.Errorf("model %q is not in the current ChatGPT catalog", model)
	}
	kind := "text"
	if classified, _ := router.Intent(prompt); classified == "classification" || classified == "summarization" {
		kind = classified
	}
	history, err := e.Store.History("")
	if err != nil {
		return task, err
	}
	stats := make(map[string]storage.ModelStats)
	for _, past := range history {
		if past.Provider == chatGPTPlan && past.Transport == "responses" && past.Kind == kind {
			stats[past.Model] = past
		}
	}
	var candidates []router.Candidate
	for _, m := range models {
		if (model != "" && m.ID != model) || !resources.AllowsModel(m.ID) {
			continue
		}
		past := stats[m.ID]
		m.LatencyMS = past.LatencyMS
		candidates = append(candidates, router.Candidate{Name: chatGPTPlan, Transport: "responses", Model: m,
			Score: router.EvidenceScore(past.Success, past.Failure, past.Tokens)})
	}
	ranked := router.Select(candidates, policy, override, kind, false, false, len(prompt), 1, 0)
	if len(ranked) == 0 {
		return task, fmt.Errorf("no permitted ChatGPT model available for %s under %s routing", kind, policy.Profile())
	}
	model, effort := ranked[0].Model.ID, ranked[0].Effort
	before, err = e.quota(group)
	if err != nil {
		return task, err
	}
	if before.State == "exhausted" {
		return task, errors.New(sharedQuotaMessage)
	}
	id := uuid()
	callStarted := time.Now()
	attempt := domain.Attempt{Kind: kind, Provider: chatGPTPlan, Model: model, Transport: "responses", Started: callStarted, ContextBytes: len(prompt), Effort: effort, Status: "succeeded", Reason: modelReason(chatGPTPlan, model, kind, len(prompt), effort, override, stats[model]), QuotaBefore: &before}
	response, runErr := p.Run(ctx, domain.Request{TaskID: id, Role: "analyst", Model: model, ExplicitModel: override != "", Effort: effort, Prompt: workspace.Clean(prompt)}, func(domain.ProviderEvent) {})
	attempt.Authorization, attempt.TerminalEvent, attempt.ReportedEffort = response.Authorization, response.TerminalEvent, response.Effort
	attempt.ReportedModel, attempt.Usage, attempt.DurationMS = response.Model, response.Usage, time.Since(callStarted).Milliseconds()
	var bookkeeping error
	var limit domain.LimitError
	state := "completed"
	if runErr != nil {
		state, attempt.Status = "failed", "failed"
		attempt.Failure = workspace.Limit(workspace.Clean(runErr.Error()), 300)
		if errors.As(runErr, &limit) {
			attempt.Status = "quota"
			bookkeeping = e.blockQuota(group, limit)
		}
	}
	if reportedOutsidePolicy(response, resources, policy, false) {
		state, attempt.Status = "waiting_for_budget", "failed"
		attempt.Failure, runErr = "provider reported a model or effort outside the task policy", nil
	}
	if errors.Is(context.Cause(ctx), errTaskTimeBudget) && runErr != nil {
		state, attempt.Status = "waiting_for_budget", "interrupted"
		attempt.Failure, runErr = errTaskTimeBudget.Error(), nil
	}
	after, quotaErr := e.quota(group)
	if quotaErr == nil {
		attempt.QuotaAfter = &after
	}
	count := 0
	task = domain.Task{ID: id, State: state, ChangedFileCount: &count, FinishedAt: time.Now(), Kind: kind, Complexity: 1, Created: started, ExecutionStarted: started, Attempts: []domain.Attempt{attempt}, Message: attempt.Failure,
		Handoff: domain.Handoff{TaskID: id, Objective: workspace.Clean(prompt)}, Results: map[int]domain.Result{0: {Text: workspace.Clean(response.Text), Passed: state == "completed"}},
		Config: domain.Config{Routing: policy, Resources: resources, ContextBytes: 16000, Providers: map[string]domain.ProviderConfig{chatGPTPlan: {Kind: chatGPTPlan}}, Workflow: []domain.Step{{Role: "analyst", Provider: chatGPTPlan, Model: model, Attempts: 1}}},
	}
	if state == "waiting_for_budget" {
		task.Results = map[int]domain.Result{}
	}
	if err := e.Store.Create(&task); err != nil {
		return domain.Task{}, errors.Join(runErr, bookkeeping, quotaErr, err)
	}
	return task, errors.Join(runErr, bookkeeping, quotaErr)
}

package workflow

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"kapell/internal/domain"
	"kapell/internal/router"
	"kapell/internal/workspace"
)

const chatGPTPlan = "chatgpt-plan"

// Ask runs a standalone text request with no repository or coding tools.
func (e Engine) Ask(ctx context.Context, prompt, model string, policy domain.RoutingPolicy) (domain.Task, error) {
	return e.AskWithResources(ctx, prompt, model, policy, domain.ResourceBudget{})
}

func (e Engine) AskWithResources(ctx context.Context, prompt, model string, policy domain.RoutingPolicy, resources domain.ResourceBudget) (domain.Task, error) {
	return e.askWithOutputLimit(ctx, prompt, model, policy, resources, 0)
}

func (e Engine) askWithOutputLimit(ctx context.Context, prompt, model string, policy domain.RoutingPolicy, resources domain.ResourceBudget, limit int) (domain.Task, error) {
	task, err := e.prepareAsk(prompt, model, policy, resources, limit)
	if err != nil {
		return task, err
	}
	return e.executeAsk(ctx, task.ID)
}

func (e Engine) prepareAsk(prompt, model string, policy domain.RoutingPolicy, resources domain.ResourceBudget, limit int) (domain.Task, error) {
	if strings.TrimSpace(prompt) == "" || len(prompt) > 131072 {
		return domain.Task{}, errors.New("text prompt must be between 1 byte and 128 KiB")
	}
	if !resources.AllowsTransport("responses") {
		return domain.Task{}, errors.New("task resources exclude SIWC Responses")
	}
	cfg := domain.Config{
		Routing: policy, Resources: resources, ContextBytes: max(16000, len(prompt)*2),
		Providers: map[string]domain.ProviderConfig{chatGPTPlan: {Kind: chatGPTPlan}},
		Workflow:  []domain.Step{{Role: "analyst", Provider: chatGPTPlan, Model: model, Attempts: 1, MaxOutputTokens: limit}},
	}
	if err := cfg.Validate(); err != nil {
		return domain.Task{}, err
	}
	kind := "text"
	if policy.Classifier.Mode != "semantic" {
		if classified, _ := router.Intent(prompt); classified == "classification" || classified == "summarization" {
			kind = classified
		}
	}
	id := uuid()
	prompt = workspace.Clean(prompt)
	task := domain.Task{ID: id, State: "pending", Kind: kind, Complexity: 1, Created: time.Now(), Config: cfg,
		Handoff: domain.Handoff{TaskID: id, Objective: prompt}, Results: map[int]domain.Result{},
		Turns: []domain.Turn{{Objective: prompt, Kind: kind, Mode: domain.ExecutionFast, Reason: "standalone text request"}},
	}
	if err := e.Store.Create(&task); err != nil {
		return domain.Task{}, err
	}
	return task, nil
}

func (e Engine) executeAsk(ctx context.Context, id string) (domain.Task, error) {
	task, err := e.Run(ctx, id, Options{})
	if err != nil || task.State == "completed" || task.State == "waiting_for_budget" {
		return task, err
	}
	if task.State == "waiting_for_user" && strings.HasPrefix(task.Message, "no permitted model") {
		return task, fmt.Errorf("no permitted ChatGPT model under %s routing: %s", task.Config.Routing.Profile(), task.Message)
	}
	return task, errors.New(task.Message)
}

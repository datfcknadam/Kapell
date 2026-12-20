package workflow

import (
	"strings"
	"testing"
	"time"

	"kapell/internal/domain"
)

func TestAdaptiveModelSelectionUsesStoredFeedback(t *testing.T) {
	e, repo := setup(t)
	var calls []domain.Request
	e.registry = func(map[string]domain.ProviderConfig, string) (map[string]domain.Provider, error) {
		return map[string]domain.Provider{chatGPTPlan: testPlanProvider{run: func(r domain.Request) (domain.Response, error) {
			calls = append(calls, r)
			input, output := int64(900), int64(100)
			if r.Model == domain.GPT56Luna {
				input = 400
				time.Sleep(2 * time.Millisecond)
			} else {
				time.Sleep(12 * time.Millisecond)
			}
			return domain.Response{Text: "OK", Model: r.Model, Effort: r.Effort, Usage: domain.Usage{Input: &input, Output: &output}}, nil
		}}}, nil
	}
	cfg := domain.Config{ContextBytes: 8192, Resources: domain.ResourceBudget{MaxTurns: 1}}
	run := func(c domain.Config, model, want string) domain.Task {
		t.Helper()
		task, err := e.NewAuto(t.Context(), repo, "Reply with exactly OK", c, ModelOverride{ChatGPT: model})
		if err == nil {
			task, err = e.Run(t.Context(), task.ID, Options{})
		}
		if err != nil || task.State != "completed" || len(task.Attempts) != 1 || task.Attempts[0].Model != want {
			t.Fatalf("wanted %s; state=%s attempts=%+v err=%v", want, task.State, task.Attempts, err)
		}
		return task
	}
	var first domain.Task
	for _, model := range []string{domain.GPT6Luna, domain.GPT56Luna} {
		for i := 0; i < 6; i++ {
			task := run(cfg, model, model)
			if err := e.Review(t.Context(), task.ID, "accepted", ""); err != nil {
				t.Fatal(err)
			}
			if first.ID == "" {
				first = task
			}
		}
	}
	// An unreviewed cheap response is not a verified observation.
	run(cfg, domain.GPT56Luna, domain.GPT56Luna)
	chosen := run(cfg, "", domain.GPT56Luna)
	if reason := chosen.Attempts[0].Reason; !strings.Contains(reason, "adaptive economy") || !strings.Contains(reason, "6/6 verified") {
		t.Fatal(reason)
	}
	shadow := cfg
	shadow.Routing.AdaptiveShadow = true
	observed := run(shadow, "", domain.GPT6Luna)
	if reason := observed.Attempts[0].Reason; !strings.Contains(reason, "shadow: adaptive economy") || !strings.Contains(reason, domain.GPT56Luna) {
		t.Fatal(reason)
	}
	// Continue an accepted conversation. Its first-turn evidence must persist.
	continued, err := e.Run(t.Context(), first.ID, Options{FollowUp: "Reply with exactly OK", Models: ModelOverride{ChatGPT: domain.GPT6Luna},
		Resources: &domain.ResourceBudget{MaxTurns: 2}})
	if err != nil || len(continued.Turns) != 2 || continued.State != "completed" {
		t.Fatalf("continuation state=%s err=%v", continued.State, err)
	}
	run(cfg, "", domain.GPT56Luna)
	explicit := run(cfg, domain.GPT6Luna, domain.GPT6Luna)
	if strings.Contains(explicit.Attempts[0].Reason, "adaptive economy") {
		t.Fatal("explicit selection was adapted")
	}
	static := cfg
	static.Routing.Adaptive = new(bool)
	run(static, "", domain.GPT6Luna)
	limited := cfg
	limited.Resources.AllowedModels = []string{domain.GPT6Luna}
	run(limited, "", domain.GPT6Luna)
	if len(calls) != 20 {
		t.Fatalf("model selection dispatched extra provider turns: %d", len(calls))
	}
}

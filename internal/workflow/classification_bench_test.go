package workflow

import (
	"encoding/json"
	"testing"
	"time"

	"kapell/internal/domain"
)

func TestTaskIntelligenceMatrix(t *testing.T) {
	e, repo := setup(t)
	cases := []struct {
		objective      string
		intent         domain.Intent
		mode           domain.ExecutionMode
		search, follow bool
	}{
		{"Reply with exactly PONG", domain.IntentConversation, domain.ExecutionFast, false, false},
		{"What is a Go interface?", domain.IntentExplanation, domain.ExecutionFast, false, false},
		{"Где объявлен Clamp?", domain.IntentRepositorySearch, domain.ExecutionFast, true, false},
		{"Why does Clamp return a negative value?", domain.IntentCodeAnalysis, domain.ExecutionFast, true, false},
		{"Исправь Clamp в value.go.", domain.IntentBugfix, domain.ExecutionDirect, false, false},
		{"Implement CRUD in handlers.go.", domain.IntentFeature, domain.ExecutionDirect, false, false},
		{"Fix the concurrency bug in queue.go.", domain.IntentBugfix, domain.ExecutionDeep, false, false},
		{"Implement a database migration.", domain.IntentFeature, domain.ExecutionDeep, false, false},
		{"Implement a multi-file change.", domain.IntentFeature, domain.ExecutionDeep, false, false},
		{"Review the architecture of our storage layer.", domain.IntentArchitecture, domain.ExecutionFast, false, false},
		{"Do the same.", domain.IntentUnknown, domain.ExecutionFast, false, false},
		{"А почему здесь ошибка?", domain.IntentCodeAnalysis, domain.ExecutionFast, true, true},
		{"Теперь добавь тесты.", domain.IntentTesting, domain.ExecutionDirect, false, true},
	}
	for _, mode := range []string{"heuristic", "llm", "hybrid"} {
		var calls, correctIntents, correctPlans int
		for _, tc := range cases {
			edit := tc.mode != domain.ExecutionFast
			profile := domain.TaskProfile{Intent: tc.intent, Complexity: domain.ComplexityLow, Scope: domain.ScopeUnknown, RequiresEdit: edit, RequiresContext: edit || tc.search}
			data, err := json.Marshal(profile)
			if err != nil {
				t.Fatal(err)
			}
			e.registry = func(map[string]domain.ProviderConfig, string) (map[string]domain.Provider, error) {
				return map[string]domain.Provider{chatGPTPlan: testPlanProvider{run: func(r domain.Request) (domain.Response, error) {
					calls++
					return domain.Response{Text: string(data)}, nil
				}}}, nil
			}
			cfg, err := autoPolicy(domain.Config{ContextBytes: 8192, Checks: [][]string{{"git", "diff", "--check"}},
				Resources: defaultResources(), Routing: domain.RoutingPolicy{Classifier: domain.ClassifierConfig{Mode: mode}}})
			if err != nil {
				t.Fatal(err)
			}
			var previous *domain.Task
			if tc.follow {
				previous = &domain.Task{Turns: []domain.Turn{{Objective: "Fix the Clamp function in value.go.", Kind: "debugging"}}}
			}
			kind, score, record, err := e.classifyTurn(t.Context(), cfg, ModelOverride{}, tc.objective, previous, time.Now())
			if err != nil {
				t.Fatal(err)
			}
			turn, _, steps, err := adaptiveTurn(t.Context(), repo, "", tc.objective, cfg, ModelOverride{}, kind, score)
			if err != nil || turn.Mode != tc.mode || len(steps) == 0 {
				t.Fatalf("%s/%s: %+v %v", mode, tc.objective, turn, err)
			}
			if tc.search && mode != "heuristic" && kind != repositorySearchKind {
				t.Errorf("%s failed contextual route for %q", mode, tc.objective)
			}
			if record.Profile.Intent == tc.intent {
				correctIntents++
			}
			if tc.search == (kind == repositorySearchKind) {
				correctPlans++
			}
		}
		t.Logf("%s fixtures=%d intent_matches=%d route_matches=%d classifier_calls=%d (canned LLM outputs)", mode, len(cases), correctIntents, correctPlans, calls)
	}
}

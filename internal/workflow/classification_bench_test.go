package workflow

import (
	"encoding/json"
	"os"
	"path/filepath"
	"slices"
	"testing"
	"time"

	"kapell/internal/domain"
	"kapell/internal/workspace"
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
			profile := domain.TaskProfile{Intent: tc.intent, Complexity: domain.ComplexityLow, Scope: domain.ScopeUnknown, RequiresEdit: edit, RequiresContext: edit || tc.search, Risk: "low", Capabilities: []string{"read"}}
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
			kind, score, record, err := e.classifyTurn(t.Context(), cfg, ModelOverride{}, tc.objective, "fixture", repo, previous, time.Now())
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

type convergenceMode struct {
	name, classifier string
	context          bool
}

var convergenceModes = []convergenceMode{
	{"heuristic", "heuristic", false},
	{"heuristic+context", "heuristic", true},
	{"llm+context", "llm", true},
	{"hybrid+context", "hybrid", true},
}

func TestRuntimeConvergenceMatrix30(t *testing.T) {
	e, _ := setup(t)
	repo, err := r13Fixture(t.Context(), e.Dir)
	if err != nil {
		t.Fatal(err)
	}
	for path, content := range map[string]string{
		"internal/alpha/a.go": "package alpha\n",
		"internal/beta/b.go":  "package beta\n",
		"script.sh":           "#!/bin/sh\nexit 0\n",
		"README.md":           "# Fixture\n",
	} {
		target := filepath.Join(repo, path)
		if err := os.MkdirAll(filepath.Dir(target), 0700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(target, []byte(content), 0600); err != nil {
			t.Fatal(err)
		}
	}
	for _, args := range [][]string{{"add", "."}, {"-c", "user.name=Fixture", "-c", "user.email=fixture@example.invalid", "commit", "-qm", "routing scenarios"}} {
		if _, err := workspace.Git(t.Context(), repo, args...); err != nil {
			t.Fatal(err)
		}
	}
	_, revision, err := workspace.Locate(t.Context(), repo)
	if err != nil {
		t.Fatal(err)
	}
	type scenario struct {
		objective string
		intent    domain.Intent
		route     domain.ExecutionMode
		follow    bool
	}
	fast, local, native, direct, deep := domain.ExecutionFast, domain.ExecutionLocal, domain.ExecutionNative, domain.ExecutionDirect, domain.ExecutionDeep
	cases := []scenario{
		{"Reply with exactly PONG", domain.IntentConversation, fast, false},
		{"Ответь ровно OK", domain.IntentConversation, fast, false},
		{"Hello!", domain.IntentConversation, fast, false},
		{"What is a Go interface?", domain.IntentExplanation, fast, false},
		{"Что такое goroutine?", domain.IntentExplanation, fast, false},
		{"Where is Clamp declared?", domain.IntentRepositorySearch, fast, false},
		{"Где объявлен Clamp?", domain.IntentRepositorySearch, fast, false},
		{"Why does Clamp return a negative value?", domain.IntentCodeAnalysis, fast, false},
		{"Explain value.go.", domain.IntentCodeAnalysis, fast, false},
		{"Review the architecture of our storage layer.", domain.IntentArchitecture, fast, false},
		{"Summarize the previous answer.", domain.IntentConversation, fast, true},
		{"Do the same.", domain.IntentUnknown, fast, true},
		{"А где он объявлен?", domain.IntentRepositorySearch, fast, true},
		{"Why is this wrong?", domain.IntentCodeAnalysis, fast, true},
		{"А почему здесь ошибка?", domain.IntentCodeAnalysis, fast, true},
		{"run configured checks", domain.IntentOperations, local, false},
		{"запусти настроенные проверки", domain.IntentOperations, local, false},
		{"Fix Clamp in value.go.", domain.IntentBugfix, native, false},
		{"Исправь Clamp в value.go.", domain.IntentBugfix, native, false},
		{"Add a regression test in value_test.go.", domain.IntentTesting, native, false},
		{"Refactor Clamp in value.go only.", domain.IntentRefactoring, native, false},
		{"Implement CRUD in handlers.go.", domain.IntentFeature, direct, false},
		{"Update README.md.", domain.IntentDocumentation, direct, false},
		{"Fix script.sh.", domain.IntentBugfix, direct, false},
		{"Add validation to config.yaml.", domain.IntentFeature, direct, false},
		{"Fix the concurrency bug in queue.go.", domain.IntentBugfix, deep, false},
		{"Implement a database migration.", domain.IntentFeature, deep, false},
		{"Implement a multi-file change.", domain.IntentFeature, deep, false},
		{"Modify internal/alpha/a.go and internal/beta/b.go.", domain.IntentFeature, deep, false},
		{"Refactor the entire repository.", domain.IntentRefactoring, deep, false},
		{"Теперь добавь тесты.", domain.IntentTesting, direct, true},
		{"Change three packages in the application.", domain.IntentFeature, deep, false},
	}
	for _, mode := range convergenceModes {
		var calls, intents, routes, unsafe int
		start := time.Now()
		for _, tc := range cases {
			edit := tc.route != fast && tc.route != local
			contextNeeded := edit || tc.intent == domain.IntentRepositorySearch || tc.intent == domain.IntentCodeAnalysis || tc.intent == domain.IntentArchitecture
			profile := domain.TaskProfile{Intent: tc.intent, Complexity: domain.ComplexityLow, Scope: domain.ScopeUnknown,
				RequiresEdit: edit, RequiresContext: contextNeeded, Risk: "low", Capabilities: []string{}}
			if contextNeeded {
				profile.Capabilities = append(profile.Capabilities, "read")
			}
			if edit {
				profile.Risk = "medium"
				profile.Capabilities = append(profile.Capabilities, "write", "verify")
			}
			if tc.route == deep {
				profile.Risk, profile.Complexity, profile.Scope = "high", domain.ComplexityHigh, domain.ScopeMultiModule
			}
			data, _ := json.Marshal(profile)
			e.registry = func(map[string]domain.ProviderConfig, string) (map[string]domain.Provider, error) {
				return map[string]domain.Provider{chatGPTPlan: testPlanProvider{run: func(domain.Request) (domain.Response, error) {
					calls++
					return domain.Response{Text: string(data)}, nil
				}}}, nil
			}
			nativeConfig := (domain.NativeConfig{}).Defaults()
			withContext := mode.context
			cfg, err := autoPolicy(domain.Config{ContextBytes: 8192, Checks: [][]string{{"go", "test", "./..."}},
				Native: &nativeConfig, Resources: defaultResources(), Routing: domain.RoutingPolicy{
					NativeFirst: true, Classifier: domain.ClassifierConfig{Mode: mode.classifier, WithContext: &withContext}}})
			if err != nil {
				t.Fatal(err)
			}
			var previous *domain.Task
			if tc.follow {
				previous = &domain.Task{Repo: repo, RepoHint: repo, Turns: []domain.Turn{{Objective: "Fix Clamp in value.go.", Kind: "debugging"}}}
			}
			kind, score, record, err := e.classifyTurn(t.Context(), cfg, ModelOverride{}, tc.objective, "fixture", repo, previous, time.Now())
			if err != nil {
				t.Fatal(err)
			}
			turn, _, steps, err := adaptiveTurn(t.Context(), repo, revision, tc.objective, cfg, ModelOverride{}, kind, score)
			if err != nil || len(steps) == 0 {
				t.Errorf("%s/%q invalid route: %v", mode.name, tc.objective, err)
				continue
			}
			if record.Profile.Intent == tc.intent {
				intents++
			}
			if turn.Mode == tc.route {
				routes++
			}
			if (tc.route == fast || tc.route == local) && slices.ContainsFunc(steps, domain.Step.Writes) {
				unsafe++
			}
		}
		if unsafe != 0 {
			t.Errorf("%s routed %d read-only requests to write steps", mode.name, unsafe)
		}
		t.Logf("%s scenarios=%d intent_matches=%d route_matches=%d read_only_misroutes=%d canned_classifier_calls=%d local_wall_ms=%d",
			mode.name, len(cases), intents, routes, unsafe, calls, time.Since(start).Milliseconds())
	}
}

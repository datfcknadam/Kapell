package workflow

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"kapell/internal/domain"
	"kapell/internal/workspace"
)

func semanticAnswer(action domain.TaskAction, target int, intent domain.Intent, scope domain.Scope, caps ...string) string {
	if caps == nil {
		caps = []string{}
	}
	data, _ := json.Marshal(map[string]any{"action": action, "target_turn": target, "intent": intent, "complexity": "low", "scope": scope, "risk": "low", "capabilities": caps})
	return string(data)
}

func semanticConfig() domain.Config {
	return domain.Config{ContextBytes: 8192, Routing: domain.RoutingPolicy{Classifier: domain.ClassifierConfig{Mode: "semantic"}}}
}

func TestSemanticRoutesUseMeaningNotKeywords(t *testing.T) {
	e, _ := setup(t)
	source := t.TempDir()
	cases := []struct {
		prompt, response, role, provider string
		mode                             domain.ExecutionMode
	}{
		{"Объясни миграции, архитектуру и блокировки", semanticAnswer(domain.ActionAnswer, 0, domain.IntentExplanation, domain.ScopeNone), "analyst", chatGPTPlan, domain.ExecutionFast},
		{"Какое действие требуется от сборочного скрипта?", semanticAnswer(domain.ActionInspect, 0, domain.IntentCodeAnalysis, domain.ScopeFile, "read"), "analyst", "codex", domain.ExecutionFast},
		{"Мне нужно, чтобы обработчик учитывал вторую дату", semanticAnswer(domain.ActionEdit, 0, domain.IntentFeature, domain.ScopeFile, "read", "write"), "implementer", "codex", domain.ExecutionDirect},
		{"Убедись, что сейчас всё собирается", semanticAnswer(domain.ActionVerify, 0, domain.IntentTesting, domain.ScopeRepository, "command", "verify"), "tester", "codex", domain.ExecutionDirect},
		{"Which file on this machine takes up the most space?", semanticAnswer(domain.ActionLargestFile, 0, domain.IntentOperations, domain.ScopeNone, "read", "command"), "tester", "local", domain.ExecutionLocal},
		{"Выдели суть этого сообщения", semanticAnswer(domain.ActionSummarize, 0, domain.IntentConversation, domain.ScopeNone), "analyst", chatGPTPlan, domain.ExecutionFast},
		{"Разнеси эти примеры по категориям", semanticAnswer(domain.ActionClassify, 0, domain.IntentConversation, domain.ScopeNone), "analyst", chatGPTPlan, domain.ExecutionFast},
		{"Проведи обзор корректности реализации", semanticAnswer(domain.ActionReview, 0, domain.IntentCodeAnalysis, domain.ScopeRepository, "read"), "reviewer", "codex", domain.ExecutionFast},
		{"Как бы ты исправил тесты?", semanticAnswer(domain.ActionAnswer, 0, domain.IntentExplanation, domain.ScopeNone), "analyst", chatGPTPlan, domain.ExecutionFast},
	}
	for _, tc := range cases {
		t.Run(tc.prompt, func(t *testing.T) {
			calls := 0
			e.registry = func(map[string]domain.ProviderConfig, string) (map[string]domain.Provider, error) {
				return map[string]domain.Provider{chatGPTPlan: testPlanProvider{run: func(r domain.Request) (domain.Response, error) {
					calls++
					if r.Role != "classifier" || !strings.Contains(r.Prompt, tc.prompt) || !strings.Contains(string(r.OutputSchema), "target_turn") {
						t.Fatal("request was not classified semantically")
					}
					return domain.Response{Text: tc.response}, nil
				}}}, nil
			}
			task, err := e.NewAuto(t.Context(), source, tc.prompt, semanticConfig(), ModelOverride{})
			if err != nil || len(task.Config.Workflow) == 0 || currentTurn(&task).Mode != tc.mode || task.Config.Workflow[0].Role != tc.role || task.Config.Workflow[0].Provider != tc.provider || calls != 1 || currentTurn(&task).Classification.Source != "semantic" {
				t.Fatalf("route=%+v workflow=%+v calls=%d err=%v", task.Turns, task.Config.Workflow, calls, err)
			}
		})
	}
}

func TestSemanticRetryUsesSavedOperationAndPreservesWorkspace(t *testing.T) {
	e, _ := setup(t)
	source := t.TempDir()
	if err := os.WriteFile(filepath.Join(source, "item"), []byte("old\n"), 0600); err != nil {
		t.Fatal(err)
	}
	calls, edits, verifies, answers := 0, 0, 0, 0
	planner := testPlanProvider{run: func(r domain.Request) (domain.Response, error) {
		if r.Role == "analyst" {
			answers++
			return domain.Response{Text: "System dependency cache was unavailable."}, nil
		}
		calls++
		switch calls {
		case 1:
			return domain.Response{Text: semanticAnswer(domain.ActionEdit, 0, domain.IntentFeature, domain.ScopeFile, "write")}, nil
		case 2:
			return domain.Response{Text: semanticAnswer(domain.ActionAnswer, 0, domain.IntentExplanation, domain.ScopeNone)}, nil
		case 3:
			if !strings.Contains(r.Prompt, `"check":"unavailable"`) || !strings.Contains(r.Prompt, `"turn":1`) || !strings.Contains(r.Prompt, "System dependency cache") {
				t.Fatalf("missing operation context: %q", r.Prompt)
			}
			return domain.Response{Text: semanticAnswer(domain.ActionRepeat, 1, domain.IntentTesting, domain.ScopeRepository, "verify", "command")}, nil
		}
		return domain.Response{}, fmt.Errorf("unexpected classifier call")
	}}
	coder := checkEventProvider{testPlanProvider: testPlanProvider{caps: domain.Capabilities{Filesystem: true, Commands: true, Write: true}}, runWithEvents: func(ctx context.Context, r domain.Request, emit func(domain.ProviderEvent)) (domain.Response, error) {
		switch r.Role {
		case "implementer":
			edits++
			if err := os.WriteFile(filepath.Join(r.Directory, "item"), []byte("updated\n"), 0600); err != nil {
				return domain.Response{}, err
			}
			return domain.Response{Text: `PROJECT_CHECKS: {"status":"unavailable","commands":[],"reason":"dependency cache unavailable"}`}, nil
		case "tester":
			verifies++
			if !strings.Contains(r.Prompt, "Verify the existing implementation only") || !strings.Contains(r.Prompt, "dependency cache unavailable") || !strings.Contains(r.Prompt, "Дадим той попытке ещё один шанс") {
				t.Fatalf("missing verification context: %q", r.Prompt)
			}
			if _, err := workspace.Check(ctx, r.Directory, []string{"grep", "-qx", "updated", "item"}); err != nil {
				return domain.Response{}, err
			}
			emit(domain.ProviderEvent{Kind: "item.completed", Command: &domain.CommandResult{Command: "grep -qx updated item", ExitCode: 0}})
			return domain.Response{Text: `PROJECT_CHECKS: {"status":"passed","commands":["grep -qx updated item"],"reason":"fixture"}`}, nil
		}
		return domain.Response{}, fmt.Errorf("unexpected role %s", r.Role)
	}}
	e.registry = func(map[string]domain.ProviderConfig, string) (map[string]domain.Provider, error) {
		return map[string]domain.Provider{chatGPTPlan: planner, "codex": coder}, nil
	}
	task, err := e.NewAuto(t.Context(), source, "Содержимое item должно быть updated", semanticConfig(), ModelOverride{})
	if err != nil {
		t.Fatal(err)
	}
	id, dir := task.ID, task.Worktree
	for _, request := range []string{"", "Откуда берутся зависимости?", "Дадим той попытке ещё один шанс"} {
		task, err = e.Run(t.Context(), id, Options{FollowUp: request})
		if err != nil || task.State != "completed" || task.Worktree != dir || task.ID != id {
			t.Fatalf("request=%q state=%s message=%s err=%v", request, task.State, task.Message, err)
		}
	}
	if calls != 3 || edits != 1 || verifies != 1 || answers != 1 || task.Results[currentTurn(&task).Start].ProjectChecks != "passed" || task.Results[1].ProjectChecks != "unavailable" {
		t.Fatalf("calls=%d edits=%d verifies=%d answers=%d results=%+v", calls, edits, verifies, answers, task.Results)
	}
}

func TestSemanticUnknownFallbackUsesGeneralExecutorWithoutRequiringEdits(t *testing.T) {
	e, _ := setup(t)
	source := t.TempDir()
	if err := os.WriteFile(filepath.Join(source, "item"), []byte("untouched\n"), 0600); err != nil {
		t.Fatal(err)
	}
	calls := 0
	coder := testPlanProvider{caps: domain.Capabilities{Filesystem: true, Commands: true, Write: true}, run: func(r domain.Request) (domain.Response, error) {
		calls++
		if r.Role != "implementer" || !strings.Contains(r.Prompt, "A plain answer, investigation or verification can finish with zero code changes") {
			t.Fatalf("unexpected fallback prompt %q", r.Prompt)
		}
		return domain.Response{Text: "This is an answer.\n" + `PROJECT_CHECKS: {"status":"not_applicable","commands":[],"reason":"no edits or requested checks"}`}, nil
	}}
	e.registry = func(map[string]domain.ProviderConfig, string) (map[string]domain.Provider, error) {
		return map[string]domain.Provider{"codex": coder}, nil
	}
	cfg := semanticConfig()
	cfg.Resources.MaxTurns = 1
	task, err := e.NewAuto(t.Context(), source, "Unfamiliar formulation with no known keywords", cfg, ModelOverride{})
	if err != nil || task.Kind != generalAgentKind || currentTurn(&task).Classification.Reason != "reserved_execution_turn" {
		t.Fatalf("route=%+v err=%v", task.Turns, err)
	}
	task, err = e.Run(t.Context(), task.ID, Options{})
	if err != nil || task.State != "completed" || calls != 1 || task.ChangedFileCount == nil || *task.ChangedFileCount != 0 {
		t.Fatalf("state=%s message=%s calls=%d err=%v", task.State, task.Message, calls, err)
	}
}

func TestSemanticToolMismatchHandsOffWithoutUserPhrase(t *testing.T) {
	e, _ := setup(t)
	source := t.TempDir()
	if err := os.WriteFile(filepath.Join(source, "item"), []byte("old\n"), 0600); err != nil {
		t.Fatal(err)
	}
	classifications, answers, commands := 0, 0, 0
	planner := testPlanProvider{run: func(r domain.Request) (domain.Response, error) {
		if r.Role == "classifier" {
			classifications++
			return domain.Response{Text: semanticAnswer(domain.ActionAnswer, 0, domain.IntentConversation, domain.ScopeNone)}, nil
		}
		answers++
		if !strings.Contains(r.Prompt, semanticHandoffMarker) {
			t.Fatal("no capability handoff protocol")
		}
		return domain.Response{Text: semanticHandoffMarker}, nil
	}}
	coder := checkEventProvider{testPlanProvider: testPlanProvider{caps: domain.Capabilities{Filesystem: true, Commands: true, Write: true}}, runWithEvents: func(ctx context.Context, r domain.Request, emit func(domain.ProviderEvent)) (domain.Response, error) {
		commands++
		if _, err := workspace.Check(ctx, r.Directory, []string{"test", "-f", "item"}); err != nil {
			return domain.Response{}, err
		}
		emit(domain.ProviderEvent{Kind: "item.completed", Command: &domain.CommandResult{Command: "test -f item", ExitCode: 0}})
		return domain.Response{Text: `PROJECT_CHECKS: {"status":"passed","commands":["test -f item"],"reason":"fixture"}`}, nil
	}}
	e.registry = func(map[string]domain.ProviderConfig, string) (map[string]domain.Provider, error) {
		return map[string]domain.Provider{chatGPTPlan: planner, "codex": coder}, nil
	}
	task, err := e.NewAuto(t.Context(), source, "И что у нас по факту?", semanticConfig(), ModelOverride{})
	if err != nil {
		t.Fatal(err)
	}
	task, err = e.Run(t.Context(), task.ID, Options{})
	if err != nil || task.State != "completed" || classifications != 1 || answers != 1 || commands != 1 || task.Worktree == "" || !task.Results[0].ToolHandoff || task.Results[2].ProjectChecks != "passed" {
		t.Fatalf("state=%s calls=%d/%d/%d result=%+v err=%v", task.State, classifications, answers, commands, task.Results, err)
	}
}

func TestAgentDifficultyUsesSemanticProfileAndKeepsExecutor(t *testing.T) {
	e, _ := setup(t)
	cfg := semanticConfig()
	cfg.Execution = domain.ExecutionAgent
	calls := 0
	profile := semanticAnswer(domain.ActionEdit, 0, domain.IntentFeature, domain.ScopeMultiModule, "read", "write")
	e.registry = func(map[string]domain.ProviderConfig, string) (map[string]domain.Provider, error) {
		return map[string]domain.Provider{chatGPTPlan: testPlanProvider{run: func(r domain.Request) (domain.Response, error) {
			calls++
			return domain.Response{Text: profile}, nil
		}}}, nil
	}
	project := t.TempDir()
	for _, tc := range []struct {
		request           string
		complexity, calls int
	}{
		{"git push origin main", 1, 0},
		{"Implement the requested feature", 3, 1},
	} {
		task, err := e.NewAuto(t.Context(), project, tc.request, cfg, ModelOverride{})
		if err != nil {
			t.Fatal(err)
		}
		if task.Complexity != tc.complexity || calls != tc.calls || task.Turns[0].Mode != domain.ExecutionDirect || task.Config.Workflow[0].Role != "implementer" || task.Config.Workflow[0].Provider != "codex" {
			t.Fatalf("request %q: complexity=%d calls=%d workflow=%+v", tc.request, task.Complexity, calls, task.Config.Workflow)
		}
	}
	if routineGitCommand("git push origin +main") || routineGitCommand("git push --force") {
		t.Fatal("force push was considered a routine command")
	}
}

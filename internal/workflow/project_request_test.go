package workflow

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"kapell/internal/domain"
	"kapell/internal/workspace"
)

const continuationObjective = "найди план развития проекта и продолжи последний пункт"
const continuationProfile = `{"intent":"feature","complexity":"medium","scope":"repository","requires_edit":true,"requires_context":true,"risk":"low","capabilities":["read","write"]}`

func TestProjectDevelopmentRoutingUsesClassifier(t *testing.T) {
	e, _ := setup(t)
	source := t.TempDir()
	plan := testPlanProvider{run: func(r domain.Request) (domain.Response, error) {
		if r.Role != "classifier" {
			t.Fatalf("unexpected provider role %s", r.Role)
		}
		return domain.Response{Text: continuationProfile}, nil
	}}
	e.registry = func(map[string]domain.ProviderConfig, string) (map[string]domain.Provider, error) {
		return map[string]domain.Provider{chatGPTPlan: plan}, nil
	}
	cfg := domain.Config{ContextBytes: 8192, Routing: domain.RoutingPolicy{Classifier: domain.ClassifierConfig{Mode: "llm"}}}
	for _, objective := range []string{continuationObjective, "Возьмись за последний пункт проекта", "Пора заняться следующим пунктом проекта"} {
		task, err := e.NewAuto(t.Context(), source, objective, cfg, ModelOverride{})
		if err != nil || currentTurn(&task).Mode != domain.ExecutionDirect || task.Revision != workspace.DirectoryRevision || task.Config.Workflow[0].Role != "implementer" {
			t.Fatalf("%q: route=%+v err=%v", objective, task.Turns, err)
		}
	}
	for _, objective := range []string{"найди план развития проекта", "покажи полный план проекта", "найди план проекта, файлы не меняй"} {
		task, err := e.NewAuto(t.Context(), source, objective, cfg, ModelOverride{})
		if err != nil || currentTurn(&task).Mode != domain.ExecutionFast || task.Worktree == "" || task.Config.Workflow[0].Role != "analyst" {
			t.Fatalf("read-only %q: route=%+v err=%v", objective, task.Turns, err)
		}
	}
}

func TestProjectClarificationRecoversLegacyTextConversation(t *testing.T) {
	for _, tc := range []struct {
		name                string
		pathAlreadySupplied bool
	}{{"path reply", false}, {"continue after path reply", true}} {
		t.Run(tc.name, func(t *testing.T) {
			e, _ := setup(t)
			project, err := filepath.EvalSymlinks(t.TempDir())
			if err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(filepath.Join(project, "ROADMAP.md"), []byte("pending item\n"), 0600); err != nil {
				t.Fatal(err)
			}
			wrong := t.TempDir()
			cfg, err := autoPolicy(domain.Config{ContextBytes: 8192, Routing: domain.RoutingPolicy{Classifier: domain.ClassifierConfig{Mode: "off"}}})
			if err != nil {
				t.Fatal(err)
			}
			cfg.Workflow = []domain.Step{{Role: "analyst", Provider: chatGPTPlan}}
			old := domain.Task{ID: uuid(), State: "completed", Automatic: true, RepoHint: wrong, Kind: "text", Config: cfg, Created: time.Now(), Results: map[int]domain.Result{0: {Passed: true, Text: "Which project?"}}, Turns: []domain.Turn{{Objective: continuationObjective, Mode: domain.ExecutionFast, Kind: "text"}}}
			old.Handoff = domain.Handoff{TaskID: old.ID, Objective: continuationObjective}
			reply := project
			if tc.pathAlreadySupplied {
				old.Turns = append(old.Turns, domain.Turn{Objective: project, Mode: domain.ExecutionFast, Kind: "text", Start: 1})
				old.Config.Workflow = append(old.Config.Workflow, domain.Step{Role: "analyst", Provider: chatGPTPlan})
				old.Results[1] = domain.Result{Passed: true, Text: "Files unavailable"}
				reply = "продолжи"
			}
			if err := e.Store.Create(&old); err != nil {
				t.Fatal(err)
			}
			writes := 0
			coder := testPlanProvider{caps: domain.Capabilities{Filesystem: true, Commands: true, Write: true}, run: func(r domain.Request) (domain.Response, error) {
				writes++
				if !r.Write || !strings.Contains(r.Prompt, continuationObjective) {
					t.Fatalf("lost original objective: %q", r.Prompt)
				}
				data, err := os.ReadFile(filepath.Join(r.Directory, "ROADMAP.md"))
				if err != nil || string(data) != "pending item\n" {
					t.Fatalf("wrong project: %q, %v", data, err)
				}
				if err := os.WriteFile(filepath.Join(r.Directory, "ROADMAP.md"), []byte("completed item\n"), 0600); err != nil {
					return domain.Response{}, err
				}
				return domain.Response{Text: `PROJECT_CHECKS: {"status":"not_applicable","commands":[],"reason":"documentation only"}`}, nil
			}}
			e.registry = func(map[string]domain.ProviderConfig, string) (map[string]domain.Provider, error) {
				return map[string]domain.Provider{"codex": coder}, nil
			}
			task, err := e.Run(t.Context(), old.ID, Options{FollowUp: reply})
			if err != nil || task.State != "completed" || writes != 1 || task.Repo != project || task.RepoHint != project || currentTurn(&task).Mode != domain.ExecutionDirect || currentTurn(&task).Objective != reply || task.Handoff.Objective != continuationObjective {
				t.Fatalf("state=%s repo=%q turns=%+v result=%+v writes=%d err=%v", task.State, task.Repo, task.Turns, task.Results, writes, err)
			}
		})
	}
}

func TestRetryInheritsUnfinishedActionAcrossTextQuestion(t *testing.T) {
	e, _ := setup(t)
	cfg := domain.Config{Routing: domain.RoutingPolicy{Classifier: domain.ClassifierConfig{Mode: "off"}}}
	task := domain.Task{State: "completed", Turns: []domain.Turn{
		{Objective: "Update value.txt", Mode: domain.ExecutionDirect, State: "failed"},
		{Objective: "What happened?", Mode: domain.ExecutionFast},
	}}
	kind, _, _, err := e.classifyTurn(t.Context(), cfg, ModelOverride{}, "попробуй еще раз", "", "", &task, time.Now())
	if err != nil || kind != "code_editing" {
		t.Fatalf("retry lost the unfinished action: %s %v", kind, err)
	}
	task.Turns[0].State = "completed"
	kind, _, _, err = e.classifyTurn(t.Context(), cfg, ModelOverride{}, "try again", "", "", &task, time.Now())
	if err != nil || kind != "text" {
		t.Fatalf("retry expanded an unrelated text request: %s %v", kind, err)
	}
}

func TestClassifierVerificationCapabilitySelectsExecutableRoute(t *testing.T) {
	e, _ := setup(t)
	source := t.TempDir()
	plan := testPlanProvider{run: func(r domain.Request) (domain.Response, error) {
		if r.Role != "classifier" {
			t.Fatalf("unexpected provider role %s", r.Role)
		}
		return domain.Response{Text: `{"intent":"testing","complexity":"low","scope":"repository","requires_edit":false,"requires_context":true,"risk":"low","capabilities":["read","command","verify"]}`}, nil
	}}
	e.registry = func(map[string]domain.ProviderConfig, string) (map[string]domain.Provider, error) {
		return map[string]domain.Provider{chatGPTPlan: plan}, nil
	}
	cfg := domain.Config{ContextBytes: 8192, Routing: domain.RoutingPolicy{Classifier: domain.ClassifierConfig{Mode: "llm"}}}
	task, err := e.NewAuto(t.Context(), source, "Пора убедиться, что проект собирается", cfg, ModelOverride{})
	if err != nil || len(task.Config.Workflow) != 1 || !task.Config.Workflow[0].ProviderCheck() || task.Worktree == "" {
		t.Fatalf("route=%+v err=%v", task.Config.Workflow, err)
	}
	if currentTurn(&task).Classification.Reason != "classified_project_verification" {
		t.Fatalf("classification=%+v", currentTurn(&task).Classification)
	}
}

package workflow

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"kapell/internal/domain"
	"kapell/internal/workspace"
)

func TestContinueDevelopmentInDirectory(t *testing.T) {
	e, _ := setup(t)
	source := t.TempDir()
	if err := os.WriteFile(filepath.Join(source, "ROADMAP.md"), []byte("Milestone R10\n"), 0600); err != nil {
		t.Fatal(err)
	}
	var writes int
	coder := testPlanProvider{caps: domain.Capabilities{Filesystem: true, Commands: true, Write: true}, run: func(r domain.Request) (domain.Response, error) {
		writes++
		if !r.Write || !strings.Contains(r.Prompt, "isolated copy of a project without Git") || r.Directory == source {
			t.Fatalf("unexpected write: %+v", r)
		}
		if _, err := os.Stat(filepath.Join(r.Directory, ".git")); !os.IsNotExist(err) {
			t.Fatalf("unexpected Git metadata: %v", err)
		}
		return domain.Response{Text: "implemented"}, os.WriteFile(filepath.Join(r.Directory, "ROADMAP.md"), []byte("Milestone R11\n"), 0600)
	}}
	plan := testPlanProvider{run: func(r domain.Request) (domain.Response, error) {
		if r.Role == "analyst" {
			return domain.Response{Text: "ready"}, nil
		}
		t.Fatalf("unexpected analyst: %s", r.Role)
		return domain.Response{}, nil
	}}
	e.registry = func(map[string]domain.ProviderConfig, string) (map[string]domain.Provider, error) {
		return map[string]domain.Provider{chatGPTPlan: plan, "codex": coder}, nil
	}
	cfg := domain.Config{ContextBytes: 8192, Checks: [][]string{{"git", "diff", "--check"}}, Routing: domain.RoutingPolicy{Classifier: domain.ClassifierConfig{Mode: "off"}}}
	task, err := e.NewAuto(t.Context(), source, "привет", cfg, ModelOverride{})
	if err != nil {
		t.Fatal(err)
	}
	task, err = e.Run(t.Context(), task.ID, Options{})
	if err != nil || task.State != "completed" || task.Worktree != "" {
		t.Fatalf("initial task %s: %v", task.State, err)
	}
	task, err = e.Run(t.Context(), task.ID, Options{FollowUp: "найди этап разработки проекта и продолжи его выполнять"})
	if err != nil || task.State != "completed" || task.Revision != workspace.DirectoryRevision || currentTurn(&task).Mode != domain.ExecutionDirect || writes != 1 {
		t.Fatalf("task %s: %s turns=%+v writes=%d err=%v", task.State, task.Message, task.Turns, writes, err)
	}
	data, err := os.ReadFile(filepath.Join(source, "ROADMAP.md"))
	if err != nil || string(data) != "Milestone R10\n" {
		t.Fatalf("source rewritten: %q, %v", data, err)
	}
	data, err = os.ReadFile(filepath.Join(task.Worktree, "ROADMAP.md"))
	if err != nil || string(data) != "Milestone R11\n" {
		t.Fatalf("work result: %q, %v", data, err)
	}
	if err := e.Review(t.Context(), task.ID, "accepted", task.FinalFingerprint); err != nil {
		t.Fatal(err)
	}
	if err := e.Undo(t.Context(), task.ID, task.FinalFingerprint); err != nil {
		t.Fatal(err)
	}
	task, err = e.Store.Get(task.ID)
	if err != nil || task.ChangedFileCount == nil || *task.ChangedFileCount != 0 {
		t.Fatalf("undo: %+v %v", task, err)
	}
}

func TestDirectoryClassificationAndReadOnlyContext(t *testing.T) {
	e, _ := setup(t)
	source := t.TempDir()
	if err := os.WriteFile(filepath.Join(source, "ROADMAP.md"), []byte("Current milestone is R10\n"), 0600); err != nil {
		t.Fatal(err)
	}
	cfg := domain.Config{ContextBytes: 8192, Checks: [][]string{{"git", "diff", "--check"}}, Routing: domain.RoutingPolicy{Classifier: domain.ClassifierConfig{Mode: "llm"}}}
	profile := `{"intent":"repository_search","complexity":"high","scope":"repository","requires_edit":true,"requires_context":true,"risk":"unknown","capabilities":["read","write","command"]}`
	plan := testPlanProvider{run: func(r domain.Request) (domain.Response, error) {
		if r.Role == "classifier" {
			return domain.Response{Text: profile}, nil
		}
		if r.Role != "analyst" || !strings.Contains(r.Prompt, "Current milestone is R10") {
			t.Fatalf("missing directory context: %+v", r)
		}
		return domain.Response{Text: "R10"}, nil
	}}
	e.registry = func(map[string]domain.ProviderConfig, string) (map[string]domain.Provider, error) {
		return map[string]domain.Provider{chatGPTPlan: plan}, nil
	}
	task, err := e.NewAuto(t.Context(), source, "найди этап разработки проекта и продолжи его выполнять", cfg, ModelOverride{})
	if err != nil || task.Revision != workspace.DirectoryRevision || currentTurn(&task).Mode == domain.ExecutionFast || !currentTurn(&task).Classification.Profile.RequiresEdit {
		t.Fatalf("edit route: %+v %v", task.Turns, err)
	}
	cfg.Routing.Classifier.Mode = "off"
	task, err = e.NewAuto(t.Context(), source, "Explain the architecture of the project", cfg, ModelOverride{})
	if err != nil {
		t.Fatal(err)
	}
	task, err = e.Run(t.Context(), task.ID, Options{})
	if err != nil || task.State != "completed" || task.Revision != workspace.DirectoryRevision || currentTurn(&task).Mode != domain.ExecutionFast {
		t.Fatalf("read-only: %s %+v %v", task.State, task.Turns, err)
	}
}

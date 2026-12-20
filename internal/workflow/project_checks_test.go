package workflow

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"kapell/internal/domain"
	"kapell/internal/workspace"
)

type checkEventProvider struct {
	testPlanProvider
	runWithEvents func(context.Context, domain.Request, func(domain.ProviderEvent)) (domain.Response, error)
}

func (p checkEventProvider) Run(ctx context.Context, req domain.Request, emit func(domain.ProviderEvent)) (domain.Response, error) {
	return p.runWithEvents(ctx, req, emit)
}

func TestAutomaticProjectChecksWithoutLanguageConfig(t *testing.T) {
	for _, tc := range []struct {
		name, command, report, want string
		stale, omit, repair         bool
	}{
		{name: "shell", command: "sh verify.sh", report: "passed", want: "completed"},
		{name: "gradle", command: "sh gradlew testDebugUnitTest", report: "passed", want: "completed"},
		{name: "unobserved", command: "sh verify.sh", report: "passed", omit: true, want: "failed"},
		{name: "stale", command: "sh verify.sh", report: "passed", stale: true, want: "failed"},
		{name: "repair", command: "sh verify.sh", report: "failed", repair: true, want: "completed"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			e, _ := setup(t)
			source := t.TempDir()
			if err := os.WriteFile(filepath.Join(source, "value.txt"), []byte("old\n"), 0600); err != nil {
				t.Fatal(err)
			}
			for _, script := range []string{"verify.sh", "gradlew"} {
				if err := os.WriteFile(filepath.Join(source, script), []byte("#!/bin/sh\ngrep -qx ready value.txt\n"), 0700); err != nil {
					t.Fatal(err)
				}
			}
			calls := 0
			coder := checkEventProvider{testPlanProvider: testPlanProvider{caps: domain.Capabilities{Filesystem: true, Commands: true, Write: true}}, runWithEvents: func(ctx context.Context, req domain.Request, emit func(domain.ProviderEvent)) (domain.Response, error) {
				calls++
				if !strings.Contains(req.Prompt, projectChecksPrefix) || !req.Write || req.Directory == source {
					t.Fatalf("missing sandbox validation instructions: %+v", req)
				}
				value, status := "ready\n", tc.report
				if tc.repair && calls == 1 {
					value = "wrong\n"
				} else if tc.repair {
					status = "passed"
				}
				if err := os.WriteFile(filepath.Join(req.Directory, "value.txt"), []byte(value), 0600); err != nil {
					return domain.Response{}, err
				}
				_, err := workspace.Check(ctx, req.Directory, strings.Fields(tc.command))
				code := 0
				if err != nil {
					code = 1
				}
				if !tc.omit {
					emit(domain.ProviderEvent{Kind: "item.completed", Command: &domain.CommandResult{Command: tc.command, ExitCode: code}})
				}
				if tc.stale {
					if err := os.WriteFile(filepath.Join(req.Directory, "value.txt"), []byte("changed after check\n"), 0600); err != nil {
						return domain.Response{}, err
					}
				}
				report, _ := json.Marshal(projectChecksReport{Status: status, Commands: []string{tc.command}, Reason: "fixture verification"})
				return domain.Response{Text: "updated\n" + projectChecksPrefix + string(report)}, nil
			}}
			e.registry = func(map[string]domain.ProviderConfig, string) (map[string]domain.Provider, error) {
				return map[string]domain.Provider{"codex": coder}, nil
			}
			cfg := domain.Config{ContextBytes: 8192, Routing: domain.RoutingPolicy{Classifier: domain.ClassifierConfig{Mode: "off"}}}
			task, err := e.NewAuto(t.Context(), source, "Update value.txt", cfg, ModelOverride{})
			if err != nil || !task.Config.AutoProjectChecks || currentTurn(&task).Mode != domain.ExecutionDirect {
				t.Fatalf("plan: %+v %v", task.Turns, err)
			}
			task, err = e.Run(t.Context(), task.ID, Options{})
			if err != nil || task.State != tc.want {
				t.Fatalf("state=%s message=%s results=%+v err=%v", task.State, task.Message, task.Results, err)
			}
			wantCalls := 1
			if tc.repair {
				wantCalls = 2
			}
			if calls != wantCalls {
				t.Fatalf("calls=%d, want %d", calls, wantCalls)
			}
			if tc.want == "completed" {
				step := 1
				if tc.repair {
					step = 3
				}
				if task.Results[step].ProjectChecks != "passed" || !strings.Contains(task.Results[step].Text, tc.command) {
					t.Fatalf("missing proof: %+v", task.Results[step])
				}
			} else if task.Results[1].ProjectChecks != "unavailable" {
				t.Fatalf("unverified result: %+v", task.Results[1])
			}
		})
	}
}

func TestProjectCheckReportMustMatchObservedExitCode(t *testing.T) {
	task := domain.Task{Config: domain.Config{Workflow: []domain.Step{{Role: "implementer"}}}, Attempts: []domain.Attempt{{Step: 0, Status: "succeeded", After: "final", Commands: []domain.CommandResult{{Command: "/bin/zsh -lc 'make check'", ExitCode: 1, Fingerprint: "final"}}}}, Results: map[int]domain.Result{0: {Text: `PROJECT_CHECKS: {"status":"passed","commands":["make check"]}`}}}
	result := projectCheckResult(&task, "final")
	if result.Passed || result.ProjectChecks != "unavailable" {
		t.Fatalf("incorrect report accepted: %+v", result)
	}
}

func TestConversationUsesCurrentChecksWhenOpeningFirstWorkspace(t *testing.T) {
	e, _ := setup(t)
	source := t.TempDir()
	if err := os.WriteFile(filepath.Join(source, "notes.txt"), []byte("old\n"), 0600); err != nil {
		t.Fatal(err)
	}
	plan := testPlanProvider{run: func(domain.Request) (domain.Response, error) { return domain.Response{Text: "ready"}, nil }}
	coder := checkEventProvider{testPlanProvider: testPlanProvider{caps: domain.Capabilities{Filesystem: true, Commands: true, Write: true}}, runWithEvents: func(ctx context.Context, req domain.Request, emit func(domain.ProviderEvent)) (domain.Response, error) {
		if !strings.Contains(req.Prompt, projectChecksPrefix) {
			t.Fatal("automatic checks missing on continuation")
		}
		if err := os.WriteFile(filepath.Join(req.Directory, "notes.txt"), []byte("new\n"), 0600); err != nil {
			return domain.Response{}, err
		}
		return domain.Response{Text: `PROJECT_CHECKS: {"status":"not_applicable","commands":[],"reason":"documentation only"}`}, nil
	}}
	e.registry = func(map[string]domain.ProviderConfig, string) (map[string]domain.Provider, error) {
		return map[string]domain.Provider{"codex": coder, chatGPTPlan: plan}, nil
	}
	cfg := domain.Config{ContextBytes: 8192, Checks: [][]string{{"go", "test", "./..."}}, Routing: domain.RoutingPolicy{Classifier: domain.ClassifierConfig{Mode: "off"}}}
	task, err := e.NewAuto(t.Context(), source, "Reply with exactly OK", cfg, ModelOverride{})
	if err != nil {
		t.Fatal(err)
	}
	task, err = e.Run(t.Context(), task.ID, Options{})
	if err != nil || task.State != "completed" {
		t.Fatalf("text: %s %v", task.State, err)
	}
	checks := [][]string{}
	task, err = e.Run(t.Context(), task.ID, Options{FollowUp: "Update notes.txt", FollowUpChecks: &checks})
	if err != nil || task.State != "completed" || len(task.Config.Checks) != 0 || !task.Config.AutoProjectChecks || task.Results[2].ProjectChecks != "not_applicable" {
		t.Fatalf("continuation: %s %+v %v", task.State, task.Results, err)
	}
}

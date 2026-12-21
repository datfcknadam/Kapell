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
		{name: "unobserved", command: "sh verify.sh", report: "passed", omit: true, want: "completed"},
		{name: "stale", command: "sh verify.sh", report: "passed", stale: true, want: "completed"},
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
			if tc.want == "completed" && !tc.omit && !tc.stale {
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

func TestUnavailableProjectChecksRetryOnlyVerification(t *testing.T) {
	for _, tc := range []struct {
		name                string
		legacy, changesTree bool
	}{{"paused", false, false}, {"legacy failed", true, false}, {"verifier changes source", false, true}} {
		t.Run(tc.name, func(t *testing.T) {
			e, _ := setup(t)
			source := t.TempDir()
			if err := os.WriteFile(filepath.Join(source, "value.txt"), []byte("old\n"), 0600); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(filepath.Join(source, "verify.sh"), []byte("#!/bin/sh\ngrep -qx ready value.txt\n"), 0700); err != nil {
				t.Fatal(err)
			}
			writes, verifies, approvals := 0, 0, 0
			e.OnApproval = func(context.Context, domain.ApprovalRequest) domain.ApprovalDecision {
				approvals++
				return domain.ApproveOnce
			}
			coder := checkEventProvider{testPlanProvider: testPlanProvider{caps: domain.Capabilities{Filesystem: true, Commands: true, Write: true}}, runWithEvents: func(ctx context.Context, r domain.Request, emit func(domain.ProviderEvent)) (domain.Response, error) {
				switch r.Role {
				case "implementer":
					writes++
					if err := os.WriteFile(filepath.Join(r.Directory, "value.txt"), []byte("ready\n"), 0600); err != nil {
						return domain.Response{}, err
					}
					emit(domain.ProviderEvent{Kind: "item.completed", Command: &domain.CommandResult{Command: "sh verify.sh", ExitCode: 1}})
					return domain.Response{Text: `PROJECT_CHECKS: {"status":"unavailable","commands":["sh verify.sh"],"reason":"cache permission required"}`}, nil
				case "tester":
					verifies++
					if !r.Write || !strings.Contains(r.Prompt, "Verify the existing implementation only") || r.Approve == nil {
						t.Fatalf("verification request: %+v", r)
					}
					if r.Approve(ctx, domain.ApprovalRequest{Kind: "Command", Details: "sh verify.sh", Choices: []domain.ApprovalDecision{domain.ApproveOnce, domain.Decline}}) != domain.ApproveOnce {
						t.Fatal("missing permission decision")
					}
					if tc.changesTree {
						if err := os.WriteFile(filepath.Join(r.Directory, "value.txt"), []byte("changed\n"), 0600); err != nil {
							return domain.Response{}, err
						}
					}
					if _, err := workspace.Check(ctx, r.Directory, []string{"sh", "verify.sh"}); err != nil && !tc.changesTree {
						return domain.Response{}, err
					}
					emit(domain.ProviderEvent{Kind: "item.completed", Command: &domain.CommandResult{Command: "sh verify.sh", ExitCode: 0}})
					return domain.Response{Text: `PROJECT_CHECKS: {"status":"passed","commands":["sh verify.sh"],"reason":"fixture"}`}, nil
				default:
					t.Fatalf("unexpected role %s", r.Role)
					return domain.Response{}, nil
				}
			}}
			e.registry = func(map[string]domain.ProviderConfig, string) (map[string]domain.Provider, error) {
				return map[string]domain.Provider{"codex": coder}, nil
			}
			cfg := domain.Config{ContextBytes: 8192, Routing: domain.RoutingPolicy{Classifier: domain.ClassifierConfig{Mode: "off"}}}
			task, err := e.NewAuto(t.Context(), source, "Update value.txt", cfg, ModelOverride{})
			if err != nil {
				t.Fatal(err)
			}
			task, err = e.Run(t.Context(), task.ID, Options{})
			if err != nil || task.State != "completed" || writes != 1 || !CanResumeProjectChecks(&task) {
				t.Fatalf("initial: %s %s writes=%d %v", task.State, task.Message, writes, err)
			}
			if tc.legacy {
				task.State, task.Message = "failed", "validation or review did not pass"
				task.Results[2], task.Results[3] = domain.Result{Passed: true, Skipped: true}, domain.Result{Passed: true, Skipped: true}
				if err := e.Store.Claim(task.ID, "legacy"); err != nil {
					t.Fatal(err)
				}
				if err := e.Store.Save(&task, "legacy"); err != nil {
					t.Fatal(err)
				}
				if err := e.Store.Release(task.ID, "legacy"); err != nil {
					t.Fatal(err)
				}
			}
			task, err = e.Run(t.Context(), task.ID, Options{})
			want := "completed"
			if tc.changesTree {
				want = "failed"
			}
			if err != nil || task.State != want || writes != 1 || verifies != 1 || approvals != 1 {
				t.Fatalf("resume: %s %s results=%+v writes=%d verifies=%d approvals=%d err=%v", task.State, task.Message, task.Results, writes, verifies, approvals, err)
			}
			if tc.changesTree {
				if _, err := e.Run(t.Context(), task.ID, Options{}); err == nil {
					t.Fatal("verification changed source, but retry was accepted")
				}
			} else if task.Results[1].ProjectChecks != "passed" {
				t.Fatalf("verification result %+v", task.Results[1])
			}
		})
	}
}

func TestNaturalRetryFindsEarlierProjectVerification(t *testing.T) {
	e, _ := setup(t)
	source := t.TempDir()
	if err := os.WriteFile(filepath.Join(source, "value.txt"), []byte("old\n"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(source, "verify.sh"), []byte("#!/bin/sh\ngrep -qx ready value.txt\n"), 0700); err != nil {
		t.Fatal(err)
	}
	writes, verifies, answers := 0, 0, 0
	coder := checkEventProvider{testPlanProvider: testPlanProvider{caps: domain.Capabilities{Filesystem: true, Commands: true, Write: true}}, runWithEvents: func(ctx context.Context, r domain.Request, emit func(domain.ProviderEvent)) (domain.Response, error) {
		switch r.Role {
		case "implementer":
			writes++
			if err := os.WriteFile(filepath.Join(r.Directory, "value.txt"), []byte("ready\n"), 0600); err != nil {
				return domain.Response{}, err
			}
			emit(domain.ProviderEvent{Kind: "item.completed", Command: &domain.CommandResult{Command: "sh verify.sh", ExitCode: 1}})
			return domain.Response{Text: `PROJECT_CHECKS: {"status":"unavailable","commands":["sh verify.sh"],"reason":"dependency cache unavailable"}`}, nil
		case "tester":
			verifies++
			if !strings.Contains(r.Prompt, "Verify the existing implementation only") || verifies == 1 && (!strings.Contains(r.Prompt, "dependency cache unavailable") || !strings.Contains(r.Prompt, "sh verify.sh")) {
				t.Fatalf("verification context missing: %s", r.Prompt)
			}
			if _, err := workspace.Check(ctx, r.Directory, []string{"sh", "verify.sh"}); err != nil {
				return domain.Response{}, err
			}
			emit(domain.ProviderEvent{Kind: "item.completed", Command: &domain.CommandResult{Command: "sh verify.sh", ExitCode: 0}})
			return domain.Response{Text: `PROJECT_CHECKS: {"status":"passed","commands":["sh verify.sh"],"reason":"fixture"}`}, nil
		default:
			t.Fatalf("unexpected write provider role %s", r.Role)
			return domain.Response{}, nil
		}
	}}
	plan := testPlanProvider{run: func(r domain.Request) (domain.Response, error) {
		answers++
		return domain.Response{Text: "The resolver uses system DNS."}, nil
	}}
	e.registry = func(map[string]domain.ProviderConfig, string) (map[string]domain.Provider, error) {
		return map[string]domain.Provider{"codex": coder, chatGPTPlan: plan}, nil
	}
	cfg := domain.Config{ContextBytes: 8192, Routing: domain.RoutingPolicy{Classifier: domain.ClassifierConfig{Mode: "off"}}}
	task, err := e.NewAuto(t.Context(), source, "Update value.txt", cfg, ModelOverride{})
	if err != nil {
		t.Fatal(err)
	}
	id, worktree := task.ID, task.Worktree
	for _, prompt := range []string{"", "What is DNS?", "попробуй  ещё раз!", "try again", "проверь ещё раз"} {
		task, err = e.Run(t.Context(), id, Options{FollowUp: prompt})
		if err != nil || task.State != "completed" || task.Worktree != worktree {
			t.Fatalf("%q: state=%s message=%s err=%v", prompt, task.State, task.Message, err)
		}
	}
	if answers != 1 || writes != 1 || verifies != 3 || len(task.Turns) != 5 || task.Results[1].Passed || task.Results[1].ProjectChecks != "unavailable" || task.Results[currentTurn(&task).Start].ProjectChecks != "passed" {
		t.Fatalf("wrong routing: writes=%d verifies=%d answers=%d turns=%+v results=%+v", writes, verifies, answers, task.Turns, task.Results)
	}
}

func TestRetryDoesNotReuseCheckBeforeLaterWrite(t *testing.T) {
	task := domain.Task{Config: domain.Config{Workflow: []domain.Step{{Role: "implementer"}, {Role: "tester"}, {Role: "analyst"}, {Role: "implementer"}}}, Results: map[int]domain.Result{1: {ProjectChecks: "unavailable"}}}
	if latestWorkspaceCheck(&task, 3) != 1 {
		t.Fatal("read-only discussion hid the project check")
	}
	task.Attempts = []domain.Attempt{{Step: 3, Status: "interrupted_write"}}
	if latestWorkspaceCheck(&task, 4) != -1 {
		t.Fatal("retry selected an obsolete check after a later write")
	}
}

func TestExplicitVerificationUsesCommandCapableExecutor(t *testing.T) {
	e, _ := setup(t)
	source := t.TempDir()
	if err := os.WriteFile(filepath.Join(source, "verify.sh"), []byte("#!/bin/sh\nexit 0\n"), 0700); err != nil {
		t.Fatal(err)
	}
	calls := 0
	coder := checkEventProvider{testPlanProvider: testPlanProvider{caps: domain.Capabilities{Filesystem: true, Commands: true, Write: true}}, runWithEvents: func(ctx context.Context, r domain.Request, emit func(domain.ProviderEvent)) (domain.Response, error) {
		calls++
		if r.Role != "tester" || r.Directory == source || !strings.Contains(r.Prompt, "Verify the existing implementation only") {
			t.Fatalf("incorrect verification request: %+v", r)
		}
		if _, err := workspace.Check(ctx, r.Directory, []string{"sh", "verify.sh"}); err != nil {
			return domain.Response{}, err
		}
		emit(domain.ProviderEvent{Kind: "item.completed", Command: &domain.CommandResult{Command: "sh verify.sh", ExitCode: 0}})
		return domain.Response{Text: `PROJECT_CHECKS: {"status":"passed","commands":["sh verify.sh"],"reason":"fixture"}`}, nil
	}}
	e.registry = func(map[string]domain.ProviderConfig, string) (map[string]domain.Provider, error) {
		return map[string]domain.Provider{"codex": coder}, nil
	}
	cfg := domain.Config{ContextBytes: 8192, Routing: domain.RoutingPolicy{Classifier: domain.ClassifierConfig{Mode: "llm"}}}
	task, err := e.NewAuto(t.Context(), source, "запусти тесты", cfg, ModelOverride{})
	if err != nil || len(task.Config.Workflow) != 1 || !task.Config.Workflow[0].ProviderCheck() || task.Worktree == "" {
		t.Fatalf("route=%+v err=%v", task.Config.Workflow, err)
	}
	task, err = e.Run(t.Context(), task.ID, Options{})
	if err != nil || task.State != "completed" || calls != 1 || !task.Results[0].Passed || task.Results[0].Fingerprint == "" || task.Config.Workflow[0].VerificationFingerprint != task.Results[0].Fingerprint || task.ChangedFileCount == nil || *task.ChangedFileCount != 0 {
		t.Fatalf("verification: state=%s calls=%d result=%+v err=%v", task.State, calls, task.Results[0], err)
	}
}

func TestRetryOfUnstartedVerificationKeepsVerificationRole(t *testing.T) {
	task := domain.Task{Automatic: true, Worktree: "/fixture", Config: domain.Config{AutoProjectChecks: true, Workflow: []domain.Step{
		{Role: "tester", Provider: "codex", VerifyProject: true}, {Role: "analyst"},
	}}, Turns: []domain.Turn{{Start: 0, Mode: domain.ExecutionDirect, Kind: localChecksKind, State: "waiting_for_budget"}, {Start: 1, Mode: domain.ExecutionFast}}}
	step := followUpVerification(&task, "попробуй еще раз", task.Config, ModelOverride{})
	if !step.ProviderCheck() || step.Writes() {
		t.Fatalf("verification was changed into another operation: %+v", step)
	}
}

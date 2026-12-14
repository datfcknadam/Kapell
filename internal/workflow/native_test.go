package workflow

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"kapell/internal/domain"
	"kapell/internal/workspace"
)

const nativeFix = "diff --git a/value.go b/value.go\n--- a/value.go\n+++ b/value.go\n@@ -1,3 +1,3 @@\n package fixture\n \n-func Clamp(n int) int { return n }\n+func Clamp(n int) int { return max(0, n) }\n"
const nativeBroken = "diff --git a/value.go b/value.go\n--- a/value.go\n+++ b/value.go\n@@ -1,3 +1,3 @@\n package fixture\n \n-func Clamp(n int) int { return n }\n+func Clamp(n int) int { return missing(n) }\n"

func nativePatch(patch string) string {
	b, _ := json.Marshal(map[string]string{"action": "apply_patch", "patch": patch, "summary": "Fix Clamp"})
	return string(b)
}

func TestNativeWorkflow(t *testing.T) {
	for _, tc := range []struct {
		name                             string
		replies                          []string
		goCheck, escalate, quota, cancel bool
		max                              int
		want                             string
		wantSIWC                         int
	}{
		{name: "one turn, no Codex", replies: []string{nativePatch(nativeFix)}, goCheck: true, want: "completed", wantSIWC: 1},
		{name: "additional context", replies: []string{`{"action":"request_context","requests":[{"type":"read_symbol","path":"value_test.go","symbol":"TestClamp"}]}`, nativePatch(nativeFix)}, want: "completed", wantSIWC: 2},
		{name: "patch repair", replies: []string{nativePatch(strings.Replace(nativeFix, "return n }", "return 99 }", 1)), nativePatch(nativeFix)}, want: "completed", wantSIWC: 2},
		{name: "compiler repair", replies: []string{nativePatch(nativeBroken), nativePatch(strings.Replace(nativeFix, "return n }", "return missing(n) }", 1))}, goCheck: true, want: "completed", wantSIWC: 2},
		{name: "test repair", replies: []string{nativePatch(strings.Replace(nativeFix, "max(0, n)", "max(1, n)", 1)), nativePatch(strings.Replace(nativeFix, "return n }", "return max(1, n) }", 1))}, goCheck: true, want: "completed", wantSIWC: 2},
		{name: "budget", max: 1, replies: []string{`{"action":"request_context","requests":[{"type":"list_files"}]}`}, want: "waiting_for_budget", wantSIWC: 1},
		{name: "context budget", want: "waiting_for_user"},
		{name: "model policy", want: "waiting_for_budget"},
		{name: "new file", replies: []string{nativePatch("diff --git a/regression_test.go b/regression_test.go\nnew file mode 100644\n--- /dev/null\n+++ b/regression_test.go\n@@ -0,0 +1 @@\n+package fixture\n")}, want: "completed", wantSIWC: 1},
		{name: "repair exhausted", replies: []string{nativePatch(strings.Replace(nativeFix, "return n }", "return 99 }", 1)), nativePatch(strings.Replace(nativeFix, "return n }", "return 99 }", 1))}, want: "waiting_for_user", wantSIWC: 2},
		{name: "shell rejected", replies: []string{`{"action":"shell","command":"echo unsupported"}`}, want: "waiting_for_user", wantSIWC: 1},
		{name: "explicit escalation", replies: []string{`{"action":"escalate","reason":"fixture handoff"}`}, escalate: true, want: "waiting_for_user", wantSIWC: 1},
		{name: "shared quota", quota: true, want: "waiting_for_quota", wantSIWC: 1},
		{name: "cancellation", cancel: true, want: "", wantSIWC: 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			e, _ := setup(t)
			repo, err := r13Fixture(t.Context(), e.Dir)
			if err != nil {
				t.Fatal(err)
			}
			cfg := domain.Config{ContextBytes: 8192, Checks: [][]string{{"git", "diff", "--check"}}}
			cfg.Resources.MaxTurns = tc.max
			if tc.name == "context budget" {
				cfg.Native = &domain.NativeConfig{}
				cfg.Native.Context.Max = 256
			}
			if tc.name == "model policy" {
				cfg.Resources.AllowedModels = []string{"gpt-6-luna"}
			}
			if tc.goCheck {
				cfg.Checks = [][]string{{filepath.Join(runtime.GOROOT(), "bin", "go"), "test", "./..."}}
			}
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			calls, codexCalls := 0, 0
			plan := testPlanProvider{caps: domain.Capabilities{QuotaGroup: "chatgpt-plan-responses"}, models: []domain.Model{{ID: nativeModel}}, run: func(r domain.Request) (domain.Response, error) {
				calls++
				if r.Write || r.Session != "" || r.Model != nativeModel || r.Effort != "low" || len(r.Prompt) > 12000 {
					t.Error("wrong SIWC request")
				}
				if calls == 1 && (!strings.Contains(r.Prompt, "func Clamp") || !strings.Contains(r.Prompt, "func TestClamp")) {
					t.Error("target or related test missing")
				}
				if tc.cancel {
					cancel()
					return domain.Response{}, context.Canceled
				}
				if tc.quota {
					return domain.Response{}, domain.LimitError{Shared: true}
				}
				if calls > len(tc.replies) {
					t.Error("extra SIWC request")
					return domain.Response{}, errors.New("unexpected call")
				}
				if tc.name == "additional context" && calls == 2 && !strings.Contains(r.Prompt, "func TestClamp") {
					t.Error("requested symbol missing")
				}
				return domain.Response{ID: "resp_fixture", Text: tc.replies[calls-1], Model: nativeModel, Effort: "low"}, nil
			}}
			codex := testPlanProvider{caps: domain.Capabilities{Filesystem: true, Commands: true, Write: true}, models: []domain.Model{{ID: nativeModel, Efforts: []string{"low"}}}, run: func(r domain.Request) (domain.Response, error) {
				codexCalls++
				if !strings.Contains(r.Prompt, "fixture handoff") {
					t.Error("handoff missing")
				}
				return domain.Response{Text: "done", Model: nativeModel, Effort: "low"}, os.WriteFile(filepath.Join(r.Directory, "value.go"), []byte(clampFix), 0600)
			}}
			e.registry = func(map[string]domain.ProviderConfig, string) (map[string]domain.Provider, error) {
				return map[string]domain.Provider{chatGPTPlan: plan, "codex": codex}, nil
			}
			task, err := e.NewAuto(ctx, repo, "Fix Clamp in value.go.", cfg, ModelOverride{Mode: domain.ExecutionNative})
			if err != nil {
				t.Fatal(err)
			}
			initial := task.ID
			if calls != 0 || codexCalls != 0 {
				t.Fatal("preparation invoked inference")
			}
			task, err = e.Run(ctx, initial, Options{})
			if tc.cancel {
				if !errors.Is(err, context.Canceled) {
					t.Fatalf("expected cancellation: %v", err)
				}
			} else if err != nil || task.State != tc.want {
				t.Fatalf("state=%s message=%s attempts=%+v err=%v", task.State, task.Message, task.Attempts, err)
			}
			persisted, err := e.Store.Get(initial)
			if err != nil || persisted.Native == nil || len(persisted.Attempts) != tc.wantSIWC || calls != tc.wantSIWC || codexCalls != 0 {
				t.Fatalf("persisted=%+v SIWC=%d Codex=%d err=%v", persisted.Native, calls, codexCalls, err)
			}
			if tc.name == "shell rejected" {
				diagnostics := persisted.Native.Diagnostics
				if len(diagnostics) != 1 || diagnostics[0].Parse != "rejected" || diagnostics[0].ResponseID != "resp_fixture" ||
					diagnostics[0].Body != "" || diagnostics[0].Reason == "" || diagnostics[0].Before == "" {
					t.Fatalf("diagnostic lost after SQLite reload: %+v", diagnostics)
				}
			}
			if strings.Contains(tc.name, "repair") && persisted.Native.Repairs != 1 {
				t.Fatal("repair count should be one")
			}
			if tc.quota {
				if _, err := e.Run(ctx, initial, Options{NativeEscalate: true}); err == nil || codexCalls != 0 {
					t.Fatal("quota allowed escalation")
				}
			}
			if tc.escalate {
				task, err = e.Run(ctx, initial, Options{NativeEscalate: true})
				if err != nil || task.State != "completed" || calls != 1 || codexCalls != 1 {
					t.Fatalf("handoff state=%s message=%s SIWC=%d Codex=%d err=%v", task.State, task.Message, calls, codexCalls, err)
				}
			}
		})
	}
}

func TestNativePatchGuards(t *testing.T) {
	for _, tc := range []struct {
		name, path string
		symlink    bool
	}{
		{"traversal", "../outside.go", false}, {"git metadata", ".git/config", false}, {"credential", "credentials.json", false},
		{"symlink", "link.go", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			e, _ := setup(t)
			repo, err := r13Fixture(t.Context(), e.Dir)
			if err != nil {
				t.Fatal(err)
			}
			outside := filepath.Join(e.Dir, "outside.go")
			if err := os.WriteFile(outside, []byte(r13Bug), 0600); err != nil {
				t.Fatal(err)
			}
			if tc.symlink {
				if err := os.Symlink(outside, filepath.Join(repo, tc.path)); err != nil {
					t.Fatal(err)
				}
				for _, args := range [][]string{{"add", "--", tc.path}, {"-c", "user.name=Fixture", "-c", "user.email=fixture@example.invalid", "commit", "-qm", "symlink"}} {
					if _, err := workspace.Git(t.Context(), repo, args...); err != nil {
						t.Fatal(err)
					}
				}
			}
			calls := 0
			e.registry = func(map[string]domain.ProviderConfig, string) (map[string]domain.Provider, error) {
				return map[string]domain.Provider{chatGPTPlan: testPlanProvider{models: []domain.Model{{ID: nativeModel}}, run: func(r domain.Request) (domain.Response, error) {
					calls++
					return domain.Response{Text: nativePatch(strings.ReplaceAll(nativeFix, "value.go", tc.path))}, nil
				}}}, nil
			}
			cfg := domain.Config{ContextBytes: 8192, Checks: [][]string{{"git", "diff", "--check"}}}
			cfg.Native = &domain.NativeConfig{}
			zero := 0
			cfg.Native.Execution.Repairs = &zero
			task, err := e.NewAuto(t.Context(), repo, "Fix Clamp in value.go.", cfg, ModelOverride{Mode: domain.ExecutionNative})
			if err != nil {
				t.Fatal(err)
			}
			task, err = e.Run(t.Context(), task.ID, Options{})
			body, readErr := os.ReadFile(outside)
			if err != nil || readErr != nil || string(body) != r13Bug || task.State != "waiting_for_user" || calls != 1 {
				t.Fatalf("unsafe patch state=%s, calls=%d, err=%v, readErr=%v", task.State, calls, err, readErr)
			}
		})
	}
}

package workflow

import (
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"kapell/internal/domain"
	"kapell/internal/workspace"
)

func TestNativeFirstLanguageIndependent(t *testing.T) {
	for _, tc := range []struct{ file, prefix, old, updated, suffix string }{
		{"value.py", "def clamp(n):\n", "    return n", "    return max(0, n)", ""},
		{"value.tsx", "function clamp(n: number) {\n", "  return n;", "  return Math.max(0, n);", "}\n"},
		{"value.rb", "def clamp(n)\n", "  n", "  [0, n].max", "end\n"},
		{"value.rs", "fn clamp(n: i32) -> i32 {\n", "    n", "    n.max(0)", "}\n"},
		{"value.kt", "fun clamp(n: Int): Int {\n", "    return n", "    return n.coerceAtLeast(0)", "}\n"},
		{"value.cpp", "int clamp(int n) {\n", "    return n;", "    return n < 0 ? 0 : n;", "}\n"},
		{"value.zig", "pub fn clamp(n: i32) i32 {\n", "    return n;", "    return @max(0, n);", "}\n"},
		{"script.sh", "clamp() {\n", "printf '%s\\n' \"$1\"", "printf '%s\\n' \"$(( $1 < 0 ? 0 : $1 ))\"", "}\n"},
	} {
		t.Run(tc.file, func(t *testing.T) {
			e, repo := setup(t)
			source := tc.prefix + tc.old + "\n" + tc.suffix
			if err := os.WriteFile(filepath.Join(repo, tc.file), []byte(source), 0600); err != nil {
				t.Fatal(err)
			}
			for _, args := range [][]string{{"add", tc.file}, {"-c", "user.name=Fixture", "-c", "user.email=fixture@example.invalid", "commit", "-qm", "language fixture"}} {
				if _, err := workspace.Git(t.Context(), repo, args...); err != nil {
					t.Fatal(err)
				}
			}
			cfg := domain.Config{ContextBytes: 8192, Routing: domain.RoutingPolicy{NativeFirst: true},
				Checks: [][]string{{"git", "grep", "-F", "-e", tc.updated, "--", tc.file}}}
			if tc.file == "script.sh" && runtime.GOOS != "windows" {
				cfg.Checks = append(cfg.Checks, []string{"/bin/sh", "-c", `. ./script.sh; test "$(clamp -7)" = 0 && test "$(clamp 9)" = 9`})
			}
			objective := "Fix the return value in " + tc.file + "."
			calls := 0
			e.registry = func(map[string]domain.ProviderConfig, string) (map[string]domain.Provider, error) {
				p := testPlanProvider{caps: domain.Capabilities{QuotaGroup: "chatgpt-plan-responses"}, models: []domain.Model{{ID: nativeModel}},
					run: func(req domain.Request) (domain.Response, error) {
						calls++
						fingerprint := fmt.Sprintf("%x", sha256.Sum256([]byte(source)))
						if !strings.Contains(req.Prompt, tc.old) || !strings.Contains(req.Prompt, fingerprint) {
							return domain.Response{}, fmt.Errorf("missing exact evidence: %s", req.Prompt)
						}
						body, err := json.Marshal(map[string]any{"version": 2, "action": "edit", "summary": "Fix return value", "edits": []map[string]string{{
							"type": "replace_exact", "path": tc.file, "old": tc.old, "text": tc.updated, "fingerprint": fingerprint,
						}}})
						return domain.Response{Text: string(body), Model: nativeModel, Effort: nativeEffort}, err
					}}
				return map[string]domain.Provider{chatGPTPlan: p}, nil
			}
			turn, err := ExplainRoute(t.Context(), repo, objective, cfg, "")
			if err != nil || turn.Mode != domain.ExecutionNative || !turn.Eligibility.ContextComplete {
				t.Fatalf("route=%+v err=%v", turn, err)
			}
			task, err := e.NewAuto(t.Context(), repo, objective, cfg, ModelOverride{})
			if err == nil {
				task, err = e.Run(t.Context(), task.ID, Options{})
			}
			if err != nil || task.State != "completed" || calls != 1 || !task.Results[1].Passed {
				t.Fatalf("state=%s calls=%d err=%v results=%+v", task.State, calls, err, task.Results)
			}
			changed, err := workspace.Changes(t.Context(), task.Worktree, task.Revision, false)
			if err != nil || len(changed.Files) != 1 || changed.Files[0] != tc.file {
				t.Fatalf("unexpected changes: %+v %v", changed, err)
			}
			updated, err := os.ReadFile(filepath.Join(task.Worktree, tc.file))
			if err != nil || string(updated) != tc.prefix+tc.updated+"\n"+tc.suffix {
				t.Fatalf("unexpected file content: %q %v", updated, err)
			}
			original, err := os.ReadFile(filepath.Join(repo, tc.file))
			if err != nil || string(original) != source {
				t.Fatalf("source checkout changed: %q %v", original, err)
			}
		})
	}
}

func TestNativeFirstPlansFromPinnedSnapshot(t *testing.T) {
	e, _ := setup(t)
	repo, err := r13Fixture(t.Context(), e.Dir)
	if err != nil {
		t.Fatal(err)
	}
	cfg := domain.Config{
		ContextBytes: 8192,
		Routing:      domain.RoutingPolicy{NativeFirst: true},
		Checks:       [][]string{{"git", "diff", "--check"}},
	}
	withoutChecks := cfg
	withoutChecks.Checks = nil
	if task, err := e.NewAuto(t.Context(), repo, "Fix Clamp in value.go.", withoutChecks, ModelOverride{}); err != nil || currentTurn(&task).Mode != domain.ExecutionDirect || !task.Config.AutoProjectChecks {
		t.Fatalf("native-first without checks: %+v %v", task.Turns, err)
	}
	dirty := filepath.Join(repo, "value.go")
	if err := os.WriteFile(dirty, []byte("user work outside task"), 0600); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name, objective string
		mode, want      domain.ExecutionMode
		max             int
		why             string
	}{
		{name: "text", objective: "Reply with exactly OK", want: domain.ExecutionFast},
		{name: "local", objective: "Fix Clamp in value.go.", want: domain.ExecutionNative},
		{name: "unknown", objective: "Fix NoSuchFunction in value.go.", want: domain.ExecutionDirect, why: "no unambiguous"},
		{name: "budget", objective: "Fix Clamp in value.go.", want: domain.ExecutionDirect, max: 1250, why: "required context"},
		{name: "dependency", objective: "Fix Clamp in value.go and update dependencies.", want: domain.ExecutionDirect, why: "dependency changes"},
		{name: "protected", objective: "Fix Clamp in value.go and change .env secrets.", want: domain.ExecutionDirect, why: "protected path"},
		{name: "deep", objective: "Implement a migration for Clamp in value.go.", want: domain.ExecutionDeep},
		{name: "explicit", objective: "Fix Clamp in value.go.", mode: domain.ExecutionDirect, want: domain.ExecutionDirect},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c := cfg
			if tc.max > 0 {
				c.Native = &domain.NativeConfig{}
				c.Native.Context.Max = tc.max
			}
			turn, err := ExplainRoute(t.Context(), repo, tc.objective, c, tc.mode)
			if err != nil || turn.Mode != tc.want {
				t.Fatalf("route=%+v err=%v", turn, err)
			}
			if tc.why != "" && (turn.Eligibility == nil || !strings.Contains(strings.Join(turn.Eligibility.Reasons, " "), tc.why)) {
				t.Fatalf("missing rejection %q: %+v", tc.why, turn.Eligibility)
			}
			task, err := e.NewAuto(t.Context(), repo, tc.objective, c, ModelOverride{Mode: tc.mode})
			if err != nil || len(task.Attempts) != 0 || task.Turns[0].Mode != tc.want {
				t.Fatalf("prepared task differs from explanation: %s (%v)", fmt.Sprint(task.Turns), err)
			}
			if tc.want == domain.ExecutionNative && (task.Native == nil || task.Turns[0].Eligibility == nil || !task.Turns[0].Eligibility.ContextComplete) {
				t.Fatalf("missing native state or eligibility: %+v", task)
			}
		})
	}
	current, err := os.ReadFile(dirty)
	if err != nil || string(current) != "user work outside task" {
		t.Fatalf("user checkout changed: %q, %v", current, err)
	}
	trees, err := workspace.Git(t.Context(), repo, "worktree", "list", "--porcelain")
	if err != nil || strings.Count(trees, "worktree ") != 1 {
		t.Fatalf("probe leaked worktrees: %q, %v", trees, err)
	}
}

func TestValidationNormalizesCodexWithoutProvider(t *testing.T) {
	e, _ := setup(t)
	repo, err := r13Fixture(t.Context(), e.Dir)
	if err != nil {
		t.Fatal(err)
	}
	cfg := domain.Config{ContextBytes: 8192, Routing: domain.RoutingPolicy{NormalizeGo: true}, Checks: [][]string{{"git", "diff", "--check"}}}
	task, err := e.NewAuto(t.Context(), repo, "Fix Clamp in value.go.", cfg, ModelOverride{Mode: domain.ExecutionDirect})
	if err != nil {
		t.Fatal(err)
	}
	if err = workspace.Prepare(t.Context(), task.Repo, task.Revision, task.Worktree); err != nil {
		t.Fatal(err)
	}
	edited := filepath.Join(task.Worktree, "value.go")
	const unformatted = "package fixture\nfunc Clamp(n int)int{return max(0,n)}\n"
	if err = os.WriteFile(edited, []byte(unformatted), 0600); err != nil {
		t.Fatal(err)
	}
	result := checks(t.Context(), &task, task.Config.Workflow[1])
	if !result.Passed || result.Normalization == nil || len(result.Normalization.FormattedFiles) != 1 ||
		!strings.Contains(result.Normalization.OriginalDiff, "int{return") ||
		!strings.Contains(result.Normalization.NormalizedDiff, "int { return") || len(task.Attempts) != 0 {
		t.Fatalf("deterministic validation: %+v", result)
	}
}

func TestNativeFirstExecutesOnlySIWC(t *testing.T) {
	e, _ := setup(t)
	repo, err := r13Fixture(t.Context(), e.Dir)
	if err != nil {
		t.Fatal(err)
	}
	cfg := domain.Config{ContextBytes: 8192, Routing: domain.RoutingPolicy{NativeFirst: true, NormalizeGo: true},
		Checks: [][]string{{"git", "diff", "--check"}}}
	calls := 0
	e.registry = func(map[string]domain.ProviderConfig, string) (map[string]domain.Provider, error) {
		p := testPlanProvider{caps: domain.Capabilities{QuotaGroup: "chatgpt-plan-responses"}, models: []domain.Model{{ID: nativeModel}},
			run: func(req domain.Request) (domain.Response, error) {
				calls++
				return domain.Response{Text: nativePatch(nativeFix), Model: nativeModel, Effort: nativeEffort}, nil
			}}
		return map[string]domain.Provider{chatGPTPlan: p}, nil
	}
	task, err := e.NewAuto(t.Context(), repo, "Fix Clamp in value.go.", cfg, ModelOverride{})
	if err != nil {
		t.Fatal(err)
	}
	task, err = e.Run(t.Context(), task.ID, Options{})
	if err != nil || task.State != "completed" || calls != 1 || len(task.Attempts) != 1 || task.Attempts[0].Provider != chatGPTPlan ||
		task.Attempts[0].PromptBudget == nil || task.Attempts[0].PromptBudget.SerializedBytes == 0 || task.Results[1].Normalization == nil {
		t.Fatalf("native-first execution: state %s, calls %d, attempts %+v, error %v", task.State, calls, task.Attempts, err)
	}
	if _, err = e.Run(t.Context(), task.ID, Options{NativeEscalate: true}); err != nil {
		t.Fatal(err)
	}
	if calls != 1 {
		t.Fatal("completed task invoked a provider")
	}
}

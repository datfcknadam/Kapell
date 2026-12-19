package native

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"kapell/internal/domain"
	"kapell/internal/workspace"
)

func TestB2StructuredRegressionOffline(t *testing.T) {
	const code = "package fixture\n\nfunc Clamp(n int) int { return max(0, n) }\n"
	const originalTest = "package fixture\nimport \"testing\"\nfunc TestClampPositive(t *testing.T) { if Clamp(7) != 7 { t.Fail() } }\n"
	const newTest = "package fixture\nimport \"testing\"\nfunc TestClampNegativeAndZero(t *testing.T){ for _,n:=range []int{-7,0}{ if Clamp(n)!=0 { t.Errorf(\"Clamp(%d) != 0\",n) } } }\n"
	dir, rev, _ := editRepo(t, map[string]string{
		"go.mod": "module example.invalid/fixture\n\ngo 1.22\n", "value.go": code, "value_test.go": originalTest,
	})
	cfg := domain.NativeConfig{}.Defaults()
	task := &domain.Task{Worktree: dir, Revision: rev, Native: &domain.NativeState{}, Results: map[int]domain.Result{},
		Config:  domain.Config{Native: &cfg, Resources: domain.ResourceBudget{MaxTurns: 1}},
		Handoff: domain.Handoff{Objective: "Add a regression test for Clamp in value_negative_test.go covering negative and zero input."}}
	check := func(ctx context.Context, tree string) (string, error) {
		return workspace.Check(ctx, tree, []string{filepath.Join(runtime.GOROOT(), "bin", "go"), "test", "-count=1", "./..."})
	}
	calls := 0
	state, _, err := Run(t.Context(), task, Loop{
		Infer: func(_ context.Context, prompt string, _ int, _ string) (domain.Response, error) {
			calls++
			if !strings.Contains(prompt, "func TestClampPositive") {
				t.Error("existing test missing from B2 context")
			}
			return domain.Response{
				ID:   "resp_mockB2",
				Text: fmt.Sprintf(`{"version":2,"action":"edit","edits":[{"type":"create_file","path":"value_negative_test.go","text":%q}],"summary":"Cover negative and zero"}`, newTest),
			}, nil
		},
		Save: func() error { return nil },
		Validate: func(ctx context.Context) domain.Result {
			report, err := check(ctx, dir)
			return domain.Result{Fingerprint: task.Native.Fingerprint, Text: report, Passed: err == nil}
		},
	})
	if err != nil || state != "completed" || calls != 1 || task.Native.Repairs != 0 {
		t.Fatalf("B2 = %s, calls=%d, err=%v, results=%+v", state, calls, err, task.Results)
	}
	snap, err := workspace.Changes(t.Context(), dir, rev, false)
	if err != nil || len(snap.Files) != 1 || snap.Files[0] != "value_negative_test.go" {
		t.Fatalf("unexpected B2 scope: %v, %v", snap.Files, err)
	}
	if len(task.Native.Diagnostics) != 1 || task.Native.Diagnostics[0].Outcome != "validated" {
		t.Fatalf("B2 diagnostics=%+v", task.Native.Diagnostics)
	}
	for name, mutant := range map[string]string{
		"negative": "package fixture\nfunc Clamp(n int) int { return n }\n",
		"zero":     "package fixture\nfunc Clamp(n int) int { if n == 0 { return 1 }; return max(0,n) }\n",
	} {
		t.Run(name, func(t *testing.T) {
			scratch := t.TempDir()
			for _, name := range []string{"go.mod", "value_test.go", "value_negative_test.go"} {
				content, err := os.ReadFile(filepath.Join(dir, name))
				if err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(filepath.Join(scratch, name), content, 0600); err != nil {
					t.Fatal(err)
				}
			}
			if err := os.WriteFile(filepath.Join(scratch, "value.go"), []byte(mutant), 0600); err != nil {
				t.Fatal(err)
			}
			report, err := check(t.Context(), scratch)
			if err == nil || !strings.Contains(report, "--- FAIL: TestClampNegativeAndZero") {
				t.Fatalf("new test did not catch the mutation: %v\n%s", err, report)
			}
		})
	}
}

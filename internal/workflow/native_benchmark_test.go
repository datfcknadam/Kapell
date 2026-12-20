//go:build livebench

package workflow

import (
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"testing"
	"time"

	"kapell/internal/domain"
	"kapell/internal/storage"
	"kapell/internal/workspace"
)

func TestR16OneComparison(t *testing.T) {
	scenario := os.Getenv("KAPELL_R16_SCENARIO")
	if scenario == "" {
		t.Skip("select an explicitly authorized R16 scenario")
	}
	if os.Getenv("KAPELL_R16_CONFIRM") != "yes" {
		t.Fatal("explicit approval is required")
	}
	dir, state := os.Getenv("KAPELL_R16_REPORT"), os.Getenv("KAPELL_R16_STATE")
	if !filepath.IsAbs(dir) || !filepath.IsAbs(state) {
		t.Fatal("set absolute report and authorized SIWC state paths")
	}
	if os.Getenv("CODEX_SANDBOX") != "" || os.Getenv("CODEX_SANDBOX_NETWORK_DISABLED") == "1" {
		t.Fatal("run the comparison from a normal terminal")
	}
	turns := 1
	if value := os.Getenv("KAPELL_R16_NATIVE_TURNS"); value != "" {
		n, err := strconv.Atoi(value)
		if err != nil || n < 1 || n > 3 {
			t.Fatal("native comparison budget must be 1–3 turns")
		}
		turns = n
	}
	handoff := os.Getenv("KAPELL_R16_HANDOFF") == "yes"
	if handoff && turns < 2 {
		t.Fatal("handoff requires an explicitly authorized shared budget of at least two turns")
	}
	objective, expected := "", ""
	overrides := map[string]string{}
	switch scenario {
	case "B1":
		objective, expected = r13Objective, "value.go"
	case "B2":
		objective, expected = "Add a regression test for Clamp in value_negative_test.go. Cover a negative input and zero. Only add the test file. Leave the existing implementation and other tests intact.", "value_negative_test.go"
		overrides["value.go"] = clampFix
		overrides["value_test.go"] = "package fixture\n\nimport \"testing\"\n\nfunc TestClampPositive(t *testing.T) {\n\tif Clamp(7) != 7 {\n\t\tt.Fatal(\"positive value changed\")\n\t}\n}\n"
	case "B3":
		objective, expected = "Fix the lower boundary in ClampRange in value.go. Reuse Bounds, lowerBound and upperBound. Change only ClampRange. Preserve the existing tests.", "value.go"
		overrides["value.go"] = "package fixture\n\ntype Bounds struct{ Min, Max int }\n\nfunc lowerBound(b Bounds) int { return b.Min }\nfunc upperBound(b Bounds) int { return b.Max }\n\nfunc ClampRange(n int, b Bounds) int {\n\treturn min(n, upperBound(b))\n}\n"
		overrides["value_test.go"] = "package fixture\n\nimport \"testing\"\n\nfunc TestClampRange(t *testing.T) {\n\tfor n,want := range map[int]int{-2:2,2:2,4:4,9:7} {\n\t\tif got:=ClampRange(n,Bounds{2,7});got!=want {t.Errorf(\"ClampRange(%d) = %d, want %d\",n,got,want)}\n\t}\n}\n"
	default:
		t.Fatal("select B1, B2 or B3")
	}
	if err := os.Mkdir(dir, 0700); err != nil {
		t.Fatal(err)
	}
	repo, err := r13Fixture(t.Context(), dir)
	if err != nil {
		t.Fatal(err)
	}
	for name, content := range overrides {
		if err := os.WriteFile(filepath.Join(repo, name), []byte(content), 0600); err != nil {
			t.Fatal(err)
		}
	}
	if len(overrides) > 0 {
		for _, args := range [][]string{{"add", "--", "value.go", "value_test.go"}, {"-c", "user.name=Kapell Fixture", "-c", "user.email=fixture@example.invalid", "commit", "-qm", scenario}} {
			if _, err := workspace.Git(t.Context(), repo, args...); err != nil {
				t.Fatal(err)
			}
		}
	}
	store, err := storage.Open(state)
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	e := Engine{Store: store, Dir: state}
	zero := 0
	var failures []string
	observed := map[domain.ExecutionMode]int64{}
	for _, mode := range []domain.ExecutionMode{domain.ExecutionNative, domain.ExecutionDirect} {
		started := time.Now()
		maxTurns := 1
		if mode == domain.ExecutionNative {
			maxTurns = turns
		}
		cfg := domain.Config{ContextBytes: 16000,
			Resources: domain.ResourceBudget{MaxTurns: maxTurns, MaxRepairs: &zero, MaxEffort: "low", AllowedModels: []string{nativeModel}, AllowedTransports: []string{"responses", "app-server"}},
			Providers: map[string]domain.ProviderConfig{"codex": {Kind: "codex", Transport: "app-server"}},
			Checks:    [][]string{{filepath.Join(runtime.GOROOT(), "bin", "go"), "test", "-count=1", "./..."}},
		}
		cfg.Native = &domain.NativeConfig{}
		if turns == 1 {
			cfg.Native.Execution.Repairs = &zero
		}
		task, err := e.NewAuto(t.Context(), repo, objective, cfg, ModelOverride{Mode: mode, Codex: nativeModel, SinglePass: mode == domain.ExecutionNative && turns == 1})
		if err == nil {
			task, err = e.Run(t.Context(), task.ID, Options{})
			if err == nil && handoff && mode == domain.ExecutionNative && task.Native != nil && task.State == "waiting_for_user" &&
				task.Native.Escalation != "" && len(task.Attempts) < turns {
				task, err = e.Run(t.Context(), task.ID, Options{NativeEscalate: true})
			}
		}
		providerTurns := 0
		for _, a := range task.Attempts {
			if a.Status != "not_started" {
				providerTurns++
			}
		}
		report := map[string]any{"scenario": scenario, "mode": mode, "task": task, "wall_ms": time.Since(started).Milliseconds(),
			"provider_turns": providerTurns, "expected_path": expected}
		// Record only fully measured totals. A missing provider field is
		// unknown, and thread-total usage cannot be summed across turns.
		usage := map[string]*int64{}
		for name, value := range map[string]func(domain.Usage) *int64{
			"input":           func(u domain.Usage) *int64 { return u.Input },
			"cached":          func(u domain.Usage) *int64 { return u.Cached },
			"uncached":        func(u domain.Usage) *int64 { return u.Uncached },
			"output":          func(u domain.Usage) *int64 { return u.Output },
			"reasoning":       func(u domain.Usage) *int64 { return u.Reasoning },
			"model_responses": func(u domain.Usage) *int64 { return u.ModelResponses },
		} {
			var total int64
			known := providerTurns > 0
			for _, a := range task.Attempts {
				if a.Status == "not_started" {
					continue
				}
				n := value(a.Usage)
				if n == nil || a.Usage.Scope == "thread_total" {
					known = false
					break
				}
				total += *n
			}
			if known {
				usage[name] = &total
			} else {
				usage[name] = nil
			}
		}
		report["observed_usage"] = usage
		var input int64
		completeInput := usage["input"] != nil
		if completeInput {
			input = *usage["input"]
		}
		if completeInput {
			observed[mode] = input
			report["observed_total_input"] = input
		}
		if mode == domain.ExecutionDirect {
			if nativeInput, ok := observed[domain.ExecutionNative]; ok && completeInput {
				report["native_minus_direct_input"] = nativeInput - input
			}
		}
		if err != nil {
			report["error"] = err.Error()
		}
		good := false
		if task.Worktree != "" {
			snap, snapshotErr := workspace.Changes(t.Context(), task.Worktree, task.Revision, true)
			if snapshotErr == nil {
				report["diff"] = snap.Diff
				report["changed_paths"] = snap.Files
				good = task.State == "completed" && snap.FileCount == 1 && len(snap.Files) == 1 && snap.Files[0] == expected
			} else {
				report["snapshot_error"] = snapshotErr.Error()
			}
		}
		if good && scenario == "B2" {
			scratch := t.TempDir()
			for name, content := range map[string]string{"go.mod": r13Module, "value.go": r13Bug, "value_test.go": overrides["value_test.go"]} {
				if err := os.WriteFile(filepath.Join(scratch, name), []byte(content), 0600); err != nil {
					t.Fatal(err)
				}
			}
			code, err := os.ReadFile(filepath.Join(task.Worktree, expected))
			if err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(filepath.Join(scratch, expected), code, 0600); err != nil {
				t.Fatal(err)
			}
			output, mutationErr := workspace.Check(t.Context(), scratch, []string{filepath.Join(runtime.GOROOT(), "bin", "go"), "test", "-count=1", "./..."})
			report["mutant_check"] = output
			good = mutationErr != nil && !strings.Contains(output, "build failed") && strings.Contains(output, "--- FAIL:")
		}
		report["quality_gate"] = good
		data, marshalErr := json.MarshalIndent(report, "", "  ")
		if marshalErr != nil {
			t.Fatal(marshalErr)
		}
		if writeErr := os.WriteFile(filepath.Join(dir, string(mode)+".json"), data, 0600); writeErr != nil {
			t.Fatal(writeErr)
		}
		if !good || err != nil {
			failures = append(failures, string(mode))
		}
		var limit domain.LimitError
		q, quotaErr := e.quota(domain.SubscriptionQuota)
		if task.State == "waiting_for_quota" || errors.As(err, &limit) || quotaErr != nil || q.State == "exhausted" {
			break
		}
	}
	if len(failures) > 0 {
		t.Fatalf("comparison retained unsuccessful arms %v in %s", failures, dir)
	}
}

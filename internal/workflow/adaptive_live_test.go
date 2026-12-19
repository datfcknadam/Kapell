//go:build livebench

package workflow

import (
	"context"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"kapell/internal/domain"
	"kapell/internal/providers"
	"kapell/internal/router"
	"kapell/internal/storage"
	"kapell/internal/workspace"
)

// TestR22LiveComparison reserves each real turn before dispatch, alternates
// model order, and starts every edit at the same committed fixture revision.
func TestR22LiveComparison(t *testing.T) {
	report := os.Getenv("KAPELL_R22_REPORT")
	if os.Getenv("KAPELL_R22_CONFIRM") != "yes" || report == "" {
		t.Skip("explicitly authorize and configure the R22 live benchmark")
	}
	maxTurns, err := strconv.Atoi(os.Getenv("KAPELL_R22_MAX_TURNS"))
	if err != nil || maxTurns < 1 || maxTurns > 12 || !filepath.IsAbs(report) {
		t.Fatal("invalid R22 turn limit or report path")
	}
	if err := os.Mkdir(report, 0700); err != nil {
		t.Fatal(err)
	}
	out, err := os.OpenFile(filepath.Join(report, "observations.jsonl"), os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0600)
	if err != nil {
		t.Fatal(err)
	}
	defer out.Close()
	models := []string{domain.GPT6Sol, domain.GPT62Sol}
	ledger := &convergenceLedger{file: out, max: maxTurns, models: models}
	state := filepath.Join(report, "state")
	store, err := storage.Open(state)
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	config := map[string]domain.ProviderConfig{"codex": {Kind: "codex", Transport: "app-server"}}
	registry, err := providers.RegistryWithState(config, state)
	if err != nil {
		t.Fatal(err)
	}
	probe, cancel := context.WithTimeout(t.Context(), 15*time.Second)
	catalog, err := providers.ConfirmedModels(probe, registry["codex"])
	cancel()
	if err != nil {
		t.Fatal(err)
	}
	for _, model := range models {
		if !slices.ContainsFunc(catalog, func(m domain.Model) bool { return m.ID == model && slices.Contains(m.Efforts, "low") }) {
			t.Fatalf("model %s/low is unavailable; no inference dispatched", model)
		}
	}
	e := Engine{Store: store, Dir: state, registry: func(cfg map[string]domain.ProviderConfig, _ string) (map[string]domain.Provider, error) {
		registry, err := providers.RegistryWithState(cfg, state)
		if err != nil {
			return nil, err
		}
		for name, adapter := range registry {
			registry[name] = convergenceProvider{Provider: adapter, name: name, ledger: ledger}
		}
		return registry, nil
	}}
	repo := filepath.Join(report, "fixture")
	if err := os.Mkdir(repo, 0700); err != nil {
		t.Fatal(err)
	}
	const source = `clamp() { printf '%s\n' "$1"; }
absolute() { printf '%s\n' "$1"; }
double() { printf '%s\n' "$1"; }
increment() { printf '%s\n' "$1"; }
negate() { printf '%s\n' "$1"; }
fallback() { printf '%s\n' "$1"; }
`
	const checks = `#!/bin/sh
set -eu
. ./script.sh
case "$1" in
  clamp) test "$(clamp -5)" = 0; test "$(clamp 9)" = 9 ;;
  absolute) test "$(absolute -5)" = 5; test "$(absolute 9)" = 9 ;;
  double) test "$(double -5)" = -10; test "$(double 9)" = 18 ;;
  increment) test "$(increment -5)" = -4; test "$(increment 9)" = 10 ;;
  negate) test "$(negate -5)" = 5; test "$(negate 9)" = -9 ;;
  fallback) test "$(fallback '')" = unknown; test "$(fallback hi)" = hi ;;
  *) exit 2 ;;
esac
`
	for path, content := range map[string]string{"script.sh": source, "check.sh": checks} {
		if err := os.WriteFile(filepath.Join(repo, path), []byte(content), 0600); err != nil {
			t.Fatal(err)
		}
	}
	for _, args := range [][]string{{"init", "-q"}, {"add", "."}, {"-c", "user.name=Fixture", "-c", "user.email=fixture@example.invalid", "commit", "-qm", "R22 paired fixture"}} {
		if _, err := workspace.Git(t.Context(), repo, args...); err != nil {
			t.Fatal(err)
		}
	}
	var samples = []struct{ name, objective string }{
		{"clamp", "Fix clamp in script.sh: return zero for negative integers and preserve nonnegative integers."},
		{"absolute", "Fix absolute in script.sh: return the absolute value of a signed integer."},
		{"double", "Fix double in script.sh: return twice the signed integer argument."},
		{"increment", "Fix increment in script.sh: return the integer argument plus one."},
		{"negate", "Fix negate in script.sh: return the additive inverse of the signed integer argument."},
		{"fallback", "Fix fallback in script.sh: return unknown when the argument is empty, otherwise return the original argument."},
	}
	zero := 0
	for _, sample := range samples {
		check := exec.CommandContext(t.Context(), "/bin/sh", "check.sh", sample.name)
		check.Dir = repo
		if err := check.Run(); err == nil {
			t.Fatalf("fixture %s already passes before edit", sample.name)
		}
	}
	for index, sample := range samples {
		for arm := range models {
			if ledger.used >= ledger.max || ledger.stopped != "" {
				if err := ledger.write(map[string]any{"event": "stopped", "turns": ledger.used, "reason": ledger.stopped}); err != nil {
					t.Fatal(err)
				}
				return
			}
			model := models[(index+arm)%len(models)]
			cfg := domain.Config{ContextBytes: 16000, ApprovalPolicy: "never", Providers: config,
				Checks:  [][]string{{"/bin/sh", "check.sh", sample.name}},
				Routing: domain.RoutingPolicy{PreferredModels: models, Classifier: domain.ClassifierConfig{Mode: "off"}},
				Resources: domain.ResourceBudget{MaxTurns: 1, MaxRepairs: &zero, MaxSeconds: 180, MaxEffort: "low",
					AllowedModels: models, AllowedTransports: []string{"app-server"}}}
			start := time.Now()
			task, err := e.NewAuto(t.Context(), repo, sample.objective+" Change only this function; preserve all other functions and check.sh.", cfg,
				ModelOverride{Mode: domain.ExecutionDirect, Codex: model})
			if err == nil {
				task, err = e.Run(t.Context(), task.ID, Options{})
			}
			row := map[string]any{"event": "task", "scenario": sample.name, "model": model, "task": task.ID, "state": task.State,
				"elapsed_ms": time.Since(start).Milliseconds(), "attempts": task.Attempts, "success": false, "message": task.Message}
			if err != nil {
				row["error"] = workspace.Limit(workspace.Clean(err.Error()), 300)
			}
			if task.State == "completed" {
				snapshot, snapErr := workspace.Changes(t.Context(), task.Worktree, task.Revision, false)
				content, readErr := os.ReadFile(filepath.Join(task.Worktree, "script.sh"))
				unchanged := readErr == nil
				for _, line := range strings.Split(strings.TrimSpace(source), "\n") {
					if !strings.HasPrefix(line, sample.name+"()") {
						unchanged = unchanged && strings.Contains(string(content), line)
					}
				}
				row["changed_files"] = snapshot.Files
				row["success"] = snapErr == nil && unchanged && slices.Equal(snapshot.Files, []string{"script.sh"}) &&
					len(task.Attempts) == 1 && task.Attempts[0].Validation != nil && *task.Attempts[0].Validation
				if row["success"] == false {
					if err := e.Review(t.Context(), task.ID, "rejected", ""); err != nil {
						t.Fatal(err)
					}
				}
			}
			if err := ledger.write(row); err != nil {
				t.Fatal(err)
			}
			t.Logf("%s %s state=%s verified=%v turns=%d", sample.name, model, task.State, row["success"], ledger.used)
		}
	}
	if err := ledger.write(map[string]any{"event": "complete", "turns": ledger.used}); err != nil {
		t.Fatal(err)
	}
}

// TestR22ReplayDecision is entirely local. It replays the model decision using
// the saved paired experiment and does not instantiate any provider.
func TestR22ReplayDecision(t *testing.T) {
	report := os.Getenv("KAPELL_R22_REPORT")
	if report == "" {
		t.Skip("provide the completed R22 report directory")
	}
	store, err := storage.Open(filepath.Join(report, "state"))
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	tasks, err := store.List()
	if err != nil || len(tasks) == 0 {
		t.Fatalf("no saved comparison tasks: %v", err)
	}
	cohort, ok := domain.SavedFirstPassCohort(&tasks[0])
	if !ok {
		t.Fatal("comparison cohort is not attributable")
	}
	history, err := store.AdaptiveHistory("", cohort)
	if err != nil || len(history) != 2 {
		t.Fatalf("expected two comparable model observations: %+v %v", history, err)
	}
	var candidates []router.Candidate
	for _, h := range history {
		if h.Samples != 6 || !slices.Contains([]string{domain.GPT6Sol, domain.GPT62Sol}, h.Model) || h.Effort != "low" {
			t.Fatalf("incomplete or unexpected paired comparison: %+v", h)
		}
		candidates = append(candidates, router.Candidate{Name: h.Provider, Transport: h.Transport,
			Model: domain.Model{ID: h.Model, Efforts: []string{h.Effort}}, Caps: domain.Capabilities{Write: true, Filesystem: true, Commands: true}})
	}
	first := tasks[0].Attempts[0]
	policy := tasks[0].Config.Routing
	policy.MaxAutomaticReasoningEffort = "low"
	ranked := router.Select(candidates, policy, "", first.Kind, true, false, first.ContextBytes, cohort.Complexity, 0)
	if len(ranked) != 2 {
		t.Fatalf("unexpected replay candidates: %+v", ranked)
	}
	chosen, reason := router.Adapt(ranked, policy, history)
	result := map[string]any{"cohort": cohort, "observations": history, "static_model": ranked[0].Model.ID,
		"selected_model": chosen.Model.ID, "effort": chosen.Effort, "reason": reason, "provider_turns": 0}
	payload, err := json.MarshalIndent(result, "", "  ")
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(report, "decision-replay.json"), payload, 0600); err != nil {
		t.Fatal(err)
	}
	t.Log(reason)
}

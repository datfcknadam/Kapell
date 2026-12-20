//go:build livebench

package workflow

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"kapell/internal/domain"
	"kapell/internal/providers"
	"kapell/internal/storage"
	"kapell/internal/workspace"
)

type convergenceLedger struct {
	mu        sync.Mutex
	file      *os.File
	max, used int
	stopped   string
	models    []string
}

func (l *convergenceLedger) write(row any) error {
	if err := json.NewEncoder(l.file).Encode(row); err != nil {
		return err
	}
	return l.file.Sync()
}

type convergenceProvider struct {
	domain.Provider
	name   string
	ledger *convergenceLedger
}

func (p convergenceProvider) Run(ctx context.Context, req domain.Request, emit func(domain.ProviderEvent)) (domain.Response, error) {
	l := p.ledger
	if err := ctx.Err(); err != nil {
		return domain.Response{}, err
	}
	probe, stop := context.WithTimeout(ctx, 5*time.Second)
	quota := p.Provider.Quota(probe)
	stop()
	l.mu.Lock()
	if quota.State == "exhausted" {
		l.stopped = "provider quota exhausted"
	}
	for _, w := range quota.Windows {
		if w.UsedPercent != nil && *w.UsedPercent >= 90 {
			l.stopped = "observed quota reserve reached"
		}
	}
	if err := ctx.Err(); err != nil {
		l.mu.Unlock()
		return domain.Response{}, err
	}
	if l.used >= l.max || l.stopped != "" {
		l.mu.Unlock()
		return domain.Response{}, domain.UnavailableError{Reason: "authorized benchmark budget stopped"}
	}
	permitted := l.models
	if len(permitted) == 0 {
		permitted = []string{nativeModel}
	}
	if !domain.NamedModel(req.Model) || domain.IsAstra(req.Model) || !slices.Contains(permitted, req.Model) {
		l.mu.Unlock()
		return domain.Response{}, domain.UnavailableError{Reason: "benchmark model excluded"}
	}
	l.used++
	index := l.used
	if err := l.write(map[string]any{"event": "call_started", "call": index, "task": req.TaskID,
		"role": req.Role, "provider": p.name, "model": req.Model, "effort": req.Effort, "quota": quota}); err != nil {
		l.stopped = "could not persist call reservation"
		l.mu.Unlock()
		return domain.Response{}, err
	}
	l.mu.Unlock()
	start := time.Now()
	result, err := p.Provider.Run(ctx, req, emit)
	row := map[string]any{"event": "call_finished", "call": index, "elapsed_ms": time.Since(start).Milliseconds(),
		"usage": result.Usage, "reported_model": result.Model, "reported_effort": result.Effort, "terminal": result.TerminalEvent}
	if err != nil {
		row["failure"] = workspace.Limit(workspace.Clean(err.Error()), 300)
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	var limit domain.LimitError
	if errors.As(err, &limit) {
		l.stopped = "provider quota exhausted"
	} else if err != nil {
		switch failureKind(err) {
		case "network", "permission", "provider_unavailable", "protocol", "runtime_process", "cancelled":
			l.stopped = failureKind(err) + ": " + workspace.Limit(workspace.Clean(err.Error()), 200)
		}
	}
	if saveErr := l.write(row); saveErr != nil {
		l.stopped = "could not record provider result"
		err = errors.Join(err, saveErr)
	}
	return result, err
}

func TestR201LiveComparison(t *testing.T) {
	state, report := os.Getenv("KAPELL_R201_AUTH_STATE"), os.Getenv("KAPELL_R201_REPORT")
	if os.Getenv("KAPELL_R201_CONFIRM") != "yes" || state == "" || report == "" {
		t.Skip("explicitly authorize and configure the R20.1 live benchmark")
	}
	maxTurns, err := strconv.Atoi(os.Getenv("KAPELL_R201_MAX_TURNS"))
	if err != nil || maxTurns < 1 || maxTurns > 24 || !filepath.IsAbs(state) || !filepath.IsAbs(report) {
		t.Fatal("invalid provider-turn limit or report path")
	}
	// A supplemental read-only run may follow a completed comparison whose
	// Fast stages were rejected before inference. Carry every reserved turn forward.
	prior := os.Getenv("KAPELL_R201_PRIOR_REPORT")
	priorTurns := 0
	if prior != "" {
		previous, err := os.Open(filepath.Join(prior, "observations.jsonl"))
		if err != nil {
			t.Fatal(err)
		}
		scanner := bufio.NewScanner(previous)
		complete := false
		for scanner.Scan() {
			var row struct {
				Event      string `json:"event"`
				Turns      int    `json:"turns"`
				PriorTurns int    `json:"prior_turns"`
				Call       int    `json:"call"`
			}
			if err := json.Unmarshal(scanner.Bytes(), &row); err != nil {
				previous.Close()
				t.Fatal(err)
			}
			if row.Event == "continuation" && priorTurns == 0 {
				priorTurns = row.PriorTurns
			}
			if row.Event == "call_started" {
				priorTurns++
				if row.Call != priorTurns {
					previous.Close()
					t.Fatal("invalid prior call sequence")
				}
			}
			complete = row.Event == "complete" && row.Turns == priorTurns
		}
		scanErr := scanner.Err()
		previous.Close()
		if scanErr != nil || !complete || priorTurns >= maxTurns {
			t.Fatal("prior benchmark is incomplete or has no remaining authorized turns")
		}
	}
	if err := os.Mkdir(report, 0700); err != nil {
		t.Fatal(err)
	}
	out, err := os.OpenFile(filepath.Join(report, "observations.jsonl"), os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0600)
	if err != nil {
		t.Fatal(err)
	}
	defer out.Close()
	ledger := &convergenceLedger{file: out, max: maxTurns, used: priorTurns}
	if prior != "" {
		if err := ledger.write(map[string]any{"event": "continuation", "prior_report": prior, "prior_turns": priorTurns}); err != nil {
			t.Fatal(err)
		}
	}
	benchState := filepath.Join(report, "state")
	store, err := storage.Open(benchState)
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	e := Engine{Store: store, Dir: benchState, registry: func(cfg map[string]domain.ProviderConfig, _ string) (map[string]domain.Provider, error) {
		registry, err := providers.RegistryWithState(cfg, state)
		if err != nil {
			return nil, err
		}
		for name, adapter := range registry {
			registry[name] = convergenceProvider{Provider: adapter, name: name, ledger: ledger}
		}
		return registry, nil
	}}
	goDir, err := r13Fixture(t.Context(), report)
	if err != nil {
		t.Fatal(err)
	}
	shellDir := filepath.Join(report, "shell-fixture")
	if err := os.Mkdir(shellDir, 0700); err != nil {
		t.Fatal(err)
	}
	for path, content := range map[string]string{
		"script.sh": "clamp() { printf '%s\\n' \"$1\"; }\n",
		"check.sh":  "#!/bin/sh\nset -eu\n. ./script.sh\ntest \"$(clamp -7)\" = 0\ntest \"$(clamp 0)\" = 0\ntest \"$(clamp 9)\" = 9\n",
	} {
		if err := os.WriteFile(filepath.Join(shellDir, path), []byte(content), 0600); err != nil {
			t.Fatal(err)
		}
	}
	for _, args := range [][]string{{"init", "-q"}, {"add", "."}, {"-c", "user.name=Fixture", "-c", "user.email=fixture@example.invalid", "commit", "-qm", "shell fixture"}} {
		if _, err := workspace.Git(t.Context(), shellDir, args...); err != nil {
			t.Fatal(err)
		}
	}
	type scenario struct {
		id, repo, objective, answer, changedFile string
		route                                    domain.ExecutionMode
		checks                                   [][]string
	}
	samples := []scenario{
		{"literal", goDir, "Reply with exactly PONG", "PONG", "", domain.ExecutionFast, nil},
		{"repository", goDir, "Где объявлен Clamp? Назови файл и функцию.", "value.go", "", domain.ExecutionFast, nil},
		{"go-edit", goDir, r13Objective, "", "value.go", domain.ExecutionNative,
			[][]string{{filepath.Join(runtime.GOROOT(), "bin", "go"), "test", "-count=1", "./..."}}},
		{"shell-edit", shellDir, "Fix the clamp function in script.sh so negative integers return zero and others stay unchanged. Change only script.sh; preserve check.sh.", "", "script.sh", domain.ExecutionNative,
			[][]string{{"/bin/sh", "check.sh"}}},
	}
	zero := 0
	only := os.Getenv("KAPELL_R201_ONLY")
	if only != "" {
		valid := false
		for _, mode := range convergenceModes {
			for _, sample := range samples {
				if only == mode.name+"/"+sample.id && (prior == "" || sample.changedFile == "") {
					valid = true
				}
			}
		}
		if !valid {
			t.Fatal("unknown benchmark scenario selection")
		}
	}
	for _, mode := range convergenceModes {
		for _, sample := range samples {
			if (only != "" && only != mode.name+"/"+sample.id) || (prior != "" && sample.changedFile != "") {
				continue
			}
			if ledger.used >= ledger.max || ledger.stopped != "" {
				t.Logf("benchmark stopped after %d calls: %s", ledger.used, ledger.stopped)
				if err := ledger.write(map[string]any{"event": "stopped", "turns": ledger.used, "reason": ledger.stopped}); err != nil {
					t.Fatal(err)
				}
				return
			}
			contextEnabled := mode.context
			limit := 2
			if mode.classifier == "heuristic" {
				limit = 1
			}
			nativeConfig := (domain.NativeConfig{}).Defaults()
			nativeConfig.Execution.Turns, nativeConfig.Execution.Repairs = 1, &zero
			cfg := domain.Config{
				ContextBytes: 16000, ApprovalPolicy: "never", Native: &nativeConfig, Checks: sample.checks,
				Providers: map[string]domain.ProviderConfig{"codex": {Kind: "codex", Transport: "app-server"}},
				Resources: domain.ResourceBudget{MaxTurns: min(limit, ledger.max-ledger.used), MaxRepairs: &zero,
					MaxSeconds: 180, MaxEffort: "low", AllowedModels: []string{nativeModel}, AllowedTransports: []string{"responses", "app-server"}},
				Routing: domain.RoutingPolicy{NativeFirst: true, Classifier: domain.ClassifierConfig{
					Mode: mode.classifier, WithContext: &contextEnabled, Model: nativeModel, Timeout: 15 * time.Second}},
			}
			start, before := time.Now(), ledger.used
			task, err := e.NewAuto(t.Context(), sample.repo, sample.objective, cfg, ModelOverride{ChatGPT: nativeModel, Codex: nativeModel})
			if err == nil {
				task, err = e.Run(t.Context(), task.ID, Options{})
			}
			row := map[string]any{"event": "task", "mode": mode.name, "scenario": sample.id, "task": task.ID,
				"state": task.State, "expected_route": sample.route, "route_match": false, "success": false,
				"provider_turns": ledger.used - before, "elapsed_ms": time.Since(start).Milliseconds(),
				"attempts": task.Attempts, "escalations": task.Escalations, "message": task.Message}
			if err != nil {
				row["error"] = workspace.Limit(workspace.Clean(err.Error()), 300)
			}
			if turn := currentTurn(&task); turn != nil {
				row["route"] = turn.Mode
				row["route_match"] = turn.Mode == sample.route
				row["classification"] = turn.Classification
				if sample.changedFile != "" && task.State == "completed" {
					snapshot, snapErr := workspace.Changes(t.Context(), task.Worktree, task.Revision, false)
					row["changed_files"] = snapshot.Files
					lastCheck, checked := task.Results[len(task.Config.Workflow)-1]
					row["success"] = snapErr == nil && checked && lastCheck.Passed && slices.Equal(snapshot.Files, []string{sample.changedFile})
				} else if sample.answer != "" && task.State == "completed" {
					answer := strings.TrimSpace(task.Results[turn.Start].Text)
					row["success"] = sample.id == "literal" && answer == sample.answer ||
						sample.id == "repository" && strings.Contains(answer, sample.answer) && strings.Contains(answer, "Clamp")
				}
			}
			if err := ledger.write(row); err != nil {
				t.Fatal(err)
			}
			t.Logf("%s/%s state=%s success=%v calls=%d total=%d", mode.name, sample.id, task.State, row["success"], ledger.used-before, ledger.used)
		}
	}
	if err := ledger.write(map[string]any{"event": "complete", "turns": ledger.used}); err != nil {
		t.Fatal(fmt.Errorf("persist the completed benchmark: %w", err))
	}
}

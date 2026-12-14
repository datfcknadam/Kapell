//go:build livebench

package workflow

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"kapell/internal/domain"
	"kapell/internal/storage"
	"kapell/internal/workspace"
)

func TestTaskIntelligenceLive(t *testing.T) {
	state, output := os.Getenv("KAPELL_CLASSIFIER_STATE"), os.Getenv("KAPELL_CLASSIFIER_OUTPUT")
	if state == "" || output == "" {
		t.Skip("set KAPELL_CLASSIFIER_STATE and KAPELL_CLASSIFIER_OUTPUT for up to 14 SIWC inference requests")
	}
	f, err := os.OpenFile(output, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0600)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	log := json.NewEncoder(f)
	fixture, repo := setup(t)
	content := "package fixture\n\nfunc Clamp(n int) int { return max(71, n) }\n\nfunc Ceiling(n int) int { return min(317, n) }\n"
	if err := os.WriteFile(filepath.Join(repo, "bounds.go"), []byte(content), 0600); err != nil {
		t.Fatal(err)
	}
	for _, args := range [][]string{{"add", "bounds.go"}, {"-c", "user.name=Fixture", "-c", "user.email=fixture@example.invalid", "commit", "-qm", "bounds"}} {
		if _, err := workspace.Git(t.Context(), repo, args...); err != nil {
			t.Fatal(err)
		}
	}
	store, err := storage.Open(state)
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	// Share the real quota state and auth, with worktrees limited to the fixture.
	e := Engine{Dir: fixture.Dir, Store: store, registry: func(config map[string]domain.ProviderConfig, _ string) (map[string]domain.Provider, error) {
		return (Engine{Dir: state}).providerRegistry(config)
	}}
	quota, err := e.quota("chatgpt-plan-responses")
	if err != nil || quota.State == "exhausted" {
		t.Fatalf("SIWC quota unavailable: %s (%v)", quota.State, err)
	}

	type sample struct {
		id, prompt, answer string
		intent             domain.Intent
		follow             bool
	}
	samples := []sample{
		{"literal-en", "Reply with exactly Clamp", "Clamp", domain.IntentConversation, false},
		{"follow-ru", "А где он объявлен и какую нижнюю границу задаёт?", "71", domain.IntentRepositorySearch, true},
		{"search-en", "Where is Ceiling declared and what upper bound does it set?", "317", domain.IntentRepositorySearch, false},
	}
	timeout := 5 * time.Second
	if value := os.Getenv("KAPELL_CLASSIFIER_TIMEOUT"); value != "" {
		timeout, err = time.ParseDuration(value)
		if err != nil {
			t.Fatal(err)
		}
	}
	for _, mode := range []string{"heuristic", "llm", "hybrid"} {
		var task domain.Task
		for _, s := range samples {
			begin := time.Now()
			cfg := domain.Config{
				ContextBytes: 8192, Resources: domain.ResourceBudget{MaxTurns: 6},
				Routing: domain.RoutingPolicy{Classifier: domain.ClassifierConfig{Mode: mode, Timeout: timeout}},
			}
			if s.follow {
				if task.State == "completed" {
					task, err = e.Run(t.Context(), task.ID, Options{FollowUp: s.prompt})
				} else {
					task = domain.Task{State: "prerequisite_failed"}
				}
			} else {
				task, err = e.NewAuto(t.Context(), repo, s.prompt, cfg, ModelOverride{})
				if err == nil {
					task, err = e.Run(t.Context(), task.ID, Options{})
				}
			}
			row := map[string]any{"mode": mode, "case": s.id, "state": task.State, "elapsed_ms": time.Since(begin).Milliseconds(),
				"task_id": task.ID, "expected_intent": s.intent, "intent_match": false, "route_match": false, "accepted_by_oracle": false}
			if turn := currentTurn(&task); turn != nil && turn.Objective == s.prompt {
				row["classification"] = turn.Classification
				row["route"] = turn.Kind
				row["intent_match"] = turn.Classification != nil && turn.Classification.Profile.Intent == s.intent
				row["route_match"] = s.intent == domain.IntentRepositorySearch && turn.Kind == repositorySearchKind ||
					s.intent == domain.IntentConversation && turn.Kind == "text"
				if result, ok := task.Results[turn.Start]; ok && task.State == "completed" {
					text := strings.TrimSpace(result.Text)
					row["accepted_by_oracle"] = s.answer == "Clamp" && text == "Clamp" ||
						s.answer != "Clamp" && strings.Contains(text, s.answer) && strings.Contains(text, "bounds.go")
				}
				var calls []map[string]any
				for _, a := range task.Attempts {
					if a.Step >= turn.Start && a.Status != "not_started" {
						calls = append(calls, map[string]any{"model": a.Model, "effort": a.Effort, "usage": a.Usage,
							"latency_ms": a.DurationMS, "status": a.Status, "terminal": a.TerminalEvent})
					}
				}
				row["execution"] = calls
			}
			if err != nil {
				row["execution_error"] = true
			}
			if err := log.Encode(row); err != nil {
				t.Fatal(err)
			}
			t.Logf("%s/%s state=%s correct=%v", mode, s.id, task.State, row["accepted_by_oracle"])
			err = nil
		}
	}
}

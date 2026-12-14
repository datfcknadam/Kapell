package native

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"strings"
	"testing"

	"kapell/internal/domain"
)

func TestBenchmarkContextProbe(t *testing.T) {
	raw := os.Getenv("KAPELL_BENCH_PROBES")
	if raw == "" {
		t.Skip("set KAPELL_BENCH_PROBES for a local context-only probe")
	}
	var probes []struct {
		Name, Worktree, Revision, Objective string
		AllowBlocked                        bool
	}
	if err := json.Unmarshal([]byte(raw), &probes); err != nil {
		t.Fatal(err)
	}
	for _, probe := range probes {
		t.Run(probe.Name, func(t *testing.T) {
			sampled := errors.New("stop before contacting a provider")
			config := domain.NativeConfig{}.Defaults()
			task := &domain.Task{
				Worktree: probe.Worktree, Revision: probe.Revision,
				Config: domain.Config{Native: &config, Resources: domain.ResourceBudget{MaxTurns: 2}},
				Native: &domain.NativeState{}, Handoff: domain.Handoff{Objective: probe.Objective},
			}
			count := 0
			_, reason, err := Run(t.Context(), task, Loop{
				Infer: func(_ context.Context, prompt string, estimate int, _ string) (domain.Response, error) {
					count++
					if !strings.Contains(prompt, "\n\nRepository data ") || estimate < 1 {
						t.Error("no repository context or budget estimate")
					}
					return domain.Response{}, sampled
				},
			})
			summary, marshalErr := json.Marshal(map[string]any{"scenario": probe.Name, "blocked": count == 0,
				"reason": reason, "estimated_prompt_with_headroom": task.Native.EstimatedInput,
				"decisions": task.Native.ContextDecisions, "budget": task.Native.PromptBudget})
			if marshalErr != nil {
				t.Fatal(marshalErr)
			}
			fmt.Printf("KAPELL_PROBE %s\n", summary)
			if probe.AllowBlocked && count == 0 && err == nil && strings.Contains(reason, "required native context") {
				return
			}
			if !errors.Is(err, sampled) || count != 1 {
				t.Fatalf("did not reach local inference interception: %s (%v)", reason, err)
			}
		})
	}
}

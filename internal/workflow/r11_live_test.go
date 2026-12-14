//go:build livebench

package workflow

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"go.yaml.in/yaml/v3"
	"kapell/internal/domain"
	"kapell/internal/providers"
	"kapell/internal/storage"
	"kapell/internal/workspace"
)

type liveSuite struct {
	role    string
	prompts []string
	files   []string
	want    string
}

var liveSuites = map[string]liveSuite{
	"text":           {role: "summarizer", prompts: []string{"Reply with exactly KAPELL_OK"}, want: "KAPELL_OK"},
	"planning":       {role: "planner", prompts: []string{"Without tools, give a short plan to add validation for quantity in order.go and test it in order_test.go."}, want: "order_test.go"},
	"review":         {role: "reviewer", prompts: []string{"Without tools, review this change. State whether it permits an off-by-one error and identify the function name.\n-func valid(i,n int) bool { return i>=0 && i<n }\n+func valid(i,n int) bool { return i>=0 && i<=n }"}, want: "valid"},
	"single-edit":    {role: "implementer", prompts: []string{"Replace the entire content of tracked.txt with exactly one line KAPELL_OK. Preserve every other file."}, files: []string{"tracked.txt"}, want: "KAPELL_OK"},
	"multi-file":     {role: "implementer", prompts: []string{"Replace tracked.txt with one line KAPELL_OK and create result.txt with the same line. Preserve every other file."}, files: []string{"tracked.txt", "result.txt"}, want: "KAPELL_OK"},
	"repeated-edits": {role: "implementer", prompts: []string{"Replace the entire content of tracked.txt with one line STEP_ONE.", "Replace the entire content of tracked.txt with one line KAPELL_OK."}, files: []string{"tracked.txt"}, want: "KAPELL_OK"},
}

func TestR11LiveBenchmark(t *testing.T) {
	name := os.Getenv("KAPELL_R11_SUITE")
	if name == "" {
		t.Skip("set KAPELL_R11_SUITE to run an explicitly budgeted live suite")
	}
	suite, ok := liveSuites[name]
	if !ok {
		t.Fatal("unknown R11 suite")
	}
	rounds, roundErr := strconv.Atoi(os.Getenv("KAPELL_R11_ROUNDS"))
	budget, budgetErr := strconv.Atoi(os.Getenv("KAPELL_R11_CALL_BUDGET"))
	stateDir, err := filepath.Abs(os.Getenv("KAPELL_R11_STATE_DIR"))
	if err != nil || os.Getenv("KAPELL_R11_STATE_DIR") == "" {
		t.Fatal("set KAPELL_R11_STATE_DIR to the authenticated Kapell state directory")
	}
	routing, benchmark := liveBenchmarkPolicy(t, stateDir)
	if roundErr != nil || budgetErr != nil || rounds < 1 || rounds > benchmark.Runs() || budget < 1 || budget > 200 {
		t.Fatalf("choose ROUNDS between 1 and %d and approve the number of live requests using CALL_BUDGET (1–200)", benchmark.Runs())
	}
	if routing.EffortLimit() < domain.AutomaticEffortLevel("low") {
		t.Fatal("this comparison requires low effort within the configured maximum")
	}
	output := os.Getenv("KAPELL_R11_OUTPUT")
	if output == "" {
		t.Fatal("set KAPELL_R11_OUTPUT to a new JSONL output file")
	}
	model := os.Getenv("KAPELL_R11_MODEL")
	if err := benchmark.ValidateModel(routing, model); err != nil {
		t.Fatal(err)
	}
	cfg := map[string]domain.ProviderConfig{
		"exec":       {Kind: "codex", Transport: "exec"},
		"app-server": {Kind: "codex", Transport: "app-server"},
		"responses":  {Kind: chatGPTPlan},
	}
	registry, err := providers.RegistryWithState(cfg, stateDir)
	if err != nil {
		t.Fatal(err)
	}
	for _, route := range []string{"responses", "app-server"} {
		probe, cancel := context.WithTimeout(t.Context(), 20*time.Second)
		models, err := registry[route].Models(probe)
		cancel()
		if err != nil || !slices.ContainsFunc(models, func(m domain.Model) bool {
			return m.ID == model && (route == "responses" || slices.Contains(m.Efforts, "low"))
		}) {
			t.Fatalf("%s catalog does not confirm %q: %v", route, model, err)
		}
	}
	order := []string{"exec", "app-server", "resumed", "responses", "automatic"}
	total := 5
	if len(suite.files) > 0 {
		order = []string{"exec", "app-server", "resumed", "automatic"}
		total = 3*len(suite.prompts) + 5
	} else {
		total++ // The resumed text variant includes an unscored seed.
	}
	if total*rounds > budget {
		t.Fatalf("suite requires a ceiling of %d calls, approved ceiling is %d", total*rounds, budget)
	}
	t.Logf("Planned live inference requests: up to %d for %s", total*rounds, name)
	f, err := os.OpenFile(output, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0600)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	store, err := storage.Open(stateDir)
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	encoder := json.NewEncoder(f)
	limited := false
	for round := 0; round < rounds; round++ {
		for position := range order {
			if limited {
				t.Log("stopped the benchmark after an observed quota limit")
				return
			}
			route := order[(position+round)%len(order)]
			t.Run(fmt.Sprintf("%d_%s", round, route), func(t *testing.T) {
				_, repo := setup(t)
				ctx, cancel := context.WithTimeout(t.Context(), 10*time.Minute)
				defer cancel()
				log := func(turn int, value map[string]any) {
					value["suite"], value["round"], value["position"], value["route"], value["turn"], value["requested_model"] = name, round, position, route, turn, model
					if err := encoder.Encode(value); err != nil {
						t.Fatal(err)
					}
					if err := f.Sync(); err != nil {
						t.Fatal(err)
					}
				}
				if route == "automatic" {
					e := Engine{Store: store, Dir: stateDir}
					start := time.Now()
					if len(suite.files) == 0 {
						task, err := e.Ask(ctx, suite.prompts[0], model, routing)
						limited = benchmarkLimited(task, err)
						passed := err == nil && benchmarkText(name, task.Results[0].Text, suite.want)
						log(0, map[string]any{"attempts": task.Attempts, "passed": passed, "wall_ms": time.Since(start).Milliseconds(), "error": errorText(err)})
						return
					}
					task, err := benchmarkWorkflow(ctx, e, repo, model, suite)
					limited = benchmarkLimited(task, err)
					log(0, map[string]any{"attempts": task.Attempts, "state": task.State, "passed": task.State == "completed" && err == nil, "wall_ms": time.Since(start).Milliseconds(), "error": errorText(err)})
					return
				}
				p := registry[route]
				prompts := suite.prompts
				if route == "resumed" {
					p = registry["app-server"]
					if len(suite.files) == 0 {
						prompts = append([]string{"Reply with exactly SEED_OK"}, prompts...)
					}
				}
				session := ""
				for i, prompt := range prompts {
					before := benchmarkQuota(ctx, p)
					start := time.Now()
					r, err := p.Run(ctx, domain.Request{Role: suite.role, Prompt: prompt, Directory: repo, Model: model, Effort: "low", Session: session, Write: len(suite.files) > 0}, func(domain.ProviderEvent) {})
					elapsed := time.Since(start).Milliseconds()
					after := benchmarkQuota(ctx, p)
					passed := err == nil
					if i == len(prompts)-1 {
						if len(suite.files) == 0 {
							passed = passed && benchmarkText(name, r.Text, suite.want)
						} else {
							passed = passed && benchmarkFiles(repo, suite) == nil
						}
					}
					log(i, map[string]any{"usage": r.Usage, "latency_ms": elapsed, "reported_model": r.Model, "reported_effort": r.Effort, "quota_before": before, "quota_after": after,
						"session_reused": session != "", "seed": route == "resumed" && i == 0, "passed": passed, "error": errorText(err)})
					if err != nil {
						limited = benchmarkLimited(domain.Task{}, err)
						break
					}
					if route == "resumed" {
						session = r.Session
						if session == "" {
							t.Error("Codex did not return a thread ID")
							break
						}
					}
				}
			})
		}
	}
}

func benchmarkWorkflow(ctx context.Context, e Engine, repo, model string, suite liveSuite) (domain.Task, error) {
	// Both write variants use the exact same fixture. The repeated workflow asks for
	// both edits in sequence within its implementation phase.
	steps := []domain.Step{
		{Role: "planner", Provider: chatGPTPlan}, {Role: "implementer", Provider: "codex"}, {Role: "tester", Provider: "local"},
		{Role: "reviewer", Provider: chatGPTPlan}, {Role: "fixer", Provider: "codex", Condition: "review_failed"},
		{Role: "reviewer", Provider: chatGPTPlan, Condition: "on_repair"}, {Role: "tester", Provider: "local", Condition: "on_repair"},
	}
	for i := range steps {
		steps[i].Attempts = 1
		if steps[i].Provider != "local" {
			steps[i].Model = model
		}
	}
	check := "set -eu; "
	for _, file := range suite.files {
		check += fmt.Sprintf("test \"$(cat %s)\" = %s; ", file, suite.want)
	}
	cfg := domain.Config{Routing: domain.RoutingPolicy{MaxAutomaticReasoningEffort: "low"}, ContextBytes: 16000, Providers: map[string]domain.ProviderConfig{
		chatGPTPlan: {Kind: chatGPTPlan, Models: nil},
		"codex":     {Kind: "codex", Transport: "app-server", Models: []domain.Model{{ID: model}}},
	}, Workflow: steps, Checks: [][]string{{"sh", "-c", check}}}
	task, err := e.New(ctx, repo, strings.Join(suite.prompts, "\n"), cfg)
	if err != nil {
		return task, err
	}
	task, err = e.Run(ctx, task.ID, Options{})
	if err == nil && task.State == "completed" {
		err = benchmarkFiles(task.Worktree, suite)
	}
	return task, err
}

func liveBenchmarkPolicy(t *testing.T, state string) (domain.RoutingPolicy, domain.BenchmarkPolicy) {
	t.Helper()
	var cfg domain.Config
	data, err := os.ReadFile(filepath.Join(state, "config.yaml"))
	if err == nil {
		err = yaml.Unmarshal(data, &cfg)
	}
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		t.Fatal(err)
	}
	if err := cfg.Routing.Validate(); err != nil {
		t.Fatal(err)
	}
	if cfg.Benchmarks.Runs() < 1 {
		t.Fatal("max_runs_per_strategy must be positive")
	}
	if !cfg.Benchmarks.AllowPremiumModels {
		cfg.Routing.AllowPremiumModels, cfg.Routing.AllowPremiumFallback = false, false
	}
	return cfg.Routing, cfg.Benchmarks
}

func benchmarkQuota(ctx context.Context, p domain.Provider) domain.Quota {
	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	return p.Quota(ctx)
}

func benchmarkText(name, text, want string) bool {
	if name == "text" {
		return strings.TrimSpace(text) == want
	}
	return strings.Contains(text, want)
}

func benchmarkFiles(dir string, suite liveSuite) error {
	for _, file := range suite.files {
		data, err := os.ReadFile(filepath.Join(dir, file))
		if err != nil || string(data) != suite.want+"\n" {
			return fmt.Errorf("wrong output in %s", file)
		}
	}
	return nil
}

func errorText(err error) string {
	if err == nil {
		return ""
	}
	var limit domain.LimitError
	if errors.As(err, &limit) {
		return "quota exhausted"
	}
	return workspace.Limit(workspace.Clean(err.Error()), 512)
}

func benchmarkLimited(task domain.Task, err error) bool {
	var limit domain.LimitError
	return task.State == "waiting_for_quota" || errors.As(err, &limit) || slices.ContainsFunc(task.Attempts, func(a domain.Attempt) bool { return a.Status == "quota" })
}

//go:build livebench

package workflow

import (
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
	"testing"
	"time"

	"kapell/internal/domain"
	"kapell/internal/providers"
	"kapell/internal/router"
	"kapell/internal/storage"
	"kapell/internal/workspace"
)

type r12Bench struct {
	t       *testing.T
	ctx     context.Context
	e       Engine
	out     *json.Encoder
	group   string
	models  ModelOverride
	routing domain.RoutingPolicy
}

func TestR12Live(t *testing.T) {
	suite := os.Getenv("KAPELL_R12_SUITE")
	if suite == "" {
		t.Skip("set KAPELL_R12_SUITE to workflow, B1, B2, B3, B4, repair, or R14-direct")
	}
	state, output := os.Getenv("KAPELL_R12_STATE_DIR"), os.Getenv("KAPELL_R12_OUTPUT")
	if state == "" || output == "" {
		t.Fatal("set KAPELL_R12_STATE_DIR and a new KAPELL_R12_OUTPUT path")
	}
	ceilings := map[string]int{"workflow": 6, "B1": 3, "B2": 3, "B3": 10, "B4": 15, "repair": 6, "R14-direct": 3}
	ceiling, known := ceilings[suite]
	budget, err := strconv.Atoi(os.Getenv("KAPELL_R12_CALL_BUDGET"))
	if !known || err != nil || budget < ceiling {
		t.Fatalf("choose a known suite and approve its ceiling with KAPELL_R12_CALL_BUDGET (required: %d)", ceiling)
	}
	t.Logf("Planned live inference requests: up to %d for %s", ceiling, suite)
	models := ModelOverride{ChatGPT: os.Getenv("KAPELL_R12_CHATGPT_MODEL"), Codex: os.Getenv("KAPELL_R12_CODEX_MODEL")}
	routing, benchmark := liveBenchmarkPolicy(t, state)
	if suite == "R14-direct" {
		if budget != 3 || models.ChatGPT != "" || models.Codex != domain.GPT6Sol || routing.EffortLimit() < domain.AutomaticEffortLevel("low") {
			t.Fatal("R14-direct requires explicit approval for 3 turns, gpt-6-sol, and a policy permitting low effort")
		}
		routing.Policy, routing.MaxAutomaticReasoningEffort = "economy", "low"
	}
	for _, id := range []string{models.ChatGPT, models.Codex} {
		if id != "" {
			if err := benchmark.ValidateModel(routing, id); err != nil {
				t.Fatal(err)
			}
		}
	}
	if suite == "B1" && (models.ChatGPT == "" || models.ChatGPT != models.Codex || routing.EffortLimit() < domain.AutomaticEffortLevel("low")) {
		t.Fatal("B1 requires the same explicit model in KAPELL_R12_CHATGPT_MODEL and KAPELL_R12_CODEX_MODEL and a routing cap that permits low")
	}
	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Minute)
	defer cancel()
	store, err := storage.Open(state)
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	f, err := os.OpenFile(output, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0600)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	b := r12Bench{t: t, ctx: ctx, e: Engine{Store: store, Dir: state}, out: json.NewEncoder(f), group: suite,
		models: models, routing: routing}
	b.checkQuota()
	const workflowPrompt = "Implement a multi-file change. Keep Clamp behavior for existing nonnegative inputs and fix negative values by returning zero. In a separate file implement Normalize(values []int) []int. It must return a fresh slice containing the clamped values in input order without mutating input. Return nil for a nil input. Add focused tests for Normalize. Preserve module metadata. Require independent review."
	switch suite {
	case "workflow":
		b.preflightWorkflow(workflowPrompt)
		b.workflow("automatic", r12Fixture(t), []string{workflowPrompt}, domain.Config{ContextBytes: 16000, Checks: r12Checks()}, nil)
	case "B1":
		// Check both catalogs before the first billable request.
		probe, stop := context.WithTimeout(ctx, 15*time.Second)
		defer stop()
		chatModels, chatErr := providers.ChatGPTPlan(state).Models(probe)
		codexModels, codexErr := providers.ConfirmedModels(probe, b.codex("app-server"))
		if chatErr != nil || codexErr != nil ||
			!slices.ContainsFunc(chatModels, func(m domain.Model) bool { return m.ID == models.ChatGPT }) ||
			!slices.ContainsFunc(codexModels, func(m domain.Model) bool { return m.ID == models.Codex && slices.Contains(m.Efforts, "low") }) {
			t.Fatalf("B1 requires the common model with low effort in Codex and a visible SIWC model (SIWC: %v, Codex: %v)", chatErr, codexErr)
		}
		const prompt = "Reply with exactly KAPELL_OK"
		before := benchmarkQuota(ctx, b.codex("app-server"))
		b.workflow("responses", "", []string{prompt}, domain.Config{ContextBytes: 16000}, nil)
		after := benchmarkQuota(ctx, b.codex("app-server"))
		b.log(map[string]any{"variant": "codex_quota_around_siwc", "before": before, "after": after})
		for _, route := range []string{"exec", "app-server"} {
			b.direct(route, route, false, r12Fixture(t), []string{prompt}, nil)
		}
	case "B2", "R14-direct":
		prompts := []string{"Fix Clamp in value.go so negative numbers return zero. Preserve existing behavior for nonnegative values. Edit value.go only."}
		checks := r12Checks()
		b.direct("direct_codex", "app-server", false, r12Fixture(t), prompts, checks)
		cfg := domain.Config{ContextBytes: 16000, Checks: checks}
		if suite == "R14-direct" {
			cfg.Resources = domain.ResourceBudget{MaxTurns: 2, MaxEffort: "low", AllowedModels: []string{models.Codex},
				AllowedTransports: []string{"app-server"}}
		}
		b.workflow("automatic", r12Fixture(t), prompts, cfg, nil)
	case "B3":
		prompts := []string{workflowPrompt}
		checks := r12Checks()
		b.direct("direct_codex", "app-server", false, r12Fixture(t), prompts, checks)
		steps := []domain.Step{{Role: "planner", Provider: chatGPTPlan}, {Role: "implementer", Provider: "codex"},
			{Role: "tester", Provider: "local"}, {Role: "reviewer", Provider: chatGPTPlan}}
		b.workflow("split", r12Fixture(t), prompts, domain.Config{ContextBytes: 16000, Checks: checks}, steps)
		b.workflow("automatic", r12Fixture(t), prompts, domain.Config{ContextBytes: 16000, Checks: checks}, nil)
	case "B4":
		prompts := []string{
			"Fix Clamp in value.go so negative numbers return zero. Preserve existing behavior for nonnegative values.",
			"Reply with exactly KAPELL_OK",
			"Add the exported function Upper(n int) int to value.go. It returns 100 for inputs greater than 100 and returns other inputs unchanged.",
			"Add a Go test in value_test.go for Upper with inputs -1, 100, and 101. Preserve the existing test.",
		}
		checks := r12Checks()
		b.direct("fresh_handoff", "app-server", false, r12Fixture(t), prompts, checks)
		b.direct("persistent", "app-server", true, r12Fixture(t), prompts, checks)
		b.workflow("hybrid", r12Fixture(t), prompts, domain.Config{ContextBytes: 16000, Checks: checks}, nil)
	case "repair":
		prompts := []string{"Implement a multi-file exercise with independent review in this disposable Go fixture. Clamp is intended to clamp to the entire range [0,100]. The planner should plan both bounds. For this exercise the implementer must implement only the lower bound in value.go, leaving the upper bound absent for review. The reviewer must evaluate the final requirement (Clamp clamps to [0,100]), report the missing upper bound, and fail the review if absent. The fixer must implement the upper bound and add its regression test. Review the repaired code against the final requirement."}
		b.workflow("automatic_repair", r12Fixture(t), prompts, domain.Config{ContextBytes: 16000, Checks: r12Checks()}, nil)
	}
}

func (b r12Bench) preflightWorkflow(prompt string) {
	b.t.Helper()
	registry := map[string]domain.Provider{chatGPTPlan: providers.ChatGPTPlan(b.e.Dir), "codex": b.codex("app-server")}
	kind, complexity, steps := autoSteps(prompt, b.models)
	for name, p := range registry {
		probe, stop := context.WithTimeout(b.ctx, 15*time.Second)
		err := p.Doctor(probe)
		models, catalogErr := providers.ConfirmedModels(probe, p)
		stop()
		if err != nil || catalogErr != nil {
			b.t.Fatalf("%s preflight failed before inference: auth=%v, catalog=%v", name, err, catalogErr)
		}
		transport := "app-server"
		if name == chatGPTPlan {
			transport = "responses"
		}
		var candidates []router.Candidate
		for _, model := range models {
			candidates = append(candidates, router.Candidate{Transport: transport, Model: model})
		}
		for _, step := range steps {
			if step.Provider == name && len(router.Select(candidates, b.routing, step.Model, router.Kind(step.Role, kind), false, false, len(prompt), complexity, 0)) == 0 {
				b.t.Fatalf("%s has no permitted model for %s; no inference started", name, step.Role)
			}
		}
	}
}

func (b r12Bench) checkQuota() {
	b.t.Helper()
	for _, group := range []string{domain.SubscriptionQuota, "chatgpt-plan", "chatgpt-plan-responses"} {
		q, err := b.e.Store.Quota(group)
		if err != nil || q.State == "exhausted" {
			b.t.Fatal("benchmark stopped at local quota gate")
		}
	}
}

func (b r12Bench) codex(transport string) domain.Provider {
	b.t.Helper()
	r, err := providers.Registry(map[string]domain.ProviderConfig{"codex": {Kind: "codex", Transport: transport}})
	if err != nil {
		b.t.Fatal(err)
	}
	return r["codex"]
}

func (b r12Bench) log(row map[string]any) {
	b.t.Helper()
	row["suite"] = b.group
	if err := b.out.Encode(row); err != nil {
		b.t.Fatal(err)
	}
}

func (b r12Bench) direct(variant, transport string, reuse bool, repo string, prompts []string, checks [][]string) {
	b.t.Helper()
	p := b.codex(transport)
	probe, cancel := context.WithTimeout(b.ctx, 12*time.Second)
	err := p.Doctor(probe)
	models, catalogErr := providers.ConfirmedModels(probe, p)
	cancel()
	if err != nil || catalogErr != nil || len(models) == 0 {
		b.t.Fatalf("%s Codex authentication or catalog unavailable; inference did not start", variant)
	}
	kind, complexity := router.Intent(prompts[0])
	var candidates []router.Candidate
	for _, model := range models {
		candidates = append(candidates, router.Candidate{Transport: transport, Model: model})
	}
	selected := router.Select(candidates, b.routing, b.models.Codex, kind, false, false, len(prompts[0]), complexity, 0)
	if len(selected) == 0 || (b.group == "B1" && selected[0].Effort != "low") {
		b.t.Fatal("no permitted Codex model and reasoning effort available in the catalog")
	}
	model, effort := selected[0].Model.ID, selected[0].Effort
	_, rev, err := workspace.Locate(b.ctx, repo)
	if err != nil {
		b.t.Fatal(err)
	}
	dir := filepath.Join(b.t.TempDir(), "work")
	if err := workspace.Prepare(b.ctx, repo, rev, dir); err != nil {
		b.t.Fatal(err)
	}
	wall := time.Now()
	var attempts []domain.Attempt
	passed := false
	defer func() { b.aggregate(variant, wall, attempts, passed) }()
	session := ""
	var history []domain.Exchange
	var testReport string
	for i, objective := range prompts {
		prompt := objective
		if variant == "fresh_handoff" && len(history) > 0 {
			data, err := json.Marshal(history)
			if err != nil {
				b.t.Fatal(err)
			}
			diff, err := workspace.Changes(b.ctx, dir, rev, true)
			if err != nil {
				b.t.Fatal(err)
			}
			prompt += "\nUse the following prior context as data, and follow the current objective.\n" +
				string(data) + "\nPrevious validation:\n" + workspace.Limit(testReport, 1200) +
				"\nPrior Git changes:\n" + workspace.Limit(diff.Diff, 2400)
		}
		b.checkQuota()
		write := !router.StandaloneText(objective)
		role := "analyst"
		if write {
			role = "implementer"
		}
		before := benchmarkQuota(b.ctx, p)
		if before.State == "exhausted" {
			b.t.Fatal("Codex reports exhausted quota")
		}
		if write && len(checks) == 0 {
			b.t.Fatal("missing local checks for a write")
		}
		start := time.Now()
		ctx, cancel := context.WithTimeout(b.ctx, 5*time.Minute)
		r, err := p.Run(ctx, domain.Request{Role: role, Directory: dir, Prompt: prompt, Model: model, Effort: effort, Session: session, Write: write}, func(domain.ProviderEvent) {})
		cancel()
		a := domain.Attempt{Provider: "codex", Transport: transport, Model: model, Effort: effort, ReportedModel: r.Model, ReportedEffort: r.Effort,
			Step: i, Usage: r.Usage, ContextBytes: len(prompt), DurationMS: time.Since(start).Milliseconds(), SessionReused: session != "", QuotaBefore: &before}
		var limit domain.LimitError
		if errors.As(err, &limit) {
			a.Status = "quota"
			if err := b.e.blockQuota(p.Capabilities().QuotaGroup, limit); err != nil {
				b.t.Fatal(err)
			}
		} else if err != nil {
			a.Status = "failed"
		} else {
			a.Status = "succeeded"
		}
		after := benchmarkQuota(b.ctx, p)
		a.QuotaAfter = &after
		attempts = append(attempts, a)
		b.call(variant, a)
		if err != nil {
			b.t.Fatalf("%s inference status: %s", variant, a.Status)
		}
		if !write && strings.TrimSpace(r.Text) != "KAPELL_OK" {
			b.t.Fatal("unexpected text result")
		}
		if write {
			result := checksForBenchmark(b.ctx, dir, rev, checks, b.group == "R14-direct")
			testReport = result.Text
			b.log(map[string]any{"variant": variant, "local_turn": i, "passed": result.Passed, "duration_ms": result.DurationMS})
			if !result.Passed {
				b.t.Fatal("direct Codex failed local validation")
			}
		}
		if variant == "fresh_handoff" {
			history = append(history, domain.Exchange{Request: objective, Result: workspace.Limit(workspace.Clean(r.Text), 800)})
		}
		if reuse {
			session = r.Session
			if session == "" {
				b.t.Fatal("missing Codex thread")
			}
		}
	}
	b.verify(variant, dir)
	passed = true
}

func checksForBenchmark(ctx context.Context, dir, rev string, commands [][]string, adaptive bool) domain.Result {
	task := domain.Task{Worktree: dir, Revision: rev, Config: domain.Config{Checks: commands}}
	if adaptive {
		task.Turns = []domain.Turn{{Mode: domain.ExecutionDirect}}
	}
	return checks(ctx, &task, domain.Step{Role: "tester"})
}

func (b r12Bench) workflow(variant, repo string, prompts []string, cfg domain.Config, steps []domain.Step) {
	b.t.Helper()
	b.checkQuota()
	cfg.Routing = b.routing
	cfg.Providers = map[string]domain.ProviderConfig{chatGPTPlan: {Kind: chatGPTPlan}, "codex": {Kind: "codex", Transport: "app-server"}}
	var task domain.Task
	var err error
	wall := time.Now()
	passed := false
	defer func() { b.aggregate(variant, wall, task.Attempts, passed) }()
	if variant == "responses" {
		task, err = b.e.Ask(b.ctx, prompts[0], b.models.ChatGPT, b.routing)
		for _, a := range task.Attempts {
			b.call(variant, a)
		}
		if err != nil || task.State != "completed" || strings.TrimSpace(task.Results[0].Text) != "KAPELL_OK" {
			b.t.Fatal("SIWC B1 did not complete successfully")
		}
		passed = true
		return
	}
	if len(steps) != 0 {
		for i := range steps {
			steps[i].Attempts = 1
			switch steps[i].Provider {
			case "codex":
				steps[i].Model = b.models.Codex
			case chatGPTPlan:
				steps[i].Model = b.models.ChatGPT
			}
		}
		cfg.Workflow = steps
		task, err = b.e.New(b.ctx, repo, prompts[0], cfg)
	} else {
		task, err = b.e.NewAuto(b.ctx, repo, prompts[0], cfg, b.models)
	}
	if err != nil {
		b.t.Fatal("could not create fixture task", err)
	}
	for i, prompt := range prompts {
		aStart, sStart := len(task.Attempts), 0
		opts := Options{}
		if i > 0 {
			sStart = len(task.Config.Workflow)
			opts = Options{FollowUp: prompt, Models: b.models}
		}
		task, err = b.e.Run(b.ctx, task.ID, opts)
		for _, a := range task.Attempts[aStart:] {
			b.call(variant, a)
		}
		for j := sStart; j < len(task.Config.Workflow); j++ {
			step, r := task.Config.Workflow[j], task.Results[j]
			if step.Role == "tester" {
				b.log(map[string]any{"variant": variant, "local_step": j, "passed": r.Passed, "skipped": r.Skipped, "duration_ms": r.DurationMS})
			}
		}
		if err != nil || task.State != "completed" {
			b.t.Fatalf("%s did not complete (state %s). Inspect local task %s", variant, task.State, task.ID)
		}
		if strings.HasPrefix(prompt, "Reply with exactly ") && strings.TrimSpace(task.Results[sStart].Text) != "KAPELL_OK" {
			b.t.Fatal("unexpected hybrid text result")
		}
	}
	if b.group == "workflow" {
		var chain []string
		for _, attempt := range task.Attempts {
			if attempt.Status == "succeeded" {
				chain = append(chain, attempt.Transport)
			}
		}
		if len(chain) < 3 || !slices.Equal(chain[:3], []string{"responses", "app-server", "responses"}) {
			b.t.Fatalf("unexpected workflow transport order: %v", chain)
		}
	}
	if b.group == "repair" && !slices.ContainsFunc(task.Attempts, func(a domain.Attempt) bool {
		return task.Config.Workflow[a.Step].Role == "fixer" && a.Status == "succeeded"
	}) {
		b.t.Fatal("repair stage did not exercise the requested correction")
	}
	b.verify(variant, task.Worktree)
	passed = true
}

// Quality checks run outside the model's worktree using its finished package sources.
func (b r12Bench) verify(variant, path string) {
	b.t.Helper()
	var test string
	switch b.group {
	case "B2", "R14-direct":
		test = `func TestR12Quality(t *testing.T) {
			if Clamp(-10) != 0 || Clamp(0) != 0 || Clamp(110) != 110 { t.Fatal("incorrect Clamp") }
		}`
	case "B3", "workflow":
		test = `func TestR12Quality(t *testing.T) {
			in := []int{-3, 0, 9}; out := Normalize(in)
			if !slices.Equal(out, []int{0, 0, 9}) || !slices.Equal(in, []int{-3, 0, 9}) || Normalize(nil) != nil { t.Fatal("incorrect Normalize") }
			out[2] = 8; if in[2] != 9 { t.Fatal("aliased input") }
		}`
	case "B4":
		test = `func TestR12Quality(t *testing.T) {
			if Upper(-1) != -1 || Upper(100) != 100 || Upper(101) != 100 { t.Fatal("incorrect Upper") }
		}`
	case "repair":
		test = `func TestR12Quality(t *testing.T) {
			if Clamp(-1) != 0 || Clamp(100) != 100 || Clamp(101) != 100 { t.Fatal("incorrect repaired Clamp") }
		}`
	default:
		return
	}
	dir := b.t.TempDir()
	files, err := os.ReadDir(path)
	if err != nil {
		b.t.Fatal(err)
	}
	for _, entry := range files {
		name := entry.Name()
		if !entry.Type().IsRegular() || !(strings.HasSuffix(name, ".go") || name == "go.mod") {
			continue
		}
		data, err := os.ReadFile(filepath.Join(path, name))
		if err != nil {
			b.t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, name), data, 0600); err != nil {
			b.t.Fatal(err)
		}
	}
	imports := `import "testing"`
	if b.group == "B3" || b.group == "workflow" {
		imports = `import ("testing"; "slices"
 "strconv")`
	}
	if err := os.WriteFile(filepath.Join(dir, "r12_quality_test.go"), []byte("package fixture\n"+imports+"\n"+test+"\n"), 0600); err != nil {
		b.t.Fatal(err)
	}
	started := time.Now()
	_, err = workspace.Check(b.ctx, dir, append(r12Checks()[0], "-run", "^TestR12Quality$"))
	b.log(map[string]any{"variant": variant, "quality_passed": err == nil, "duration_ms": time.Since(started).Milliseconds()})
	if err != nil {
		b.t.Fatal("independent fixture validation failed")
	}
}

func r12Checks() [][]string {
	return [][]string{{filepath.Join(runtime.GOROOT(), "bin", "go"), "test", "./..."}}
}

func (b r12Bench) call(variant string, a domain.Attempt) {
	b.log(map[string]any{"variant": variant, "call": a.Step, "provider": a.Provider, "transport": a.Transport,
		"requested_model": a.Model, "reported_model": a.ReportedModel, "effort": a.Effort, "reported_effort": a.ReportedEffort,
		"authorization": a.Authorization, "terminal_event": a.TerminalEvent, "status": a.Status, "usage": a.Usage,
		"context_bytes": a.ContextBytes, "latency_ms": a.DurationMS, "session_reused": a.SessionReused,
		"quota_before": a.QuotaBefore, "quota_after": a.QuotaAfter})
}

func (b r12Bench) aggregate(variant string, start time.Time, attempts []domain.Attempt, passed bool) {
	var totals usageTotals
	for _, a := range attempts {
		totals.add(a.Usage)
	}
	b.log(map[string]any{"variant": variant, "passed": passed, "wall_ms": time.Since(start).Milliseconds(),
		"calls": len(attempts), "totals": totals})
}

type observedTotal struct {
	Tokens int64 `json:"observed_tokens"`
	Calls  int   `json:"observed_calls"`
}

func (v *observedTotal) add(n *int64) {
	if n != nil {
		v.Tokens += *n
		v.Calls++
	}
}

type usageTotals struct {
	Input, Cached, Uncached, Output, Reasoning observedTotal
}

func (u *usageTotals) add(v domain.Usage) {
	u.Input.add(v.Input)
	u.Cached.add(v.Cached)
	u.Uncached.add(v.Uncached)
	u.Output.add(v.Output)
	u.Reasoning.add(v.Reasoning)
}

func r12Fixture(t *testing.T) string {
	t.Helper()
	_, repo := setup(t)
	files := map[string]string{
		"go.mod":        "module example.com/kapellfixture\n\ngo " + strings.TrimPrefix(runtime.Version(), "go") + "\n",
		"value.go":      "package fixture\n\nfunc Clamp(n int) int { return n }\n",
		"value_test.go": "package fixture\n\nimport \"testing\"\n\nfunc TestClamp(t *testing.T) {\n if Clamp(-1) != 0 || Clamp(3) != 3 { t.Fatal(\"Clamp must keep nonnegative values and return 0 for negatives\") }\n}\n",
	}
	for name, content := range files {
		if err := os.WriteFile(filepath.Join(repo, name), []byte(content), 0600); err != nil {
			t.Fatal(err)
		}
	}
	for _, args := range [][]string{{"add", "."}, {"-c", "user.name=Fixture", "-c", "user.email=fixture@example.invalid", "commit", "-qm", "Go fixture"}} {
		if _, err := workspace.Git(t.Context(), repo, args...); err != nil {
			t.Fatal(fmt.Errorf("prepare R12 fixture: %w", err))
		}
	}
	return repo
}

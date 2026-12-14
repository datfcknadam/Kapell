package providers

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"kapell/internal/domain"
	"kapell/internal/router"
	"kapell/internal/workspace"
)

// CodexDiagnostics reports only derived results. Provider output can contain account data.
func CodexDiagnostics(ctx context.Context, cfg domain.ProviderConfig, directory string, models []string, effort string, policy domain.RoutingPolicy, lifecycle, overhead bool) map[string]any {
	a := adapter{config: cfg}
	if a.config.Command == "" {
		a.config.Command = "codex"
	}
	result := map[string]any{"quota": domain.Quota{State: "unknown"}, "inference": "not_requested"}
	_, err := exec.LookPath(a.config.Command)
	result["executable"] = err == nil
	home, homeErr := os.UserHomeDir()
	codexHome, explicit := os.LookupEnv("CODEX_HOME")
	if !explicit {
		codexHome = filepath.Join(home, ".codex")
	}
	info, statErr := os.Stat(codexHome)
	result["launch_environment"] = map[string]any{
		"path_set":             os.Getenv("PATH") != "",
		"home_set":             homeErr == nil && home != "",
		"codex_home_explicit":  explicit,
		"codex_home_directory": statErr == nil && info.IsDir(),
	}
	if err != nil {
		return result
	}
	run := func(args ...string) error {
		ctx, stop := context.WithTimeout(ctx, 3*time.Second)
		defer stop()
		cmd := workspace.Command(ctx, a.config.Command, args...)
		cmd.Env = workspace.Env(true)
		return cmd.Run()
	}
	result["cli"] = run("--version") == nil
	result["exec_cli"] = run("exec", "--help") == nil
	authCtx, stop := context.WithTimeout(ctx, 3*time.Second)
	result["chatgpt_login"] = a.Doctor(authCtx) == nil
	stop()
	var catalog []domain.Model
	err = a.queryCodex(ctx, "", nil, nil)
	result["app_server"] = diagnosticStatus(err)
	if err != nil {
		home, homeErr := os.MkdirTemp(directory, "codex-home-")
		if homeErr == nil {
			defer os.RemoveAll(home)
			homeErr = a.codexRPC(ctx, home, "", nil, nil)
		}
		result["app_server_empty_home"] = diagnosticStatus(homeErr)
	} else {
		var err error
		catalog, err = a.codexModels(ctx)
		result["model_catalog"] = diagnosticStatus(err)
		if err == nil {
			result["catalog_models"] = catalog
		}
	}
	snapshot := func() {
		limits, err := a.readRateLimits(ctx)
		if err == nil {
			result["quota"] = limits.quota()
			result["quota_windows"] = limits.RateLimits
		}
	}
	if err == nil {
		snapshot()
	}
	if len(models) == 0 {
		return result
	}
	if len(models) != 1 || domain.IsAstra(models[0]) || !domain.NamedModel(models[0]) {
		result["inference"] = "choose one named non-Astra model"
		return result
	}
	transport := a.config.Transport
	if transport == "" {
		transport = "exec"
	}
	var candidates []router.Candidate
	for _, model := range catalog {
		if model.ID == models[0] {
			candidates = append(candidates, router.Candidate{Transport: transport, Model: model})
		}
	}
	selected := router.Select(candidates, policy, models[0], "text", false, false, 0, 1, 0)
	if effort == "" {
		if len(selected) == 1 {
			effort = selected[0].Effort
		}
	}
	if len(candidates) != 1 || domain.AutomaticEffortLevel(effort) < 0 ||
		domain.AutomaticEffortLevel(effort) > policy.EffortLimit() || !slices.Contains(candidates[0].Model.Efforts, effort) {
		result["inference"] = "model or permitted reasoning effort unavailable in the Codex catalog"
		return result
	}
	probeDir := filepath.Join(directory, "inference")
	if err := os.MkdirAll(probeDir, 0700); err != nil {
		result["inference"] = "could not prepare probe directory"
		return result
	}
	if overhead {
		result["overhead"] = a.measureCodex(ctx, probeDir, models[0], effort)
		return result
	}
	var probes []map[string]any
	for _, model := range models {
		r := domain.Request{Directory: probeDir, Model: model, Effort: effort}
		probes = append(probes, a.probeCodex(ctx, r, lifecycle))
	}
	result["inference"] = probes
	if err == nil {
		result["quota_before_inference"] = result["quota"]
		result["quota_windows_before_inference"] = result["quota_windows"]
		result["quota"] = domain.Quota{State: "unknown"}
		delete(result, "quota_windows")
		snapshot()
	}
	return result
}

func (a *adapter) probeCodex(ctx context.Context, r domain.Request, lifecycle bool) map[string]any {
	call := func(request domain.Request, interrupt bool) (domain.Response, []string, error) {
		ctx, stop := context.WithTimeout(ctx, 90*time.Second)
		defer stop()
		var events []string
		response, err := a.codex(ctx, request, func(event domain.ProviderEvent) {
			events = append(events, event.Kind)
			if interrupt && event.Kind == "turn.started" {
				stop()
			}
		})
		return response, events, err
	}
	const word = "KAPELL_CEDAR"
	r.Prompt = "Reply with exactly KAPELL_OK"
	expected := "KAPELL_OK"
	if lifecycle {
		r.Prompt = "Remember the word " + word + ". Do not use any tools. Reply with exactly that word."
		expected = word
	}
	first, events, err := call(r, false)
	row := map[string]any{
		"model": r.Model, "effort": r.Effort, "status": diagnosticStatus(err),
		"usage": first.Usage, "events": events,
	}
	if err != nil {
		return row
	}
	firstOK := strings.TrimSpace(first.Text) == expected && first.Session != "" &&
		slices.Contains(events, "turn.started") && slices.Contains(events, "turn.completed")
	row["verified"] = firstOK
	if !firstOK || !lifecycle {
		return row
	}
	r.Session = first.Session
	r.Prompt = "Write a long poem about a tree. Do not use tools."
	_, events, err = call(r, true)
	row["cancelled"] = errors.Is(err, context.Canceled) && slices.Contains(events, "turn.started") &&
		!slices.Contains(events, "turn.completed")
	row["cancel_events"] = events

	r.Prompt = "Reply with only the exact word I asked you to remember during our first turn. Do not use tools."
	resumed, events, err := call(r, false)
	row["resume_status"] = diagnosticStatus(err)
	row["resume_events"] = events
	row["resume_usage"] = resumed.Usage
	row["resumed"] = err == nil && resumed.Session == r.Session && strings.TrimSpace(resumed.Text) == word &&
		slices.Contains(events, "turn.completed")
	return row
}

func diagnosticStatus(err error) string {
	switch {
	case err == nil:
		return "ok"
	case errors.Is(err, context.DeadlineExceeded):
		return "timeout"
	case errors.Is(err, context.Canceled):
		return "cancelled"
	}
	var unavailable domain.UnavailableError
	var limit domain.LimitError
	switch {
	case errors.As(err, &unavailable):
		return unavailable.Reason
	case errors.As(err, &limit):
		return "quota exhausted"
	default:
		return "failed"
	}
}

func (a *adapter) measureCodex(ctx context.Context, directory, model, effort string) []map[string]any {
	const minimal = "Reply with exactly KAPELL_OK"
	const handoff = "Handoff: Clamp returns min below the lower bound, max above the upper bound, and value otherwise. Bounds are ordered. Preserve signature and tests."
	full := "Prior context:\n" + strings.Repeat("Planning note: inspect Clamp and its tests. Consider negative bounds, equal bounds, and an interior value. Preserve go.mod and existing tests. No files have been changed.\n", 24) + handoff
	transport := a.config.Transport
	if transport == "" {
		transport = "exec"
	}
	snapshot := func() map[string]any {
		limits, err := a.readRateLimits(ctx)
		if err != nil {
			return map[string]any{"state": "unknown"}
		}
		return map[string]any{"state": limits.quota().State, "windows": limits.RateLimits}
	}
	call := func(label, prompt, role, session string, rpc *codexRPCClient) (domain.Response, error, map[string]any) {
		before := snapshot()
		start := time.Now()
		probeCtx, cancel := context.WithTimeout(ctx, 90*time.Second)
		defer cancel()
		r := domain.Request{Role: role, Directory: directory, Model: model, Effort: effort, Session: session, Prompt: prompt}
		emit := func(domain.ProviderEvent) {}
		var response domain.Response
		var err error
		if rpc == nil {
			response, err = a.codex(probeCtx, r, emit)
		} else {
			// A timed-out measurement closes the shared child and its pipes.
			stopClose := context.AfterFunc(probeCtx, rpc.cancel)
			response, err = rpc.runTurn(probeCtx, r, emit)
			stopClose()
		}
		elapsed := time.Since(start).Milliseconds()
		row := map[string]any{"case": label, "transport": transport, "model": model, "reported_model": response.Model,
			"effort": effort, "reported_effort": response.Effort, "role": role, "prompt_bytes": len(prompt), "session_reused": session != "",
			"process_reused": rpc != nil && session != "", "latency_ms": elapsed, "status": diagnosticStatus(err),
			"verified": err == nil && strings.TrimSpace(response.Text) == "KAPELL_OK",
			"usage":    response.Usage, "quota_before": before, "quota_after": snapshot()}
		return response, err, row
	}
	var rows []map[string]any
	run := func(label, prompt, role string) bool {
		_, err, row := call(label, prompt, role, "", nil)
		rows = append(rows, row)
		return err == nil
	}
	if !run("minimal_default", minimal, "") {
		return rows
	}
	if !run("minimal_summarizer", minimal, "summarizer") {
		return rows
	}
	run("empty", "", "summarizer")
	if !run("fresh_compact_handoff", handoff+"\n"+minimal, "summarizer") ||
		!run("fresh_full_context", full+"\n"+minimal, "summarizer") {
		return rows
	}

	first, err, row := call("resume_seed", full+"\n"+minimal, "summarizer", "", nil)
	rows = append(rows, row)
	if err != nil {
		return rows
	}
	resumed, err, row := call("resume_after_restart", minimal, "summarizer", first.Session, nil)
	if err == nil && resumed.Usage.Scope == "thread_total" {
		count := func(u domain.Usage) appTokenCount {
			return appTokenCount{InputTokens: u.Input, OutputTokens: u.Output, CachedInputTokens: u.Cached, ReasoningOutputTokens: u.Reasoning}
		}
		row["turn_usage_from_delta"] = count(resumed.Usage).minus(count(first.Usage))
	}
	rows = append(rows, row)
	if transport == "app-server" && err == nil {
		rpc, err := a.openCodexAppServer(ctx, domain.Request{Directory: directory, Role: "summarizer"})
		if err != nil {
			return append(rows, map[string]any{"case": "same_process", "status": diagnosticStatus(err)})
		}
		defer rpc.close()
		first, err, row := call("same_process_seed", full+"\n"+minimal, "summarizer", "", rpc)
		rows = append(rows, row)
		if err == nil {
			_, _, row = call("same_process_thread", minimal, "summarizer", first.Session, rpc)
			rows = append(rows, row)
		}
	}
	return rows
}

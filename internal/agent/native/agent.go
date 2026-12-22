package native

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"kapell/internal/benchtrace"
	"kapell/internal/domain"
	"kapell/internal/workspace"
)

type Loop struct {
	Step     int
	Turns    func() int
	Repairs  func() int
	StateDir string
	Infer    func(context.Context, string, int, string) (domain.Response, error)
	Validate func(context.Context) domain.Result
	Save     func() error
}

func Run(ctx context.Context, t *domain.Task, hooks Loop) (string, string, error) {
	cfg := t.Native.ExecutionConfig(*t.Config.Native)
	state := t.Native
	step := hooks.Step
	turns := hooks.Turns
	if turns == nil {
		turns = func() int { return len(t.Attempts) }
	}
	pruneBodies(hooks.StateDir, time.Now())
	if state.Tools == nil {
		state.Tools = map[string]int{}
	}
	stop := func(reason string) (string, string, error) {
		state.Escalation = workspace.Limit(workspace.Clean(reason), 600)
		if snap, err := workspace.Changes(ctx, t.Worktree, t.Revision, true, t.DirectoryBaseline); err == nil {
			state.FailureDiff = snap.Diff
		}
		return "waiting_for_user", state.Escalation, nil
	}
	repair := func(reason string) bool {
		state.Diagnosis = workspace.Limit(workspace.Clean(reason), 900)
		if state.Repairs >= *cfg.Execution.Repairs ||
			hooks.Repairs != nil && t.Config.Resources.MaxRepairs != nil && hooks.Repairs() >= *t.Config.Resources.MaxRepairs {
			return false
		}
		state.AwaitingRepair = true
		return true
	}
	for ctx.Err() == nil {
		snap, err := workspace.Changes(ctx, t.Worktree, t.Revision, state.Diagnosis != "" || len(state.Requests) > 0, t.DirectoryBaseline)
		if err != nil {
			return "", "", err
		}
		if state.Fingerprint == "" {
			if snap.FileCount != 0 {
				return "failed", "native requires a clean initial worktree", nil
			}
			state.InitialFingerprint, state.Fingerprint = snap.Fingerprint, snap.Fingerprint
		}
		if snap.Fingerprint != state.Fingerprint {
			return "failed", "native worktree changed outside its checkpoint", nil
		}
		if state.Validate {
			t.State = "testing"
			if err := hooks.Save(); err != nil {
				return "", "", err
			}
			state.Tools["run_validation"]++
			endValidation := benchtrace.Start("local_validation")
			result := hooks.Validate(ctx)
			endValidation()
			if ctx.Err() != nil {
				return "", "", ctx.Err()
			}
			t.Results[step+1] = result
			state.ValidationRuns = append(state.ValidationRuns, result)
			if len(t.Attempts) > 0 {
				if result.Fingerprint == state.Fingerprint && (result.Passed || result.CheckFailure == "failed") {
					passed := result.Passed
					t.Attempts[len(t.Attempts)-1].Validation = &passed
				}
			}
			state.Validate = false
			if n := len(state.Diagnostics); n > 0 {
				d := &state.Diagnostics[n-1]
				d.Outcome = "validated"
				if !result.Passed || result.Fingerprint != state.Fingerprint {
					d.Outcome = "validation_failed"
					d.Reason = workspace.Limit(workspace.Clean(result.Text), 900)
				}
			}
			if result.Passed && result.Fingerprint == state.Fingerprint {
				t.Results[step] = domain.Result{Passed: true, Text: state.Summary, Fingerprint: state.Fingerprint}
				return "completed", "native patch validated", nil
			}
			msg := result.Text
			if msg == "" {
				msg = "worktree validation did not pass"
			}
			state.Diagnosis = workspace.Limit(workspace.Clean(msg), 900)
			if result.CheckFailure != "failed" || !repair(msg) {
				return stop("native validation did not pass")
			}
			if err := hooks.Save(); err != nil {
				return "", "", err
			}
			continue
		}
		if turns() >= cfg.Execution.Turns {
			if hooks.Turns != nil {
				return stop("native executor turn limit reached")
			}
			return "waiting_for_budget", "native provider turn budget exhausted", nil
		}
		if hooks.Turns == nil && t.Config.Resources.MaxTurns > 0 && turns() >= t.Config.Resources.MaxTurns {
			return "waiting_for_budget", "provider turn budget exhausted", nil
		}
		endContext := benchtrace.Start("context_preparation")
		r, err := openRepository(ctx, t.Worktree, state.Modified)
		if err != nil {
			return "", "", err
		}
		prompt, err := r.prompt(ctx, t, cfg, snap)
		r.root.Close()
		endContext()
		if err != nil {
			return stop(err.Error())
		}
		prefix := 0
		for prefix < min(len(prompt), len(state.Prompt)) && prompt[prefix] == state.Prompt[prefix] {
			prefix++
		}
		state.SharedPrefixBytes = prefix
		state.Prompt, state.EstimatedInput = prompt, estimate(prompt)
		t.State = "implementing"
		repairing, before := state.AwaitingRepair, turns()
		if repairing {
			state.Repairs++
			state.AwaitingRepair = false
		}
		response, err := hooks.Infer(ctx, prompt, state.EstimatedInput, state.Fingerprint)
		if err != nil && turns() == before {
			if repairing {
				state.Repairs--
				state.AwaitingRepair = true
			}
			return "", "", err
		}
		d := domain.NativeDiagnostic{
			Attempt: max(len(t.Attempts), len(state.Diagnostics)+1), Version: protocolVersion,
			Before: state.Fingerprint, After: state.Fingerprint, Usage: response.Usage, Parse: "not_attempted",
		}
		if responseID.MatchString(response.ID) {
			d.ResponseID = response.ID
		}
		if cfg.Diagnostics.SaveResponseBody {
			d.Body = saveBody(hooks.StateDir, t.ID, d.Attempt, response.Text)
		}
		state.Diagnostics = append(state.Diagnostics, d)
		diagnostic := &state.Diagnostics[len(state.Diagnostics)-1]
		if err != nil {
			diagnostic.Outcome, diagnostic.Reason = "inference_failed", workspace.Limit(workspace.Clean(err.Error()), 600)
			return "", "", errors.Join(err, hooks.Save())
		}
		a, err := Parse(response.Text)
		if a.Version == 0 && a.Action == "apply_patch" {
			diagnostic.Version = 1
		} else if a.Version != 0 {
			diagnostic.Version = a.Version
		}
		for _, op := range a.Edits {
			switch op.Type {
			case "replace_exact", "replace_symbol", "insert_before", "insert_after", "create_file":
				diagnostic.Operations = append(diagnostic.Operations, op.Type)
			default:
				diagnostic.Operations = append(diagnostic.Operations, "invalid")
			}
		}
		if a.Action == "apply_patch" {
			diagnostic.Operations = []string{"unified_diff"}
		}
		if err != nil {
			diagnostic.Parse, diagnostic.Outcome, diagnostic.Reason = "rejected", "parse_failed", err.Error()
			return stop(err.Error())
		}
		diagnostic.Parse, diagnostic.Action, diagnostic.Outcome = "accepted", a.Action, a.Action
		state.Requests = nil
		switch a.Action {
		case "request_context":
			state.Requests = a.Requests
			state.ContextRequests += len(a.Requests)
			benchtrace.Emit("request_context", len(a.Requests))
		case "edit", "apply_patch":
			endEdit := benchtrace.Start("apply_patch")
			err := applyAction(ctx, t, cfg, a, diagnostic, hooks.Save)
			endEdit()
			if err != nil {
				diagnostic.Outcome, diagnostic.Reason = "edit_rejected", workspace.Limit(workspace.Clean(err.Error()), 900)
				if ctx.Err() != nil {
					return "", "", errors.Join(ctx.Err(), hooks.Save())
				}
				canRepair := repair(err.Error())
				benchtrace.Emit("patch_failure", state.Diagnosis)
				if !canRepair {
					return stop("native edit could not be applied")
				}
			} else {
				continue // applyAction checkpointed the validated batch for local checks
			}
		case "escalate":
			return stop(a.Reason)
		case "complete":
			state.Summary = workspace.Limit(workspace.Clean(a.Summary), 1600)
			return stop("native returned an explanation without a validated edit")
		}
		if err := hooks.Save(); err != nil {
			return "", "", err
		}
	}
	return "", "", ctx.Err()
}

func applyAction(ctx context.Context, t *domain.Task, cfg domain.NativeConfig, a Action, d *domain.NativeDiagnostic, save func() error) error {
	state := t.Native
	r, err := openRepository(ctx, t.Worktree, state.Modified)
	if err != nil {
		return err
	}
	defer r.root.Close()
	var files []fileEdit
	if a.Action == "edit" {
		state.Tools["edit"]++
		files, err = r.planEdits(ctx, a.Edits, state.Modified, cfg.Execution.Files, t.SelfHosting)
	} else {
		state.Tools["apply_patch"]++
		files, err = r.planPatch(ctx, a.Patch, state.Modified, cfg.Execution.Files, t.SelfHosting)
	}
	if err != nil {
		return err
	}
	raw := slices.Clone(files)
	if files, err = formatEdits(files); err != nil {
		return err
	}
	record := &domain.Normalization{OriginalFingerprint: state.Fingerprint}
	if record.OriginalDiff, err = stagedDiff(ctx, raw); err != nil {
		return err
	}
	for _, final := range files {
		for _, original := range raw {
			if final.name == original.name && final.text != original.text {
				record.FormattedFiles = append(record.FormattedFiles, final.name)
			}
		}
	}

	var base workspace.Snapshot
	verify := func() error {
		snap, err := workspace.Changes(ctx, t.Worktree, t.Revision, false, t.DirectoryBaseline)
		if err != nil {
			return err
		}
		if snap.Fingerprint != state.Fingerprint {
			return errors.New("worktree changed since context was collected")
		}
		base = snap
		return nil
	}
	return r.publish(ctx, files, verify, func() error {
		if err := workspace.CheckDiff(ctx, t.Worktree, t.Revision); err != nil {
			return err
		}
		snap, err := workspace.Changes(ctx, t.Worktree, t.Revision, true, t.DirectoryBaseline)
		if err != nil {
			return err
		}
		touched := func(name string) bool {
			return slices.ContainsFunc(files, func(f fileEdit) bool { return f.name == name })
		}
		if base.FileCount-len(base.Files) != snap.FileCount-len(snap.Files) {
			return errors.New("an unexpected protected worktree path changed")
		}
		for _, name := range append(slices.Clone(snap.Files), base.Files...) {
			if !touched(name) && (base.Digests[name] != snap.Digests[name] ||
				slices.Contains(base.Files, name) != slices.Contains(snap.Files, name)) {
				return fmt.Errorf("unexpected worktree change outside the edit batch: %s", name)
			}
		}
		oldState := *state
		record.NormalizedDiff, record.Fingerprint = snap.Diff, snap.Fingerprint
		state.Normalization = record
		state.Modified = slices.Clone(state.Modified)
		for _, f := range files {
			if !slices.Contains(state.Modified, f.name) {
				state.Modified = append(state.Modified, f.name)
			}
		}
		state.Fingerprint, state.Validate = snap.Fingerprint, true
		state.Summary = workspace.Limit(workspace.Clean(a.Summary), 1600)
		state.Diagnosis = ""
		d.After, d.Outcome = snap.Fingerprint, "applied"
		if err := save(); err != nil {
			*state = oldState
			d.After = d.Before
			return err
		}
		return nil
	})
}

func (r *repository) prompt(ctx context.Context, t *domain.Task, cfg domain.NativeConfig, snap workspace.Snapshot) (string, error) {
	s := t.Native
	s.ContextDecisions, s.PromptBudget = nil, nil
	var fragments []fragment
	prompt := instructions + "\n\nObjective:\n" + workspace.Clean(t.Handoff.Objective)
	// Reserve the latest diagnostic, but put it after the reusable source
	// context so a changing diagnostic does not invalidate the stable prefix.
	suffix := ""
	if s.Diagnosis != "" {
		suffix = "\n\nValidation or edit diagnostic:\n" + s.Diagnosis
	}
	if estimate(prompt+suffix) > cfg.Context.Max {
		return "", errors.New("native context policy cannot fit the instructions, objective and diagnostics")
	}
	if len(t.Handoff.Conversation) > 0 {
		history, err := json.Marshal(t.Handoff.Conversation)
		if err != nil {
			return "", err
		}
		fragments = append(fragments, fragment{text: string(history), reason: "prior conversation"})
	}
	for _, name := range []string{"AGENTS.md", "CONTRIBUTING.md"} {
		if text, err := r.read(name); err == nil {
			fragments = append(fragments, fragment{path: name, text: workspace.Clean(text), required: true, reason: "repository instructions"})
		}
	}
	s.Tools["list_files"]++
	s.Tools["search_text"]++
	selection, selectionErr := workspace.SelectContext(ctx, r.dir, workspace.ContextQuery{Objective: t.Handoff.Objective, MaxFiles: 64})
	graph, notes, textTarget := r.textContext(selection, t.Handoff.Objective)
	if !textTarget {
		graph, notes = r.graphContext(ctx, t.Handoff.Objective, selection, selectionErr)
	}
	s.ContextDecisions = notes
	if len(graph) == 0 && len(notes) == 0 {
		graph = r.initial(ctx, t.Handoff.Objective, snap)
	}
	for _, f := range graph {
		if f.required || len(s.Requests) == 0 {
			fragments = append(fragments, f)
		}
	}
	// Reconstruct previously requested evidence only for the same worktree
	// fingerprint. A new edit invalidates old observations.
	var delivered []domain.NativeRequest
	if s.DeliveredFingerprint == snap.Fingerprint {
		delivered = slices.Clone(s.Delivered)
	}
	added := 0
	for _, req := range s.Requests {
		key := fmt.Sprintf("%s:%s:%q:%q:%q", snap.Fingerprint, req.Type, req.Path, req.Symbol, req.Query)
		if slices.Contains(s.Seen, key) || slices.Contains(delivered, req) {
			continue
		}
		delivered = append(delivered, req)
		s.Seen = append(s.Seen, key)
		added++
	}
	if len(s.Requests) > 0 && added == 0 {
		return "", errors.New("native requested only previously delivered context")
	}
	for _, req := range delivered {
		if req.Type == "git_diff" && !fitsDiff(s, cfg.Context.Files) {
			return "", errors.New("native diff exceeds the remaining file budget")
		}
		f, err := r.tool(ctx, req, snap)
		if err != nil {
			f = fragment{path: req.Path, symbol: req.Symbol, text: err.Error()}
		}
		f.reason, f.required = "requested "+req.Type, true
		s.Tools[req.Type]++
		if f.fingerprint != "" && slices.ContainsFunc(fragments, func(existing fragment) bool {
			return existing.path == f.path && existing.fingerprint == f.fingerprint &&
				(existing.text == f.text || (existing.symbol != "" && existing.symbol == f.symbol && !existing.signature))
		}) {
			f = fragment{text: "Requested declaration is already present in the mandatory context.", reason: f.reason, required: true}
		}
		if f.fingerprint == "" {
			f.text = workspace.Limit(workspace.Clean(f.text), 2400)
		}
		fragments = append(fragments, f)
	}
	if s.Diagnosis != "" && snap.Diff != "" && fitsDiff(s, cfg.Context.Files) && !slices.ContainsFunc(delivered, func(req domain.NativeRequest) bool { return req.Type == "git_diff" }) {
		fragments = append(fragments, fragment{path: "git diff", text: workspace.Limit(snap.Diff, 1900), reason: "previous changes"})
	}
	endAssembly := benchtrace.Start("assemble_context")
	defer endAssembly()
	defer func() { benchtrace.Emit("context_decisions", s.ContextDecisions) }()
	slices.SortStableFunc(fragments, func(a, b fragment) int {
		if a.required == b.required {
			return 0
		}
		if a.required {
			return -1
		}
		return 1
	})
	var sent []fragment
	fingerprints, requiredFingerprints := map[string]bool{}, map[string]bool{}
	var requiredPrompt strings.Builder
	requiredPrompt.WriteString(prompt)
	files := slices.Clone(s.Files)

	var blocking string
	for _, d := range s.ContextDecisions {
		if d.Required && blocking == "" {
			blocking = d.Reason + ": " + d.Path + " " + d.Symbol
		}
	}
	for _, f := range fragments {
		if ctx.Err() != nil {
			return "", ctx.Err()
		}
		reason := f.reason
		if reason == "" {
			reason = "related search result"
		}
		decision := domain.NativeContextDecision{Path: f.path, Symbol: f.symbol, Required: f.required, Reason: reason, Bytes: len(f.text)}
		newFile := f.path != "" && f.path != "git diff" && !slices.Contains(files, f.path)
		render := func(printed bool) string {
			label := f.path
			if f.fingerprint != "" && !f.signature && !printed {
				label += " [sha256 " + f.fingerprint + "]"
			}
			return "\n\nRepository data " + label + ":\n" + f.text
		}
		addition := render(fingerprints[f.path])
		if f.required {
			requiredPrompt.WriteString(render(requiredFingerprints[f.path]))
			if f.fingerprint != "" && !f.signature {
				requiredFingerprints[f.path] = true
			}
		}
		limit := cfg.Context.Target
		if f.required {
			limit = cfg.Context.Max
		}
		switch {
		case f.fingerprint != "" && !exactEvidence(f.text):
			decision.Reason += " — sensitive text cannot be sent as exact evidence"
		case newFile && len(files) >= cfg.Context.Files:
			decision.Reason += " — file budget"
		case estimate(prompt+addition+suffix) > limit:
			decision.Reason += " — input budget"
		default:
			decision.Included = true
			prompt += addition
			if f.fingerprint != "" && !f.signature {
				fingerprints[f.path] = true
			}
			if newFile {
				files = append(files, f.path)
			}
			if benchtrace.Enabled {
				sent = append(sent, f)
			}
		}
		s.ContextDecisions = append(s.ContextDecisions, decision)
		if decision.Required && !decision.Included && blocking == "" {
			blocking = fmt.Sprintf("%s %s: %s", f.path, f.symbol, decision.Reason)
		}
	}
	prompt += suffix
	budget := promptBudget(prompt, estimate(requiredPrompt.String()+suffix))
	s.PromptBudget = &budget
	if benchtrace.Enabled {
		r.reportContext(prompt, sent)
	}
	if blocking != "" {
		return "", fmt.Errorf("required native context unavailable (%s); expand within policy or hand off to Codex", strings.TrimSpace(blocking))
	}
	if len(files) == 0 && len(s.Requests) == 0 && len(r.files) == 0 {
		return "", errors.New("no regular tracked source files for native context")
	}
	s.Files = files
	s.Delivered, s.DeliveredFingerprint = delivered, snap.Fingerprint
	s.Requests = nil
	return prompt, nil
}

func fitsDiff(s *domain.NativeState, budget int) bool {
	files := append(slices.Clone(s.Files), s.Modified...)
	slices.Sort(files)
	return len(slices.Compact(files)) <= budget
}

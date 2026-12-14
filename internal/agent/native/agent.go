package native

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"

	"kapell/internal/domain"
	"kapell/internal/workspace"
)

type Loop struct {
	Infer    func(context.Context, string, int, string) (domain.Response, error)
	Validate func(context.Context) domain.Result
	Save     func() error
}

func Run(ctx context.Context, t *domain.Task, hooks Loop) (string, string, error) {
	cfg := t.Config.Native.Defaults()
	state := t.Native
	snippetCache := workspace.SnippetCache{}
	if state.Tools == nil {
		state.Tools = map[string]int{}
	}
	stop := func(reason string) (string, string, error) {
		state.Escalation = workspace.Limit(workspace.Clean(reason), 600)
		return "waiting_for_user", state.Escalation, nil
	}
	repair := func(reason string) bool {
		state.Diagnosis = workspace.Limit(workspace.Clean(reason), 900)
		if state.Repairs >= *cfg.Execution.Repairs {
			return false
		}
		state.AwaitingRepair = true
		return true
	}
	for ctx.Err() == nil {
		snap, err := workspace.Changes(ctx, t.Worktree, t.Revision, state.Diagnosis != "" || len(state.Requests) > 0)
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
			result := hooks.Validate(ctx)
			if ctx.Err() != nil {
				return "", "", ctx.Err()
			}
			t.Results[1] = result
			state.ValidationRuns = append(state.ValidationRuns, result)
			if len(t.Attempts) > 0 {
				t.Attempts[len(t.Attempts)-1].Validation = &result.Passed
			}
			state.Validate = false
			if result.Passed && result.Fingerprint == state.Fingerprint {
				t.Results[0] = domain.Result{Passed: true, Text: state.Summary, Fingerprint: state.Fingerprint}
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
		if len(t.Attempts) >= min(cfg.Execution.Turns, t.Config.Resources.MaxTurns) {
			return "waiting_for_budget", "native provider turn budget exhausted", nil
		}
		r, err := openRepository(ctx, t.Worktree, state.Modified)
		if err != nil {
			return "", "", err
		}
		r.cache = snippetCache
		prompt, err := r.prompt(ctx, t, cfg, snap)
		r.root.Close()
		if err != nil {
			return stop(err.Error())
		}
		state.Prompt, state.EstimatedInput = prompt, estimate(prompt)
		t.State = "implementing"
		if state.AwaitingRepair {
			state.Repairs++
			state.AwaitingRepair = false
		}
		response, err := hooks.Infer(ctx, prompt, state.EstimatedInput, state.Fingerprint)
		if err != nil {
			return "", "", err
		}
		a, err := Parse(response.Text)
		if err != nil {
			return stop(err.Error())
		}
		state.Requests = nil
		switch a.Action {
		case "request_context":
			state.Requests = a.Requests
		case "apply_patch":
			r, err := openRepository(ctx, t.Worktree, state.Modified)
			if err != nil {
				return "", "", err
			}
			state.Tools["apply_patch"]++
			paths, err := r.apply(ctx, t.Revision, state.Fingerprint, a.Patch, state.Modified, cfg.Execution.Files, t.SelfHosting)
			r.root.Close()
			if err != nil {
				if ctx.Err() != nil {
					return "", "", ctx.Err()
				}
				if !repair(err.Error()) {
					return stop("native patch could not be applied")
				}
				break
			}
			next, err := workspace.Changes(ctx, t.Worktree, t.Revision, false)
			if err != nil {
				return "", "", err
			}
			if next.Fingerprint == state.Fingerprint {
				return stop("native patch produced no change")
			}
			for _, name := range paths {
				if !slices.Contains(state.Modified, name) {
					state.Modified = append(state.Modified, name)
				}
			}
			state.Fingerprint, state.Validate = next.Fingerprint, true
			state.Summary = workspace.Limit(workspace.Clean(a.Summary), 1600)
			state.Diagnosis = ""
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

func (r *repository) prompt(ctx context.Context, t *domain.Task, cfg domain.NativeConfig, snap workspace.Snapshot) (string, error) {
	s := t.Native
	var fragments []fragment
	prompt := instructions + "\n\nObjective:\n" + workspace.Clean(t.Handoff.Objective)
	if s.Diagnosis != "" {
		prompt += "\n\nValidation or patch diagnostic:\n" + s.Diagnosis
		if snap.Diff != "" && fitsDiff(s, cfg.Context.Files) {
			fragments = append(fragments, fragment{"git diff", workspace.Limit(snap.Diff, 1900), false})
		}
	}
	if estimate(prompt) > cfg.Context.Max {
		return "", errors.New("native context policy cannot fit the instructions, objective and diagnostics")
	}
	if len(s.Requests) > 0 {
		for _, req := range s.Requests {
			key := fmt.Sprintf("%s:%s:%q:%q:%q", snap.Fingerprint, req.Type, req.Path, req.Symbol, req.Query)
			if slices.Contains(s.Seen, key) {
				continue
			}
			if req.Type == "git_diff" && !fitsDiff(s, cfg.Context.Files) {
				return "", errors.New("native diff exceeds the remaining file budget")
			}
			f, err := r.tool(ctx, req, snap)
			if err != nil {
				f = fragment{"", err.Error(), false}
			}
			s.Seen = append(s.Seen, key)
			s.Tools[req.Type]++
			f.text = workspace.Limit(workspace.Clean(f.text), 2400)
			fragments = append(fragments, f)
		}
		if len(fragments) == 0 {
			return "", errors.New("native requested only previously delivered context")
		}
	} else if s.Diagnosis == "" || len(s.Modified) == 0 {
		s.Tools["list_files"]++
		s.Tools["search_text"]++
		fragments = append(fragments, r.initial(ctx, t.Handoff.Objective, t.Revision, snap)...)
	}
	for _, f := range fragments {
		if ctx.Err() != nil {
			return "", ctx.Err()
		}
		newFile := f.path != "" && f.path != "git diff" && !slices.Contains(s.Files, f.path)
		if newFile && len(s.Files) >= cfg.Context.Files {
			if f.required {
				return "", errors.New("native file budget cannot fit required context")
			}
			continue
		}
		addition := "\n\nRepository data " + f.path + ":\n" + f.text
		mandatory := f.required
		limit := cfg.Context.Target
		if mandatory || len(s.Requests) > 0 || s.Diagnosis != "" {
			limit = cfg.Context.Max
		}
		if estimate(prompt+addition) > limit {
			if mandatory {
				return "", errors.New("native context budget cannot fit repository constraints")
			}
			continue
		}
		prompt += addition
		if newFile {
			s.Files = append(s.Files, f.path)
		}
		if f.path == "git diff" {
			for _, name := range s.Modified {
				if !slices.Contains(s.Files, name) {
					s.Files = append(s.Files, name)
				}
			}
		}
	}
	if len(s.Requests) > 0 && !strings.Contains(prompt, "Repository data ") {
		return "", errors.New("native context requests exceed the remaining context budget")
	}
	if len(s.Files) == 0 && len(s.Requests) == 0 && len(r.files) == 0 {
		return "", errors.New("no regular tracked source files for native context")
	}
	return prompt, nil
}

func fitsDiff(s *domain.NativeState, budget int) bool {
	files := append(slices.Clone(s.Files), s.Modified...)
	slices.Sort(files)
	return len(slices.Compact(files)) <= budget
}

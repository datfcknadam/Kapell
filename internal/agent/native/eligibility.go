package native

import (
	"context"
	"fmt"
	"strings"

	"kapell/internal/domain"
	"kapell/internal/workspace"
)

// Probe builds the same mandatory context as inference against a pinned detached
// tree. It returns decisions and resource estimates only.
func Probe(ctx context.Context, tree, revision, objective string, cfg domain.NativeConfig, self bool) domain.NativeEligibility {
	result := domain.NativeEligibility{Capabilities: []string{"tracked text source", "structured local edits", "configured local validation"}}
	r, err := openRepository(ctx, tree, nil)
	if err != nil {
		result.Reasons = append(result.Reasons, "cannot inspect tracked source")
		return result
	}
	defer r.root.Close()
	state := &domain.NativeState{Tools: map[string]int{}}
	t := &domain.Task{Revision: revision, Worktree: tree, Native: state, Handoff: domain.Handoff{Objective: objective}}
	_, err = r.prompt(ctx, t, cfg, workspace.Snapshot{})
	result.Budget = state.PromptBudget
	if err != nil {
		result.Reasons = append(result.Reasons, fmt.Sprintf("required context: %v", err))
	}
	seenFiles := map[string]bool{}
	targetFiles := map[string]bool{}
	for _, d := range state.ContextDecisions {
		if !d.Required {
			continue
		}
		if d.Reason == "target declaration" || strings.HasPrefix(d.Reason, "target declaration —") ||
			d.Reason == "target file" || strings.HasPrefix(d.Reason, "target file —") {
			target := d.Path
			if d.Symbol != "" {
				target += ":" + d.Symbol
			}
			result.Targets = append(result.Targets, target)
			if !targetFiles[d.Path] && !editable(d.Path, self) {
				result.Reasons = append(result.Reasons, "target is protected: "+d.Path)
			}
			targetFiles[d.Path] = true
		}
		if d.Path != "" && d.Included && !seenFiles[d.Path] {
			result.Files = append(result.Files, d.Path)
			seenFiles[d.Path] = true
		}
	}
	if len(result.Targets) == 0 {
		result.Reasons = append(result.Reasons, "no unambiguous editable target found")
	}
	if len(targetFiles) > cfg.Execution.Files {
		result.Reasons = append(result.Reasons, "target files exceed native changed-file budget")
	}
	result.ContextComplete = err == nil && len(result.Targets) != 0
	result.Eligible = len(result.Reasons) == 0
	return result
}

func EditablePath(name string, self bool) bool { return editable(name, self) }

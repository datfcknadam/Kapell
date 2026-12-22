package workflow

import (
	"context"
	"os"
	"path/filepath"
	"slices"
	"time"

	"kapell/internal/classify"
	"kapell/internal/domain"
	"kapell/internal/workspace"
)

const generalAgentKind = domain.KindAgentRequest

// The project directory must be selected independently of the model. In an
// unbound home/root conversation, uncertainty cannot trigger a project copy.
func selectedProject(project string, previous *domain.Task) bool {
	if previous != nil && previous.Worktree != "" {
		return true
	}
	if project == "" {
		return false
	}
	root, err := filepath.Abs(project)
	if err != nil {
		return false
	}
	if resolved, err := filepath.EvalSymlinks(root); err == nil {
		root = resolved
	}
	home, _ := os.UserHomeDir()
	if resolved, err := filepath.EvalSymlinks(home); err == nil {
		home = resolved
	}
	return root != home && filepath.Dir(root) != root
}

func actionForTurn(turn domain.Turn) domain.TaskAction {
	if isSemanticRoute(turn.Classification) && turn.Kind == "text" {
		action := turn.Classification.ResolvedAction
		if action == domain.ActionEdit || action == domain.ActionInspect || action == domain.ActionVerify || action == domain.ActionReview {
			return action
		}
	}
	switch turn.Kind {
	case domain.KindLargestFile:
		return domain.ActionLargestFile
	case localChecksKind:
		return domain.ActionVerify
	case repositorySearchKind, "architecture", "research", "planning":
		return domain.ActionInspect
	case "code_review":
		return domain.ActionReview
	case "classification":
		return domain.ActionClassify
	case "summarization":
		return domain.ActionSummarize
	case "text":
		return domain.ActionAnswer
	case generalAgentKind:
		if turn.Classification != nil && turn.Classification.ResolvedAction != "" {
			return turn.Classification.ResolvedAction
		}
		return domain.ActionUnknown
	}
	if turn.Mode == domain.ExecutionDirect || turn.Mode == domain.ExecutionDeep || turn.Mode == domain.ExecutionNative {
		return domain.ActionEdit
	}
	return domain.ActionAnswer
}

func semanticContext(project, objective string, previous *domain.Task, enabled bool) classify.ClassificationContext {
	input := classify.ClassificationContext{Objective: objective, BoundProject: selectedProject(project, previous)}
	if previous == nil || !enabled {
		return input
	}
	latestCheck := latestWorkspaceCheck(previous, len(previous.Config.Workflow))
	// Always include the latest project verification even if newer turns were
	// conversational. Three other recent turns are enough to ground references.
	for i := len(previous.Turns) - 1; i >= 0; i-- {
		turn := previous.Turns[i]
		end := len(previous.Config.Workflow)
		state := previous.State
		if i+1 < len(previous.Turns) {
			end, state = previous.Turns[i+1].Start, turn.State
		}
		ownsCheck := latestCheck >= turn.Start && latestCheck < end
		if len(input.Operations) >= 3 && !ownsCheck {
			continue
		}
		op := classify.Operation{Turn: i + 1, Action: actionForTurn(turn), State: state, Objective: turn.Objective}
		for step := end - 1; step >= turn.Start; step-- {
			if r, ok := previous.Results[step]; ok && !r.Skipped && r.Text != "" {
				if turn.Kind == generalAgentKind && !previous.Config.Workflow[step].Writes() {
					continue
				}
				op.Result = DisplayText(r.Text)
				if r.CompletionStatus != "" && r.CompletionStatus != "completed" {
					op.Result = "Outstanding: " + r.CompletionDetail + "\n" + op.Result
				}
				break
			}
		}
		if ownsCheck {
			result := previous.Results[latestCheck]
			op.Check = "failed"
			if result.Passed {
				op.Check = "passed"
			} else if result.CheckFailure == "unavailable" {
				op.Check = "unavailable"
			}
		}
		if ownsCheck && op.Check != "passed" {
			input.Operations = append([]classify.Operation{op}, input.Operations...)
		} else {
			input.Operations = append(input.Operations, op)
		}
	}
	return input
}

func semanticAction(p domain.TaskProfile, previous *domain.Task) domain.TaskAction {
	if p.Action != domain.ActionRepeat && p.Action != domain.ActionContinue {
		return p.Action
	}
	if previous == nil || p.TargetTurn <= 0 || p.TargetTurn > len(previous.Turns) {
		return domain.ActionUnknown
	}
	turn := previous.Turns[p.TargetTurn-1]
	action := actionForTurn(turn)
	if p.Action == domain.ActionRepeat && action == domain.ActionEdit {
		end := len(previous.Config.Workflow)
		if p.TargetTurn < len(previous.Turns) {
			end = previous.Turns[p.TargetTurn].Start
		}
		check := latestWorkspaceCheck(previous, len(previous.Config.Workflow))
		if check >= turn.Start && check < end && !previous.Results[check].Passed {
			return domain.ActionVerify
		}
	}
	return action
}

func semanticKind(p domain.TaskProfile, previous *domain.Task, project bool) (string, int) {
	action := semanticAction(p, previous)
	if !project && (action == domain.ActionInspect || action == domain.ActionReview || action == domain.ActionEdit || action == domain.ActionVerify) {
		return "text", 1
	}
	switch action {
	case domain.ActionAnswer:
		return "text", 1
	case domain.ActionClassify:
		return "classification", 1
	case domain.ActionSummarize:
		return "summarization", 1
	case domain.ActionInspect:
		return repositorySearchKind, 1
	case domain.ActionReview:
		return "code_review", 2
	case domain.ActionVerify:
		return localChecksKind, 1
	case domain.ActionLargestFile:
		return domain.KindLargestFile, 1
	case domain.ActionEdit:
		complexity := 1
		if p.Risk == "high" || p.Scope == domain.ScopeMultiModule {
			complexity = 3
		} else if p.Complexity == domain.ComplexityMedium || p.Complexity == domain.ComplexityHigh || p.Complexity == domain.ComplexityExtreme {
			complexity = 2
		}
		return "code_editing", complexity
	default:
		if project {
			return generalAgentKind, 1
		}
		return "text", 1
	}
}

func isSemanticRoute(record *domain.Classification) bool {
	return record != nil && (record.Source == "semantic" || record.Source == "semantic_fallback")
}

func (e Engine) classifySemanticTurn(ctx context.Context, cfg domain.Config, models ModelOverride, objective, taskID, project string, previous *domain.Task, started time.Time) (string, int, *domain.Classification, error) {
	settings := cfg.Routing.Classifier.WithDefaults()
	input := semanticContext(project, objective, previous, *settings.WithContext)
	record := &domain.Classification{Source: "semantic_fallback", Profile: domain.TaskProfile{Action: domain.ActionUnknown, Intent: domain.IntentUnknown}}
	result := func(err error) (string, int, *domain.Classification, error) {
		record.ResolvedAction = semanticAction(record.Profile, previous)
		kind, complexity := semanticKind(record.Profile, previous, input.BoundProject)
		return kind, complexity, record, err
	}
	switch cfg.Execution {
	case domain.ExecutionFast:
		record.Profile.Action = domain.ActionAnswer
	case domain.ExecutionLocal:
		record.Profile.Action = domain.ActionVerify
	case domain.ExecutionNative, domain.ExecutionDeep:
		record.Profile.Action = domain.ActionEdit
	}
	if record.Profile.Action != domain.ActionUnknown {
		record.Reason = "explicit_execution_mode"
		return result(nil)
	}
	switch {
	case models.PlanOnly:
		record.Reason = "offline_preparation"
	case domain.IsAstra(models.ChatGPT) || domain.IsAstra(models.Codex):
		record.Reason = "model_policy"
	case cfg.Resources.MaxTurns == 1:
		record.Reason = "reserved_execution_turn"
	case !cfg.Resources.AllowsTransport("responses"):
		record.Reason = "transport_excluded"
	default:
		profile, ok, err := e.inferTaskProfile(ctx, cfg, settings, taskID, started, input, record, true)
		if ok {
			record.Source, record.Profile, record.Reason = "semantic", profile, "classified_action"
		}
		return result(err)
	}
	return result(nil)
}

// Explicit workflows already specify the operation and do not need language
// recognition to pick an executor.
func configuredWorkflowKind(steps []domain.Step) string {
	if slices.ContainsFunc(steps, domain.Step.Writes) {
		return "code_editing"
	}
	for _, step := range steps {
		switch step.Role {
		case "tester":
			return localChecksKind
		case "reviewer":
			return "code_review"
		case "summarizer":
			return "summarization"
		}
	}
	return repositorySearchKind
}

func semanticObjective(request string, previous *domain.Task, record *domain.Classification) string {
	if !isSemanticRoute(record) || previous == nil {
		return request
	}
	p := record.Profile
	if p.TargetTurn > 0 && p.TargetTurn <= len(previous.Turns) {
		return request + "\nReferenced previous request: " + workspace.Limit(workspace.Clean(previous.Turns[p.TargetTurn-1].Objective), 1000)
	}
	return request
}

// A text-only executor can explicitly report a capability mismatch. This is a
// model-to-orchestrator protocol, never a match against the user's wording.
const semanticHandoffMarker = "KAPELL_TOOL_HANDOFF"
const semanticHandoffInstruction = "If the current user request requires actual filesystem access, command execution or project changes that this text executor cannot perform, end the response with the standalone line " + semanticHandoffMarker + ". Use this only for an action the user actually requests. For ordinary explanations, answer directly.\n"

func semanticTextAnalyst(t *domain.Task, step domain.Step) bool {
	turn := currentTurn(t)
	return turn != nil && isSemanticRoute(turn.Classification) && turn.Classification.Reason != "explicit_execution_mode" && step.Role == "analyst" && t.Config.Providers[step.Provider].Kind == chatGPTPlan
}

func (e Engine) expandSemanticHandoff(ctx context.Context, t *domain.Task) (bool, error) {
	turn := currentTurn(t)
	if turn == nil || !isSemanticRoute(turn.Classification) || turn.Mode != domain.ExecutionFast || len(t.Config.Workflow) != turn.Start+1 || !t.Results[turn.Start].ToolHandoff {
		return false, nil
	}
	if selectedProject(t.RepoHint, t) {
		if t.Worktree == "" {
			root, revision, err := workspace.LocateProject(ctx, t.RepoHint)
			if err != nil {
				return false, err
			}
			self, err := workspace.IsKapell(ctx, root, revision)
			if err != nil {
				return false, err
			}
			t.Repo, t.Revision, t.Worktree, t.SelfHosting = root, revision, filepath.Join(e.Dir, "worktrees", t.ID), self
			e.bindWorkspace(t)
		}
		if err := e.prepareWorkspace(ctx, t); err != nil {
			return false, err
		}
		if t.SelfHosting {
			if err := workspace.SelfChanges(ctx, t.Worktree, t.Revision); err != nil {
				return false, err
			}
		}
		turn.Kind, turn.Mode, turn.ScopeCheck = generalAgentKind, domain.ExecutionDirect, true
		t.Kind = generalAgentKind
		steps := executionSteps(turn.Mode, turn.Kind, false, ModelOverride{Codex: turn.WriteModel})
		t.Config.Workflow = append(t.Config.Workflow, steps...)
	} else {
		// With no selected project the tool-capable executor remains read-only.
		t.Config.Workflow = append(t.Config.Workflow, domain.Step{Role: "analyst", Provider: "codex", Model: turn.WriteModel, Attempts: 1})
	}
	turn.Classification.ResolvedAction = domain.ActionUnknown
	turn.Reason = "text executor reported missing tools"
	e.escalation(t, turn.Start+1, turn.Reason)
	return true, nil
}

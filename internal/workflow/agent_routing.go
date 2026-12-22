package workflow

import (
	"context"
	"slices"
	"strings"
	"time"

	"kapell/internal/classify"
	"kapell/internal/domain"
	"kapell/internal/router"
	"kapell/internal/workspace"
)

// Routing only estimates the resources an executor needs. The project agent
// remains responsible for interpreting and completing the original request.
func agentComplexity(profile domain.TaskProfile) int {
	if profile.Risk == "high" || profile.Scope == domain.ScopeMultiModule ||
		profile.Complexity == domain.ComplexityHigh || profile.Complexity == domain.ComplexityExtreme ||
		profile.Scope == domain.ScopeRepository && profile.Intent != domain.IntentOperations &&
			(profile.RequiresEdit || profile.Intent == domain.IntentArchitecture || profile.Action == domain.ActionReview) {
		return 3
	}
	if profile.Complexity == domain.ComplexityMedium || profile.Complexity == domain.ComplexityUnknown ||
		profile.Scope == domain.ScopeMultiFile || profile.Intent == domain.IntentArchitecture {
		return 2
	}
	return 1
}

// Only recognize literal, routine commands here. Natural-language requests
// still get a semantic assessment, especially when they describe several tasks.
func routineGitCommand(objective string) bool {
	args := strings.Fields(objective)
	if len(args) < 2 || len(args) > 4 || args[0] != "git" || strings.ContainsAny(objective, "\n\r;|&<>$`\"'()") {
		return false
	}
	if !slices.Contains([]string{"status", "diff", "log", "fetch", "pull", "push"}, args[1]) {
		return false
	}
	for _, arg := range args[2:] {
		if strings.HasPrefix(arg, "-") || strings.ContainsAny(arg, "+:*?\\") {
			return false
		}
	}
	return true
}

// Bound the routing prompt independently of the executor prompt. Preserve
// both ends of a long pasted log or specification, including trailing requests.
func agentRoutingExcerpt(objective string) string {
	const half = 500
	if len(objective) <= half*2 {
		return objective
	}
	return workspace.Limit(objective, half) + "\n[omitted middle of request]\n" + strings.ToValidUTF8(objective[len(objective)-half:], "")
}

func (e Engine) classifyAgentTurn(ctx context.Context, cfg domain.Config, models ModelOverride, objective, taskID, project string, previous *domain.Task, started time.Time) (string, int, *domain.Classification, error) {
	kind, _ := localIntent(objective)
	if kind == domain.KindLargestFile {
		return kind, 1, nil, nil
	}
	if router.StandaloneText(objective) || routineGitCommand(objective) || kind == localChecksKind {
		profile := domain.TaskProfile{Complexity: domain.ComplexityLow, Scope: domain.ScopeNone, Risk: "low", Intent: domain.IntentConversation, Action: domain.ActionAnswer}
		if kind == localChecksKind {
			profile.Intent, profile.Action, profile.Scope = domain.IntentTesting, domain.ActionVerify, domain.ScopeRepository
		} else if routineGitCommand(objective) {
			profile.Intent, profile.Action, profile.Scope = domain.IntentOperations, domain.ActionUnknown, domain.ScopeRepository
		}
		return generalAgentKind, 1, &domain.Classification{Source: "agent_local", Reason: "routine_request", Profile: profile, ResolvedAction: profile.Action}, nil
	}
	if previous != nil && previous.State != "completed" && (continuationReply(objective) || retryReply(objective)) {
		if last := currentTurn(previous); last != nil && last.Classification != nil {
			profile := last.Classification.Profile
			profile.Action, profile.TargetTurn = domain.ActionContinue, len(previous.Turns)
			complexity := min(3, max(previous.Complexity, agentComplexity(profile))+agentStalledAttempts(previous, len(previous.Config.Workflow)))
			return generalAgentKind, complexity, &domain.Classification{Source: "semantic_fallback", Profile: profile, ResolvedAction: last.Classification.ResolvedAction, Reason: "unfinished_request"}, nil
		}
	}
	// Use the existing local classifier as a fallback, never as a decision
	// about whether the agent may edit, inspect or execute a command.
	local, _ := (classify.HeuristicClassifier{}).Classify(ctx, classify.ClassificationContext{Objective: objective})
	fallback := agentComplexity(local)
	if fallback == 1 && (local.RequiresEdit || local.Intent == domain.IntentUnknown) {
		fallback = 2
	}
	settings := cfg.Routing.Classifier.WithDefaults()
	if settings.Mode == "" || settings.Mode == "off" || settings.Mode == "heuristic" ||
		cfg.AgentEffort != "" && (cfg.AgentModel != "" || models.Codex != "") {
		return generalAgentKind, fallback, &domain.Classification{Source: "agent_local", Profile: local, Reason: "local_effort_estimate"}, nil
	}
	cfg.Routing.Classifier.Mode = "semantic"
	_, _, record, err := e.classifySemanticTurn(ctx, cfg, models, agentRoutingExcerpt(objective), taskID, project, previous, started)
	if err != nil {
		return generalAgentKind, fallback, record, err
	}
	if record.Source != "semantic" {
		return generalAgentKind, max(2, fallback), record, nil
	}
	complexity := agentComplexity(record.Profile)
	if record.Profile.Action == domain.ActionUnknown {
		complexity = max(2, complexity, fallback)
	}
	if previous != nil && record.Profile.Action == domain.ActionContinue && record.Profile.TargetTurn == len(previous.Turns) && previous.State != "completed" {
		complexity = max(complexity, min(3, previous.Complexity+agentStalledAttempts(previous, len(previous.Config.Workflow))))
	}
	return generalAgentKind, complexity, record, nil
}

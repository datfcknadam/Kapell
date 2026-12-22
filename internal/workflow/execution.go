package workflow

import (
	"context"
	"fmt"
	"path"
	"regexp"
	"slices"
	"strings"

	"kapell/internal/domain"
	"kapell/internal/router"
	"kapell/internal/workspace"
)

const repositorySearchKind = string(domain.IntentRepositorySearch)
const localChecksKind = "local_checks"

var pathToken = regexp.MustCompile(`[[:alnum:]_./-]+`)

// Match complete, read-only requests about the local computer. Questions
// about how to write a search program and compound commands use normal routing.
var largestFileRequests = []*regexp.Regexp{
	regexp.MustCompile(`^(?:пожалуйста,? )?(?:(?:найди(?:те)?|найти|покажи(?:те)?|показать|определи(?:те)?|определить|какой) (?:мне )?)?(?:самый большой(?: по размеру)?|самый крупный|самый тяжелый|крупнейший) файл (?:на (?:моем |этом )?(?:компьютере|маке|mac|пк|компе)|на (?:всех )?локальных дисках|у меня на компьютере|в системе)(?:,? пожалуйста)?$`),
	regexp.MustCompile(`^(?:please )?(?:(?:find|show|locate|what is) (?:me )?)?(?:the )?(?:largest|biggest) file (?:on (?:my |this |the )?(?:computer|machine|mac|pc|laptop)|on (?:all )?local disks|on the system)(?:,? please)?$`),
}

func localIntent(objective string) (string, int) {
	normalized := strings.TrimRight(strings.Join(strings.Fields(strings.ToLower(objective)), " "), ".!?")
	normalized = strings.ReplaceAll(normalized, "ё", "е")
	if slices.ContainsFunc(largestFileRequests, func(pattern *regexp.Regexp) bool { return pattern.MatchString(normalized) }) {
		return domain.KindLargestFile, 1
	}
	if verificationReply(objective) || normalized == "запусти настроенные проверки" {
		return localChecksKind, 1
	}
	return router.Intent(objective)
}

func adaptiveTurn(ctx context.Context, repo, revision, objective string, cfg domain.Config, models ModelOverride, kind string, complexity int, records ...*domain.Classification) (domain.Turn, int, []domain.Step, error) {
	var record *domain.Classification
	if len(records) > 0 {
		record = records[0]
	}
	semantic := isSemanticRoute(record)
	hint, review := routeExecutionHint(objective, kind, complexity, record)
	if domain.IsAstra(models.ChatGPT) || domain.IsAstra(models.Codex) {
		return domain.Turn{}, 0, nil, fmt.Errorf("automatic execution excludes Astra")
	}
	turn := domain.Turn{Objective: objective, Kind: kind, Mode: hint, ReviewModel: models.ChatGPT, WriteModel: models.Codex}
	if kind == domain.KindLargestFile {
		if cfg.Execution != "" && cfg.Execution != domain.ExecutionAgent && cfg.Execution != domain.ExecutionAuto && cfg.Execution != domain.ExecutionLocal {
			return turn, 0, nil, fmt.Errorf("largest file search requires local mode")
		}
		turn.Reason = "local filesystem metadata search"
		return turn, complexity, executionSteps(domain.ExecutionLocal, kind, false, models), nil
	}
	if cfg.Execution == domain.ExecutionAgent {
		if models.Codex == "" {
			models.Codex = cfg.AgentModel
		}
		turn.Mode, turn.WriteModel, turn.Reason = domain.ExecutionDirect, models.Codex, "project agent"
		return turn, complexity, executionSteps(turn.Mode, generalAgentKind, false, models), nil
	}
	if cfg.Execution != "" && cfg.Execution != domain.ExecutionAuto {
		turn.Mode, turn.Reason = cfg.Execution, "explicit execution mode"
		if cfg.Execution == domain.ExecutionFast && hint != domain.ExecutionFast {
			return turn, 0, nil, fmt.Errorf("fast mode cannot modify files")
		}
		if cfg.Execution != domain.ExecutionLocal && cfg.Execution != domain.ExecutionFast && hint == domain.ExecutionFast {
			return turn, 0, nil, fmt.Errorf("%s mode requires a code-change objective", cfg.Execution)
		}
	} else {
		turn.ScopeCheck = hint == domain.ExecutionDirect
		switch hint {
		case domain.ExecutionLocal:
			turn.Reason = "configured local checks only"
		case domain.ExecutionFast:
			turn.Reason = "single read-only response"
		case domain.ExecutionDirect:
			turn.Reason = "local change with deterministic validation"
		case domain.ExecutionDeep:
			turn.Reason = "objective describes a broad or high-risk change"
		}
	}
	if semantic && turn.Mode == domain.ExecutionFast {
		steps := executionSteps(turn.Mode, kind, false, models)
		if repositoryRead(kind) || record.ResolvedAction == domain.ActionUnknown || kind == "text" && record.ResolvedAction != domain.ActionAnswer {
			steps[0].Provider, steps[0].Model = "codex", models.Codex
			turn.Reason = "semantic request needs a tool-capable read-only executor"
		}
		return turn, complexity, steps, nil
	}
	if semantic && kind == generalAgentKind && turn.Mode == domain.ExecutionDirect {
		turn.Reason = "semantic classification unavailable or uncertain; delegate the request to the project executor"
		turn.ScopeCheck = true
		return turn, complexity, executionSteps(turn.Mode, kind, false, models), nil
	}
	if turn.Mode == domain.ExecutionLocal || kind == localChecksKind && (turn.Mode == domain.ExecutionDirect || turn.Mode == domain.ExecutionDeep) {
		if len(cfg.Checks) == 0 && (!cfg.AutoProjectChecks || cfg.Execution == domain.ExecutionLocal) {
			return turn, 0, nil, fmt.Errorf("local mode requires configured checks")
		}
		turn.Kind, turn.Mode = localChecksKind, domain.ExecutionLocal
		turn.ScopeCheck = false
		step := projectVerificationStep(cfg, models)
		if step.ProviderCheck() {
			turn.Mode, turn.WriteModel = domain.ExecutionDirect, models.Codex
			turn.Reason = "discover and execute project verification"
		}
		return turn, complexity, []domain.Step{step}, nil
	}
	if turn.Mode == domain.ExecutionNative {
		if revision == workspace.DirectoryRevision {
			return turn, 0, nil, fmt.Errorf("native mode requires Git; directory projects support direct or deep mode")
		}
		if len(cfg.Checks) == 0 {
			return turn, 0, nil, fmt.Errorf("native mode requires configured checks; automatic project checks use Codex")
		}
		if cfg.Native.Enabled != nil && !*cfg.Native.Enabled {
			return turn, 0, nil, fmt.Errorf("native mode is disabled by configuration")
		}
		if hint == domain.ExecutionDeep {
			return turn, 0, nil, fmt.Errorf("native requires a localized code change; use direct or deep")
		}
		model := nativeModel
		if cfg.Routing.AdaptiveStages {
			if models.ChatGPT != "" && models.Codex != "" && models.ChatGPT != models.Codex {
				return turn, 0, nil, fmt.Errorf("native requires one explicit model")
			}
			if models.ChatGPT != "" {
				model = models.ChatGPT
			} else if models.Codex != "" {
				model = models.Codex
			}
		} else if models.ChatGPT != "" && models.ChatGPT != nativeModel || models.Codex != "" && models.Codex != nativeModel {
			return turn, 0, nil, fmt.Errorf("native currently uses %s with low effort", nativeModel)
		}
		if cfg.Routing.Excluded(model) || !slices.Contains(cfg.Routing.Preferred(), model) {
			return turn, 0, nil, fmt.Errorf("native model %s is outside routing policy", model)
		}
		turn.WriteModel = model
	}
	if turn.Mode != domain.ExecutionFast {
		if revision != "" && revision != workspace.DirectoryRevision {
			files, err := requestedFiles(ctx, repo, revision, objective)
			if err != nil {
				return turn, 0, nil, err
			}
			if activeNativeFirst(cfg) {
				if hint == domain.ExecutionDeep || componentCount(files) > 1 || !semantic && objectivelyDeep(review, files, objective) {
					turn.Mode, turn.Reason = domain.ExecutionDeep, "cross-component or high-risk change needs deliberate review"
					turn.ScopeCheck = false
				} else if len(cfg.Checks) == 0 {
					turn.Mode, turn.Reason = domain.ExecutionDirect, "project checks run by Codex"
				} else {
					eligibility := nativeEligibility(ctx, repo, revision, objective, cfg, files, models, record)
					turn.Eligibility = &eligibility
					if eligibility.Eligible {
						turn.Mode, turn.WriteModel, turn.Reason = domain.ExecutionNative, nativeModel, "native-first eligibility passed"
						turn.ScopeCheck = false
					} else {
						turn.Mode, turn.Reason = domain.ExecutionDirect, "native-first eligibility rejected: "+strings.Join(eligibility.Reasons, "; ")
					}
				}
			}
			turn.ScopeFiles, turn.ScopeComponents = len(files), componentCount(files)
			if turn.Mode == domain.ExecutionNative && (turn.ScopeComponents > 1 || turn.ScopeFiles > cfg.Native.Execution.Files) {
				return turn, 0, nil, fmt.Errorf("requested paths exceed the native change scope")
			}
			if turn.ScopeCheck && (turn.ScopeFiles >= 3 || turn.ScopeComponents > 1) {
				turn.Mode, turn.ScopeCheck = domain.ExecutionDeep, false
				turn.Reason = fmt.Sprintf("Git matched %d requested files in %d components", turn.ScopeFiles, turn.ScopeComponents)
			}
			review = review || turn.ScopeComponents > 1
		}
	}
	if turn.Mode == domain.ExecutionDeep {
		complexity = max(3, complexity)
	}
	stepKind := kind
	if kind == "compilation" && len(cfg.Checks) == 0 {
		// With project-discovered checks the implementer first discovers the build failure.
		stepKind = "code_editing"
	}
	steps := executionSteps(turn.Mode, stepKind, review, models)
	if turn.Mode == domain.ExecutionNative {
		steps[0].Model = turn.WriteModel
	}
	return turn, complexity, steps, nil
}

// A semantic decision never consults natural-language keyword tables.
func routeExecutionHint(objective, kind string, complexity int, record *domain.Classification) (domain.ExecutionMode, bool) {
	if !isSemanticRoute(record) {
		return executionHint(objective, kind, complexity)
	}
	switch kind {
	case localChecksKind, domain.KindLargestFile:
		return domain.ExecutionLocal, false
	case "text", repositorySearchKind, "architecture", "research", "planning", "classification", "summarization", "code_review":
		return domain.ExecutionFast, false
	}
	if kind == generalAgentKind {
		return domain.ExecutionDirect, false
	}
	if complexity >= 3 || record.Profile.Risk == "high" || record.Profile.Scope == domain.ScopeMultiModule {
		return domain.ExecutionDeep, true
	}
	return domain.ExecutionDirect, false
}

func executionHint(objective, kind string, complexity int) (mode domain.ExecutionMode, review bool) {
	switch kind {
	case localChecksKind, domain.KindLargestFile:
		return domain.ExecutionLocal, false
	case "text", repositorySearchKind, "architecture", "research", "planning", "summarization", "classification", "code_review":
		return domain.ExecutionFast, false
	}
	s := strings.ToLower(objective)
	review = slices.ContainsFunc([]string{"migration", "миграци", "concurren", "конкурент", "architecture", "архитектур", "security", "безопасност", "independent review", "независим"}, func(word string) bool { return strings.Contains(s, word) })
	if complexity >= 3 || review {
		return domain.ExecutionDeep, review
	}
	return domain.ExecutionDirect, false
}

func executionSteps(mode domain.ExecutionMode, kind string, review bool, models ModelOverride) []domain.Step {
	read := func(role string) domain.Step {
		return domain.Step{Role: role, Provider: chatGPTPlan, Model: models.ChatGPT, Attempts: 1}
	}
	write := func(role string) domain.Step {
		return domain.Step{Role: role, Provider: "codex", Model: models.Codex, Attempts: 1}
	}
	test := domain.Step{Role: "tester", Provider: "local"}
	fix, final := write("fixer"), test
	fix.Condition, final.Condition = "validation_failed", "on_repair"
	if mode == domain.ExecutionLocal {
		return []domain.Step{test}
	}
	if mode == domain.ExecutionFast {
		if kind == "code_review" {
			return []domain.Step{read("reviewer")}
		}
		return []domain.Step{read("analyst")}
	}
	if mode == domain.ExecutionNative {
		return []domain.Step{{Role: "implementer", Provider: "auto", Model: nativeModel, Attempts: 1}, test}
	}
	if mode == domain.ExecutionDirect {
		if kind == "compilation" {
			return []domain.Step{test, fix, final}
		}
		return []domain.Step{write("implementer"), test, fix, final}
	}
	steps := []domain.Step{read("planner"), write("implementer"), test}
	if !review {
		return append(steps, fix, final)
	}
	first, last := read("reviewer"), read("reviewer")
	first.Condition, last.Condition, fix.Condition = "validation_passed", "on_repair", "review_failed"
	return append(steps, first, fix, final, last)
}

func requestedFiles(ctx context.Context, repo, revision, objective string) ([]string, error) {
	tokens := pathToken.FindAllString(strings.ToLower(objective), -1)
	tokens = slices.DeleteFunc(tokens, func(s string) bool { return !strings.ContainsAny(s, "./") })
	if len(tokens) == 0 {
		return nil, nil
	}
	tree, err := workspace.Git(ctx, repo, "ls-tree", "-r", "--name-only", "-z", revision)
	if err != nil {
		return nil, err
	}
	requested := make(map[string]bool)
	for _, token := range tokens {
		requested[strings.TrimSuffix(strings.TrimPrefix(token, "./"), ".")] = true
	}
	var files []string
	basenames := make(map[string][]string)
	for file := range strings.SplitSeq(tree, "\x00") {
		if file == "" || workspace.Sensitive(file) {
			continue
		}
		name := strings.ToLower(file)
		if requested[name] {
			files = append(files, file)
		} else if base := path.Base(name); requested[base] {
			basenames[base] = append(basenames[base], file)
		}
	}
	for name, matches := range basenames {
		if len(matches) == 1 && !slices.ContainsFunc(files, func(f string) bool { return strings.EqualFold(path.Base(f), name) }) {
			files = append(files, matches[0])
		}
	}
	slices.Sort(files)
	return files, nil
}

func componentCount(files []string) int {
	components := make(map[string]bool)
	for _, file := range files {
		component, rest, nested := strings.Cut(file, "/")
		if !nested {
			component = "."
		} else if slices.Contains([]string{"internal", "pkg", "src", "app", "cmd", "services", "modules", "lib"}, component) {
			if name, _, hasPackage := strings.Cut(rest, "/"); hasPackage {
				component += "/" + name
			}
		}
		components[component] = true
	}
	return len(components)
}

// A roadmap or README updated alongside one source component does not add a
// separate implementation component. The total changed-file limit still applies.
func implementationComponentCount(files []string) int {
	var source []string
	for _, name := range files {
		lower := strings.ToLower(name)
		if lower == "readme.md" || lower == "changelog.md" || strings.HasPrefix(lower, "docs/") && strings.HasSuffix(lower, ".md") {
			continue
		}
		source = append(source, name)
	}
	if len(source) == 0 {
		return componentCount(files)
	}
	return componentCount(source)
}

func currentTurn(t *domain.Task) *domain.Turn {
	if len(t.Turns) == 0 {
		return nil
	}
	return &t.Turns[len(t.Turns)-1]
}

func (e Engine) escalation(t *domain.Task, step int, reason string) {
	if slices.ContainsFunc(t.Escalations, func(record domain.Escalation) bool { return record.Step == step && record.Reason == reason }) {
		return
	}
	t.Escalations = append(t.Escalations, domain.Escalation{Step: step, Reason: reason})
	e.log(t, reason)
}

// Check the observed scope only after a passing local check. A broader change
// needs review of the actual diff rather than planning the already-completed edit.
func (e Engine) expandReview(ctx context.Context, t *domain.Task) (bool, error) {
	turn := currentTurn(t)
	if turn == nil || !turn.ScopeCheck || turn.Mode != domain.ExecutionDirect ||
		failedRole(t, len(t.Config.Workflow), "tester") {
		return false, nil
	}
	if t.Kind == generalAgentKind {
		for i := len(t.Attempts) - 1; i >= 0; i-- {
			a := t.Attempts[i]
			if a.Step < turnStart(t) {
				break
			}
			if t.Config.Workflow[a.Step].Writes() && a.Status == "succeeded" && a.Before == a.After {
				return false, nil
			}
		}
	}
	snap, err := workspace.Changes(ctx, t.Worktree, t.Revision, false, t.DirectoryBaseline)
	if err != nil {
		return false, err
	}
	components := implementationComponentCount(snap.Files)
	if components <= max(1, turn.ScopeComponents) && len(snap.Files) <= max(3, turn.ScopeFiles+1) {
		return false, nil
	}
	reviewer := domain.Step{Role: "reviewer", Provider: chatGPTPlan, Model: turn.ReviewModel, Attempts: 1}
	turn.Mode = domain.ExecutionDeep
	e.escalation(t, len(t.Config.Workflow), fmt.Sprintf("independent review required after the diff expanded to %d files in %d components", len(snap.Files), components))
	fixer := domain.Step{Role: "fixer", Provider: "codex", Model: turn.WriteModel, Condition: "review_failed", Attempts: 1}
	recheck := domain.Step{Role: "tester", Provider: "local", Condition: "on_repair"}
	final := reviewer
	final.Condition = "on_repair"
	t.Config.Workflow = append(t.Config.Workflow, reviewer, fixer, recheck, final)
	return true, nil
}

func repositoryRead(kind string) bool {
	return kind == "architecture" || kind == "code_review" || kind == repositorySearchKind
}

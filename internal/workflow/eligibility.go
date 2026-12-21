package workflow

import (
	"context"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"time"

	"kapell/internal/agent/native"
	"kapell/internal/domain"
	"kapell/internal/workspace"
)

var capabilityHints = []struct {
	pattern *regexp.Regexp
	reason  string
}{
	{regexp.MustCompile(`(?i)\b(sudo|execute arbitrary commands|(?:run|execute|invoke) (?:a |the )?(?:shell|bash)\b)\b`), "arbitrary shell requested"},
	{regexp.MustCompile(`(?i)(https?://|\b(network|internet|download|curl|wget)\b|сеть|скачай)`), "network capability requested"},
	{regexp.MustCompile(`(?i)(\bgo (get|mod tidy)\b|\b(add|upgrade|update|install|replace) (a |the )?(dependency|dependencies|library|package)\b|go\.mod\b|go\.sum\b)`), "dependency changes requested"},
}

func nativeEligibility(ctx context.Context, repo, revision, objective string, cfg domain.Config, paths []string, models ModelOverride, records ...*domain.Classification) domain.NativeEligibility {
	policy := domain.NativeConfig{}.Defaults()
	if cfg.Native != nil {
		policy = cfg.Native.Defaults()
	}
	var reasons []string
	if policy.Enabled != nil && !*policy.Enabled {
		reasons = append(reasons, "native is disabled")
	}
	if cfg.Routing.Profile() != "economy" || !cfg.Resources.AllowsModel(nativeModel) || cfg.Routing.Excluded(nativeModel) || !slices.Contains(cfg.Routing.Preferred(), nativeModel) ||
		!cfg.Resources.AllowsTransport("responses") || cfg.Resources.Routing(cfg.Routing).EffortLimit() < domain.AutomaticEffortLevel(nativeEffort) ||
		(models.ChatGPT != "" && models.ChatGPT != nativeModel) || (models.Codex != "" && models.Codex != nativeModel) {
		reasons = append(reasons, "native economy model, effort or transport is outside policy")
	}
	if len(cfg.Checks) == 0 {
		reasons = append(reasons, "no objective local checks configured")
	}
	if len(paths) > policy.Execution.Files || componentCount(paths) > 1 {
		reasons = append(reasons, "requested edit scope exceeds native limits")
	}
	if len(records) > 0 && isSemanticRoute(records[0]) {
		if slices.Contains(records[0].Profile.Capabilities, "command") {
			reasons = append(reasons, "requested operation requires a command-capable executor")
		}
	} else {
		for _, h := range capabilityHints {
			if h.pattern.MatchString(objective) {
				reasons = append(reasons, h.reason)
			}
		}
	}
	self, err := workspace.IsKapell(ctx, repo, revision)
	if err != nil {
		reasons = append(reasons, "cannot verify repository edit protections")
	}
	for _, p := range pathToken.FindAllString(objective, -1) {
		p = strings.TrimSuffix(strings.TrimPrefix(p, "./"), ".")
		if strings.ContainsAny(p, "./") && workspace.Sensitive(p) {
			reasons = append(reasons, "objective mentions a protected path")
			break
		}
	}
	for _, p := range paths {
		if !native.EditablePath(p, self) {
			reasons = append(reasons, "requested path is unsupported or protected: "+p)
		}
	}
	result := domain.NativeEligibility{Reasons: reasons, Capabilities: []string{"local text editing", "configured local checks"}}
	dir, err := os.MkdirTemp("", "kapell-eligibility-")
	if err != nil {
		result.Reasons = append(result.Reasons, "cannot allocate an isolated context probe")
		return result
	}
	defer os.RemoveAll(dir)
	tree := filepath.Join(dir, "snapshot")
	if err := workspace.Prepare(ctx, repo, revision, tree); err != nil {
		result.Reasons = append(result.Reasons, "cannot load the pinned Git snapshot")
		return result
	}
	defer func() {
		cleanup, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
		defer cancel()
		_, _ = workspace.Git(cleanup, repo, "worktree", "remove", "--force", tree)
	}()
	probe := native.Probe(ctx, tree, revision, objective, policy, self)
	probe.Reasons = append(reasons, probe.Reasons...)
	probe.Eligible = len(probe.Reasons) == 0
	return probe
}

// ExplainRoute shares the automatic planner and never constructs a provider.
func ExplainRoute(ctx context.Context, repo, objective string, cfg domain.Config, override domain.ExecutionMode) (domain.Turn, error) {
	if override != "" {
		cfg.Execution = override
	}
	if err := cfg.Execution.Validate(); err != nil {
		return domain.Turn{}, err
	}
	if err := cfg.Routing.Validate(); err != nil {
		return domain.Turn{}, err
	}
	cfg.Resources = defaultResources().With(cfg.Resources)
	if err := validObjective(objective, max(cfg.ContextBytes, 8192)); err != nil {
		return domain.Turn{}, err
	}
	var kind string
	var score int
	var record *domain.Classification
	if cfg.Routing.Classifier.Mode == "semantic" {
		cfg.AutoProjectChecks = len(cfg.Checks) == 0
		kind, score, record, _ = (Engine{}).classifySemanticTurn(ctx, cfg, ModelOverride{PlanOnly: true}, objective, "", repo, nil, time.Now())
	} else {
		kind, score = localIntent(objective)
	}
	hint, _ := routeExecutionHint(objective, kind, score, record)
	var root, revision string
	if kind != domain.KindLargestFile && (cfg.Execution == domain.ExecutionLocal || hint != domain.ExecutionFast && cfg.Execution != domain.ExecutionFast || repositoryRead(kind)) {
		var err error
		root, revision, err = workspace.LocateProject(ctx, repo)
		if err != nil {
			return domain.Turn{}, err
		}
	}
	c := domain.NativeConfig{}.Defaults()
	if cfg.Native != nil {
		c = cfg.Native.Defaults()
	}
	if err := c.Validate(); err != nil {
		return domain.Turn{}, err
	}
	cfg.Native = &c
	turn, _, _, err := adaptiveTurn(ctx, root, revision, objective, cfg, ModelOverride{}, kind, score, record)
	if err != nil {
		return turn, err
	}
	turn.Classification = record
	if record != nil && record.Reason == "offline_preparation" {
		turn.Reason = "semantic intent will be resolved at execution; showing the available fallback route"
	}
	if record == nil && turn.Eligibility == nil && root != "" && revision != workspace.DirectoryRevision && len(cfg.Checks) > 0 && (turn.Mode == domain.ExecutionNative || turn.Mode == domain.ExecutionDirect) {
		paths, err := requestedFiles(ctx, root, revision, objective)
		if err != nil {
			return turn, err
		}
		e := nativeEligibility(ctx, root, revision, objective, cfg, paths, ModelOverride{})
		turn.Eligibility = &e
	}
	return turn, nil
}

var crossComponent = regexp.MustCompile(`(?i)(cross-package|across (multiple|several) packages|multi-package|нескольк[а-я]+ пакет)`)

func objectivelyDeep(review bool, files []string, objective string) bool {
	return review || crossComponent.MatchString(objective) || componentCount(files) > 1
}

func activeNativeFirst(cfg domain.Config) bool {
	return cfg.Routing.NativeFirst && slices.Contains([]domain.ExecutionMode{"", domain.ExecutionAuto}, cfg.Execution)
}

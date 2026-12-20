package workflow

import "kapell/internal/domain"

// A headless or never-approval run must start a fresh provider session if a
// previous interactive run may have created a session-scoped approval cache.
func canReuseApprovalSession(t *domain.Task, provider, session, policy string) bool {
	if session == "" || policy == "on-request" {
		return true
	}
	for _, a := range t.Attempts {
		if a.Provider == provider && a.Session == session && a.ApprovalPolicy == "on-request" {
			return false
		}
	}
	return true
}

// Tasks retain one isolated repository, revision and worktree. Only reuse the most
// recent write when the exact resulting tree, transport, model and effort still match.
func affineSession(t *domain.Task, stage int, provider, model, effort, fingerprint string, promptBytes int) string {
	if t.Repo == "" || t.Revision == "" || t.Worktree == "" || model == "default" || fingerprint == "" {
		return ""
	}
	const maxRetainedPromptBytes = 64 << 10
	const maxTurnInput = 256 << 10
	const maxLowCacheInput = 32 << 10
	for i := len(t.Attempts) - 1; i >= 0; i-- {
		a := t.Attempts[i]
		if a.Step == stage || !t.Config.Workflow[a.Step].Writes() {
			continue
		}
		if a.Status != "succeeded" || a.After != fingerprint || a.Provider != provider || a.Model != model || a.Effort != effort ||
			a.Transport != "app-server" || a.Session == "" || (a.ReportedModel != "" && a.ReportedModel != model) {
			return ""
		}
		if a.Usage.Scope == "thread_total" || a.Usage.Input == nil || *a.Usage.Input >= maxTurnInput {
			return ""
		}
		if a.Usage.Cached != nil && *a.Usage.Input >= maxLowCacheInput && *a.Usage.Cached < *a.Usage.Input/2 {
			return ""
		}
		for _, previous := range t.Attempts[:i+1] {
			if previous.Provider == provider && previous.Session == a.Session {
				promptBytes += previous.ContextBytes
			}
		}
		if promptBytes >= maxRetainedPromptBytes {
			return ""
		}
		return a.Session
	}
	return ""
}

// verifiedRepair attributes a concrete local failure to the last completed
// write of this turn, with the exact tree verified by the failing check.
func verifiedRepair(t *domain.Task, stage int, fingerprint string) (domain.Attempt, bool) {
	if fingerprint == "" {
		return domain.Attempt{}, false
	}
	start := turnStart(t)
	test := -1
	for i := stage - 1; i >= start; i-- {
		if t.Config.Workflow[i].Role != "tester" {
			continue
		}
		r, ok := t.Results[i]
		if !ok || r.Skipped || r.CheckFailure != "failed" || r.Passed || r.Fingerprint != fingerprint {
			return domain.Attempt{}, false
		}
		test = i
		break
	}
	for i := len(t.Attempts) - 1; test >= 0 && i >= 0; i-- {
		a := t.Attempts[i]
		if a.Step < start || a.Step >= test || !t.Config.Workflow[a.Step].Writes() {
			continue
		}
		return a, a.Status == "succeeded"
	}
	return domain.Attempt{}, false
}

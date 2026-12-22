package workflow

import (
	"encoding/json"
	"slices"
	"strings"

	"kapell/internal/domain"
	"kapell/internal/workspace"
)

const agentStatusPrefix = "TASK_STATUS: "

const agentCompletionInstruction = `Own the whole user request until it is complete. Short follow-ups such as approval or requests to continue refer to the unfinished work in the conversation. Carry forward all outstanding requirements. When implementation is requested, inspect, edit and verify within this execution; implement every requested part. Do not stop after analysis, an arbitrary first step, a plan, or a promise to continue later. Resolve routine implementation decisions yourself. Respect denied permissions and finish independent authorized work. A successful command or passing checks alone does not establish that the user's objective is complete. Stop only when the entire request is complete or there is a concrete blocker requiring user action or unavailable resources. End the response with TASK_STATUS: {"status":"completed","detail":""} if all requested work is done; use "continue" with the concrete remaining work if you must yield before completion, or "blocked" with a nonempty detail identifying the actual blocker and what is needed to proceed, plus "blocker":"permission", "user_input", "environment" or "resource". A task's size, multiple modules, and a desire to split work are not blockers. If PROJECT_CHECKS is required, put TASK_STATUS immediately before the final PROJECT_CHECKS line. Only run final verification after all requested changes are in place. `

type agentCompletionReport struct {
	Status  string `json:"status"`
	Detail  string `json:"detail"`
	Blocker string `json:"blocker,omitempty"`
}

func parseAgentCompletion(text string) agentCompletionReport {
	lines := strings.Split(strings.TrimSpace(text), "\n")
	last := len(lines) - 1
	if strings.HasPrefix(strings.TrimSpace(lines[last]), projectChecksPrefix) && last > 0 {
		last--
	}
	data, ok := strings.CutPrefix(strings.TrimSpace(lines[last]), agentStatusPrefix)
	var report agentCompletionReport
	if ok && json.Unmarshal([]byte(data), &report) == nil {
		report.Detail = workspace.Limit(strings.TrimSpace(report.Detail), 1600)
		validBlocker := slices.Contains([]string{"permission", "user_input", "environment", "resource"}, report.Blocker)
		if report.Status == "completed" && report.Detail == "" && report.Blocker == "" ||
			report.Status == "continue" && report.Detail != "" && report.Blocker == "" ||
			report.Status == "blocked" && report.Detail != "" && validBlocker {
			return report
		}
	}
	return agentCompletionReport{Status: "continue", Detail: "The previous executor did not confirm completion. Inspect its actual work and finish every remaining user requirement; do not repeat completed operations."}
}

// Count only consecutive unfinished executions that left the workspace unchanged.
// Real progress resets the count; normal read-only answers never enter this path.
func agentStalledAttempts(t *domain.Task, before int) int {
	count := 0
	for i := len(t.Attempts) - 1; i >= 0; i-- {
		a := t.Attempts[i]
		if a.Step >= before {
			continue
		}
		if a.Step < turnStart(t) {
			break
		}
		r := t.Results[a.Step]
		if r.CompletionStatus != "continue" || a.Status != "succeeded" || a.After == "" || a.Before != a.After {
			break
		}
		count++
	}
	return count
}

func (e Engine) recordAgentCompletion(t *domain.Task, a *domain.Attempt, response string) string {
	report := parseAgentCompletion(response)
	result := t.Results[a.Step]
	result.CompletionStatus, result.CompletionDetail = report.Status, report.Detail
	result.Passed = report.Status == "completed"
	t.Results[a.Step] = result
	if result.Passed {
		return ""
	}

	// The agent's write stages are sequential. The next check/repair stages
	// have not been dispatched, so insert the continuation before them.
	next := t.Config.Workflow[a.Step]
	next.Condition = ""
	t.Config.Workflow = slices.Insert(t.Config.Workflow, a.Step+1, next)
	if report.Status == "blocked" {
		t.Message = "Task incomplete: " + report.Detail
		return "waiting_for_user"
	}
	if agentStalledAttempts(t, a.Step+1) >= 3 {
		t.Message = "Task remains incomplete after repeated continuations without progress: " + report.Detail
		return "waiting_for_user"
	}
	e.log(t, "continuing unfinished user objective")
	return ""
}

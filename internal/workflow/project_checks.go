package workflow

import (
	"encoding/json"
	"fmt"
	"strings"
	"time"

	"context"
	"kapell/internal/domain"
	"kapell/internal/workspace"
)

const projectChecksPrefix = "PROJECT_CHECKS: "

const projectChecksInstruction = `Discover and run relevant project verification using the project's own instructions, build files and existing test commands. Run checks in your sandbox after the final edits, sequentially, and make no further edits after those checks. Use the provided TMPDIR for disposable caches; preserve project files. If a necessary check is blocked by sandbox network or filesystem permissions, request the specific command approval through your provider tools. Proceed only if approval is granted. Report their outcome in the last line as PROJECT_CHECKS: {"status":"passed","commands":["command exactly as executed"],"reason":"brief explanation"}. Use status "failed" for observed failing checks, "unavailable" if they cannot run, or "not_applicable" only when the change needs no executable verification. List actual check commands (not file inspection commands), including commands attempted when checks are unavailable. Never invent results. `

type projectChecksReport struct {
	Status   string   `json:"status"`
	Commands []string `json:"commands"`
	Reason   string   `json:"reason"`
}

func automaticProjectChecks(t *domain.Task) bool {
	return t.Config.AutoProjectChecks && len(t.Config.Checks) == 0 && !t.SelfHosting
}

func projectCheckResult(t *domain.Task, fingerprint string) domain.Result {
	unavailable := func(reason string) domain.Result {
		return domain.Result{ProjectChecks: "unavailable", CheckFailure: "unavailable", Text: "Project checks unavailable: " + reason + "\n"}
	}
	for i := len(t.Attempts) - 1; i >= 0; i-- {
		a := t.Attempts[i]
		if a.Step < turnStart(t) {
			break
		}
		if a.Step >= len(t.Config.Workflow) || !t.Config.Workflow[a.Step].NeedsWritableWorkspace() {
			continue
		}
		if a.Status != "succeeded" || a.After != fingerprint {
			return unavailable("no completed writer on this workspace snapshot")
		}
		text := a.VerificationReport
		if text == "" {
			result, ok := t.Results[a.Step]
			if !ok {
				return unavailable("writer result missing")
			}
			text = result.Text
		}
		lines := strings.Split(strings.TrimSpace(text), "\n")
		data, ok := strings.CutPrefix(strings.TrimSpace(lines[len(lines)-1]), projectChecksPrefix)
		var report projectChecksReport
		if !ok || json.Unmarshal([]byte(data), &report) != nil {
			return unavailable("writer did not supply a valid verification report")
		}
		switch report.Status {
		case "unavailable":
			return unavailable(report.Reason)
		case "not_applicable":
			if strings.TrimSpace(report.Reason) == "" || len(report.Commands) != 0 {
				return unavailable("missing explanation for inapplicable checks")
			}
			return domain.Result{Passed: true, ProjectChecks: "not_applicable", Text: "No executable project checks applicable: " + report.Reason + "\n"}
		case "passed", "failed":
		default:
			return unavailable("unrecognized verification status")
		}
		if len(report.Commands) == 0 || len(report.Commands) > 32 {
			return unavailable("missing check commands")
		}
		var evidence strings.Builder
		failed := false
		for _, command := range report.Commands {
			var observed *domain.CommandResult
			for j := len(a.Commands) - 1; j >= 0; j-- {
				if matchesProjectCommand(a.Commands[j].Command, command) {
					observed = &a.Commands[j]
					break
				}
			}
			if observed == nil || observed.Fingerprint != fingerprint {
				return unavailable("check command not observed on final workspace: " + command)
			}
			if observed.ExitCode < 0 || observed.ExitCode >= 126 {
				return unavailable("check command could not execute: " + command)
			}
			failed = failed || observed.ExitCode != 0
			fmt.Fprintf(&evidence, "%s: exit %d (sandbox)\n", observed.Command, observed.ExitCode)
		}
		if failed != (report.Status == "failed") {
			return unavailable("verification report disagrees with command exit codes")
		}
		if report.Reason != "" {
			evidence.WriteString(report.Reason + "\n")
		}
		r := domain.Result{Passed: !failed, ProjectChecks: report.Status, Text: evidence.String()}
		if failed {
			r.CheckFailure = "failed"
		}
		return r
	}
	return unavailable("no executor ran project checks")
}

func matchesProjectCommand(actual, reported string) bool {
	reported = strings.TrimSpace(reported)
	if reported == "" {
		return false
	}
	if actual == reported {
		return true
	}
	// Codex can expose the shell wrapper rather than the command's argument.
	for _, wrapper := range []string{" -lc ", " -c "} {
		if shell, argument, ok := strings.Cut(actual, wrapper); ok && (strings.HasSuffix(shell, "sh") || strings.HasSuffix(shell, "sh\"")) {
			if len(argument) >= 2 && (argument[0] == '\'' || argument[0] == '"') && argument[len(argument)-1] == argument[0] {
				argument = argument[1 : len(argument)-1]
			}
			if argument == reported {
				return true
			}
		}
	}
	return false
}

// A task with unavailable automatic checks retains its completed implementation.
// Only the latest unresolved tester may be retried; later work must be absent.
func pendingProjectCheck(t *domain.Task) int {
	if !t.Automatic || !automaticProjectChecks(t) || t.Worktree == "" {
		return -1
	}
	for i := len(t.Config.Workflow) - 1; i >= turnStart(t); i-- {
		r, ok := t.Results[i]
		if !ok || r.Skipped {
			continue
		}
		if t.Config.Workflow[i].Role == "tester" && r.ProjectChecks == "unavailable" && r.CheckFailure == "unavailable" && !r.Passed && r.Fingerprint != "" {
			for _, a := range t.Attempts {
				if a.Step > i {
					return -1
				}
			}
			return i
		}
		return -1
	}
	return -1
}

func CanResumeProjectChecks(t *domain.Task) bool {
	return (t.State == "waiting_for_user" || t.State == "failed") && pendingProjectCheck(t) >= 0
}

func (e Engine) prepareProjectCheckRetry(ctx context.Context, t *domain.Task) error {
	i := pendingProjectCheck(t)
	if i < 0 {
		return nil
	}
	expected := t.Results[i].Fingerprint
	snap, err := workspace.Changes(ctx, t.Worktree, t.Revision, false)
	if err != nil {
		return err
	}
	if expected != snap.Fingerprint {
		return fmt.Errorf("workspace changed since the unavailable check; inspect the retained changes before retrying")
	}
	step := &t.Config.Workflow[i]
	step.Provider, step.VerificationFingerprint = "codex", expected
	for j := i; j < len(t.Config.Workflow); j++ {
		delete(t.Results, j)
	}
	t.State, t.Message = "pending", ""
	t.FinishedAt = time.Time{}
	e.log(t, "retrying project verification without repeating implementation")
	return nil
}

const unavailableProjectChecksMessage = "Project checks unavailable; changes retained. Use /resume to retry verification and approve any necessary permissions."

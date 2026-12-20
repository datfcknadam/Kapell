package workflow

import (
	"encoding/json"
	"fmt"
	"strings"

	"kapell/internal/domain"
)

const projectChecksPrefix = "PROJECT_CHECKS: "

const projectChecksInstruction = `Discover and run relevant project verification using the project's own instructions, build files and existing test commands. Run checks in your sandbox after the final edits, sequentially, and make no further edits after those checks. Report their outcome in the last line as PROJECT_CHECKS: {"status":"passed","commands":["command exactly as executed"],"reason":"brief explanation"}. Use status "failed" for observed failing checks, "unavailable" if they cannot run, or "not_applicable" only when the change needs no executable verification. List the actual check commands (not file inspection commands) for passed or failed status. Never invent results. `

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
		if a.Step >= len(t.Config.Workflow) || !t.Config.Workflow[a.Step].Writes() {
			continue
		}
		if a.Status != "succeeded" || a.After != fingerprint {
			return unavailable("no completed writer on this workspace snapshot")
		}
		result, ok := t.Results[a.Step]
		if !ok {
			return unavailable("writer result missing")
		}
		lines := strings.Split(strings.TrimSpace(result.Text), "\n")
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
		var text strings.Builder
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
			fmt.Fprintf(&text, "%s: exit %d (sandbox)\n", observed.Command, observed.ExitCode)
		}
		if failed != (report.Status == "failed") {
			return unavailable("verification report disagrees with command exit codes")
		}
		if report.Reason != "" {
			text.WriteString(report.Reason + "\n")
		}
		r := domain.Result{Passed: !failed, ProjectChecks: report.Status, Text: text.String()}
		if failed {
			r.CheckFailure = "failed"
		}
		return r
	}
	return unavailable("no writer ran project checks")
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

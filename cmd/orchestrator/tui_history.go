package main

import (
	"fmt"
	"strings"
	"time"

	"kapell/internal/domain"
)

// Each turn keeps its requests, provider messages, completed operations and
// results in stage order. Legacy events can still be attributed by time.
func (m *conversation) writeStage(b *strings.Builder, t domain.Task, step int, turn domain.Turn) {
	stage := t.Config.Workflow[step]
	result, hasResult := t.Results[step]
	if stage.Role == "tester" {
		if hasResult && !result.Skipped {
			label := m.theme.success.Render("✓ Local checks passed")
			if !result.Passed {
				label = m.theme.failure.Render("! Local checks failed")
			}
			fmt.Fprintln(b, label, m.theme.muted.Render("· /checks for details"))
		}
		return
	}
	shown := false
	resultShown := false
	for i, a := range t.Attempts {
		if a.Step != step || a.Status == "not_started" {
			continue
		}
		shown = true
		model := a.ReportedModel
		if model == "" {
			model = a.Model
		}
		fmt.Fprintln(b, m.theme.heading.Render("Kapell"), m.theme.muted.Render(safeText(strings.TrimSpace(stage.Role+" · "+a.Provider+" "+model))))
		for eventIndex, event := range t.Events {
			if !attemptEvent(t, i, event) {
				continue
			}
			if action, ok := strings.CutPrefix(event.Message, a.Provider+" approval requested · "); ok {
				fmt.Fprintln(b, m.theme.warning.Render("Permission requested · "+safeText(action)))
				if m.approval == nil || eventIndex != len(t.Events)-1 {
					fmt.Fprintln(b, safeText(event.Text))
				}
				fmt.Fprintln(b)
				continue
			}
			if decision, ok := strings.CutPrefix(event.Message, a.Provider+" approval decision · "); ok {
				fmt.Fprintln(b, m.theme.muted.Render("Permission decision · "+safeText(decision)))
				continue
			}
			if event.Text != "" {
				fmt.Fprintln(b, m.markdown(event.Text))
				fmt.Fprintln(b)
				if strings.TrimSpace(event.Text) == strings.TrimSpace(result.Text) {
					resultShown = true
				}
				continue
			}
			if operation, ok := strings.CutPrefix(event.Message, a.Provider+" item.completed · "); ok {
				if t.Worktree != "" {
					operation = strings.ReplaceAll(operation, t.Worktree+"/", "")
				}
				fmt.Fprintln(b, m.theme.muted.Render("  • "+safeText(operation)))
			}
		}
		if turn.Mode == domain.ExecutionNative {
			state := turn.Native
			if state == nil && step == t.Turns[len(t.Turns)-1].Start {
				state = t.Native
			}
			if state != nil {
				for _, diagnostic := range state.Diagnostics {
					if diagnostic.Attempt == i+1 {
						fmt.Fprintln(b, m.theme.muted.Render(safeText("Native · "+diagnostic.Action+" · "+diagnostic.Outcome)))
						if diagnostic.Reason != "" {
							fmt.Fprintln(b, safeText(diagnostic.Reason))
						}
						for _, operation := range diagnostic.Operations {
							fmt.Fprintln(b, m.theme.muted.Render("  • "+safeText(operation)))
						}
					}
				}
			}
		}
		if a.Status == "running" && a.ToolActive && a.Activity != nil && a.Activity.Operation != "" {
			operation := a.Activity.Operation
			if len(a.Activity.Files) > 0 {
				operation += " · " + strings.Join(a.Activity.Files, ", ")
			}
			if t.Worktree != "" {
				operation = strings.ReplaceAll(operation, t.Worktree+"/", "")
			}
			fmt.Fprintln(b, m.theme.accent.Render("  … "+safeText(operation)))
		}
		if a.Failure != "" {
			fmt.Fprintln(b, m.theme.warning.Render("! "+safeText(a.Status)+" · "+safeText(a.Failure)))
		}
		fmt.Fprintln(b)
	}
	if hasResult && !result.Skipped && result.Text != "" && !resultShown {
		if !shown {
			fmt.Fprintln(b, m.theme.heading.Render("Kapell"), m.theme.muted.Render(string(turn.Mode)))
		}
		fmt.Fprintln(b, m.markdown(result.Text))
		fmt.Fprintln(b)
	}
}

func attemptEvent(t domain.Task, i int, event domain.Event) bool {
	if event.Attempt != nil {
		return *event.Attempt == i
	}
	a := t.Attempts[i]
	if a.Started.IsZero() || event.At.Before(a.Started) {
		return false
	}
	if a.DurationMS > 0 && event.At.After(a.Started.Add(time.Duration(a.DurationMS)*time.Millisecond)) {
		return false
	}
	// Older snapshots have no attempt index. Avoid assigning the same event to
	// multiple sequential attempts from the same provider.
	for _, next := range t.Attempts[i+1:] {
		if next.Provider == a.Provider && !next.Started.IsZero() && !event.At.Before(next.Started) {
			return false
		}
	}
	return strings.HasPrefix(event.Message, a.Provider+" ")
}

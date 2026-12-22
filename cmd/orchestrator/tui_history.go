package main

import (
	"fmt"
	"strings"
	"time"

	"github.com/charmbracelet/x/ansi"
	"kapell/internal/domain"
	"kapell/internal/workflow"
)

const historyMaxWidth = 120

type operationGroupID struct {
	attempt, event int
}

type operationGroup struct {
	id       operationGroupID
	row, end int
}

// History rows are wrapped before adding the guide so wrapped text retains
// its visual parent. Group row positions address the actual viewport rows.
type historyRenderer struct {
	m           *conversation
	width       int
	rows        []string
	groups      []operationGroup
	streamShown bool
}

func (r *historyRenderer) write(text, prefix string) {
	if r.width-ansi.StringWidth(prefix) < 2 {
		prefix = "│ "
	}
	width := max(2, r.width-ansi.StringWidth(prefix))
	text = strings.ReplaceAll(strings.TrimRight(text, "\n"), "\t", "    ")
	for _, row := range strings.Split(ansi.Wrap(text, width, ""), "\n") {
		r.rows = append(r.rows, prefix+row)
	}
}

func (r *historyRenderer) line(text string) { r.write(text, "") }
func (r *historyRenderer) body(text string) { r.write(text, "  ") }

func (r *historyRenderer) operation(text string) {
	r.write(r.m.theme.muted.Render("↳ "+text), "    ")
}

func (m *conversation) conversationContent() string {
	t := m.task
	if m.groupTask != t.ID {
		m.groupTask = t.ID
		m.expandedGroups, m.focusedGroup = nil, nil
	}
	m.operationGroups = nil
	r := historyRenderer{m: m, width: m.historyTextWidth()}
	if t.ID == "" {
		if m.submitted != "" {
			r.line(m.theme.heading.Render("You"))
			r.body(safeText(m.submitted))
			r.body(m.theme.muted.Render("Submitting request…"))
			return strings.Join(r.rows, "\n")
		}
		if m.notice != "" && m.updates == nil {
			return m.theme.failure.Render("! Request not submitted") + "\n" + safeText(m.notice) + "\n\nYour draft is available below."
		}
		return m.theme.heading.Render("Start a conversation") + "\n\nAsk about the project or describe a change.\nUse /sessions to open previous work."
	}
	turns := t.Turns
	if len(turns) == 0 {
		turns = []domain.Turn{{Objective: t.Handoff.Objective}}
	}
	for i, turn := range turns {
		r.line(m.theme.heading.Render("You"))
		r.body(safeText(turn.Objective))
		r.line("")
		end := len(t.Config.Workflow)
		if i+1 < len(turns) {
			end = min(end, turns[i+1].Start)
		}
		for step := max(0, turn.Start); step < end; step++ {
			r.writeStage(t, step, turn)
		}
		if i+1 < len(turns) && turn.State != "" && (turn.State != "completed" || turn.Message != "workflow completed") {
			r.line(m.theme.warning.Render(friendly(turn.Message)))
			r.line("")
		}
	}
	if m.stream != "" && !r.streamShown {
		r.line(m.theme.heading.Render("● Kapell") + m.theme.muted.Render(" · Responding"))
		r.body(m.markdown(workflow.DisplayText(m.stream)))
		r.line("")
	}
	if t.Terminal() || m.updates == nil && strings.HasPrefix(t.State, "waiting_for_") {
		r.line(m.completionSummary())
	} else {
		if t.Message != "" {
			r.line(m.theme.warning.Render(friendly(t.Message)))
		}
	}
	if m.submitted != "" {
		r.line(m.theme.heading.Render("You"))
		r.body(safeText(m.submitted))
		r.body(m.theme.muted.Render("Submitting request…"))
	}
	m.operationGroups = r.groups
	return strings.Join(r.rows, "\n") + "\n"
}

func (m *conversation) historyTextWidth() int { return min(historyMaxWidth, max(4, m.width-2)) }

func roleLabel(role string) string {
	if role == "" {
		return "Kapell"
	}
	return strings.ToUpper(role[:1]) + role[1:]
}

func attemptModel(a domain.Attempt) (string, string) {
	model, effort := a.ReportedModel, a.ReportedEffort
	if model == "" {
		model = a.Model
	}
	if effort == "" {
		effort = a.Effort
	}
	return model, effort
}

func (r *historyRenderer) attemptHeader(_ string, a domain.Attempt) {
	t := r.m.theme
	status, style := "○", t.muted
	switch a.Status {
	case "succeeded":
		status, style = "✓", t.success
		switch r.m.task.Results[a.Step].CompletionStatus {
		case "continue":
			status, style = "●", t.accent
		case "blocked":
			status, style = "!", t.warning
		}
	case "running":
		status, style = "●", t.accent
	case "failed", "validation_failed", "no_progress":
		status, style = "!", t.failure
	case "interrupted", "interrupted_write", "quota", "unavailable", "cancelled":
		status, style = "!", t.warning
	}
	model, effort := attemptModel(a)
	meta := []string{strings.TrimSpace(model + " " + effort)}
	if completion := r.m.task.Results[a.Step].CompletionStatus; completion == "continue" {
		meta = append(meta, "continuing")
	} else if completion == "blocked" {
		meta = append(meta, "blocked")
	}
	if a.Status != "succeeded" && a.Status != "running" {
		meta = append(meta, strings.ReplaceAll(a.Status, "_", " "))
	}

	header := style.Render(status) + " " + t.heading.Render(safeText("Kapell"))
	for _, part := range meta {
		if part != "" {
			header += t.muted.Render(" · " + safeText(part))
		}
	}
	r.line(header)
}

func operationSummary(operations []string) string {
	labels := []string{"shell command", "read", "file listing", "search", "file change event", "tool call", "other operation"}
	counts := make([]int, len(labels))
	for _, op := range operations {
		switch {
		case op == "Shell command" || strings.HasPrefix(op, "Shell command · "):
			counts[0]++
		case strings.HasPrefix(op, "Reading "):
			counts[1]++
		case strings.HasPrefix(op, "Listing files"):
			counts[2]++
		case strings.HasPrefix(op, "Searching"):
			counts[3]++
		case op == "File changes" || strings.HasPrefix(op, "File changes · "):
			counts[4]++
		case op == "Tool call" || strings.HasPrefix(op, "Tool call · "):
			counts[5]++
		default:
			counts[6]++
		}
	}
	var parts []string
	for i, label := range labels {
		if n := counts[i]; n > 0 {
			if n > 1 {
				if label == "search" {
					label = "searches"
				} else {
					label += "s"
				}
			}
			parts = append(parts, fmt.Sprintf("%d %s", n, label))
		}
	}
	return strings.Join(parts, " · ")
}

func (r *historyRenderer) operations(id operationGroupID, operations []string) {
	if len(operations) == 0 {
		return
	}
	if len(operations) == 1 && !strings.HasPrefix(operations[0], "Shell command") && !strings.Contains(operations[0], "\n") && ansi.StringWidth(operations[0]) <= 100 {
		r.operation(operations[0])
		return
	}
	m := r.m
	row := len(r.rows)
	arrow, prefix, style := "▸", "    ", m.theme.muted
	if m.expandedGroups[id] {
		arrow = "▾"
	}
	if m.focusedGroup != nil && *m.focusedGroup == id {
		prefix, style = "  › ", m.theme.heading
	}
	r.write(style.Render(arrow+" "+operationSummary(operations)), prefix)
	if m.expandedGroups[id] {
		for _, op := range operations {
			r.operation(op)
		}
	}
	r.groups = append(r.groups, operationGroup{id: id, row: row, end: len(r.rows)})
}

// Each turn keeps provider messages, completed operations, and results in
// stage order. Instrumentation between completed tools stays in /activity.
func (r *historyRenderer) writeStage(t domain.Task, step int, turn domain.Turn) {
	m := r.m
	stage := t.Config.Workflow[step]
	result, hasResult := t.Results[step]
	if stage.Role == "tester" && turn.Kind == domain.KindLargestFile {
		if hasResult && !result.Skipped {
			label := m.theme.success.Render("✓ Local search")
			if !result.Passed {
				label = m.theme.failure.Render("! Local search")
			}
			r.line(label + m.theme.muted.Render(" · filesystem"))
			r.body(safeText(result.Text))
			r.line("")
		} else if t.State == "testing" {
			r.line(m.theme.heading.Render("Local search") + m.theme.muted.Render(" · scanning file metadata"))
		}
		return
	}
	if stage.Role == "tester" && !stage.ProviderCheck() {
		if hasResult && !result.Skipped && !result.Passed && result.CheckFailure != "unavailable" {
			r.line(m.theme.warning.Render("! Checks failed · /checks"))
		}
		return
	}
	shown, resultShown := false, false
	for i, a := range t.Attempts {
		if a.Step != step || a.Status == "not_started" {
			continue
		}
		shown = true
		r.attemptHeader(stage.Role, a)
		var operations []string
		firstEvent := 0
		flush := func() {
			r.operations(operationGroupID{attempt: i, event: firstEvent}, operations)
			operations = nil
		}
		for eventIndex, event := range t.Events {
			if !attemptEvent(t, i, event) {
				continue
			}
			if action, ok := strings.CutPrefix(event.Message, a.Provider+" approval requested · "); ok {
				if t.Config.ApprovalPolicy == "always-allow" {
					continue
				}
				flush()
				r.body(m.theme.warning.Render("! Permission requested · " + safeText(action)))
				if m.approval == nil || eventIndex != len(t.Events)-1 {
					r.body(safeText(event.Text))
				}
				continue
			}
			if decision, ok := strings.CutPrefix(event.Message, a.Provider+" approval decision · "); ok {
				if t.Config.ApprovalPolicy == "always-allow" {
					continue
				}
				flush()
				r.body(m.theme.muted.Render("Permission decision · " + safeText(decision)))
				continue
			}
			message := strings.TrimPrefix(event.Message, a.Provider+" ")
			if message == "error" || strings.HasPrefix(message, "error · ") || message == "turn.failed" || strings.HasPrefix(message, "item.failed") {
				flush()
				r.body(m.theme.failure.Render("! " + safeText(message)))
				if event.Text != "" {
					r.body(safeText(event.Text))
				}
				continue
			}
			if event.Text != "" {
				flush()
				r.body(m.markdown(workflow.DisplayText(event.Text)))
				r.body("")
				if strings.TrimSpace(event.Text) == strings.TrimSpace(result.Text) {
					resultShown = true
				}
				continue
			}
			if operation, ok := strings.CutPrefix(message, "item.completed · "); ok {
				if len(operations) == 0 {
					firstEvent = eventIndex
				}
				if t.Worktree != "" {
					operation = strings.ReplaceAll(operation, t.Worktree+"/", "")
				}
				operations = append(operations, safeText(operation))
			}
		}
		flush()
		if turn.Mode == domain.ExecutionNative {
			state := turn.Native
			if state == nil && (len(t.Turns) == 0 || step == t.Turns[len(t.Turns)-1].Start) {
				state = t.Native
			}
			if state != nil {
				for _, diagnostic := range state.Diagnostics {
					if diagnostic.Attempt == i+1 {
						r.body(m.theme.muted.Render(safeText("Native · " + diagnostic.Action + " · " + diagnostic.Outcome)))
						if diagnostic.Reason != "" {
							r.body(safeText(diagnostic.Reason))
						}
						for _, operation := range diagnostic.Operations {
							r.operation(safeText(operation))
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
			r.body(m.theme.accent.Render("… " + safeText(operation)))
		}
		if a.Status == "running" && &t.Attempts[i] == m.currentAttempt() && m.stream != "" {
			r.body(m.markdown(workflow.DisplayText(m.stream)))
			r.streamShown = true
		}
		if a.Failure != "" {
			r.body(m.theme.warning.Render("! " + safeText(a.Failure)))
		}
		r.line("")
	}
	if hasResult && !result.Skipped && result.Text != "" && !resultShown {
		if shown {
			r.rows = r.rows[:len(r.rows)-1]
		} else {
			label := m.theme.success.Render("✓")
			if !result.Passed {
				label = m.theme.failure.Render("!")
			}
			header := label + " " + m.theme.heading.Render(safeText(roleLabel(stage.Role)))
			if turn.Mode != "" {
				header += m.theme.muted.Render(" · " + string(turn.Mode))
			}
			r.line(header)
		}
		r.body(m.markdown(workflow.DisplayText(result.Text)))
		r.line("")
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

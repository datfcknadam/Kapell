package main

import (
	"context"
	"fmt"
	"image"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"
	"unicode/utf8"

	tea "github.com/charmbracelet/bubbletea"
	"github.com/charmbracelet/x/ansi"
	"kapell/configs"
	"kapell/internal/domain"
	"kapell/internal/storage"
	"kapell/internal/workflow"
	"kapell/internal/workspace"
)

func TestConversationPasteAndPalette(t *testing.T) {
	m := newConversation(context.Background(), workflow.Engine{Dir: t.TempDir()}, "/project")
	request := "/exit\n## Задание\n" + strings.Repeat("строка\n", 400)
	m.Update(tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune(request), Paste: true})
	if m.editor.Value() != request || len(m.matches()) != 0 || m.updates != nil {
		t.Fatal("paste changed or executed the prompt")
	}
	marker := fmt.Sprintf("[%d chars]", utf8.RuneCountInString(request))
	if m.editor.Model.Value() != marker || !strings.Contains(m.View(), marker) {
		t.Fatal("large paste was not compacted")
	}
	m.Update(tea.KeyMsg{Type: tea.KeyCtrlP})
	if len(m.matches()) == 0 {
		t.Fatal("palette unavailable with an existing draft")
	}
	m.Update(tea.KeyMsg{Type: tea.KeyEsc})
	if m.editor.Value() != request || m.editor.Model.Value() != marker {
		t.Fatal("palette lost the draft")
	}
	if err := m.saveDraft(); err != nil {
		t.Fatal(err)
	}
	m.editor.Reset()
	m.loadDraft()
	if m.editor.Value() != request {
		t.Fatal("draft recovery changed the prompt")
	}
}

func TestCompactPasteEditing(t *testing.T) {
	m := newConversation(t.Context(), workflow.Engine{}, "/project")
	paste := strings.Repeat("日本語🚀\t\n", 200)
	marker := fmt.Sprintf("[%d chars]", utf8.RuneCountInString(paste))
	key := func(k tea.KeyType) { m.Update(tea.KeyMsg{Type: k}) }
	insert := func(value string, paste bool) {
		m.Update(tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune(value), Paste: paste})
	}
	insert(marker+" before ", false)
	insert(paste, true)
	insert(paste, true)
	insert(" after", false)
	if got := m.editor.Value(); got != marker+" before "+paste+paste+" after" {
		t.Fatalf("expanded draft differs: %q", got)
	}
	for range len(" after") {
		key(tea.KeyLeft)
	}
	key(tea.KeyLeft) // Jump from the end of the second paste to its start.
	key(tea.KeyDelete)
	if got := m.editor.Value(); got != marker+" before "+paste+" after" {
		t.Fatal("Delete did not remove exactly one paste")
	}
	key(tea.KeyBackspace)
	if got := m.editor.Value(); got != marker+" before  after" || len(m.editor.blocks) != 0 {
		t.Fatal("Backspace did not remove the adjacent paste")
	}
	key(tea.KeyHome)
	key(tea.KeyDelete)
	if got := m.editor.Value(); got != marker[1:]+" before  after" {
		t.Fatal("literal marker was treated as a paste")
	}
	key(tea.KeyEnd)
	insert(paste, true)
	key(tea.KeyCtrlW)
	if got := m.editor.Value(); got != marker[1:]+" before  after" {
		t.Fatal("word deletion left part of a paste")
	}
}

func tuiGoFixture(t *testing.T) (string, string) {
	t.Helper()
	repo := t.TempDir()
	path := filepath.Join(repo, "value.go")
	const source = `package fixture

func Clamp(n int)int{return n}

type A struct{}
type B struct{}

func (A) Count() {}
func (B) Count() {}
`
	if err := os.WriteFile(path, []byte(source), 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("value.go", filepath.Join(repo, "link.go")); err != nil {
		t.Fatal(err)
	}
	for _, args := range [][]string{
		{"init", "-q"},
		{"add", "--", "value.go", "link.go"},
		{"-c", "user.name=Fixture", "-c", "user.email=fixture@example.invalid", "-c", "commit.gpgsign=false", "commit", "-qm", "base"},
	} {
		if _, err := workspace.Git(t.Context(), repo, args...); err != nil {
			t.Fatal(err)
		}
	}
	return repo, path
}

func TestConversationLocalGoCommands(t *testing.T) {
	repo, path := tuiGoFixture(t)
	const draftSource = "package fixture\nfunc Unsaved() {}\n"
	if err := os.WriteFile(path, []byte(draftSource), 0600); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct{ command, want string }{
		{"/decl Clamp value.go", "value.go:3:6"},
		{"/decl Count value.go", "Found 2 declarations"},
		{"/decl Unsaved value.go", "No declaration"},
		{"/format-go value.go", "func Clamp(n int) int { return n }"},
		{"/format-go link.go", "is not a regular Go file"},
		{"/format-go ../value.go", "repository-relative path"},
	} {
		t.Run(tc.command, func(t *testing.T) {
			m := newConversation(t.Context(), workflow.Engine{}, repo)
			m.Update(tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune(tc.command), Paste: true})
			_, cmd := m.Update(tea.KeyMsg{Type: tea.KeyEnter})
			got := m.notice
			if cmd != nil {
				m.Update(cmd())
				got = m.details
			}
			if !strings.Contains(got, tc.want) || m.updates != nil || m.task.ID != "" {
				t.Fatalf("local command result %q, task %q", got, m.task.ID)
			}
		})
	}
	if data, err := os.ReadFile(path); err != nil || string(data) != draftSource {
		t.Fatalf("working file changed: %q, %v", data, err)
	}
}

func TestConversationNativeCommandRespectsModelBudget(t *testing.T) {
	repo, _ := tuiGoFixture(t)
	root := t.TempDir()
	store, err := storage.Open(root)
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	m := newConversation(t.Context(), workflow.Engine{Dir: root, Store: store}, repo)
	m.policy, m.explicit = filepath.Join(root, "config.yaml"), true
	const config = `execution_mode: auto
context_bytes: 8192
resources:
  allowed_models: [gpt-6-luna]
routing:
  classifier:
    mode: off
workflow:
  - role: tester
    provider: local
checks:
  - [git, diff, --check]
`
	if err := os.WriteFile(m.policy, []byte(config), 0600); err != nil {
		t.Fatal(err)
	}
	const objective = "Fix Clamp in value.go."
	m.editor.SetValue("/native " + objective)
	_, wait := m.Update(tea.KeyMsg{Type: tea.KeyEnter})
	if wait == nil {
		t.Fatalf("native command did not start: %s", m.notice)
	}
	m.work.Wait()
	update := wait().(runUpdate)
	if update.err != nil || update.task.State != "waiting_for_budget" || len(update.task.Attempts) != 0 ||
		len(update.task.Turns) != 1 || update.task.Turns[0].Mode != domain.ExecutionNative ||
		update.task.Turns[0].Objective != objective || update.task.Native == nil || !update.task.Native.SinglePass {
		t.Fatalf("native route: state=%s attempts=%d turns=%+v err=%v",
			update.task.State, len(update.task.Attempts), update.task.Turns, update.err)
	}
}

func TestConversationFirstRunGolden(t *testing.T) {
	m := newConversation(context.Background(), workflow.Engine{}, "/project")
	got := m.content()
	want, err := os.ReadFile("testdata/conversation-first-run.golden")
	if err != nil {
		t.Fatal(err)
	}
	if got != strings.TrimSuffix(string(want), "\n") {
		t.Fatalf("first run content changed: %q", got)
	}
	for _, size := range [][2]int{{80, 24}, {100, 30}, {120, 40}, {160, 50}, {200, 60}} {
		m.Update(tea.WindowSizeMsg{Width: size[0], Height: size[1]})
		frame := m.View()
		for _, line := range strings.Split(frame, "\n") {
			if ansi.StringWidth(line) > size[0] {
				t.Fatalf("frame line exceeds %v: %q", size, line)
			}
		}
		if strings.Count(frame, "\n") >= size[1] || !strings.Contains(frame, "Describe your next task") {
			t.Fatalf("layout at %v: %q", size, frame)
		}
	}
}

func TestUnexecutedChecks(t *testing.T) {
	m := newConversation(context.Background(), workflow.Engine{}, "/project")
	m.task = domain.Task{ID: "private-id", State: "completed", Handoff: domain.Handoff{Objective: "Question"}}
	if got := m.content(); !strings.Contains(got, "Checks not run") || strings.Contains(got, "private-id") {
		t.Fatal(got)
	}
}

func TestRunMailboxCoalescesWithoutLosingAcceptance(t *testing.T) {
	b := &runMailbox{ready: make(chan struct{}, 1)}
	b.publish(runUpdate{task: domain.Task{ID: "one", State: "pending"}, saved: true})
	var workers sync.WaitGroup
	for range 8 {
		workers.Go(func() {
			for range 100 {
				b.publish(runUpdate{text: "delta"})
			}
		})
	}
	workers.Wait()
	b.publish(runUpdate{task: domain.Task{ID: "one", State: "implementing"}})
	message := waitRun(t.Context(), b)().(runUpdate)
	if !message.saved || message.task.State != "implementing" {
		t.Fatalf("lost persisted request or newest snapshot: %+v", message)
	}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if msg := waitRun(ctx, b)(); msg != nil {
		t.Fatalf("subscriber returned %v after cancellation", msg)
	}
}

func TestMailboxKeepsMessageBoundaryDuringCoalescing(t *testing.T) {
	b := &runMailbox{ready: make(chan struct{}, 1)}
	b.publish(runUpdate{text: "old streamed message"})
	b.publish(runUpdate{task: domain.Task{ID: "one"}, clearText: true})
	b.publish(runUpdate{task: domain.Task{ID: "one"}})
	message := waitRun(t.Context(), b)().(runUpdate)
	if !message.clearText || message.text != "" {
		t.Fatalf("old streamed text would be repeated: %+v", message)
	}
}

func TestActiveConversationRemainsInteractive(t *testing.T) {
	ctx, cancel := context.WithCancelCause(t.Context())
	defer cancel(nil)
	m := newConversation(t.Context(), workflow.Engine{}, "/project")
	request := strings.Repeat("Keep the full request.\n", 250)
	m.submitted = request
	m.updates = &runMailbox{ready: make(chan struct{}, 1)}
	m.cancel = cancel
	m.started = time.Now().Add(-5 * time.Minute)
	m.Update(runUpdate{saved: true, task: domain.Task{ID: "saved", State: "implementing",
		Handoff:  domain.Handoff{Objective: request},
		Attempts: []domain.Attempt{{Provider: "codex", Status: "running", Model: "gpt-6-sol", Started: m.started}},
	}})
	if m.editor.Value() != "" || m.task.Handoff.Objective != request || strings.Count(ansi.Strip(m.content()), "│ Keep the full request.") != 250 {
		t.Fatal("submitted request was not moved out of the editor")
	}
	m.Update(heartbeat(time.Now()))
	if got := m.View(); !strings.Contains(got, "No recent activity") || !strings.Contains(got, "Elapsed 5m") {
		t.Fatal(got)
	}
	m.Update(tea.WindowSizeMsg{Width: 100, Height: 30})
	m.Update(tea.KeyMsg{Type: tea.KeyCtrlP})
	if !m.paletteOpen || !strings.Contains(m.View(), "Keyboard shortcuts") {
		t.Fatal("command palette failed during active work")
	}
	m.Update(tea.KeyMsg{Type: tea.KeyEsc})
	m.Update(tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune("next draft")})
	m.Update(tea.KeyMsg{Type: tea.KeyEnter})
	if m.editor.Value() != "next draft" || !strings.Contains(m.View(), "current task") {
		t.Fatal("draft editing or submission guard failed")
	}
	m.Update(tea.KeyMsg{Type: tea.KeyEsc})
	if got := m.View(); !strings.Contains(got, "Cancellation requested") || context.Cause(ctx) != workflow.ErrUserCancelled {
		t.Fatal(got)
	}
	m.Update(runUpdate{done: true, task: domain.Task{ID: "saved", State: "cancelled"}})
	if m.updates != nil || !strings.Contains(m.View(), "Cancelled") {
		t.Fatal("terminal cancellation was not visible")
	}
}

func TestResourceObservationAndUsage(t *testing.T) {
	m := newConversation(t.Context(), workflow.Engine{}, "/project")
	if got := m.resourceBar(80); !strings.Contains(got, "5h N/A · Week N/A") {
		t.Fatal(got)
	}
	used := 100
	q := domain.Quota{State: "exhausted", Source: "account/rateLimits/read", ObservedAt: time.Now().Add(-3 * time.Minute),
		Windows: map[string]domain.QuotaWindow{"primary": {UsedPercent: &used, WindowMinutes: 300, ResetsAt: time.Now().Add(time.Hour)}}}
	m.Update(resourceUpdate{quotas: map[string]domain.Quota{"codex": q}})
	if got := m.resourceBar(80); !strings.Contains(got, "5h 0% LOW stale") {
		t.Fatal(got)
	}
	m.Update(resourceUpdate{quotas: map[string]domain.Quota{"codex": {State: "unknown"}}})
	if got := m.resourceBar(80); !strings.Contains(got, "5h 0% LOW stale") {
		t.Fatal("transient error discarded last observation", got)
	}
	available, in, out := 22, int64(29), int64(13)
	q.ObservedAt = time.Now()
	q.Windows["primary"] = domain.QuotaWindow{UsedPercent: &available, WindowMinutes: 300}
	m.Update(resourceUpdate{quotas: map[string]domain.Quota{"codex": q}})
	m.task.Attempts = []domain.Attempt{{Usage: domain.Usage{Input: &in, Output: &out}}, {Usage: domain.Usage{Scope: "thread_total", Input: &in}}}
	if got := m.usage(); !strings.Contains(got, "5h · 78%") || !strings.Contains(got, "input 29 · output 13 · cached N/A · total 42") {
		t.Fatal(got)
	}
}

func TestDraftRejectedThenSavedAndScroll(t *testing.T) {
	m := newConversation(t.Context(), workflow.Engine{}, "/project")
	m.submitted = "Keep this draft"
	m.updates = &runMailbox{ready: make(chan struct{}, 1)}
	_, m.cancel = context.WithCancelCause(t.Context())
	m.Update(runUpdate{done: true, err: os.ErrPermission})
	if m.editor.Value() != "Keep this draft" || !strings.Contains(m.content(), "Request not submitted") {
		t.Fatal(m.View())
	}
	m.submitted = m.editor.Value()
	m.editor.Reset()
	m.updates = &runMailbox{ready: make(chan struct{}, 1)}
	_, m.cancel = context.WithCancelCause(t.Context())
	long := strings.Repeat("Long response with a detailed explanation.\n", 100)
	task := domain.Task{ID: "one", State: "implementing", Turns: []domain.Turn{{Objective: "Keep this draft"}}, Config: domain.Config{Workflow: []domain.Step{{Role: "implementer"}}}, Results: map[int]domain.Result{0: {Text: long}}}
	m.Update(runUpdate{saved: true, task: task})
	if m.editor.Value() != "" || m.editor.Line() != 0 {
		t.Fatal("editor was not reset")
	}
	m.Update(tea.KeyMsg{Type: tea.KeyPgUp})
	offset := m.history.YOffset
	if m.conversationFollowing {
		t.Fatal("viewport is unexpectedly following")
	}
	m.Update(runUpdate{text: "New streamed response", at: time.Now()})
	if m.history.YOffset != offset {
		t.Fatal("new response moved manual scroll position")
	}
	m.command("/request")
	m.layout()
	m.Update(tea.KeyMsg{Type: tea.KeyEsc})
	if m.history.YOffset != offset {
		t.Fatal("closing request panel moved history position")
	}
	m.Update(tea.WindowSizeMsg{Width: 100, Height: 30})
	if m.conversationFollowing {
		t.Fatal("resize started following")
	}
}

func TestSubmitImmediatelyAndRestoreRejectedRequest(t *testing.T) {
	m := newConversation(t.Context(), workflow.Engine{Dir: t.TempDir()}, "/project")
	m.policy = filepath.Join(t.TempDir(), "missing.yaml")
	m.explicit = true
	request := "First request\n" + strings.Repeat("details\n", 200)
	marker := fmt.Sprintf("[%d chars]", utf8.RuneCountInString(request))
	m.Update(tea.KeyMsg{Type: tea.KeyRunes, Paste: true, Runes: []rune(request)})
	_, wait := m.Update(tea.KeyMsg{Type: tea.KeyEnter})
	if m.editor.Value() != "" || !strings.Contains(m.content(), "First request") ||
		!strings.Contains(m.content(), "Submitting request") || m.draftText() != request {
		t.Fatal("request did not move to history immediately", m.View())
	}
	m.Update(tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune("Next draft")})
	m.work.Wait()
	update := wait().(runUpdate)
	if !update.done || update.err == nil {
		t.Fatal("expected a rejected request", update)
	}
	m.Update(update)
	if m.editor.Value() != request+"\n\nNext draft" || m.editor.Model.Value() != marker+"\n\nNext draft" || m.submitted != "" {
		t.Fatal("rejected request or next draft lost", m.editor.Value())
	}
}

func TestAcceptedSubmissionPreservesIdenticalNewDraft(t *testing.T) {
	m := newConversation(t.Context(), workflow.Engine{}, "/project")
	m.submitted = "repeat"
	m.editor.SetValue("repeat")
	m.updates = &runMailbox{ready: make(chan struct{}, 1)}
	m.Update(runUpdate{saved: true, task: domain.Task{ID: "one", State: "pending", Turns: []domain.Turn{{Objective: "repeat"}}}})
	if m.editor.Value() != "repeat" || m.submitted != "" {
		t.Fatal("new draft was cleared by persistence of the previous request")
	}
}

func TestApprovalCardKeepsDraftAndRequiresExplicitDecision(t *testing.T) {
	m := newConversation(t.Context(), workflow.Engine{}, "/project")
	m.editor.SetValue("next draft")
	m.updates = &runMailbox{ready: make(chan struct{}, 1)}
	prompt := &approvalPrompt{ctx: t.Context(), reply: make(chan domain.ApprovalDecision, 1),
		request: domain.ApprovalRequest{Kind: "Command", Provider: "codex", Details: "go test ./...\n" + strings.Repeat("Long preview\n", 30),
			Choices: []domain.ApprovalDecision{domain.ApproveOnce, domain.ApproveSession, domain.Decline, domain.CancelApproval}}}
	m.Update(runUpdate{approval: prompt})
	for _, size := range [][2]int{{80, 24}, {100, 30}, {120, 40}} {
		m.Update(tea.WindowSizeMsg{Width: size[0], Height: size[1]})
		frame := ansi.Strip(m.View())
		if !strings.Contains(frame, "Permission required") || !strings.Contains(frame, "go test ./...") ||
			!strings.Contains(frame, "❯ 3. Deny") || !strings.Contains(frame, "Cancel this task") {
			t.Fatal(frame)
		}
		if len(strings.Split(frame, "\n")) > size[1] {
			t.Fatalf("approval card exceeds terminal height: %v", size)
		}
		for _, line := range strings.Split(frame, "\n") {
			if ansi.StringWidth(line) > size[0] {
				t.Fatal("approval card exceeds terminal width", line)
			}
		}
	}
	m.Update(tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune("1"), Paste: true})
	if m.approval.choice != 2 {
		t.Fatal("pasted input changed approval selection")
	}
	m.Update(tea.KeyMsg{Type: tea.KeyPgDown})
	if m.approval.preview.YOffset == 0 {
		t.Fatal("approval details cannot be scrolled")
	}
	m.Update(tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune("1")})
	select {
	case <-prompt.reply:
		t.Fatal("selection alone approved action")
	default:
	}
	m.Update(tea.KeyMsg{Type: tea.KeyEnter})
	if decision := <-prompt.reply; decision != domain.ApproveOnce || m.editor.Value() != "next draft" || m.approval != nil {
		t.Fatal("approval did not preserve the draft", decision, m.editor.Value())
	}
}

func TestApprovalEscapeAndExpiredRequestNeverGrant(t *testing.T) {
	m := newConversation(t.Context(), workflow.Engine{}, "/project")
	m.updates = &runMailbox{ready: make(chan struct{}, 1)}
	ctx, cancel := context.WithCancel(t.Context())
	p := &approvalPrompt{ctx: ctx, reply: make(chan domain.ApprovalDecision, 1),
		request: domain.ApprovalRequest{Kind: "Command", Details: "command", Choices: []domain.ApprovalDecision{domain.ApproveOnce, domain.Decline}}}
	m.Update(runUpdate{approval: p})
	m.Update(tea.KeyMsg{Type: tea.KeyEsc})
	if decision := <-p.reply; decision != domain.Decline {
		t.Fatal(decision)
	}
	m.Update(runUpdate{approval: p})
	cancel()
	m.Update(heartbeat(time.Now()))
	if m.approval != nil || len(p.reply) != 0 {
		t.Fatal("expired permission generated a decision")
	}
}

func TestScreenSelectionCopiesPlainUnicodeAndReverseDrag(t *testing.T) {
	s := screenSelection{
		rows:  []string{"prefix \x1b[34mпривет 世界\x1b[0m", "ещё текст   "},
		start: image.Pt(2, 1),
		end:   image.Pt(7, 0),
	}
	if got := s.text(); got != "привет 世界\nещё" {
		t.Fatalf("selection: %q", got)
	}
	if got := ansi.Strip(s.render()); got != ansi.Strip(strings.Join(s.rows, "\n")) {
		t.Fatalf("highlight changed visible text: %q", got)
	}
	wide := screenSelection{rows: []string{"A界B"}, start: image.Pt(2, 0), end: image.Pt(3, 0)}
	if got := wide.text(); got != "界B" {
		t.Fatalf("wide character selection: %q", got)
	}
}

func TestHistorySelectionAcrossScrolling(t *testing.T) {
	m := newConversation(t.Context(), workflow.Engine{}, "/project")
	var request strings.Builder
	for i := 0; i < 80; i++ {
		fmt.Fprintf(&request, "line %02d 世界\n", i)
	}
	m.task = domain.Task{ID: "selection", State: "implementing", Turns: []domain.Turn{{Objective: request.String()}}}
	m.layout()
	m.Update(tea.KeyMsg{Type: tea.KeyCtrlHome})
	m.Update(tea.MouseMsg{Button: tea.MouseButtonLeft, Action: tea.MouseActionPress, X: 2, Y: historyTop + 1})
	s := m.selection
	if s == nil || !s.history || !s.dragging {
		t.Fatal("history selection was not started")
	}
	// Drag past the lower edge and keep the mouse there to scroll.
	m.Update(tea.MouseMsg{Button: tea.MouseButtonLeft, Action: tea.MouseActionMotion, X: 40, Y: historyTop + m.history.Height})
	m.Update(selectionScroll{s})
	if m.history.YOffset < 2 {
		t.Fatal("dragging past the viewport did not scroll")
	}
	for range 5 {
		m.Update(tea.MouseMsg{Button: tea.MouseButtonWheelDown, Action: tea.MouseActionPress, X: 40, Y: historyTop + m.history.Height - 1})
	}
	m.Update(tea.KeyMsg{Type: tea.KeyPgDown})
	if m.selection != s || s.end.Y-s.start.Y < m.history.Height || !strings.Contains(m.View(), "\x1b[7m") {
		t.Fatal("selection was lost while scrolling")
	}
	// Incoming history should not replace the rows under an active drag.
	m.Update(runUpdate{text: "New live output", at: time.Now()})
	if m.selection != s || !m.contentDirty || strings.Contains(strings.Join(m.historyRows, "\n"), "New live output") {
		t.Fatal("live output replaced the selection snapshot")
	}
	_, copyCmd := m.Update(tea.MouseMsg{Button: tea.MouseButtonLeft, Action: tea.MouseActionRelease, X: 40, Y: historyTop + m.history.Height - 1})
	if copyCmd == nil || s.dragging || !strings.HasPrefix(s.text(), "line 00 世界\nline 01 世界") || strings.Contains(s.text(), "│") {
		t.Fatalf("copy did not retain the selected history: %q", s.text())
	}
	if !strings.Contains(strings.Join(m.historyRows, "\n"), "New live output") {
		t.Fatal("history did not catch up after the drag")
	}
	m.Update(tea.MouseMsg{Button: tea.MouseButtonWheelUp, Action: tea.MouseActionPress, X: 10, Y: historyTop + 1})
	if m.selection != s {
		t.Fatal("scrolling after release cleared selection")
	}
	_, copyCmd = m.Update(tea.KeyMsg{Type: tea.KeyCtrlC})
	if copyCmd == nil || m.selection != nil {
		t.Fatal("Ctrl+C did not copy the history selection")
	}
}

func TestOperationGroupsAndStageHeaders(t *testing.T) {
	t.Setenv("NO_COLOR", "1")
	m := newConversation(t.Context(), workflow.Engine{}, "/project")
	planner, implementer := 0, 1
	longCommand := "rg " + strings.Repeat("long-path/", 14)
	m.task = domain.Task{
		ID: "grouped", State: "implementing", Turns: []domain.Turn{{Objective: strings.Repeat("A long request. ", 40)}},
		Config: domain.Config{Workflow: []domain.Step{{Role: "planner"}, {Role: "implementer"}}},
		Attempts: []domain.Attempt{
			{Step: 0, Status: "succeeded", Provider: "chatgpt-plan", Model: "requested", ReportedModel: "planner-model", ReportedEffort: "low", DurationMS: 12000},
			{Step: 1, Status: "running", Provider: "codex", Model: "implementation-model", Effort: "medium", ToolActive: true, Activity: &domain.ProviderEvent{Operation: "Shell command · Active check"}},
		},
		Events: []domain.Event{
			{Attempt: &planner, Text: "Plan first."},
			{Attempt: &planner, Message: "chatgpt-plan item.completed · Reading main.go"},
			{Attempt: &planner, Message: "chatgpt-plan item.started · Shell command · hidden command"},
			{Attempt: &planner, Message: "chatgpt-plan item.completed · Shell command · hidden command"},
			{Attempt: &planner, Message: "chatgpt-plan item.completed · File changes · x.go, y.go"},
			{Attempt: &planner, Text: "Plan complete."},
			{Attempt: &implementer, Message: "codex item.completed · Shell command · " + longCommand},
			{Attempt: &implementer, Message: "codex approval requested · Command", Text: "Permission details"},
			{Attempt: &implementer, Message: "codex item.completed · Reading another.go"},
			{Attempt: &implementer, Text: "Editing."},
		},
	}
	m.editor.SetValue("next draft")
	m.Update(tea.WindowSizeMsg{Width: 200, Height: 40})
	content := ansi.Strip(strings.Join(m.historyRows, "\n"))
	for _, want := range []string{"✓ Planner · chatgpt-plan · planner-model · low · 12s", "● Implementer · codex · implementation-model · medium", "▸ 1 shell command · 1 read · 1 file change event", "! Permission requested", "Reading another.go", "… Shell command · Active check"} {
		if !strings.Contains(content, want) {
			t.Fatalf("missing %q in %s", want, content)
		}
	}
	if len(m.operationGroups) != 2 || strings.Contains(content, "hidden command") || strings.Contains(content, longCommand) {
		t.Fatal("operation groups were not collapsed independently")
	}
	for _, line := range m.historyRows {
		if ansi.StringWidth(line) > historyMaxWidth {
			t.Fatalf("history line exceeds reading width: %q", line)
		}
	}
	m.Update(tea.KeyMsg{Type: tea.KeyCtrlHome})
	m.Update(tea.KeyMsg{Type: tea.KeyCtrlG})
	first := *m.focusedGroup
	m.Update(tea.KeyMsg{Type: tea.KeyEnter})
	if !m.expandedGroups[first] || !strings.Contains(strings.Join(m.historyRows, "\n"), "hidden command") || m.editor.Value() != "next draft" {
		t.Fatal("group Enter did not unfold the operations")
	}
	m.Update(tea.KeyMsg{Type: tea.KeyDown})
	second := *m.focusedGroup
	m.Update(tea.KeyMsg{Type: tea.KeyEnter})
	if first == second || !m.expandedGroups[second] || !m.expandedGroups[first] {
		t.Fatal("groups could not be opened independently")
	}
	ctx, cancel := context.WithCancelCause(t.Context())
	defer cancel(nil)
	m.cancel, m.updates = cancel, &runMailbox{}
	offset := m.history.YOffset
	m.Update(runUpdate{text: "Live response", at: time.Now()})
	if m.focusedGroup == nil || *m.focusedGroup != second || m.history.YOffset != offset {
		t.Fatal("live output moved the focused group")
	}
	m.Update(tea.KeyMsg{Type: tea.KeyEsc})
	if m.focusedGroup != nil || ctx.Err() != nil || m.editor.Value() != "next draft" {
		t.Fatal("Esc did not return to the composer safely")
	}
	m.command("/activity")
	m.layout()
	if got := ansi.Strip(m.content()); !strings.Contains(got, longCommand) || !strings.Contains(got, "hidden command") {
		t.Fatal("full recorded commands are unavailable")
	}
}

func TestWorkspaceSelectionKeepsDraftsAndTaskBases(t *testing.T) {
	root, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	repo, target := filepath.Join(root, "main"), filepath.Join(root, "next branch")
	if err := os.Mkdir(repo, 0700); err != nil {
		t.Fatal(err)
	}
	for _, args := range [][]string{
		{"init", "-b", "main"},
		{"-c", "user.name=Fixture", "-c", "user.email=fixture@example.invalid", "commit", "--allow-empty", "-m", "base"},
		{"worktree", "add", "-b", "next", target},
		{"worktree", "add", "--detach", filepath.Join(root, "detached")},
	} {
		if _, err := workspace.Git(t.Context(), repo, args...); err != nil {
			t.Fatal(err)
		}
	}
	store, err := storage.Open(root)
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	m := newConversation(t.Context(), workflow.Engine{Dir: root, Store: store}, repo)
	m.editor.SetValue("main draft")
	m.task = domain.Task{ID: "main-task", Repo: repo, Revision: "old-base", Worktree: "/task/main"}
	m.command("/workspace")
	if len(m.workspaces) != 2 || !strings.Contains(m.workspaceContent(), "Task base: old-base") {
		t.Fatal(m.workspaceContent())
	}
	m.Update(tea.KeyMsg{Type: tea.KeyDown})
	if !strings.Contains(m.workspaceContent(), target) {
		t.Fatal(m.workspaceContent())
	}
	m.Update(tea.KeyMsg{Type: tea.KeyEnter})
	if m.project != target || m.task.ID != "" || m.editor.Value() != "" {
		t.Fatal("worktree selection did not switch project", m.project, m.task.ID, m.editor.Value())
	}
	m.editor.SetValue("next draft")
	m.command("/workspace")
	m.Update(tea.KeyMsg{Type: tea.KeyUp})
	m.Update(tea.KeyMsg{Type: tea.KeyEnter})
	if m.project != repo || m.editor.Value() != "main draft" {
		t.Fatal("worktree switch lost source draft", m.project, m.editor.Value())
	}
}

func TestRecoveryConfirmationAndPalette(t *testing.T) {
	m := newConversation(t.Context(), workflow.Engine{}, "/project")
	m.task = domain.Task{ID: "interrupted", State: "waiting_for_user", Attempts: []domain.Attempt{{Status: "interrupted_write"}}}
	m.showRecovery()
	if m.panel != "/recovery" {
		t.Fatal("recovery not shown")
	}
	m.Update(tea.KeyMsg{Type: tea.KeyDown})
	m.Update(tea.KeyMsg{Type: tea.KeyDown})
	m.Update(tea.KeyMsg{Type: tea.KeyEnter})
	if m.recoveryConfirm != 2 || m.updates != nil || !strings.Contains(m.content(), "continue the saved workflow through validation") {
		t.Fatal(m.content())
	}
	m.Update(tea.KeyMsg{Type: tea.KeyEsc})
	if m.recoveryConfirm != -1 || m.panel != "/recovery" || m.updates != nil {
		t.Fatal("escape did not dismiss confirmation safely")
	}
	m.editor.SetValue("next draft")
	m.Update(tea.KeyMsg{Type: tea.KeyCtrlP})
	m.Update(tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune("us")})
	if !strings.Contains(m.View(), "/usage") {
		t.Fatal(m.View())
	}
	m.Update(tea.KeyMsg{Type: tea.KeyTab})
	if m.editor.Value() != "/usage" {
		t.Fatal(m.editor.Value())
	}
	m.Update(tea.KeyMsg{Type: tea.KeyEsc})
	if m.editor.Value() != "next draft" || m.panel != "/recovery" {
		t.Fatal("palette lost recovery or draft")
	}
}

func TestConversationMarkdownAndCompletion(t *testing.T) {
	m := newConversation(t.Context(), workflow.Engine{}, "/project")
	rendered := m.markdown("# Heading\n- list\n| Column | Value |\n| --- | --- |\n| α | 2 |\n```go\nfunc test() {}\n```\n\x1b[31m")
	for _, want := range []string{"Heading", "• list", "Column │ Value", "α      │ 2", "func test() {}"} {
		if !strings.Contains(rendered, want) {
			t.Fatalf("missing %q: %s", want, rendered)
		}
	}
	m.task = domain.Task{State: "completed", ID: "done", Config: domain.Config{Workflow: []domain.Step{{Role: "implementer"}, {Role: "tester"}}, Checks: [][]string{{"go", "test", "./..."}}}, Results: map[int]domain.Result{0: {Passed: true}, 1: {Passed: true}}}
	if got := m.completionSummary(); !strings.Contains(got, "✓ go test ./...") || !strings.Contains(got, "✓ Execution completed") {
		t.Fatal(got)
	}
	m.task.Results[1] = domain.Result{Passed: false, Text: "go: passed"}
	if got := m.completionSummary(); strings.Contains(got, "✓ go test") || !strings.Contains(got, "Checks failed") {
		t.Fatal(got)
	}
}

func TestConversationScreenGoldens(t *testing.T) {
	t.Setenv("NO_COLOR", "1")
	m := newConversation(t.Context(), workflow.Engine{}, "/project")
	m.connection = "Codex connected"
	m.profile = "economy · auto"
	cases := []struct {
		name    string
		prepare func()
	}{
		{"first-run", func() {}},
		{"palette", func() { m.editor.SetValue("/us") }},
		{"recovery", func() {
			m.editor.Reset()
			m.task = domain.Task{ID: "recovery", State: "waiting_for_user", Attempts: []domain.Attempt{{Status: "interrupted_write"}}}
			m.showRecovery()
		}},
		{"completion", func() {
			m.closePanel()
			m.task = domain.Task{ID: "complete", State: "completed", Turns: []domain.Turn{{Objective: "Fix transaction handling."}}, Config: domain.Config{Workflow: []domain.Step{{Role: "implementer"}, {Role: "tester"}}, Checks: [][]string{{"go", "test", "./..."}}}, Results: map[int]domain.Result{0: {Passed: true, Text: "## Changes\n- Fixed rollback"}, 1: {Passed: true}}}
			m.changeSummary = "2 changed files · +20 / -4 lines"
		}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			tc.prepare()
			m.Update(tea.WindowSizeMsg{Width: 100, Height: 30})
			lines := strings.Split(ansi.Strip(m.View()), "\n")
			for i, line := range lines {
				lines[i] = strings.TrimRight(line, " ")
			}
			got := strings.Join(lines, "\n") + "\n"
			path := "testdata/screen-" + tc.name + ".golden"
			if os.Getenv("UPDATE_GOLDEN") == "1" {
				if err := os.WriteFile(path, []byte(got), 0600); err != nil {
					t.Fatal(err)
				}
			}
			want, err := os.ReadFile(path)
			if err != nil || string(want) != got {
				t.Fatalf("screen differs: %v\n%s", err, got)
			}
		})
	}
}

func TestSettingsPersistAndKeepDraft(t *testing.T) {
	m := newConversation(t.Context(), workflow.Engine{}, "/project")
	m.policy = filepath.Join(t.TempDir(), "config.yaml")
	config := strings.Replace(string(configs.Default), "max_seconds: 900", "max_seconds: 900\n  allowed_models: [] # deliberately block new models", 1)
	if err := os.WriteFile(m.policy, []byte(config), 0600); err != nil {
		t.Fatal(err)
	}
	m.editor.SetValue("Unsubmitted draft")
	m.command("/config")
	m.layout()
	if m.settings == nil || !strings.Contains(m.View(), "Time limit (seconds)") {
		t.Fatal(m.View())
	}
	m.Update(tea.KeyMsg{Type: tea.KeyEnter})
	m.Update(tea.KeyMsg{Type: tea.KeyCtrlU})
	m.Update(tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune("-1")})
	m.Update(tea.KeyMsg{Type: tea.KeyEnter})
	m.Update(tea.KeyMsg{Type: tea.KeyCtrlS})
	if m.settings == nil || !strings.Contains(m.settings.error, "non-negative integer") {
		t.Fatal(m.View())
	}
	m.Update(tea.KeyMsg{Type: tea.KeyEnter})
	m.Update(tea.KeyMsg{Type: tea.KeyCtrlU})
	m.Update(tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune("7200")})
	m.Update(tea.KeyMsg{Type: tea.KeyEnter})
	m.Update(tea.KeyMsg{Type: tea.KeyCtrlS})
	if m.settings != nil || m.editor.Value() != "Unsubmitted draft" {
		t.Fatal(m.View())
	}
	cfg, err := readConfig(m.policy)
	if err != nil || cfg.Resources.MaxSeconds != 7200 || cfg.Resources.AllowedModels == nil || len(cfg.Resources.AllowedModels) != 0 {
		t.Fatalf("settings not preserved: %+v, %v", cfg.Resources, err)
	}
	data, err := os.ReadFile(m.policy)
	if err != nil || !strings.Contains(string(data), "deliberately block new models") {
		t.Fatal("existing YAML comment was lost", err)
	}
	m.command("/config")
	m.settings.selected = len(m.settings.fields) + 1
	m.Update(tea.KeyMsg{Type: tea.KeyEnter})
	if m.settings.yamlEditor == nil {
		t.Fatal("YAML editor did not open")
	}
	m.settings.yamlEditor.SetValue(string(data) + "\nunknown_setting: true\n")
	m.Update(tea.KeyMsg{Type: tea.KeyCtrlS})
	if m.settings == nil || !strings.Contains(m.settings.error, "unknown_setting") {
		t.Fatal(m.View())
	}
	m.Update(tea.KeyMsg{Type: tea.KeyEsc})
	m.Update(tea.KeyMsg{Type: tea.KeyEsc})
	unchanged, _ := os.ReadFile(m.policy)
	if string(unchanged) != string(data) || m.editor.Value() != "Unsubmitted draft" {
		t.Fatal("unsaved YAML edits changed persisted configuration or draft")
	}
}

func TestTaskLimitsArePersistedWithoutExecution(t *testing.T) {
	store, err := storage.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	m := newConversation(t.Context(), workflow.Engine{Store: store}, "/project")
	m.task = domain.Task{ID: "paused", State: "waiting_for_user", Config: domain.Config{Workflow: []domain.Step{{Role: "implementer"}}, Resources: domain.ResourceBudget{MaxSeconds: 900, MaxTurns: 6, AllowedModels: []string{domain.GPT6Luna}}}, Attempts: []domain.Attempt{{Status: "interrupted_write"}}}
	if err := store.Create(&m.task); err != nil {
		t.Fatal(err)
	}
	m.command("/limits")
	m.settings.fields[0].value = "7200"
	m.settings.fields[1].value = "20"
	m.settings.fields[2].value = "0"
	m.Update(tea.KeyMsg{Type: tea.KeyCtrlS})
	if !strings.Contains(m.View(), "Settings saved") {
		t.Fatal(m.View())
	}
	task, err := store.Get(m.task.ID)
	if err != nil || task.Config.Resources.MaxSeconds != 7200 || task.Config.Resources.MaxTurns != 20 || task.Config.Resources.MaxRepairs == nil || *task.Config.Resources.MaxRepairs != 0 || !slices.Equal(task.Config.Resources.AllowedModels, []string{domain.GPT6Luna}) || task.State != "waiting_for_user" || len(task.Attempts) != 1 || task.Attempts[0].Status != "interrupted_write" {
		t.Fatalf("unexpected saved task: %+v %v", task, err)
	}
}

func TestFullHistoryAndMouseScrolling(t *testing.T) {
	m := newConversation(t.Context(), workflow.Engine{}, "/project")
	m.width, m.height = 80, 24
	request := "Beginning of request\n" + strings.Repeat("details\n", 70) + "End of request"
	index := 0
	m.task = domain.Task{ID: "history", State: "implementing", Turns: []domain.Turn{{Objective: request}}, Config: domain.Config{Workflow: []domain.Step{{Role: "implementer"}}}, Attempts: []domain.Attempt{{Status: "running", Provider: "codex", Model: "gpt-6-sol"}}, Events: []domain.Event{{Attempt: &index, Text: "I will inspect the code."}, {Attempt: &index, Message: "codex item.completed · Reading main.go"}, {Attempt: &index, Text: "Now I will run the checks."}}}
	m.layout()
	content := ansi.Strip(m.content())
	previous := -1
	for _, want := range []string{"Beginning of request", "End of request", "I will inspect the code.", "Reading main.go", "Now I will run the checks."} {
		pos := strings.Index(content, want)
		if pos <= previous {
			t.Fatalf("missing or out-of-order %q", want)
		}
		previous = pos
	}
	m.Update(tea.MouseMsg{Button: tea.MouseButtonWheelUp, Action: tea.MouseActionPress})
	offset := m.history.YOffset
	if m.conversationFollowing || m.history.AtBottom() {
		t.Fatal("mouse wheel did not scroll the history")
	}
	m.Update(runUpdate{text: "New live commentary", at: time.Now()})
	if m.history.YOffset != offset {
		t.Fatal("new output moved the manual scroll position")
	}
	m.Update(tea.KeyMsg{Type: tea.KeyCtrlHome})
	if m.history.YOffset != 0 || !strings.Contains(m.history.View(), "Beginning of request") {
		t.Fatal(m.View())
	}
	m.Update(tea.KeyMsg{Type: tea.KeyCtrlEnd})
	if !m.conversationFollowing || !strings.Contains(m.history.View(), "New live commentary") {
		t.Fatal(m.View())
	}
}

func TestClearAndResumeTerminalConversation(t *testing.T) {
	m := newConversation(t.Context(), workflow.Engine{}, "/project")
	m.task = domain.Task{ID: "failed-task", State: "failed", Automatic: true}
	m.editor.SetValue("next request")
	if cmd := m.command("/resume"); cmd != nil || !strings.Contains(m.notice, "failed") {
		t.Fatal("terminal task resume did not explain failure", m.notice)
	}
	m.command("/new")
	if m.task.ID != "" || m.editor.Value() != "next request" {
		t.Fatal("new conversation lost draft")
	}
	m.task = domain.Task{ID: "failed-task", State: "failed"}
	m.command("/clear")
	if m.task.ID != "" || m.editor.Value() != "" {
		t.Fatal("clear did not reset conversation")
	}
	m.task = domain.Task{ID: "active", State: "running"}
	m.updates = &runMailbox{}
	m.editor.SetValue("draft")
	m.command("/clear")
	if m.task.ID != "active" || m.editor.Value() != "draft" {
		t.Fatal("clear discarded active work")
	}
}

func TestInterruptedConversationAcceptsNextRequest(t *testing.T) {
	for _, state := range []string{"failed", "cancelled", "waiting_for_user", "waiting_for_budget", "waiting_for_quota"} {
		t.Run(state, func(t *testing.T) {
			root := t.TempDir()
			repo := filepath.Join(root, "repo")
			if err := os.Mkdir(repo, 0700); err != nil {
				t.Fatal(err)
			}
			for _, args := range [][]string{{"init", "-q"}, {"-c", "user.name=Fixture", "-c", "user.email=fixture@example.invalid", "commit", "--allow-empty", "-qm", "base"}} {
				if _, err := workspace.Git(t.Context(), repo, args...); err != nil {
					t.Fatal(err)
				}
			}
			store, err := storage.Open(root)
			if err != nil {
				t.Fatal(err)
			}
			defer store.Close()
			engine := workflow.Engine{Dir: root, Store: store}
			cfg := domain.Config{Execution: domain.ExecutionLocal, ContextBytes: 65536, Checks: [][]string{{"git", "diff", "--check"}}, Routing: domain.RoutingPolicy{Classifier: domain.ClassifierConfig{Mode: "off"}}}
			previous, err := engine.NewAuto(t.Context(), repo, "run configured checks", cfg, workflow.ModelOverride{})
			if err != nil {
				t.Fatal(err)
			}
			previous, err = engine.Run(t.Context(), previous.ID, workflow.Options{})
			if err != nil || previous.State != "completed" {
				t.Fatalf("initial: %s %v", previous.State, err)
			}
			previous.State, previous.Message = state, "Previous error"
			if err := store.Claim(previous.ID, "fixture"); err != nil {
				t.Fatal(err)
			}
			if err := store.Save(&previous, "fixture"); err != nil {
				t.Fatal(err)
			}
			if err := store.Release(previous.ID, "fixture"); err != nil {
				t.Fatal(err)
			}
			m := newConversation(t.Context(), engine, repo)
			m.policy = filepath.Join(root, "config.yaml")
			m.explicit = true
			const config = `execution_mode: local
context_bytes: 65536
routing:
  classifier:
    mode: off
providers:
  mock:
    kind: mock
workflow:
  - role: tester
    provider: local
checks:
  - [git, diff, --check]
`
			if err := os.WriteFile(m.policy, []byte(config), 0600); err != nil {
				t.Fatal(err)
			}
			prompt := "Run configured checks"
			if err := saveDraft(m.draftPath(), prompt); err != nil {
				t.Fatal(err)
			}
			m.task, _ = store.Get(previous.ID)
			m.loadDraft()
			if !strings.Contains(m.screen(), "Enter send") || m.editor.Value() != prompt {
				t.Fatal("failed to restore the previous conversation and draft")
			}
			_, wait := m.Update(tea.KeyMsg{Type: tea.KeyEnter})
			if wait == nil || m.editor.Value() != "" || m.submitted != prompt {
				t.Fatal("terminal task blocked the new request")
			}
			m.work.Wait()
			update := wait().(runUpdate)
			if !update.done || update.err != nil || !update.saved || update.task.ID != previous.ID || update.task.Worktree != previous.Worktree || update.task.State != "completed" {
				t.Fatalf("follow-up was not completed: state=%s id=%s err=%v", update.task.State, update.task.ID, update.err)
			}
			m.Update(update)
			m.work.Wait()
			if m.editor.Value() != "" || m.submitted != "" || m.task.ID != update.task.ID || len(m.task.Turns) != 2 || m.task.Turns[1].Objective != prompt {
				t.Fatal("follow-up did not preserve the conversation")
			}
			old, err := store.Get(previous.ID)
			if err != nil || old.State != "completed" || len(old.Turns) != 2 || old.Turns[0].State != state || old.Turns[0].Message != "Previous error" || !old.Results[0].Passed {
				t.Fatal("previous outcome was lost", old.State, err)
			}
		})
	}
}

func TestWholeDraftEditingAndPersistence(t *testing.T) {
	root := t.TempDir()
	engine := workflow.Engine{Dir: root}
	const project = "/project"
	prompt := strings.Repeat("Строка длинного черновика 🚀\n", 500)
	m := newConversation(t.Context(), engine, project)
	if err := saveDraft(m.draftPath(), prompt); err != nil {
		t.Fatal(err)
	}
	m.loadDraft()
	m.Update(tea.KeyMsg{Type: tea.KeyCtrlA})
	if !m.draftSelected || !strings.Contains(m.View(), "Draft selected") || !strings.Contains(m.View(), "\x1b[7m") {
		t.Fatal("entire draft was not visibly selected")
	}
	m.Update(tea.KeyMsg{Type: tea.KeyRunes, Paste: true, Runes: []rune(strings.Repeat("x\n", 10000))})
	if !m.draftSelected || m.editor.Value() != prompt {
		t.Fatal("oversized paste discarded the selected draft")
	}
	m.Update(tea.KeyMsg{Type: tea.KeyEsc})
	if m.draftSelected || m.editor.Value() != prompt {
		t.Fatal("escape did not preserve the draft")
	}
	m.Update(tea.KeyMsg{Type: tea.KeyCtrlA})
	m.Update(tea.KeyMsg{Type: tea.KeyBackspace})
	m.work.Wait()
	if m.editor.Value() != "" || m.draftSelected || m.draftRevision == 0 {
		t.Fatal("whole draft was not cleared")
	}
	reopened := newConversation(t.Context(), engine, project)
	reopened.loadDraft()
	if reopened.editor.Value() != "" {
		t.Fatal("cleared draft returned after reopening")
	}
	reopened.Update(tea.KeyMsg{Type: tea.KeyRunes, Paste: true, Runes: []rune(prompt)})
	reopened.Update(tea.KeyMsg{Type: tea.KeyCtrlA})
	reopened.Update(tea.KeyMsg{Type: tea.KeyRunes, Paste: true, Runes: []rune("replacement\nтекст")})
	if reopened.editor.Value() != "replacement\nтекст" || reopened.draftSelected {
		t.Fatal("paste did not replace selection", reopened.editor.Value())
	}
	reopened.task = domain.Task{ID: "active", State: "implementing"}
	reopened.submitted = "already submitted request"
	reopened.updates = &runMailbox{}
	reopened.Update(tea.KeyMsg{Type: tea.KeyCtrlU})
	if reopened.editor.Value() != "" || reopened.task.ID != "active" || reopened.submitted != "already submitted request" {
		t.Fatal("clearing the next draft affected active work")
	}
}

func TestSettingsEnumSelection(t *testing.T) {
	m := newConversation(t.Context(), workflow.Engine{}, "/project")
	m.policy = filepath.Join(t.TempDir(), "config.yaml")
	m.command("/config")
	for i, field := range m.settings.fields {
		choices := field.choices()
		if len(choices) == 0 {
			continue
		}
		m.settings.selected = i
		m.Update(tea.KeyMsg{Type: tea.KeyEnter})
		if !m.settings.editing || !strings.Contains(m.settingsContent(), choices[1]) {
			t.Fatal("missing enum choices", field.path)
		}
		m.Update(tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune("invalid")})
		m.Update(tea.KeyMsg{Type: tea.KeyEsc})
		if m.settings.fields[i].value != field.value {
			t.Fatal("cancel changed enum", field.path)
		}
		m.Update(tea.KeyMsg{Type: tea.KeyEnter})
		m.settings.option = 0
		m.Update(tea.KeyMsg{Type: tea.KeyDown})
		m.Update(tea.KeyMsg{Type: tea.KeyEnter})
		if m.settings.fields[i].value != choices[1] {
			t.Fatal("enum choice not applied", field.path)
		}
	}
	m.Update(tea.KeyMsg{Type: tea.KeyCtrlS})
	if m.settings != nil {
		t.Fatal(m.settings.error)
	}
	cfg, err := readConfig(m.policy)
	if err != nil || cfg.Execution != domain.ExecutionAuto || cfg.Resources.MaxEffort != "none" || cfg.Routing.Policy != "economy" || cfg.Routing.Classifier.Mode != "off" || cfg.Routing.AdaptiveEnabled() {
		t.Fatalf("enum values not saved: %+v %v", cfg, err)
	}
}

func TestConversationLocalLargestFileResult(t *testing.T) {
	m := newConversation(t.Context(), workflow.Engine{}, "/project")
	m.task = domain.Task{
		ID: "local-search", State: "completed", Kind: domain.KindLargestFile,
		Turns:   []domain.Turn{{Objective: "найти самый большой файл на компьютере", Kind: domain.KindLargestFile, Mode: domain.ExecutionLocal}},
		Config:  domain.Config{Workflow: []domain.Step{{Role: "tester", Provider: "local"}}, Checks: [][]string{{"go", "test", "./..."}}},
		Results: map[int]domain.Result{0: {Passed: true, Text: "Largest accessible regular file:\n/tmp/large.bin\n50 bytes"}},
	}
	got := m.conversationContent()
	for _, want := range []string{"Local search", "/tmp/large.bin", "50 bytes", "0 provider turns"} {
		if !strings.Contains(got, want) {
			t.Fatalf("missing %q: %s", want, got)
		}
	}
	if strings.Contains(got, "✓ go test") || strings.Contains(got, "Checks passed") {
		t.Fatalf("search was reported as repository verification: %s", got)
	}
}

func TestWorkspaceSelectionWithoutGit(t *testing.T) {
	project, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	m := newConversation(t.Context(), workflow.Engine{}, project)
	m.editor.SetValue("continue development")
	m.command("/workspace")
	if len(m.workspaces) != 1 || m.workspaces[0].revision != workspace.DirectoryRevision || !strings.Contains(m.workspaceContent(), "Project without Git") {
		t.Fatal(m.workspaceContent())
	}
	m.Update(tea.KeyMsg{Type: tea.KeyEnter})
	if m.project != project || m.editor.Value() != "continue development" {
		t.Fatalf("directory selection lost project or draft: %s %q", m.project, m.editor.Value())
	}
}

func TestProjectClarificationSwitchesSourceAndPreservesDrafts(t *testing.T) {
	root, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	old, target := filepath.Join(root, "old"), filepath.Join(root, "target")
	for _, dir := range []string{old, target} {
		if err := os.Mkdir(dir, 0700); err != nil {
			t.Fatal(err)
		}
	}
	m := newConversation(t.Context(), workflow.Engine{Dir: root}, old)
	oldDraft := m.draftPath()
	m.editor.SetValue("previous draft")
	targetDraft := filepath.Join(root, "drafts", fmt.Sprintf("%x.txt", draftKey(target)))
	if err := saveDraft(targetDraft, "target draft"); err != nil {
		t.Fatal(err)
	}
	m.task = domain.Task{ID: "selected", Repo: target, Worktree: filepath.Join(root, "task")}
	m.syncTaskProject()
	data, err := os.ReadFile(oldDraft)
	if err != nil || string(data) != "previous draft" || m.project != target || m.editor.Value() != "target draft" {
		t.Fatalf("drafts: %q, project %q, editor %q, err=%v", data, m.project, m.editor.Value(), err)
	}
}

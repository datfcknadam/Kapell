package main

import (
	"context"
	"errors"
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"time"
	"unicode"

	"github.com/charmbracelet/bubbles/textarea"
	"github.com/charmbracelet/bubbles/viewport"
	tea "github.com/charmbracelet/bubbletea"
	"github.com/mattn/go-isatty"
	"github.com/spf13/cobra"
	"kapell/internal/domain"
	"kapell/internal/siwc"
	"kapell/internal/storage"
	"kapell/internal/workflow"
	"kapell/internal/workspace"
)

var version = "R23.19-rc"

func tuiCommand(state stateCommand, policy func() string) *cobra.Command {
	var repo string
	var quietAfter time.Duration
	var quotaWarning, quotaLow int
	c := &cobra.Command{Use: "tui [task-id]", Short: "Open the Kapell conversation", Args: cobra.MaximumNArgs(1),
		RunE: state(func(cmd *cobra.Command, args []string, e workflow.Engine) error {
			ctx, cancel := context.WithCancel(cmd.Context())
			defer cancel()
			project, err := filepath.Abs(repo)
			if err != nil {
				return err
			}
			if root, _, projectErr := workspace.LocateProject(ctx, project); projectErr == nil {
				project = root
			}
			m := newConversation(ctx, e, project)
			m.policy = policy()
			if quietAfter <= 0 || quotaLow < 0 || quotaWarning < quotaLow || quotaWarning > 100 {
				return fmt.Errorf("invalid activity or quota thresholds")
			}
			m.quietAfter, m.quotaWarning, m.quotaLow = quietAfter, quotaWarning, quotaLow
			m.explicit = cmd.Root().PersistentFlags().Changed("config")
			if len(args) > 0 {
				m.task, err = e.Store.Get(args[0])
				if err != nil {
					return err
				}
				m.project = taskProject(m.task)
			}
			if len(args) == 0 {
				cfg, _ := readInteractiveConfig(m.policy, m.explicit)
				tasks, err := e.Store.List()
				if err != nil {
					return err
				}
				for _, task := range tasks {
					if taskProject(task) == project && (cfg.Workspace != "local" || task.DirectWorkspace || task.SelfHosting) {
						m.task = task
						break
					}
				}
			}
			m.sessionAttempt, m.sessionStep = len(m.task.Attempts), len(m.task.Config.Workflow)
			for _, a := range m.task.Attempts {
				m.observeQuota(a.Provider, a.QuotaBefore)
				m.observeQuota(a.Provider, a.QuotaAfter)
			}
			m.loadDraft()
			if cfg, err := readInteractiveConfig(m.policy, m.explicit); err == nil {
				m.profile = profileLabel(cfg)
				m.workspaceMode, m.permissionMode = cfg.Workspace, cfg.ApprovalPolicy
			}
			m.refreshWorkspaces()
			p := tea.NewProgram(m, tea.WithContext(ctx), tea.WithInput(cmd.InOrStdin()), tea.WithOutput(cmd.OutOrStdout()), tea.WithAltScreen(), tea.WithMouseCellMotion())
			_, err = p.Run()
			cancel()
			m.work.Wait()
			if m.updates != nil {
				m.updates.mu.Lock()
				if m.updates.accepted {
					m.submitted = ""
				}
				m.updates.mu.Unlock()
			}
			if draftErr := m.saveDraft(); err == nil {
				err = draftErr
			}
			return err
		})}
	c.Flags().StringVar(&repo, "repo", ".", "target project directory")
	c.Flags().DurationVar(&quietAfter, "quiet-after", 30*time.Second, "show inactivity after this interval")
	c.Flags().IntVar(&quotaWarning, "quota-warning", 50, "warn below this remaining percentage")
	c.Flags().IntVar(&quotaLow, "quota-low", 20, "show low below this remaining percentage")
	return c
}

func interactiveTerminal() bool {
	return isatty.IsTerminal(os.Stdin.Fd()) && isatty.IsTerminal(os.Stdout.Fd())
}

type runUpdate struct {
	approval  *approvalPrompt
	text      string
	task      domain.Task
	err       error
	done      bool
	saved     bool
	clearText bool
	at        time.Time
}

type localGoResult struct {
	text string
}

// runMailbox retains the latest durable snapshot while coalescing repaints.
type runMailbox struct {
	mu       sync.Mutex
	accepted bool
	ready    chan struct{}
	next     runUpdate
}

func (b *runMailbox) publish(update runUpdate) {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.next.saved = b.next.saved || update.saved
	b.accepted = b.accepted || update.saved
	if update.task.ID != "" {
		b.next.task = update.task
		b.next.clearText = b.next.clearText || update.clearText
		if update.clearText {
			b.next.text = ""
		}
	}
	if update.text != "" {
		b.next.text, b.next.at = update.text, update.at
	}
	if update.approval != nil {
		b.next.approval = update.approval
	}
	b.next.done, b.next.err = update.done, update.err
	select {
	case b.ready <- struct{}{}:
	default:
	}
}

type heartbeat time.Time

func nextHeartbeat() tea.Cmd {
	return tea.Tick(time.Second, func(at time.Time) tea.Msg { return heartbeat(at) })
}

type diffResult struct {
	taskID, text, fingerprint string
	turns                     int
}
type sessionsResult struct {
	tasks []domain.Task
	err   error
}

type editorResult struct {
	value string
	err   error
}

type conversation struct {
	submitted                            string
	submittedDraft                       composerDraft
	stream                               string
	draftRevision, draftPersisted        uint64
	draftValue                           string
	draftWriting                         bool
	draftSelected                        bool
	ctx                                  context.Context
	engine                               workflow.Engine
	project, policy, connection, profile string
	workspaceMode, permissionMode        string
	theme                                conversationTheme
	settings                             *settingsForm
	approval                             *approvalCard
	workspaces                           []projectWorktree
	workspaceChoice                      int
	workspaceError                       string
	workspaceStatus                      string
	selection                            *screenSelection
	conversationOffset                   int
	conversationFollowing                bool
	groupTask                            string
	operationGroups                      []operationGroup
	expandedGroups                       map[operationGroupID]bool
	focusedGroup                         *operationGroupID
	recoveryChoice, recoveryConfirm      int
	verifying                            bool
	reviewing                            bool
	changeSummary                        string
	reviewTaskID, reviewFingerprint      string
	reviewTurn                           int
	explicit                             bool
	task                                 domain.Task
	editor                               composer
	history                              viewport.Model
	historyRows                          []string
	width, height                        int
	notice, panel, details               string
	paletteDraft                         composerDraft
	paletteOpen                          bool
	sessions                             []domain.Task
	cursor, choice, historyIndex         int
	historySearch                        bool
	historyQuery                         string
	pasted                               bool
	menuClosed                           bool
	updates                              *runMailbox
	started, now, lastText               time.Time
	cancelling                           bool
	quietAfter                           time.Duration
	contentDirty                         bool
	quotas                               map[string]domain.Quota
	quotaWarning, quotaLow               int
	resourcePending, resourceFailed      bool
	resourceChecked                      time.Time
	usageHistory                         []storage.ModelStats
	sessionStep, sessionAttempt          int
	cancel                               context.CancelCauseFunc
	work                                 sync.WaitGroup
}

var palette = []struct{ name, explanation string }{
	{"/help", "Keyboard shortcuts and commands"},
	{"/config", "Edit configuration for new conversations"},
	{"/limits", "Edit resource limits for this conversation"},
	{"/workspace", "Choose the source Git worktree"},
	{"/new", "Start a new conversation"},
	{"/sessions", "Open a saved conversation"},
	{"/tasks", "Open the task list"},
	{"/resume", "Retry or continue saved work"},
	{"/escalate", "Authorize a pending Native to Codex handoff"},
	{"/accept", "Record acceptance of the reviewed result"},
	{"/reject", "Record rejection of a terminal result"},
	{"/undo", "Archive changes and restore a clean task worktree"},
	{"/cancel", "Stop active work"},
	{"/status", "Show connection and task status"},
	{"/route", "Explain the selected route"},
	{"/usage", "Show observed usage"},
	{"/diff", "View changes in the task worktree"},
	{"/checks", "Read verification results"},
	{"/activity", "Inspect recorded operations"},
	{"/request", "Expand full requests"},
	{"/editor", "Edit the draft in VISUAL or EDITOR"},
	{"/clear", "Start a fresh conversation and clear the draft"},
	{"/exit", "Exit Kapell"},
	{"/decl", "Find a Go declaration in a file at project HEAD"},
	{"/format-go", "Preview Go formatting for a file at project HEAD"},
	{"/native", "Run a localized change with one Native response"},
}

func newConversation(ctx context.Context, e workflow.Engine, project string) *conversation {
	a := textarea.New()
	a.Prompt = "❯ "
	a.Placeholder = "Describe your next task…"
	a.ShowLineNumbers = false
	a.MaxHeight = 0
	a.CharLimit = 0
	a.MaxWidth = 0
	theme := tuiTheme()
	theme.styleEditor(&a)
	a.Focus()
	return &conversation{ctx: ctx, engine: e, project: project, editor: composer{Model: a}, history: viewport.New(78, 15),
		theme: theme, conversationFollowing: true, recoveryConfirm: -1, width: 80, height: 24, connection: "Checking ChatGPT", profile: "Auto", historyIndex: -1, quietAfter: 30 * time.Second, contentDirty: true, quotaWarning: 50, quotaLow: 20}
}

type connectionChecked string
type draftWritten struct {
	revision uint64
	err      error
}

func (m *conversation) checkConnection() tea.Cmd {
	dir, ctx := m.engine.Dir, m.ctx
	return func() tea.Msg {
		statuses, err := siwc.New(dir).Status(ctx)
		if err != nil {
			return connectionChecked("ChatGPT plan: unavailable")
		}
		for _, s := range statuses {
			if s.Active && s.State == "signed_in" {
				return connectionChecked("ChatGPT plan: signed in")
			}
		}
		return connectionChecked("ChatGPT plan: signed out")
	}
}

func (m *conversation) Init() tea.Cmd {
	return tea.Batch(m.checkConnection(), nextHeartbeat(), m.refreshResources(), m.loadChangeSummary())
}

func (m *conversation) matches() []int {
	value := m.editor.Value()
	if (m.pasted && !m.paletteOpen) || m.menuClosed || !strings.HasPrefix(value, "/") || strings.ContainsAny(value, " \t\n") {
		return nil
	}
	var result []int
	for i, c := range palette {
		if m.task.DirectWorkspace && (c.name == "/accept" || c.name == "/reject" || c.name == "/undo") {
			continue
		}
		if strings.HasPrefix(c.name, strings.ToLower(value)) {
			result = append(result, i)
		}
	}
	return result
}

func (m *conversation) Update(message tea.Msg) (tea.Model, tea.Cmd) {
	var cmd tea.Cmd
	switch msg := message.(type) {
	case heartbeat:
		m.now = time.Time(msg)
		if m.draftRevision != m.draftPersisted {
			cmd = m.writeDraft()
		}
		if m.approval != nil && m.approval.ctx.Err() != nil {
			m.closeApproval(domain.Decline)
			return m.finish(tea.Batch(nextHeartbeat(), m.periodicResources(), cmd))
		}
		return m, tea.Batch(nextHeartbeat(), m.periodicResources(), cmd)
	case resourceUpdate:
		m.resourcePending = false
		m.resourceChecked = time.Now()
		m.resourceFailed = true
		if m.quotas == nil {
			m.quotas = make(map[string]domain.Quota)
		}
		for name, q := range msg.quotas {
			if _, ok := m.quotas[name]; !ok {
				m.quotas[name] = q
			}
			if len(q.Windows) > 0 {
				m.resourceFailed = false
				m.observeQuota(name, &q)
			}
		}
		if msg.history != nil {
			m.usageHistory = msg.history
		}
		if m.panel == "/usage" {
			m.contentDirty = true
		}
	case tea.WindowSizeMsg:
		m.selection = nil
		m.width, m.height = msg.Width, msg.Height
		m.contentDirty = true
	case draftWritten:
		m.draftWriting = false
		if msg.err != nil {
			m.notice = friendly(msg.err.Error())
		}
		if msg.err == nil {
			m.draftPersisted = msg.revision
		}
		m.syncTaskProject()
	case connectionChecked:
		m.connection = string(msg)
	case sessionsResult:
		if m.panel == "/sessions" || m.panel == "/tasks" {
			m.contentDirty = true
			m.sessions, m.cursor = msg.tasks, 0
			if msg.err != nil {
				m.notice = friendly(msg.err.Error())
			}
		}
	case diffResult:
		if m.panel == "/diff" && msg.taskID == m.task.ID && msg.turns == len(m.task.Turns) {
			m.contentDirty = true
			m.details = msg.text
			m.reviewTaskID, m.reviewFingerprint, m.reviewTurn = msg.taskID, msg.fingerprint, msg.turns
		}
	case changeSummaryResult:
		if msg.taskID == m.task.ID && msg.turns == len(m.task.Turns) && m.updates == nil {
			m.changeSummary = msg.text
			m.contentDirty = true
		}
	case recoveryVerification:
		m.verifying = false
		m.contentDirty = true
		m.details = msg.text
		m.openPanel("/verification")
	case reviewResultMessage:
		m.verifying, m.reviewing = false, false
		m.contentDirty = true
		if msg.err != nil {
			m.notice = friendly(msg.err.Error())
		} else if m.task.ID == msg.task.ID {
			m.task = msg.task
			m.notice = "Result " + msg.outcome
			if msg.outcome == "undone" {
				m.changeSummary = ""
			}
		}
	case editorResult:
		if msg.err != nil {
			m.notice = friendly(msg.err.Error())
		} else {
			m.draftSelected = false
			m.editor.SetValue(safeText(msg.value))
			m.pasted = true
		}
	case localGoResult:
		m.verifying = false
		if m.panel == "/verification" {
			m.details = msg.text
			m.contentDirty = true
		}
	case clipboardResult:
		if msg.err != nil {
			m.notice = "Clipboard unavailable: " + friendly(msg.err.Error())
		}
	case selectionScroll:
		return m, m.scrollSelection(msg.selection)
	case runUpdate:
		m.contentDirty = true
		if msg.approval != nil && !msg.done && msg.approval.ctx.Err() == nil {
			m.approval = newApprovalCard(msg.approval)
			m.selection = nil
			m.draftSelected = false
			m.leaveOperationGroups()
		}
		if msg.task.ID != "" {
			if m.task.ID != msg.task.ID {
				m.sessionStep, m.sessionAttempt = 0, 0
			}
			m.task = msg.task
			for _, a := range m.task.Attempts {
				m.observeQuota(a.Provider, a.QuotaBefore)
				m.observeQuota(a.Provider, a.QuotaAfter)
			}
		}
		if msg.clearText {
			m.stream = ""
		}
		if msg.text != "" {
			m.stream, m.lastText = msg.text, msg.at
		}
		if msg.saved && m.submitted != "" {
			m.notice = ""
			m.submitted = ""
			m.submittedDraft = composerDraft{}
		}
		if msg.done {
			m.approval = nil
			if m.submitted != "" {
				m.restoreSubmission()
			}
			m.submitted = ""
			m.submittedDraft = composerDraft{}
			m.updates = nil
			m.stream = ""
			m.cancel(nil)
			m.cancel = nil
			m.cancelling = false
			m.notice = friendly(m.task.Message)
			m.syncTaskProject()
			if msg.err != nil {
				m.notice = friendly(msg.err.Error())
				if errors.Is(msg.err, context.Canceled) && !m.task.Terminal() {
					m.notice = "Cancelled"
				}
			}
			return m.finish(tea.Batch(m.checkConnection(), m.refreshResources(), m.loadChangeSummary()))
		}
		cmd = waitRun(m.ctx, m.updates)
	case tea.MouseMsg:
		if msg.Button == tea.MouseButtonLeft && msg.Action == tea.MouseActionPress {
			m.draftSelected = false
		}
		if handled, cmd := m.selectScreen(msg); handled {
			if msg.Action == tea.MouseActionRelease {
				return m.finish(cmd)
			}
			return m, cmd
		}
		if m.approval != nil && tea.MouseEvent(msg).IsWheel() {
			m.approval.preview, _ = m.approval.preview.Update(msg)
			return m, nil
		}
		if m.settings == nil && (msg.Button == tea.MouseButtonWheelUp || msg.Button == tea.MouseButtonWheelDown) && msg.Action == tea.MouseActionPress {
			wasFocused := m.focusedGroup != nil
			m.leaveOperationGroups()
			m.history, _ = m.history.Update(msg)
			m.extendHistorySelection()
			if m.panel == "" {
				m.conversationFollowing = m.history.AtBottom() && !m.draggingHistory()
			}
			if wasFocused {
				return m.finish(nil)
			}
		}
		return m, nil
	case tea.KeyMsg:
		key := msg.String()
		if m.selection != nil {
			if !msg.Paste && key == "ctrl+c" {
				text := m.selection.text()
				m.selection = nil
				return m.finish(copySelection(text))
			}
			if !msg.Paste && key == "esc" {
				m.selection = nil
				return m.finish(nil)
			}
			if !m.selection.history || !historyScrollKey(key) {
				m.selection = nil
			}
		}
		if m.approval != nil {
			return m.finish(m.approvalKey(msg))
		}
		if m.panel == "/escalate" && !m.paletteOpen && !msg.Paste {
			switch key {
			case "up", "down", "enter":
				return m.finish(m.nativeHandoffKey(key))
			}
		}
		if m.settings != nil && key != "ctrl+c" {
			return m.finish(m.settingsKey(msg))
		}
		if m.operationGroupKey(msg) {
			return m.finish(nil)
		}
		if !msg.Paste && key == "ctrl+v" {
			return m, pasteFromClipboard
		}
		if handled, cmd := m.draftEditKey(msg); handled {
			return m.finish(cmd)
		}
		if key == "ctrl+c" {
			if m.cancel == nil {
				return m, tea.Quit
			}
			m.stopRun()
			break
		}
		if m.panel == "/workspace" && !m.paletteOpen && !msg.Paste {
			switch key {
			case "up", "down", "enter":
				return m.finish(m.workspaceKey(key))
			}
		}
		if key == "ctrl+p" && !m.paletteOpen {
			m.paletteDraft = m.editor.snapshot()
			m.paletteOpen = true
			m.editor.SetValue("/")
			m.choice = 0
			m.menuClosed = false
			break
		}
		if key == "esc" {
			if !m.paletteOpen && m.panel == "/recovery" && m.recoveryConfirm >= 0 {
				m.recoveryConfirm = -1
				m.contentDirty = true
				return m.finish(nil)
			}
			if m.updates != nil && !m.paletteOpen && m.panel == "" {
				m.stopRun()
				break
			}
			m.contentDirty = true
			if m.paletteOpen {
				m.editor.restore(m.paletteDraft)
				m.paletteDraft = composerDraft{}
				m.paletteOpen = false
				m.menuClosed = true
				return m.finish(nil)
			}
			m.closePanel()
			m.sessions = nil
			m.historySearch = false
			m.menuClosed = true
			break
		}
		if historyScrollKey(key) {
			switch key {
			case "ctrl+up":
				m.history.ScrollUp(1)
			case "ctrl+down":
				m.history.ScrollDown(1)
			case "ctrl+home":
				m.history.GotoTop()
			case "ctrl+end":
				m.history.GotoBottom()
			default:
				m.history, _ = m.history.Update(msg)
			}
			if m.panel == "" {
				m.conversationFollowing = m.history.AtBottom() && !m.draggingHistory()
			}
			m.extendHistorySelection()
			return m, nil
		}
		if m.panel == "/recovery" && !m.paletteOpen && !msg.Paste && len(m.matches()) == 0 {
			switch key {
			case "up", "down", "enter":
				return m.finish(m.recoveryKey(key))
			}
		}
		if m.sessions != nil && !msg.Paste && !m.paletteOpen {
			switch key {
			case "up":
				m.contentDirty = true
				m.cursor = max(0, m.cursor-1)
			case "down":
				m.contentDirty = true
				m.cursor = max(0, min(len(m.sessions)-1, m.cursor+1))
			case "enter":
				if len(m.sessions) > 0 && m.updates == nil {
					m.task = m.sessions[m.cursor]
					m.changeSummary = ""
					m.conversationFollowing = true
					m.closePanel()
					cmd = m.loadChangeSummary()
					m.sessionAttempt, m.sessionStep = len(m.task.Attempts), len(m.task.Config.Workflow)
					m.notice = ""
					m.historyIndex = -1
				}
				m.sessions = nil
			default:
				m.sessions = nil
				m.closePanel()
			}
			break
		}
		if key == "ctrl+r" {
			if m.updates == nil {
				if !m.historySearch {
					m.historyQuery = m.editor.Value()
					m.historyIndex = len(m.task.Turns)
					m.historySearch = true
				}
				for i := m.historyIndex - 1; i >= 0; i-- {
					if strings.Contains(strings.ToLower(m.task.Turns[i].Objective), strings.ToLower(m.historyQuery)) {
						m.historyIndex = i
						m.editor.SetValue(m.task.Turns[i].Objective)
						m.pasted = true
						break
					}
				}
			}
			break
		}
		matches := m.matches()
		if !msg.Paste && len(matches) > 0 {
			m.choice = min(m.choice, len(matches)-1)
			switch key {
			case "up":
				m.choice = max(0, m.choice-1)
				return m.finish(nil)
			case "down":
				m.choice = min(len(matches)-1, m.choice+1)
				return m.finish(nil)
			case "tab":
				m.editor.SetValue(palette[matches[m.choice]].name)
				m.choice = 0
				return m.finish(nil)
			case "enter":
				command := palette[matches[m.choice]].name
				m.editor.Reset()
				if m.paletteOpen {
					m.editor.restore(m.paletteDraft)
					m.paletteDraft = composerDraft{}
					m.paletteOpen = false
				}
				return m.finish(m.command(command))
			}
		}
		if !msg.Paste && key == "enter" {
			if m.paletteOpen {
				m.notice = "Choose a registered command or press Esc to restore the draft."
				return m.finish(nil)
			}
			value := m.editor.Value()
			if strings.TrimSpace(value) != "" {
				command, argument, hasArgument := strings.Cut(value, " ")
				switch {
				case hasArgument && (command == "/decl" || command == "/format-go"):
					cmd = m.startLocalGo(command, argument)
				case hasArgument && command == "/native":
					if strings.TrimSpace(argument) == "" {
						m.notice = "Usage: /native <localized change objective>"
					} else {
						cmd = m.startWithOptions(argument, false, workflow.Options{
							Models: workflow.ModelOverride{Mode: domain.ExecutionNative, SinglePass: true},
						}, false)
						if cmd != nil {
							m.submitted = value
						}
					}
				case !m.pasted && strings.HasPrefix(value, "/") && !strings.ContainsAny(value, " \t\n"):
					m.notice = "Unknown command. Edit it or press Esc to close the palette."
				default:
					cmd = m.start(value, false)
				}
			}
			break
		}
		if key == "ctrl+l" {
			return m.finish(tea.ClearScreen)
		}
		m.historySearch = false
		if m.updates == nil && m.notice != "" {
			m.notice = ""
			m.contentDirty = true
		}
		m.menuClosed = false
		m.choice = 0
		if msg.Paste {
			if 1+strings.Count(m.editor.Value(), "\n")+strings.Count(string(msg.Runes), "\n") > 10000 {
				m.notice = "Paste exceeds the editor limit of 10,000 lines. Existing draft preserved."
				break
			}
			m.pasted = true
		}
		if msg.Paste {
			m.editor.paste(safeText(string(msg.Runes)))
		} else if key == "alt+enter" || key == "ctrl+j" {
			m.editor.InsertString("\n")
		} else {
			m.editor, cmd = m.editor.Update(msg)
		}
		if msg.Paste || key == "alt+enter" || key == "ctrl+j" {
			_ = m.editor.View()
			m.editor, _ = m.editor.Update(nil)
		}
	}
	return m.finish(cmd)
}

func (m *conversation) finish(cmd tea.Cmd) (tea.Model, tea.Cmd) {
	m.layout()
	if m.editor.Value() == "" && !m.paletteOpen {
		m.pasted = false
		m.draftSelected = false
	}
	value := m.draftText()
	if value != m.draftValue {
		m.draftValue = value
		m.draftRevision++
		if value == "" && m.engine.Dir != "" {
			cmd = tea.Batch(cmd, m.writeDraft())
		}
	}
	return m, cmd
}

func waitRun(ctx context.Context, b *runMailbox) tea.Cmd {
	return func() tea.Msg {
		select {
		case <-ctx.Done():
			return nil
		case <-b.ready:
			b.mu.Lock()
			defer b.mu.Unlock()
			select {
			case <-b.ready:
			default:
			}
			update := b.next
			b.next = runUpdate{}
			return update
		}
	}
}

func (m *conversation) startLocalGo(command, argument string) tea.Cmd {
	if m.updates != nil || m.verifying {
		m.notice = "Wait for active work before running a local Go command."
		return nil
	}
	name, path := "", strings.TrimSpace(argument)
	if command == "/decl" {
		name, path, _ = strings.Cut(path, " ")
		path = strings.TrimSpace(path)
		if !token.IsIdentifier(name) || name == "_" {
			m.notice = "Usage: /decl <identifier> <Go file>"
			return nil
		}
	}
	if !filepath.IsLocal(path) || filepath.ToSlash(filepath.Clean(path)) != path ||
		filepath.Ext(path) != ".go" || strings.ContainsAny(path, "\r\n\x00") || workspace.Sensitive(path) {
		m.notice = "Use a repository-relative path to a non-sensitive Go file."
		return nil
	}
	m.editor.Reset()
	m.pasted, m.draftSelected = false, false
	m.notice = ""
	m.details = "Reading Go source from project HEAD…"
	m.openPanel("/verification")
	m.verifying = true
	ctx, project := m.ctx, m.project
	return func() tea.Msg {
		result, err := localGo(ctx, project, path, name)
		if err != nil {
			result = err.Error()
		}
		return localGoResult{text: workspace.Clean(result)}
	}
}

func localGo(ctx context.Context, project, path, name string) (string, error) {
	// Resolve the repository root and pin its current revision before reading.
	root, revision, err := workspace.Locate(ctx, project)
	if err != nil {
		return "", err
	}
	// A tree entry exposes the mode before Git reads the blob.
	entry, err := workspace.Git(ctx, root, "--literal-pathspecs", "ls-tree", "-z", revision, "--", path)
	if err != nil {
		return "", err
	}
	meta, listed, _ := strings.Cut(entry, "\t")
	fields := strings.Fields(meta)
	if listed != path+"\x00" || len(fields) != 3 ||
		(fields[0] != "100644" && fields[0] != "100755") || fields[1] != "blob" {
		return "", fmt.Errorf("%s is not a regular Go file in project HEAD", path)
	}
	source, err := workspace.Git(ctx, root, "cat-file", "blob", fields[2])
	if err != nil {
		return "", err
	}
	if name == "" {
		formatted, err := workspace.FormatGo(path, source)
		if err != nil {
			return "", err
		}
		if formatted == source {
			return fmt.Sprintf("%s is already formatted in project HEAD.", path), nil
		}
		const previewBytes = 16000
		if len(formatted) > previewBytes {
			formatted = workspace.Limit(formatted, previewBytes) + "\n[preview truncated]"
		}
		return "Formatted preview from project HEAD\n\n" + formatted, nil
	}
	fset := token.NewFileSet()
	file, err := parser.ParseFile(fset, path, source, parser.SkipObjectResolution)
	if err != nil {
		return "", err
	}
	var matches []token.Position
	add := func(id *ast.Ident) {
		if id.Name == name {
			matches = append(matches, fset.PositionFor(id.Pos(), false))
		}
	}
	for _, decl := range file.Decls {
		switch d := decl.(type) {
		case *ast.FuncDecl:
			add(d.Name)
		case *ast.GenDecl:
			for _, spec := range d.Specs {
				switch s := spec.(type) {
				case *ast.TypeSpec:
					add(s.Name)
				case *ast.ValueSpec:
					for _, id := range s.Names {
						add(id)
					}
				}
			}
		}
	}
	switch len(matches) {
	case 0:
		return fmt.Sprintf("No declaration of %s in %s at project HEAD.", name, path), nil
	case 1:
		return fmt.Sprintf("%s is declared at %s (project HEAD).", name, matches[0]), nil
	default:
		var result strings.Builder
		fmt.Fprintf(&result, "Found %d declarations of %s at project HEAD. Refine the request.\n", len(matches), name)
		for _, match := range matches[:min(len(matches), 20)] {
			fmt.Fprintln(&result, match)
		}
		return result.String(), nil
	}
}

func (m *conversation) start(prompt string, resume bool) tea.Cmd {
	if resume && m.updates == nil && (m.hasInterruptedWrite() || m.nativeHandoffPending()) {
		m.showRecovery()
		return nil
	}
	return m.startWithOptions(prompt, resume, workflow.Options{}, false)
}

func (m *conversation) startWithOptions(prompt string, resume bool, options workflow.Options, cancelTask bool) tea.Cmd {
	if m.updates != nil || m.verifying {
		m.notice = "Work is already running. Ctrl+C stops it."
		return nil
	}
	if resume && (m.task.ID == "" || m.task.Terminal() && !workflow.CanResumeProjectChecks(&m.task)) {
		m.notice = "There is no unfinished task to resume."
		if m.task.ID != "" && m.task.State != "completed" {
			m.notice = "Task is " + m.task.State + ". Inspect changes with /diff or send a new request."
		}
		return nil
	}
	if !resume {
		m.submitted = prompt
		m.submittedDraft = m.editor.snapshot()
		m.editor.Reset()
		m.pasted = false
		m.draftSelected = false
	}
	m.contentDirty = true
	m.changeSummary = ""
	m.notice = "Understanding request"
	m.closePanel()
	m.conversationFollowing = true
	m.history.GotoBottom()
	ctx, cancel := context.WithCancelCause(m.ctx)
	m.cancel = cancel
	if cancelTask {
		cancel(workflow.ErrUserCancelled)
	}
	ch := &runMailbox{ready: make(chan struct{}, 1)}
	m.started = time.Now()
	m.now, m.lastText = m.started, time.Time{}
	m.updates = ch
	task, e := m.task, m.engine
	project, policy, explicit := m.project, m.policy, m.explicit
	e.Log = nil
	e.OnApproval = func(ctx context.Context, request domain.ApprovalRequest) domain.ApprovalDecision {
		prompt := &approvalPrompt{ctx: ctx, request: request, reply: make(chan domain.ApprovalDecision, 1)}
		ch.publish(runUpdate{approval: prompt})
		select {
		case decision := <-prompt.reply:
			return decision
		case <-ctx.Done():
			return domain.CancelApproval
		}
	}
	var stream strings.Builder
	var lastFlush time.Time
	seenEvents, seenAttempts := len(task.Events), len(task.Attempts)
	e.OnText = func(delta string) {
		if stream.Len() >= 65536 {
			return
		}
		stream.WriteString(delta)
		if time.Since(lastFlush) < 100*time.Millisecond {
			return
		}
		ch.publish(runUpdate{text: workspace.Clean(stream.String()), at: time.Now()})
		lastFlush = time.Now()
	}
	e.OnUpdate = func(t domain.Task) {
		clearText := len(t.Attempts) != seenAttempts || len(t.Attempts) > 0 && t.Attempts[len(t.Attempts)-1].Status != "running"
		for _, ev := range t.Events[min(seenEvents, len(t.Events)):] {
			if ev.Text != "" {
				clearText = true
			}
		}
		seenEvents, seenAttempts = len(t.Events), len(t.Attempts)
		if clearText {
			stream.Reset()
			lastFlush = time.Time{}
		}
		ch.publish(runUpdate{task: t, saved: !resume && len(t.Turns) > len(task.Turns), clearText: clearText})
	}
	m.work.Go(func() {
		saved := false
		var err error
		if task.ID == "" || (!resume && (!task.Automatic || task.DirectWorkspace && options.Models.Mode == domain.ExecutionNative)) {
			var cfg domain.Config
			cfg, err = readInteractiveConfig(policy, explicit)
			if err == nil {
				task, err = e.NewAuto(ctx, project, prompt, cfg, options.Models)
			}
			saved = err == nil
			if !saved {
				task = domain.Task{}
			}
			if saved {
				ch.publish(runUpdate{task: task, saved: true})
			}
			prompt = ""
		}
		if err == nil && !resume && prompt != "" && task.Automatic && (task.Worktree == "" || task.Config.Routing.Classifier.Mode == "hybrid") {
			cfg, configErr := readInteractiveConfig(policy, explicit)
			if configErr == nil {
				if task.Worktree == "" {
					options.FollowUpChecks = &cfg.Checks
				}
				if task.Config.Routing.Classifier.Mode == "hybrid" && cfg.Routing.Classifier.Mode == "semantic" {
					options.FollowUpClassifier = &cfg.Routing.Classifier
				}
			} else if task.Worktree == "" {
				err = configErr
			}
		}
		if err == nil {
			if cfg, configErr := readInteractiveConfig(policy, explicit); configErr == nil {
				options.AgentSettings = &cfg
			}
			if ctx.Err() == nil || (!task.Terminal() && errors.Is(context.Cause(ctx), workflow.ErrUserCancelled)) {
				before := len(task.Turns)
				options.FollowUp = prompt
				task, err = e.Run(ctx, task.ID, options)
				// An OnUpdate snapshot confirms a persisted follow-up, even if execution fails.
				saved = saved || (err == nil && len(task.Turns) > before)
				if err != nil {
					if persisted, getErr := e.Store.Get(task.ID); getErr == nil {
						task = persisted
						saved = saved || len(task.Turns) > before
					}
				}
			} else {
				err = ctx.Err()
			}
		}
		ch.publish(runUpdate{task: task, err: err, done: true, saved: saved})
	})
	return waitRun(m.ctx, ch)
}

func (m *conversation) stopRun() {
	m.cancelling = true
	m.cancel(workflow.ErrUserCancelled)
}

// A directory supplied in a text-only conversation can bind that conversation
// to a different project. Switch the source after saving the previous draft.
func (m *conversation) syncTaskProject() {
	project := taskProject(m.task)
	if m.updates != nil || m.draftWriting || m.task.Worktree == "" || project == "" || project == m.project {
		return
	}
	if err := m.saveDraft(); err != nil {
		m.notice = friendly(err.Error())
		return
	}
	m.project = project
	m.editor.Reset()
	m.pasted = false
	m.loadDraft()
	m.draftRevision = m.draftPersisted
	m.refreshWorkspaces()
}

func taskProject(t domain.Task) string {
	if t.Repo != "" {
		return t.Repo
	}
	return t.RepoHint
}

func (m *conversation) command(name string) tea.Cmd {
	m.contentDirty = true
	m.draftSelected = false
	m.closePanel()
	m.sessions = nil
	m.notice = ""
	switch name {
	case "/exit":
		return tea.Quit
	case "/decl":
		m.notice = "Usage: /decl <identifier> <Go file>"
	case "/format-go":
		m.notice = "Usage: /format-go <Go file>"
	case "/native":
		m.notice = "Usage: /native <localized change objective>"
	case "/config":
		return m.openSettings(false)
	case "/limits":
		return m.openSettings(true)
	case "/workspace":
		m.refreshWorkspaces()
		m.openPanel(name)
	case "/new", "/clear":
		if m.updates != nil || m.verifying {
			m.notice = "Stop active work before starting another conversation."
			break
		}
		m.task = domain.Task{}
		m.changeSummary = ""
		m.conversationFollowing = true
		m.historyIndex = -1
		m.historySearch = false
		m.sessionAttempt, m.sessionStep = 0, 0
		m.stream, m.submitted = "", ""
		m.submittedDraft = composerDraft{}
		if name == "/clear" {
			m.clearComposer()
		}
	case "/sessions", "/tasks":
		if m.updates != nil || m.verifying {
			m.notice = "Wait for active work before switching conversations."
			break
		}
		m.openPanel(name)
		store, project := m.engine.Store, m.project
		return func() tea.Msg {
			tasks, err := store.List()
			found := make([]domain.Task, 0)
			for _, t := range tasks {
				if taskProject(t) == project {
					found = append(found, t)
				}
			}
			return sessionsResult{found, err}
		}
	case "/resume":
		return m.start("", true)
	case "/escalate":
		m.openNativeHandoff()
	case "/accept", "/reject", "/undo":
		return m.reviewResult(name)
	case "/cancel":
		if m.cancel != nil {
			m.stopRun()
		} else {
			m.notice = "No active work to stop."
		}
	case "/status":
		return tea.Batch(m.checkConnection(), m.refreshResources())
	case "/usage":
		m.openPanel(name)
		return m.refreshResources()
	case "/diff":
		if m.task.Worktree == "" {
			m.notice = "This conversation has no worktree."
			break
		}
		m.openPanel(name)
		m.details = "Reading changes…"
		task, ctx := m.task, m.ctx
		return func() tea.Msg {
			snap, err := workspace.Changes(ctx, task.Worktree, task.Revision, true, task.DirectoryBaseline)
			if err != nil {
				return diffResult{taskID: task.ID, text: friendly(err.Error()), turns: len(task.Turns)}
			}
			var details strings.Builder
			fmt.Fprintln(&details, safeText(task.Worktree))
			if task.DirectWorkspace {
				fmt.Fprintln(&details, "Working directory changes")
			} else {
				fmt.Fprintln(&details, "Isolated workspace changes")
			}
			for _, file := range snap.Files {
				fmt.Fprintf(&details, "  %s\n", file)
			}
			if snap.Diff == "" {
				details.WriteString("\nNo changes to display.")
			} else {
				details.WriteString("\n" + snap.Diff)
			}
			return diffResult{taskID: task.ID, text: details.String(), fingerprint: snap.Fingerprint, turns: len(task.Turns)}
		}
	case "/editor":
		return m.externalEditor()
	default:
		m.openPanel(name)
	}
	return nil
}

func (m *conversation) draftPath() string {
	return filepath.Join(m.engine.Dir, "drafts", fmt.Sprintf("%x.txt", draftKey(m.project)))
}

func (m *conversation) loadDraft() {
	if b, err := os.ReadFile(m.draftPath()); err == nil {
		m.editor.SetValue(safeText(string(b)))
		m.pasted = len(b) > 0
		_ = m.editor.View()
		m.editor, _ = m.editor.Update(nil)
	}
	m.draftSelected = false
	m.draftValue = m.draftText()
}

func (m *conversation) writeDraft() tea.Cmd {
	if m.draftWriting {
		return nil
	}
	m.draftWriting = true
	path, value, revision := m.draftPath(), m.draftValue, m.draftRevision
	done := make(chan draftWritten, 1)
	m.work.Go(func() { done <- draftWritten{revision, saveDraft(path, value)} })
	return func() tea.Msg { return <-done }
}

func (m *conversation) saveDraft() error {
	return saveDraft(m.draftPath(), m.draftText())
}

func (m *conversation) draftText() string {
	value := m.editor.Value()
	if m.paletteOpen {
		value = m.paletteDraft.Value()
	}
	if m.submitted == "" {
		return value
	}
	if value == "" {
		return m.submitted
	}
	return m.submitted + "\n\n" + value
}

func (m *conversation) restoreSubmission() {
	previous := m.submittedDraft
	if previous.Value() != m.submitted {
		previous = composerDraft{display: m.submitted}
	}
	next := m.editor.snapshot()
	if m.paletteOpen {
		next = m.paletteDraft
	}
	if next.display != "" {
		offset := len([]rune(previous.display)) + 2
		previous.display += "\n\n" + next.display
		for _, block := range next.blocks {
			block.start += offset
			block.end += offset
			previous.blocks = append(previous.blocks, block)
		}
	}
	if m.paletteOpen {
		m.paletteDraft = previous
	} else {
		m.editor.restore(previous)
	}
	m.pasted = true
	m.draftSelected = false
}

func saveDraft(path, value string) error {
	if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
		return err
	}
	f, err := os.CreateTemp(filepath.Dir(path), ".draft-*")
	if err != nil {
		return err
	}
	defer os.Remove(f.Name())
	_, err = f.WriteString(value)
	closeErr := f.Close()
	if err != nil {
		return err
	}
	if closeErr != nil {
		return closeErr
	}
	return os.Rename(f.Name(), path)
}

func (m *conversation) externalEditor() tea.Cmd {
	if m.updates != nil {
		return nil
	}
	editor := strings.Fields(os.Getenv("VISUAL"))
	if len(editor) == 0 {
		editor = strings.Fields(os.Getenv("EDITOR"))
	}
	if len(editor) == 0 {
		m.notice = "Set VISUAL or EDITOR to open a draft."
		return nil
	}
	if err := m.saveDraft(); err != nil {
		m.notice = friendly(err.Error())
		return nil
	}
	path := m.draftPath()
	return tea.ExecProcess(exec.CommandContext(m.ctx, editor[0], append(editor[1:], path)...), func(err error) tea.Msg {
		if err != nil {
			return editorResult{err: err}
		}
		b, err := os.ReadFile(path)
		return editorResult{string(b), err}
	})
}

func safeText(s string) string {
	return strings.Map(func(r rune) rune {
		if r != '\n' && r != '\t' && unicode.IsControl(r) {
			return -1
		}
		return r
	}, s)
}

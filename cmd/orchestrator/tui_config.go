package main

import (
	"bytes"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"

	"github.com/charmbracelet/bubbles/textarea"
	"github.com/charmbracelet/bubbles/textinput"
	tea "github.com/charmbracelet/bubbletea"
	"go.yaml.in/yaml/v3"
	"kapell/configs"
	"kapell/internal/domain"
	"kapell/internal/providers"
)

type settingField struct {
	path, label, value, help string
	number                   bool
}

func (f settingField) choices() []string {
	switch f.path {
	case "approval_policy":
		return []string{"on-request", "always-allow", "never"}
	case "workspace_mode":
		return []string{"local", "isolated"}
	case "agent_model":
		return []string{"", domain.GPT56Luna, domain.GPT6Luna, domain.GPT6Sol, domain.GPT62Sol}
	case "agent_effort":
		return []string{"", "none", "minimal", "low", "medium", "high"}
	case "resources.max_effort", "routing.max_automatic_reasoning_effort":
		return []string{"", "none", "minimal", "low", "medium", "high"}
	case "execution_mode":
		return []string{string(domain.ExecutionAgent), string(domain.ExecutionAuto), string(domain.ExecutionLocal), string(domain.ExecutionFast), string(domain.ExecutionNative), string(domain.ExecutionDirect), string(domain.ExecutionDeep)}
	case "routing.native_first", "routing.adaptive", "routing.adaptive_shadow", "routing.adaptive_stages":
		return []string{"true", "false"}
	case "routing.policy":
		return []string{"", "economy", "balanced", "quality"}
	case "routing.classifier.mode":
		return []string{"", "off", "heuristic", "llm", "hybrid", "semantic"}
	}
	return nil
}

type settingsForm struct {
	fields     []settingField
	initial    []string
	yamlEditor *textarea.Model
	selected   int
	option     int
	editing    bool
	input      textinput.Model
	original   []byte
	path       string
	missing    bool
	taskID     string
	budget     domain.ResourceBudget
	error      string
}

func resourceFields(b domain.ResourceBudget, task bool) []settingField {
	seconds, turns := "0 uses the default (900 seconds)", "0 uses the default (6 turns)"
	if task {
		seconds, turns = "Cumulative active execution time; 0 uses the 600s stage limit", "0 allows unlimited provider turns"
	}
	repairs := ""
	if b.MaxRepairs != nil {
		repairs = strconv.Itoa(*b.MaxRepairs)
	}
	return []settingField{
		{"resources.max_seconds", "Time limit (seconds)", strconv.Itoa(b.MaxSeconds), seconds, true},
		{"resources.max_turns", "Provider turns", strconv.Itoa(b.MaxTurns), turns, true},
		{"resources.max_repairs", "Repair attempts", repairs, "0 disables repairs; blank uses the default (1)", true},
		{"resources.max_effort", "Maximum reasoning", b.MaxEffort, "none / minimal / low / medium / high; blank uses default", false},
	}
}

func (m *conversation) openSettings(task bool) tea.Cmd {
	form := &settingsForm{input: textinput.New()}
	if task {
		if m.task.ID == "" || m.updates != nil || m.verifying || !m.task.Automatic && m.task.Terminal() && m.task.State != "completed" {
			m.notice = "Open an idle conversation to edit its limits."
			return nil
		}
		form.taskID, form.budget = m.task.ID, m.task.Config.Resources
		form.fields = resourceFields(form.budget, true)
		form.fields[2].help = "0 disables repairs; blank allows unlimited repairs"
		m.openPanel("/limits")
	} else {
		form.path = m.policy
		if resolved, err := filepath.EvalSymlinks(m.policy); err == nil {
			form.path = resolved
		}
		info, err := os.Stat(form.path)
		if errors.Is(err, os.ErrNotExist) {
			form.original, form.missing = configs.Default, true
		} else if err != nil {
			m.notice = friendly(err.Error())
			return nil
		} else {
			if !info.Mode().IsRegular() || info.Size() > maxConfigBytes {
				m.notice = "Configuration must be a regular file under 1 MiB"
				return nil
			}
			form.original, err = os.ReadFile(form.path)
			if err != nil {
				m.notice = friendly(err.Error())
				return nil
			}
		}
		var cfg domain.Config
		err = decodeYAML(bytes.NewReader(form.original), &cfg)
		if err == nil {
			err = cfg.Validate()
		}
		if err != nil {
			m.openPanel("/config")
			m.settings = form
			form.error = err.Error()
			return m.editConfigYAML(form.original)
		}
		cfg = interactiveConfig(cfg)
		form.fields = []settingField{
			{"workspace_mode", "Workspace", cfg.Workspace, "local project / isolated worktree", false},
			{"execution_mode", "Execution mode", string(cfg.Execution), "agent (Codex) / auto / advanced modes", false},
			{"agent_model", "Model", cfg.AgentModel, "blank: automatic selection from permitted catalog models", false},
			{"agent_effort", "Reasoning effort", cfg.AgentEffort, "blank: automatic by task difficulty; chosen value is fixed", false},
			{"routing.max_automatic_reasoning_effort", "Automatic effort ceiling", cfg.Routing.MaxAutomaticReasoningEffort, "upper bound for automatic reasoning; blank allows high", false},
			{"approval_policy", "Permissions", cfg.ApprovalPolicy, "on-request / always-allow / never", false},
		}
		form.fields = append(form.fields, resourceFields(cfg.Resources, false)...)
		form.fields = append(form.fields,
			settingField{"routing.native_first", "Native-first", strconv.FormatBool(cfg.Routing.NativeFirst), "try native for eligible local edits", false},
			settingField{"routing.policy", "Routing policy", cfg.Routing.Policy, "economy / balanced / quality", false},
			settingField{"routing.adaptive", "Adaptive model selection", strconv.FormatBool(cfg.Routing.AdaptiveEnabled()), "use comparable verified outcome and usage history", false},
			settingField{"routing.adaptive_stages", "Adaptive repair routing", strconv.FormatBool(cfg.Routing.AdaptiveStages), "raise effort or change model after a verified failure", false},
			settingField{"routing.adaptive_shadow", "Adaptive shadow mode", strconv.FormatBool(cfg.Routing.AdaptiveShadow), "record candidate decisions without changing the model", false},
			settingField{"routing.classifier.mode", "Classifier", cfg.Routing.Classifier.Mode, "semantic / off / heuristic / llm / hybrid", false},
			settingField{"context_bytes", "Context bytes", strconv.Itoa(cfg.ContextBytes), "4096–262144 bytes", true},
		)
		m.openPanel("/config")
	}
	for _, field := range form.fields {
		form.initial = append(form.initial, field.value)
	}
	form.input.CharLimit = 64
	m.settings = form
	return nil
}

func (f *settingsForm) actionCount() int {
	if f.taskID == "" {
		return 2
	}
	return 1
}

func (m *conversation) settingsKey(msg tea.KeyMsg) tea.Cmd {
	f := m.settings
	m.contentDirty = true
	if msg.String() == "ctrl+l" {
		return tea.ClearScreen
	}
	if f.yamlEditor != nil {
		switch msg.String() {
		case "esc":
			if len(f.fields) == 0 {
				m.closePanel()
			} else {
				f.yamlEditor = nil
				f.error = ""
			}
		case "ctrl+s":
			m.saveConfig([]byte(f.yamlEditor.Value()))
		default:
			if msg.Paste {
				msg.Runes = []rune(safeText(string(msg.Runes)))
			}
			var cmd tea.Cmd
			*f.yamlEditor, cmd = f.yamlEditor.Update(msg)
			return cmd
		}
		return nil
	}
	if f.editing {
		if choices := f.fields[f.selected].choices(); len(choices) > 0 {
			switch msg.String() {
			case "esc":
				f.editing = false
			case "up", "shift+tab":
				f.option = max(0, f.option-1)
			case "down", "tab":
				f.option = min(len(choices)-1, f.option+1)
			case "enter":
				f.fields[f.selected].value = choices[f.option]
				f.editing = false
				f.error = ""
			}
			return nil
		}
		switch msg.String() {
		case "esc":
			f.editing = false
		case "enter", "tab":
			f.error = ""
			f.fields[f.selected].value = strings.TrimSpace(f.input.Value())
			f.editing = false
		default:
			var cmd tea.Cmd
			f.input, cmd = f.input.Update(msg)
			return cmd
		}
		return nil
	}
	switch msg.String() {
	case "esc":
		m.closePanel()
	case "up", "shift+tab":
		f.selected = max(0, f.selected-1)
	case "down", "tab":
		f.selected = min(len(f.fields)+f.actionCount()-1, f.selected+1)
	case "enter":
		if f.selected == len(f.fields) {
			m.saveSettings()
			return nil
		}
		if f.selected > len(f.fields) {
			data, err := f.encoded()
			if err != nil {
				f.error = err.Error()
				return nil
			}
			return m.editConfigYAML(data)
		}
		if choices := f.fields[f.selected].choices(); len(choices) > 0 {
			f.option = max(0, slices.Index(choices, f.fields[f.selected].value))
			f.editing = true
			return nil
		}
		f.input.SetValue(f.fields[f.selected].value)
		f.input.CursorEnd()
		f.editing = true
		return f.input.Focus()
	case "ctrl+s":
		m.saveSettings()
	}
	return nil
}

func (m *conversation) editConfigYAML(data []byte) tea.Cmd {
	a := textarea.New()
	a.ShowLineNumbers, a.CharLimit, a.MaxHeight, a.MaxWidth = true, maxConfigBytes, 0, 0
	m.theme.styleEditor(&a)
	a.SetWidth(max(4, m.history.Width))
	a.SetHeight(max(1, m.history.Height-3))
	a.SetValue(safeText(string(data)))
	cmd := a.Focus()
	a, _ = a.Update(tea.KeyMsg{Type: tea.KeyCtrlHome})
	m.settings.yamlEditor = &a
	return cmd
}

func (m *conversation) settingsContent() string {
	f := m.settings
	if f == nil {
		return "Settings unavailable"
	}
	var b strings.Builder
	if f.yamlEditor != nil {
		fmt.Fprintln(&b, m.theme.heading.Render("Edit full YAML configuration"))
		if f.error != "" {
			fmt.Fprintln(&b, m.theme.failure.Render(safeText(f.error)))
		}
		f.yamlEditor.SetWidth(max(4, m.history.Width))
		f.yamlEditor.SetHeight(max(1, m.history.Height-3))
		fmt.Fprintln(&b, f.yamlEditor.View())
		return b.String()
	}
	if f.taskID == "" {
		fmt.Fprintln(&b, m.theme.heading.Render("Settings · model and permissions"))
		fmt.Fprintln(&b, m.theme.muted.Render(safeText(m.policy)))
	} else {
		fmt.Fprintln(&b, m.theme.heading.Render("Settings · current conversation"))
		fmt.Fprintln(&b, m.theme.muted.Render("Saved limits apply when the task runs again."))
	}
	if f.error != "" {
		fmt.Fprintln(&b, m.theme.failure.Render(safeText(f.error)))
	}
	if f.editing {
		field := f.fields[f.selected]
		if choices := field.choices(); len(choices) > 0 {
			fmt.Fprintln(&b, m.theme.heading.Render(field.label))
			visible := max(1, m.history.Height-5)
			start := max(0, f.option-visible+1)
			for i := start; i < min(len(choices), start+visible); i++ {
				label := choices[i]
				if label == "" {
					label = "(default)"
				}
				marker, style := "  ", m.theme.text
				if i == f.option {
					marker, style = "❯ ", m.theme.heading
				}
				fmt.Fprintln(&b, style.Render(marker+label))
			}
			return b.String()
		}
	}
	visible := max(1, m.history.Height-6)
	start := max(0, f.selected-visible+1)
	for i := start; i < min(len(f.fields)+f.actionCount(), start+visible); i++ {
		marker, style := "  ", m.theme.text
		if i == f.selected {
			marker, style = "❯ ", m.theme.heading
		}
		if i >= len(f.fields) {
			label := "Save settings"
			if i > len(f.fields) {
				label = "Edit full YAML…"
			}
			fmt.Fprintln(&b, style.Render(marker+label))
			continue
		}
		field := f.fields[i]
		value := safeText(field.value)
		if value == "" {
			value = "(default)"
			if f.taskID != "" && field.path == "resources.max_repairs" {
				value = "(unlimited)"
			}
		}
		if i == f.selected && f.editing {
			f.input.Width = max(8, m.history.Width-30)
			value = f.input.View()
		}
		fmt.Fprintln(&b, style.Render(fmt.Sprintf("%s%-23s", marker, field.label))+"  "+value)
	}
	if f.selected < len(f.fields) {
		fmt.Fprintln(&b, m.theme.muted.Render(f.fields[f.selected].help))
	}
	return b.String()
}

func (m *conversation) saveSettings() {
	f := m.settings
	data, err := f.encoded()
	if err != nil {
		f.error = err.Error()
		return
	}
	if f.taskID == "" {
		m.saveConfig(data)
		return
	}
	var values struct {
		Resources domain.ResourceBudget `yaml:"resources"`
	}
	if err := decodeYAML(bytes.NewReader(data), &values); err != nil {
		f.error = err.Error()
		return
	}
	b := values.Resources
	b.AllowedModels, b.AllowedTransports = f.budget.AllowedModels, f.budget.AllowedTransports
	task, err := m.engine.SetResourceBudget(f.taskID, f.budget, b)
	if err != nil {
		f.error = err.Error()
		return
	}
	m.task = task
	m.closePanel()
	m.notice = "Settings saved"
}

// Preserve all unrelated YAML values and comments; only edited form fields are changed.
func (f *settingsForm) encoded() ([]byte, error) {
	data := f.original
	if f.taskID != "" {
		data = []byte("resources: {}\n")
	}
	var node yaml.Node
	if err := yaml.Unmarshal(data, &node); err != nil {
		return nil, err
	}
	for i, field := range f.fields {
		if f.taskID == "" && field.value == f.initial[i] && field.path != "workspace_mode" && field.path != "execution_mode" {
			continue
		}
		if err := setSetting(&node, field); err != nil {
			return nil, err
		}
	}
	return yaml.Marshal(&node)
}

func (m *conversation) saveConfig(data []byte) {
	f := m.settings
	var cfg domain.Config
	if len(data) > maxConfigBytes {
		f.error = "Configuration must be under 1 MiB"
		return
	}
	err := decodeYAML(bytes.NewReader(data), &cfg)
	if err == nil {
		err = cfg.Validate()
	}
	if err == nil {
		_, err = providers.Registry(cfg.Providers)
	}
	if err == nil {
		var current []byte
		current, err = os.ReadFile(f.path)
		if f.missing && errors.Is(err, os.ErrNotExist) {
			err = nil
		} else if err == nil && (f.missing || !bytes.Equal(current, f.original)) {
			err = errors.New("configuration changed on disk; reopen settings")
		}
	}
	if err == nil {
		err = saveDraft(f.path, string(data))
	}
	if err != nil {
		f.error = err.Error()
		return
	}
	cfg = interactiveConfig(cfg)
	m.profile = profileLabel(cfg)
	m.workspaceMode, m.permissionMode = cfg.Workspace, cfg.ApprovalPolicy
	m.closePanel()
	m.notice = "Settings saved"
}

func setSetting(doc *yaml.Node, field settingField) error {
	node := doc.Content[0]
	path := strings.Split(field.path, ".")
	for i, key := range path {
		if node.Kind == yaml.ScalarNode && node.Tag == "!!null" {
			node.Kind, node.Tag, node.Value = yaml.MappingNode, "!!map", ""
		}
		if node.Kind != yaml.MappingNode {
			return fmt.Errorf("%s is not a YAML mapping", strings.Join(path[:i], "."))
		}
		var value *yaml.Node
		for j := 0; j < len(node.Content); j += 2 {
			if node.Content[j].Value == key {
				value = node.Content[j+1]
				break
			}
		}
		if value == nil {
			value = &yaml.Node{Kind: yaml.MappingNode, Tag: "!!map"}
			node.Content = append(node.Content, &yaml.Node{Kind: yaml.ScalarNode, Tag: "!!str", Value: key}, value)
		}
		if i == len(path)-1 {
			tag, text := "!!str", field.value
			if field.path == "routing.native_first" || field.path == "routing.adaptive" || field.path == "routing.adaptive_shadow" || field.path == "routing.adaptive_stages" {
				if _, err := strconv.ParseBool(text); err != nil {
					return err
				}
				tag = "!!bool"
			}
			if field.number {
				if text == "" && key == "max_repairs" {
					tag, text = "!!null", "null"
				} else if n, err := strconv.Atoi(text); err != nil || n < 0 {
					return fmt.Errorf("%s must be a non-negative integer", field.label)
				} else {
					tag, text = "!!int", strconv.Itoa(n)
				}
			}
			value.Kind, value.Tag, value.Value = yaml.ScalarNode, tag, text
			value.Content, value.Alias, value.Style = nil, nil, 0
			return nil
		}
		node = value
	}
	return nil
}

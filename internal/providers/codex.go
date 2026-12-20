package providers

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"time"

	"kapell/internal/domain"
	"kapell/internal/workspace"
)

// Codex re-executes its own binary inside the filesystem sandbox to read AGENTS.md.
func codexSandbox(command string, write bool, approvalPolicy string) (string, []string, error) {
	executable, err := exec.LookPath(command)
	if err != nil {
		return "", nil, err
	}
	executable, err = filepath.Abs(executable)
	if err != nil {
		return "", nil, err
	}
	resolved, err := filepath.EvalSymlinks(executable)
	if err != nil {
		return "", nil, err
	}
	if runtime.GOOS == "darwin" {
		// The Homebrew build can fail before thread/start under a custom profile.
		// Set the built-in mode through config so exec resume and app-server share it.
		mode := "read-only"
		if write {
			mode = "workspace-write"
		}
		return resolved, []string{
			"-a", approvalPolicy,
			"-c", "sandbox_mode=" + strconv.Quote(mode),
			"-c", "sandbox_workspace_write.network_access=false",
			"-c", "sandbox_workspace_write.exclude_tmpdir_env_var=true",
			"-c", "sandbox_workspace_write.exclude_slash_tmp=true",
		}, nil
	}
	runtimeFiles := strconv.Quote(executable) + `="read",`
	if resolved != executable {
		runtimeFiles += strconv.Quote(resolved) + `="read",`
	}
	access := "read"
	if write {
		access = "write"
	}
	profile := `{filesystem={":minimal"="read",glob_scan_max_depth=8,` + runtimeFiles + `":workspace_roots"={"."=` + strconv.Quote(access) + `,"**/.env"="deny","**/.env.*"="deny","**/.aws/**"="deny","**/.ssh/**"="deny","**/.codex/**"="deny","**/*.pem"="deny","**/*.key"="deny","**/*.p12"="deny","**/*.pfx"="deny","**/*credential*"="deny","**/*secret*"="deny"}},network={enabled=false}}`
	return executable, []string{"-a", approvalPolicy, "-c", "default_permissions=\"kapell\"", "-c", "permissions.kapell=" + profile}, nil
}

func codexRolePolicy(role string) []string {
	switch role {
	case "analyst", "classifier", "planner", "reviewer", "summarizer":
		return []string{"--disable", "memories", "-c", "skills.include_instructions=false"}
	case "implementer", "fixer", "tester":
		return []string{"--disable", "memories"}
	default:
		return nil
	}
}

// Keep temporary tool files inside the writable task directory. The macOS
// sandbox deliberately excludes the system temp directories.
func codexTempPolicy(r domain.Request) ([]string, func(), error) {
	if runtime.GOOS != "darwin" || !r.Write {
		return nil, func() {}, nil
	}
	if r.Directory == "" {
		return nil, func() {}, domain.UnavailableError{Reason: "Codex write requires a task worktree"}
	}
	root, err := filepath.Abs(r.Directory)
	if err != nil {
		return nil, func() {}, err
	}
	dir, err := os.MkdirTemp(root, workspace.RuntimeTempPrefix)
	if err != nil {
		return nil, func() {}, domain.UnavailableError{Reason: "Cannot create a temporary directory in the task worktree"}
	}
	return []string{"-c", "shell_environment_policy.set.TMPDIR=" + strconv.Quote(dir)}, func() {
		_ = os.RemoveAll(dir)
	}, nil
}

func (a *adapter) codexLogin(ctx context.Context, dir string) error {
	if _, err := exec.LookPath(a.config.Command); err != nil {
		return domain.UnavailableError{Reason: "Codex executable unavailable"}
	}
	cmd := workspace.Command(ctx, a.config.Command, "login", "status")
	cmd.Dir, cmd.Env = dir, workspace.Env(true)
	output := &tail{}
	cmd.Stdout, cmd.Stderr = output, output
	err := cmd.Run()
	switch {
	case ctx.Err() != nil:
		return ctx.Err()
	case err != nil && codexPermissionDenied(output.text()):
		return domain.UnavailableError{Reason: "Codex login status was denied by local permissions"}
	case err != nil || !strings.Contains(output.text(), "Logged in using ChatGPT"):
		return domain.UnavailableError{Reason: "Codex requires an existing ChatGPT login"}
	}
	return nil
}

func (a *adapter) codex(ctx context.Context, r domain.Request, emit func(domain.ProviderEvent)) (domain.Response, error) {
	if !domain.NamedModel(r.Model) || (domain.IsAstra(r.Model) && !r.ExplicitModel) || domain.AutomaticEffortLevel(r.Effort) < 0 {
		return domain.Response{}, errors.New("Codex requires a permitted named model and bounded reasoning effort")
	}

	if _, bounded := ctx.Deadline(); !bounded {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, 10*time.Minute)
		defer cancel()
	}
	authCtx, stopAuth := context.WithTimeout(ctx, 5*time.Second)
	err := a.codexLogin(authCtx, r.Directory)
	stopAuth()
	if err != nil {
		if ctx.Err() != nil {
			return domain.Response{}, ctx.Err()
		}
		return domain.Response{}, err
	}
	if a.config.Transport == "app-server" {
		return a.codexAppServer(ctx, r, emit)
	}
	return a.codexExec(ctx, r, emit)
}

type codexItem struct {
	ID, Type, Text, Phase, Command string
	ExitCode                       *int `json:"exitCode"`
	ExecExitCode                   *int `json:"exit_code"`
	Changes                        []struct {
		Path, Diff string
		Kind       struct {
			Type     string
			MovePath string `json:"move_path"`
		}
	}
	CommandActions []struct{ Type, Path string }
}

func codexActivity(kind, session string, item codexItem) domain.ProviderEvent {
	ev := domain.ProviderEvent{Kind: kind, Session: session}
	switch item.Type {
	case "commandExecution", "command_execution":
		ev.Operation = "Shell command"
		if len(item.CommandActions) == 1 {
			action := item.CommandActions[0]
			switch action.Type {
			case "read":
				ev.Operation = "Reading " + action.Path
			case "listFiles":
				ev.Operation = strings.TrimSpace("Listing files " + action.Path)
			case "search":
				ev.Operation = strings.TrimSpace("Searching " + action.Path)
			}
		}
		if ev.Operation == "Shell command" && item.Command != "" {
			ev.Operation += " · " + item.Command
		}
		code := item.ExitCode
		if code == nil {
			code = item.ExecExitCode
		}
		if kind == "item.completed" && code != nil && item.Command != "" {
			ev.Command = &domain.CommandResult{Command: workspace.Limit(workspace.Clean(item.Command), 2048), ExitCode: *code}
		}
	case "reasoning":
		if kind == "item.started" {
			ev.Operation = "Reasoning"
		}
	case "agent_message", "agentMessage":
		if kind == "item.completed" {
			ev.Text = workspace.Limit(workspace.Clean(item.Text), 65536)
		}
	case "fileChange", "file_change":
		ev.Operation = "File changes"
	case "mcpToolCall", "mcp_tool_call", "dynamicToolCall", "webSearch", "web_search":
		ev.Operation = "Tool call"
	}
	ev.Operation = workspace.Limit(workspace.Clean(ev.Operation), 400)
	ev.Tool = ev.Operation != "" && item.Type != "reasoning"
	for _, change := range item.Changes {
		ev.Files = append(ev.Files, change.Path)
	}
	return ev
}

type codexTurn struct {
	domain.Response
	final                                       bool
	completed, failed                           bool
	quota, permissionDenied, networkUnavailable bool
}

func (t *codexTurn) item(item codexItem) {
	if item.Type != "agent_message" && item.Type != "agentMessage" {
		return
	}
	text := workspace.Limit(workspace.Clean(item.Text), 32768)
	if strings.TrimSpace(text) == "" {
		return
	}
	if item.Phase == "final_answer" {
		t.final, t.Text = true, text
	} else if item.Phase == "" && !t.final {
		t.Text = text
	}
}

func (t *codexTurn) reportError(message string) {
	lower := strings.ToLower(message)
	t.quota = t.quota || limitMessage(message)
	t.permissionDenied = t.permissionDenied || codexPermissionDenied(message)
	t.networkUnavailable = t.networkUnavailable || strings.Contains(lower, "dns error") ||
		strings.Contains(lower, "could not resolve host") || strings.Contains(lower, "error sending request")
}

func (t *codexTurn) result(ctx context.Context, processErr error, stderr string) (domain.Response, error) {
	switch {
	case ctx.Err() != nil:
		return t.Response, ctx.Err()
	case processErr == nil && t.completed && !t.failed && t.Session != "" && t.Text != "":
		return t.Response, nil
	case t.quota || (!t.completed && limitMessage(stderr)):
		return t.Response, domain.LimitError{}
	case codexFilesystemHelperDenied(stderr):
		return t.Response, domain.UnavailableError{Reason: "Codex sandbox could not start its filesystem helper (EPERM)"}
	case t.permissionDenied || codexPermissionDenied(stderr):
		return t.Response, domain.UnavailableError{Reason: "Codex initialization or execution was denied by local permissions"}
	case t.networkUnavailable:
		return t.Response, domain.UnavailableError{Reason: "Codex inference request could not reach the provider"}
	case processErr != nil:
		return t.Response, fmt.Errorf("Codex process: %w", processErr)
	default:
		return t.Response, domain.RuntimeError{Kind: "protocol", Reason: "Codex exited without a successful turn and final answer"}
	}
}

func codexFilesystemHelperDenied(message string) bool {
	return strings.Contains(message, "fs sandbox helper failed") && codexPermissionDenied(message)
}

func (a *adapter) codexExec(ctx context.Context, r domain.Request, emit func(domain.ProviderEvent)) (domain.Response, error) {
	executable, sandbox, err := codexSandbox(a.config.Command, r.Write, "never")
	if err != nil {
		return domain.Response{}, err
	}
	args := append(sandbox, codexPolicy()...)
	tempPolicy, cleanup, err := codexTempPolicy(r)
	if err != nil {
		return domain.Response{}, err
	}
	defer cleanup()
	args = append(args, tempPolicy...)
	args = append(args, codexRolePolicy(r.Role)...)
	if r.Effort != "" {
		args = append(args, "-c", "model_reasoning_effort="+strconv.Quote(r.Effort))
	}
	args = append(args, "exec")
	if r.Session != "" {
		args = append(args, "resume")
	}
	args = append(args, "--json", "--skip-git-repo-check", "--ignore-user-config")
	if r.Model != "" && r.Model != "default" {
		args = append(args, "--model", r.Model)
	}
	args = append(args, "--")
	if r.Session != "" {
		args = append(args, r.Session)
	}
	args = append(args, "-")
	cmd := workspace.Command(ctx, executable, args...)
	cmd.Dir, cmd.Env, cmd.Stdin = r.Directory, workspace.Env(true), strings.NewReader(r.Prompt)
	stderr := &tail{}
	cmd.Stderr = stderr
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		return domain.Response{}, err
	}
	if err := cmd.Start(); err != nil {
		_ = stdout.Close()
		return domain.Response{}, err
	}
	stopRead := context.AfterFunc(ctx, func() { _ = stdout.Close() })
	defer stopRead()
	scanner := bufio.NewScanner(stdout)
	scanner.Buffer(make([]byte, 64<<10), 4<<20)
	turn, scanErr := readCodexExec(scanner, emit)
	if scanErr != nil && ctx.Err() == nil {
		_ = cmd.Cancel()
		_ = stdout.Close()
	}
	waitErr := cmd.Wait()
	if scanErr != nil && ctx.Err() == nil {
		return turn.Response, scanErr
	}
	if r.Session != "" && turn.Usage.Input != nil {
		// exec reports cumulative usage after resume. Keep it out of per-attempt sums.
		turn.Usage.Scope = "thread_total"
	}
	return turn.result(ctx, waitErr, stderr.text())
}

func readCodexExec(scanner *bufio.Scanner, emit func(domain.ProviderEvent)) (codexTurn, error) {
	var turn codexTurn
	for scanner.Scan() {
		var event struct {
			Type   string `json:"type"`
			Thread string `json:"thread_id"`
			Tokens struct {
				Input     *int64 `json:"input_tokens"`
				Output    *int64 `json:"output_tokens"`
				Cached    *int64 `json:"cached_input_tokens"`
				Reasoning *int64 `json:"reasoning_output_tokens"`
			} `json:"usage"`
			Item    codexItem
			Message string
			Error   struct{ Message string }
		}
		if len(strings.TrimSpace(scanner.Text())) == 0 {
			continue
		}
		if err := json.Unmarshal(scanner.Bytes(), &event); err != nil {
			return turn, errors.New("invalid Codex JSONL event")
		}
		switch event.Type {
		case "thread.started":
			turn.Session = event.Thread
		case "turn.started", "item.started", "item.updated":
		case "item.completed":
			turn.item(event.Item)
		case "turn.completed":
			turn.completed = true
			u := event.Tokens
			turn.Usage = codexUsage(u.Input, u.Output, u.Cached, u.Reasoning)
		case "turn.failed", "error":
			turn.failed = turn.failed || event.Type == "turn.failed"
			turn.reportError(event.Message + " " + event.Error.Message)
		default:
			continue
		}
		emit(codexActivity(event.Type, turn.Session, event.Item))
	}
	if err := scanner.Err(); err != nil {
		return turn, fmt.Errorf("Codex JSONL stream: %w", err)
	}
	return turn, nil
}

func codexUsage(input, output, cached, reasoning *int64) domain.Usage {
	usage := domain.Usage{Input: input, Output: output, Cached: cached, Reasoning: reasoning}
	if input != nil && cached != nil && *cached >= 0 && *input >= *cached {
		uncached := *input - *cached
		usage.Uncached = &uncached
	}
	return usage
}

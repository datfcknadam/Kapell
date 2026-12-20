package providers

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"kapell/internal/domain"
)

const successfulCodexJSONL = `{"type":"thread.started","thread_id":"01a2711c-8d24-7f20-996b-ff06c9864cb8"}
{"type":"turn.started"}
{"type":"item.completed","item":{"id":"item_0","type":"agent_message","text":"KAPELL_OK","phase":"final_answer"}}
{"type":"turn.completed","usage":{"input_tokens":22353,"cached_input_tokens":12928,"cache_write_input_tokens":0,"output_tokens":8,"reasoning_output_tokens":0}}
`

func TestCodexExecJSONL(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("fixture requires /bin/sh")
	}
	dir := t.TempDir()
	t.Setenv("CODEX_HOME", dir)
	t.Setenv("KAPELL_TEST_SECRET", "must-not-be-inherited")
	filename := filepath.Join(dir, "codex-fixture")
	for _, test := range []struct {
		name, stream, exit, session string
		wantError, cancel           bool
	}{
		{name: "reported regression", stream: successfulCodexJSONL, exit: "0"},
		{name: "resumed", stream: successfulCodexJSONL, exit: "0", session: "test-session"},
		{name: "nonzero exit", stream: successfulCodexJSONL, exit: "1", wantError: true},
		{name: "failed turn", stream: successfulCodexJSONL + `{"type":"turn.failed","error":{"message":"failed"}}`, exit: "0", wantError: true},
		{name: "commentary only", stream: `{"type":"thread.started","thread_id":"x"}
{"type":"turn.started"}
{"type":"item.completed","item":{"type":"agent_message","text":"progress","phase":"commentary"}}
{"type":"turn.completed"}`, exit: "0", wantError: true},
		{name: "item lifecycle and recoverable error", stream: `{"type":"item.started","item":{"type":"agent_message"}}
{"type":"item.updated","item":{"type":"agent_message"}}
{"type":"error","message":"retry after rate limit"}
` + successfulCodexJSONL, exit: "0"},
		{name: "cancel", stream: `{"type":"turn.started"}`, exit: "0", wantError: true, cancel: true},
	} {
		t.Run(test.name, func(t *testing.T) {
			body := `#!/bin/sh
[ . -ef "$CODEX_HOME" ] && [ -n "$HOME" ] && [ -n "$PATH" ] && [ -z "$KAPELL_TEST_SECRET" ] || exit 2
case " $* " in *"model_provider="*" exec --json "*|*"model_provider="*" exec resume --json "*) ;; *) exit 3;; esac
case " $* " in *'model_reasoning_effort="low"'*' --model gpt-6-luna '*) ;; *) exit 6;; esac
`
			if test.session != "" {
				body += `case "$*" in *" exec resume "*"-- test-session -") ;; *) exit 4;; esac
`
			}
			body += `[ "$(cat)" = "prompt with spaces; literal" ] || exit 5
dd if=/dev/zero bs=16384 count=8 >&2 2>/dev/null
echo "warning: approval policy is ignored" >&2
echo "codex_memories_write::phase2: Phase 2 no changes" >&2
cat <<'JSONL'
` + test.stream + "\nJSONL\n"
			if test.cancel {
				body += "sleep 30\n"
			}
			if err := os.WriteFile(filename, []byte(body+"exit "+test.exit+"\n"), 0700); err != nil {
				t.Fatal(err)
			}
			a := adapter{config: domain.ProviderConfig{Command: filename}}
			deadline, stop := context.WithTimeout(context.Background(), 5*time.Second)
			defer stop()
			ctx, cancel := context.WithCancel(deadline)
			defer cancel()
			var events []string
			response, err := a.codexExec(ctx, domain.Request{Directory: dir, Prompt: "prompt with spaces; literal", Session: test.session, Model: domain.GPT6Luna, Effort: "low"}, func(event domain.ProviderEvent) {
				events = append(events, event.Kind)
				if test.cancel && event.Kind == "turn.started" {
					cancel()
				}
			})
			if test.cancel && !errors.Is(err, context.Canceled) {
				t.Fatalf("cancel returned %v", err)
			}
			if (err != nil) != test.wantError {
				t.Fatalf("error = %v", err)
			}
			if test.wantError {
				return
			}
			u := response.Usage
			if response.Text != "KAPELL_OK" || response.Session != "01a2711c-8d24-7f20-996b-ff06c9864cb8" ||
				u.Input == nil || *u.Input != 22353 || u.Cached == nil || *u.Cached != 12928 || u.Uncached == nil || *u.Uncached != 9425 ||
				u.Output == nil || *u.Output != 8 || u.Reasoning == nil || *u.Reasoning != 0 {
				t.Fatalf("unexpected response %+v", response)
			}
			if test.session != "" && u.Scope != "thread_total" {
				t.Fatalf("resumed usage scope = %q", u.Scope)
			}
			if !slices.Contains(events, "turn.started") || !slices.Contains(events, "turn.completed") {
				t.Fatalf("unexpected events %v", events)
			}
		})
	}
}

func TestCodexAppServerTurn(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("fixture requires /bin/sh")
	}
	dir := t.TempDir()
	filename := filepath.Join(dir, "codex-fixture")
	script := `#!/bin/sh
IFS= read -r message
case "$message" in *'"method":"initialize"'*) ;; *) exit 2;; esac
echo '{"id":1,"result":{}}'
IFS= read -r message
IFS= read -r message
case "$message" in *'"method":"thread/start"'*'"model":"gpt-6-luna"'*) ;; *) exit 3;; esac
echo '{"id":2,"result":{"model":"gpt-6-luna","reasoningEffort":"low","thread":{"id":"thread-1"}}}'
IFS= read -r message
case "$message" in *'"method":"turn/start"'*'"effort":"low"'*'"model":"gpt-6-luna"'*) ;; *) exit 4;; esac
echo '{"id":3,"result":{"turn":{"id":"turn-1"}}}'
echo '{"method":"turn/started","params":{"threadId":"thread-1","turn":{"id":"turn-1"}}}'
echo '{"method":"item/started","params":{"threadId":"thread-1","turnId":"turn-1","item":{"type":"commandExecution","commandActions":[{"type":"read","path":"fixture.go"}]}}}'
echo '{"method":"item/agentMessage/delta","params":{"threadId":"thread-1","turnId":"turn-1","delta":"Inspecting "}}'
echo '{"method":"item/agentMessage/delta","params":{"threadId":"thread-1","turnId":"turn-1","delta":"fixture"}}'
echo '{"method":"item/completed","params":{"threadId":"thread-1","turnId":"turn-1","item":{"type":"agentMessage","phase":"commentary","text":"Inspecting fixture"}}}'
echo '{"method":"item/completed","params":{"threadId":"thread-1","turnId":"turn-1","item":{"type":"agentMessage","phase":"final_answer","text":"KAPELL_OK"}}}'
echo '{"method":"thread/tokenUsage/updated","params":{"threadId":"thread-1","turnId":"turn-1","tokenUsage":{"total":{"inputTokens":40,"outputTokens":8,"cachedInputTokens":30,"reasoningOutputTokens":2}}}}'
echo '{"method":"turn/completed","params":{"threadId":"thread-1","turn":{"id":"turn-1","status":"completed"}}}'
IFS= read -r message
case "$message" in *'"method":"turn/start"'*'"effort":"medium"'*'"model":"gpt-6-luna"'*) ;; *) exit 5;; esac
echo '{"id":4,"result":{"turn":{"id":"turn-2"}}}'
echo '{"method":"turn/started","params":{"threadId":"thread-1","turn":{"id":"turn-2"}}}'
echo '{"method":"thread/tokenUsage/updated","params":{"threadId":"thread-1","turnId":"turn-2","tokenUsage":{"last":{"totalTokens":53},"modelContextWindow":100,"total":{"inputTokens":85,"outputTokens":13,"cachedInputTokens":65,"reasoningOutputTokens":2}}}}'
echo '{"method":"turn/completed","params":{"threadId":"thread-1","turn":{"id":"turn-2","status":"completed","items":[{"type":"agentMessage","text":"KAPELL_OK"}]}}}'
`
	if err := os.WriteFile(filename, []byte(script), 0700); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	a := adapter{config: domain.ProviderConfig{Command: filename}}
	req := domain.Request{Directory: dir, Prompt: "Reply with exactly KAPELL_OK", Model: domain.GPT6Luna, Effort: "low"}
	rpc, err := a.openCodexAppServer(ctx, req)
	if err != nil {
		t.Fatal(err)
	}
	defer rpc.close()
	var sample domain.ProviderEvent
	var reading bool
	var stream strings.Builder
	var messages []string
	emit := func(ev domain.ProviderEvent) {
		stream.WriteString(ev.TextDelta)
		if ev.Text != "" {
			messages = append(messages, ev.Text)
		}
		if ev.Kind == "item.started" && ev.Tool && ev.Operation == "Reading fixture.go" {
			reading = true
		}
		if ev.Kind == "usage.updated" {
			sample = ev
		}
	}
	response, err := rpc.runTurn(ctx, req, emit)
	if err != nil || response.Session != "thread-1" || response.Model != domain.GPT6Luna || response.Text != "KAPELL_OK" || response.Effort != "low" ||
		response.Usage.Input == nil || *response.Usage.Input != 40 {
		t.Fatalf("first response: %+v, %v", response, err)
	}
	req.Session, req.Effort = response.Session, "medium"
	response, err = rpc.runTurn(ctx, req, emit)
	if err != nil || response.Text != "KAPELL_OK" || response.Effort != "" || response.Usage.Input == nil || *response.Usage.Input != 45 ||
		response.Usage.Uncached == nil || *response.Usage.Uncached != 10 ||
		response.Usage.Reasoning == nil || *response.Usage.Reasoning != 0 {
		t.Fatalf("second response: %+v, %v", response, err)
	}
	if !reading {
		t.Fatal("structured read activity was not delivered")
	}
	if stream.String() != "Inspecting fixture" || !slices.Equal(messages, []string{"Inspecting fixture", "KAPELL_OK"}) {
		t.Fatalf("streamed or completed agent messages were lost: %q, %v", stream.String(), messages)
	}
	if sample.Context == nil || sample.Context.Used != 53 || sample.Context.Window != 100 ||
		sample.Usage == nil || sample.Usage.Input == nil || *sample.Usage.Input != 45 {
		t.Fatalf("wrong context or live usage: %+v", sample)
	}

}

func TestCodexSandboxKeepsWorkspaceWriteScoped(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("fixture requires creating a symbolic link")
	}
	dir, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	binary := filepath.Join(dir, "installed", "codex")
	if err := os.Mkdir(filepath.Dir(binary), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(binary, []byte("#!/bin/sh\n"), 0700); err != nil {
		t.Fatal(err)
	}
	alias := filepath.Join(dir, "codex")
	if err := os.Symlink(binary, alias); err != nil {
		t.Fatal(err)
	}
	for _, access := range []string{"read", "write"} {
		executable, args, err := codexSandbox(alias, access == "write", "never")
		if err != nil {
			t.Fatal(err)
		}
		if runtime.GOOS == "darwin" {
			mode := "read-only"
			if access == "write" {
				mode = "workspace-write"
			}
			if executable != binary ||
				!slices.Contains(args, "sandbox_mode="+strconv.Quote(mode)) ||
				!slices.Contains(args, "sandbox_workspace_write.network_access=false") ||
				!slices.Contains(args, "sandbox_workspace_write.exclude_tmpdir_env_var=true") ||
				!slices.Contains(args, "sandbox_workspace_write.exclude_slash_tmp=true") {
				t.Fatalf("unexpected macOS sandbox for %s: %v", access, args)
			}
			continue
		}
		profile := args[len(args)-1]
		if executable != alias ||
			!strings.Contains(profile, strconv.Quote(alias)+`="read"`) ||
			!strings.Contains(profile, strconv.Quote(binary)+`="read"`) ||
			strings.Contains(profile, strconv.Quote(filepath.Dir(binary))+"=") ||
			!strings.Contains(profile, `":workspace_roots"={"."=`+strconv.Quote(access)) ||
			!strings.Contains(profile, `"**/.env"="deny"`) ||
			!strings.Contains(profile, "network={enabled=false}") {
			t.Fatalf("unexpected sandbox for %s: %v", access, args)
		}
	}
}

func TestCodexToolEnvironmentAndScopedTempDirectory(t *testing.T) {
	t.Setenv("PATH", "/opt/homebrew/bin:/usr/bin:/bin")
	if !slices.Contains(codexPolicy(), "shell_environment_policy.set.PATH="+strconv.Quote(os.Getenv("PATH"))) {
		t.Fatal("Codex tool PATH is not explicitly forwarded")
	}
	if runtime.GOOS != "darwin" {
		t.Skip("macOS-specific temporary directory")
	}
	root := t.TempDir()
	args, cleanup, err := codexTempPolicy(domain.Request{Directory: root, Write: true})
	if err != nil {
		t.Fatal(err)
	}
	defer cleanup()
	dir, err := strconv.Unquote(strings.TrimPrefix(args[1], "shell_environment_policy.set.TMPDIR="))
	if err != nil || filepath.Dir(dir) != root {
		t.Fatalf("temporary directory outside task worktree: %q", args)
	}
	if err := os.WriteFile(filepath.Join(dir, "cache"), []byte("fixture"), 0600); err != nil {
		t.Fatal(err)
	}
	cleanup()
	if _, err := os.Stat(dir); !os.IsNotExist(err) {
		t.Fatal("temporary tool files were retained", err)
	}
	args, cleanup, err = codexTempPolicy(domain.Request{Directory: root, Write: false})
	defer cleanup()
	if err != nil || len(args) != 0 {
		t.Fatal("read-only role received a writable tool directory", args, err)
	}
}

func TestCodexAppServerRejectsPermissionRequests(t *testing.T) {
	for _, method := range []string{
		"item/commandExecution/requestApproval",
		"item/fileChange/requestApproval",
		"item/permissions/requestApproval",
		"item/tool/requestUserInput",
	} {
		t.Run(method, func(t *testing.T) {
			var response strings.Builder
			rpc := codexRPCClient{
				ctx: t.Context(),
				scanner: bufio.NewScanner(strings.NewReader(
					`{"id":42,"method":` + strconv.Quote(method) + `,"params":{}}` + "\n")),
				encoder: json.NewEncoder(&response),
			}
			msg, err := rpc.read()
			if err != nil || msg.Method != "" || !strings.Contains(response.String(), `"id":42`) ||
				!strings.Contains(response.String(), `"code":-32601`) {
				t.Fatal("server-initiated approval request was not rejected", msg, response.String(), err)
			}
		})
	}
}

func TestCodexModelResponsesFromMatchingRollout(t *testing.T) {
	sessions := t.TempDir()
	path := filepath.Join(sessions, "rollout-thread-1.jsonl")
	record := func(turn, response string) string {
		return fmt.Sprintf(`{"type":"token_usage_record","payload":{"thread_id":"thread-1","turn_id":%q,"response_id":%q,"usage":{"input_tokens":10}}}`+"\n", turn, response)
	}
	if err := os.WriteFile(path, []byte(record("turn-1", "one")+record("turn-1", "one")+record("turn-1", "two")+record("other", "three")), 0600); err != nil {
		t.Fatal(err)
	}
	actual := codexModelResponses(sessions, path, "thread-1", "turn-1")
	if actual == nil || *actual != 2 || codexModelResponses(t.TempDir(), path, "thread-1", "turn-1") != nil {
		t.Fatalf("unexpected model response observation: %v", actual)
	}
}

func TestCodexCompletedCommandExitCode(t *testing.T) {
	for _, fixture := range []string{
		`{"type":"commandExecution","command":"make check","exitCode":0}`,
		`{"type":"command_execution","command":"make check","exit_code":0}`,
	} {
		var item codexItem
		if err := json.Unmarshal([]byte(fixture), &item); err != nil {
			t.Fatal(err)
		}
		event := codexActivity("item.completed", "session", item)
		if event.Command == nil || event.Command.Command != "make check" || event.Command.ExitCode != 0 {
			t.Fatalf("missing completed command: %+v", event)
		}
		if event := codexActivity("item.started", "session", item); event.Command != nil {
			t.Fatal("unfinished command reported as completed")
		}
	}
}

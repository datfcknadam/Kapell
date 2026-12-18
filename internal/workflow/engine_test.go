package workflow

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"kapell/internal/domain"
	"kapell/internal/storage"
)

func setup(t *testing.T) (Engine, string) {
	t.Helper()
	root := t.TempDir()
	repo := filepath.Join(root, "repo")
	if err := os.Mkdir(repo, 0700); err != nil {
		t.Fatal(err)
	}
	for _, args := range [][]string{{"init", "-q"}, {"add", "tracked.txt"}, {"-c", "user.name=Fixture", "-c", "user.email=fixture@example.invalid", "commit", "-qm", "fixture"}} {
		if args[0] == "add" {
			if err := os.WriteFile(filepath.Join(repo, "tracked.txt"), []byte("original\n"), 0600); err != nil {
				t.Fatal(err)
			}
		}
		cmd := exec.Command("git", args...)
		cmd.Dir = repo
		if b, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("git %v: %s: %v", args, b, err)
		}
	}
	dir := filepath.Join(root, "state")
	s, err := storage.Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { s.Close() })
	return Engine{Store: s, Dir: dir}, repo
}

func executable(t *testing.T, body string) string {
	t.Helper()
	if runtime.GOOS == "windows" {
		t.Skip("uses POSIX shell fixtures")
	}
	path := filepath.Join(t.TempDir(), "codex")
	if err := os.WriteFile(path, []byte("#!/bin/sh\nset -eu\n"+body), 0700); err != nil {
		t.Fatal(err)
	}
	return path
}

const cliHeader = `
case "${1-}" in
  login) printf 'Logged in using ChatGPT\n'; exit 0 ;;
esac
case " $* " in
  *" app-server "*)
    while IFS= read -r line; do
      case "$line" in
        *'"method":"initialize"'*) printf '%s\n' '{"id":1,"result":{}}' ;;
        *'"method":"model/list"'*) printf '%s\n' '{"id":2,"result":{"data":[{"model":"gpt-6.3-astra","isDefault":true},{"model":"gpt-6.2-sol","supportedReasoningEfforts":[{"reasoningEffort":"low"},{"reasoningEffort":"medium"}]},{"model":"gpt-6-sol","supportedReasoningEfforts":[{"reasoningEffort":"low"},{"reasoningEffort":"medium"}]}]}}'; exit 0 ;;
        *'"method":"account/rateLimits/read"'*) printf '%s\n' '{"id":2,"result":{}}'; exit 0 ;;
      esac
    done
    exit 0 ;;
esac
prompt=$(cat)
`

const cliDone = `
printf '%s\n' '{"type":"thread.started","thread_id":"a-thread"}'
printf '%s\n' '{"type":"item.completed","item":{"type":"agent_message","text":"Fixture output\nVERDICT: PASS"}}'
printf '%s\n' '{"type":"turn.completed","usage":{"input_tokens":8,"output_tokens":2,"cached_input_tokens":1}}'
`

func TestManualCodexManualAndValidation(t *testing.T) {
	e, repo := setup(t)
	codex := executable(t, cliHeader+`
case "$prompt" in *"implement READY"*) ;; *) exit 9 ;; esac
printf 'validated\n' > tracked.txt
`+cliDone)
	cfg := domain.Config{
		ContextBytes: 8192,
		Providers:    map[string]domain.ProviderConfig{"manual": {Kind: "chatgpt"}, "codex": {Kind: "codex", Command: codex}},
		Workflow:     []domain.Step{{Role: "planner", Provider: "manual"}, {Role: "implementer", Provider: "auto"}, {Role: "tester", Provider: "local"}, {Role: "reviewer", Provider: "manual"}},
		Checks:       [][]string{{"sh", "-c", "grep -qx validated tracked.txt"}},
	}
	ctx := context.Background()
	task, err := e.New(ctx, repo, "Implement synthetic feature", cfg)
	if err != nil {
		t.Fatal(err)
	}
	first, err := e.Run(ctx, task.ID, Options{})
	if err != nil || first.State != "waiting_for_user" || !strings.Contains(first.PendingPrompt, "synthetic feature") {
		t.Fatalf("first: %s %v", first.State, err)
	}
	// Simulate an application restart with a second SQLite connection.
	reopened, err := storage.Open(e.Dir)
	if err != nil {
		t.Fatal(err)
	}
	defer reopened.Close()
	e.Store = reopened
	plan := "implement READY"
	second, err := e.Run(ctx, task.ID, Options{Reply: &plan})
	if err != nil || second.State != "waiting_for_user" || len(second.Results) != 3 {
		t.Fatalf("second: %s %s %v", second.State, second.Message, err)
	}
	if !strings.Contains(second.PendingPrompt, "+validated") || second.Attempts[1].Session != "a-thread" || second.Attempts[1].Usage.Input == nil {
		t.Fatalf("missing diff, session or usage: %+v", second.Attempts)
	}
	answer := "The task matches the fixture.\nVERDICT: PASS"
	third, err := e.Run(ctx, task.ID, Options{Reply: &answer})
	if err != nil || third.State != "completed" || len(third.Attempts) != 3 {
		t.Fatalf("third: %s %s %v", third.State, third.Message, err)
	}
	base, err := os.ReadFile(filepath.Join(repo, "tracked.txt"))
	if err != nil || string(base) != "original\n" {
		t.Fatalf("source worktree changed: %q, %v", base, err)
	}
}

func TestFallbackAndQueue(t *testing.T) {
	e, repo := setup(t)
	codex := executable(t, cliHeader+`
case " $* " in *" --model gpt-6.2-sol "*) exit 2 ;; esac
`+cliDone)
	cfg := domain.Config{
		ContextBytes: 8192, Providers: map[string]domain.ProviderConfig{
			"codex": {Kind: "codex", Command: codex, Models: []domain.Model{{ID: "gpt-6.2-sol", Quality: 2}, {ID: "gpt-6-sol"}}},
			"mock":  {Kind: "mock"},
		},
		Workflow: []domain.Step{{Role: "planner", Provider: "auto"}, {Role: "reviewer", Provider: "mock"}},
	}
	ctx := context.Background()
	task, err := e.New(ctx, repo, "Plan a fixture", cfg)
	if err != nil {
		t.Fatal(err)
	}
	if err := e.Queue(task.ID, append(cfg.Workflow, domain.Step{Role: "classifier", Provider: "mock"})); err != nil {
		t.Fatal(err)
	}
	result, err := e.Run(ctx, task.ID, Options{})
	if err != nil || result.State != "completed" || len(result.Attempts) != 4 {
		t.Fatalf("unexpected result: %+v %v", result, err)
	}
	if result.Attempts[0].Model != "gpt-6.2-sol" || result.Attempts[0].Status != "failed" || result.Attempts[1].Model != "gpt-6-sol" || !strings.Contains(result.Attempts[1].Reason, "after codex/gpt-6.2-sol failed") {
		t.Fatalf("missing fallback: %+v", result.Attempts)
	}
}

func TestQuotaAndInterruptedWrite(t *testing.T) {
	e, repo := setup(t)
	ctx := context.Background()
	cmd := executable(t, cliHeader+`
printf '%s\n' '{"type":"thread.started","thread_id":"interrupted"}'
printf 'partial work\n' > tracked.txt
printf '%s\n' '{"type":"turn.failed","error":{"message":"usage limit reached"}}'
exit 1
`)
	cfg := domain.Config{ContextBytes: 8192,
		Providers: map[string]domain.ProviderConfig{"codex": {Kind: "codex", Command: cmd}},
		Workflow:  []domain.Step{{Role: "implementer", Provider: "codex"}, {Role: "tester", Provider: "local"}},
		Checks:    [][]string{{"sh", "-c", "grep -qx 'partial work' tracked.txt"}},
	}
	task, err := e.New(ctx, repo, "Edit fixture", cfg)
	if err != nil {
		t.Fatal(err)
	}
	result, err := e.Run(ctx, task.ID, Options{})
	if err != nil || result.State != "waiting_for_user" || result.Attempts[0].Status != "interrupted_write" {
		t.Fatalf("first: %+v %v", result, err)
	}
	q, err := e.Store.Quota("chatgpt-plan")
	if err != nil || q.State != "exhausted" || !q.ResetsAt.IsZero() {
		t.Fatalf("quota %+v: %v", q, err)
	}
	result, err = e.Run(ctx, task.ID, Options{})
	if err != nil || result.State != "waiting_for_user" || len(result.Attempts) != 1 {
		t.Fatalf("unexpected replay: %+v %v", result, err)
	}
	verified, verifyErr := e.VerifyPartial(ctx, task.ID)
	if verifyErr != nil || !verified.Passed {
		t.Fatalf("partial verification: %+v %v", verified, verifyErr)
	}
	saved, err := e.Store.Get(task.ID)
	if err != nil || saved.State != "waiting_for_user" || saved.Attempts[0].Status != "interrupted_write" || len(saved.Results) != 0 {
		t.Fatalf("preview changed saved recovery: %+v %v", saved, err)
	}
	if err = e.Store.Claim(task.ID, "other-worker"); err != nil {
		t.Fatal(err)
	}
	if _, err = e.VerifyPartial(ctx, task.ID); err == nil {
		t.Fatal("verification ignored the active lease")
	}
	if err = e.Store.Release(task.ID, "other-worker"); err != nil {
		t.Fatal(err)
	}
	result, err = e.Run(ctx, task.ID, Options{AcceptInterrupted: true})
	if err != nil || result.State != "completed" || len(result.Attempts) != 1 {
		t.Fatalf("accept: %+v %v", result, err)
	}
}

func TestCancellationStopsActiveProvider(t *testing.T) {
	e, repo := setup(t)
	marker := filepath.Join(t.TempDir(), "worker")
	provider := executable(t, cliHeader+fmt.Sprintf("printf running > %q\nsleep 40\n", marker)+cliDone)
	cfg := domain.Config{ContextBytes: 8192,
		Providers: map[string]domain.ProviderConfig{"codex": {Kind: "codex", Command: provider}},
		Workflow:  []domain.Step{{Role: "planner", Provider: "codex"}},
	}
	ctx, cancel := context.WithTimeout(context.Background(), 8*time.Second)
	defer cancel()
	task, err := e.New(ctx, repo, "Plan a fixture", cfg)
	if err != nil {
		t.Fatal(err)
	}
	done := make(chan domain.Task, 1)
	go func() { result, _ := e.Run(ctx, task.ID, Options{}); done <- result }()
	for {
		if _, err := os.Stat(marker); err == nil {
			break
		}
		select {
		case <-ctx.Done():
			t.Fatal("provider did not start")
		case <-time.After(20 * time.Millisecond):
		}
	}
	if err := e.Store.Cancel(task.ID); err != nil {
		t.Fatal(err)
	}
	select {
	case result := <-done:
		if result.State != "cancelled" {
			t.Fatalf("state=%s", result.State)
		}
	case <-ctx.Done():
		t.Fatal("cancellation did not stop active provider")
	}
}

func TestContextCancellationKeepsPartialWork(t *testing.T) {
	e, repo := setup(t)
	provider := executable(t, cliHeader+`
printf 'partial\n' > tracked.txt
echo '{"type":"item.started","item":{"type":"command_execution"}}'
sleep 40
`+cliDone)
	cfg := domain.Config{
		ContextBytes: 8192,
		Providers:    map[string]domain.ProviderConfig{"codex": {Kind: "codex", Command: provider}},
		Workflow:     []domain.Step{{Role: "implementer", Provider: "codex"}, {Role: "tester", Provider: "local"}},
		Checks:       [][]string{{"grep", "-qx", "partial", "tracked.txt"}},
	}
	deadline, stop := context.WithTimeout(t.Context(), 8*time.Second)
	defer stop()
	ctx, cancel := context.WithCancelCause(deadline)
	defer cancel(nil)
	task, err := e.New(ctx, repo, "Change tracked.txt", cfg)
	if err != nil {
		t.Fatal(err)
	}
	e.OnUpdate = func(snapshot domain.Task) {
		if n := len(snapshot.Attempts); n > 0 && snapshot.Attempts[n-1].ToolActive {
			cancel(ErrUserCancelled)
		}
	}
	result, err := e.Run(ctx, task.ID, Options{})
	if err != nil || result.State != "cancelled" {
		t.Fatalf("cancellation outcome %s: %v", result.State, err)
	}
	body, err := os.ReadFile(filepath.Join(result.Worktree, "tracked.txt"))
	if err != nil || string(body) != "partial\n" || len(result.Handoff.ChangedFiles) != 1 {
		t.Fatalf("worktree or checkpoint lost: %q, %v, %v", body, result.Handoff.ChangedFiles, err)
	}
}

func TestParallelRejectsFailedReview(t *testing.T) {
	e, repo := setup(t)
	fail := executable(t, cliHeader+`
printf '%s\n' '{"type":"thread.started","thread_id":"review-thread"}'
printf '%s\n' '{"type":"item.completed","item":{"type":"agent_message","text":"VERDICT: FAIL"}}'
printf '%s\n' '{"type":"turn.completed"}'
`)
	cfg := domain.Config{ContextBytes: 8192,
		Providers: map[string]domain.ProviderConfig{"codex": {Kind: "codex", Command: fail}, "mock": {Kind: "mock"}},
		Workflow:  []domain.Step{{Role: "reviewer", Provider: "codex", Parallel: "reviews"}, {Role: "reviewer", Provider: "mock", Parallel: "reviews"}},
	}
	task, err := e.New(context.Background(), repo, "Review fixture", cfg)
	if err != nil {
		t.Fatal(err)
	}
	result, err := e.Run(context.Background(), task.ID, Options{})
	if err != nil || result.State != "failed" || len(result.Results) != 2 {
		t.Fatalf("result=%+v err=%v", result, err)
	}
}

func TestRepairRepeatsAgainstLocalChecks(t *testing.T) {
	e, repo := setup(t)
	codex := executable(t, cliHeader+`
case "$prompt" in
  *'"next_action":"implementer"'*) printf 'invalid\n' > tracked.txt ;;
  *'"next_action":"fixer"'*)
    if grep -qx invalid tracked.txt; then
      printf 'still invalid\n' > tracked.txt
    else
      printf 'validated\n' > tracked.txt
    fi ;;
  *) exit 5 ;;
esac
`+cliDone)
	cfg := domain.Config{ContextBytes: 8192,
		Providers: map[string]domain.ProviderConfig{"codex": {Kind: "codex", Command: codex}},
		Workflow: []domain.Step{
			{Role: "implementer", Provider: "codex"},
			{Role: "tester", Provider: "local"},
			{Role: "fixer", Condition: "validation_failed", Provider: "codex", Attempts: 2},
			{Role: "tester", Condition: "on_repair", Provider: "local"},
		},
		Checks: [][]string{{"sh", "-c", "grep -qx validated tracked.txt"}},
	}
	ctx := context.Background()
	task, err := e.New(ctx, repo, "Implement synthetic feature", cfg)
	if err != nil {
		t.Fatal(err)
	}
	result, err := e.Run(ctx, task.ID, Options{})
	if err != nil || result.State != "completed" || len(result.Attempts) != 3 || result.Attempts[1].Status != "validation_failed" || result.Results[1].Passed || !result.Results[3].Passed {
		t.Fatalf("result=%+v err=%v", result, err)
	}
}

func TestResumeAfterCodexStartupDenied(t *testing.T) {
	testResumeCodex(t, "Operation not permitted", "local permissions")
}

func TestResumeAfterCodexNetworkError(t *testing.T) {
	testResumeCodex(t, "error sending request: could not resolve host", "could not reach the provider")
}

func testResumeCodex(t *testing.T, reason, want string) {
	t.Helper()
	e, repo := setup(t)
	marker := filepath.Join(t.TempDir(), "recovered")
	provider := executable(t, cliHeader+fmt.Sprintf(`
if ! test -f %q; then
  printf '%%s\n' '{"type":"error","message":%q}'
  exit 1
fi
printf 'modified\n' > tracked.txt
`, marker, reason)+cliDone)
	cfg := domain.Config{ContextBytes: 8192,
		Providers: map[string]domain.ProviderConfig{"codex": {Kind: "codex", Command: provider}},
		Workflow:  []domain.Step{{Role: "implementer", Provider: "codex"}, {Role: "tester"}},
		Checks:    [][]string{{"git", "diff", "--check"}},
	}
	ctx := context.Background()
	task, err := e.New(ctx, repo, "Fix the fixture", cfg)
	if err != nil {
		t.Fatal(err)
	}
	first, err := e.Run(ctx, task.ID, Options{})
	if err != nil || first.State != "waiting_for_user" || !strings.Contains(first.Message, want) {
		t.Fatalf("startup outcome: %s, %q, %v", first.State, first.Message, err)
	}
	if err := os.WriteFile(marker, nil, 0600); err != nil {
		t.Fatal(err)
	}
	resumed, err := e.Run(ctx, task.ID, Options{})
	if err != nil || resumed.State != "completed" || resumed.Worktree != first.Worktree ||
		len(resumed.Attempts) != 2 || resumed.Attempts[1].Session != "a-thread" {
		t.Fatalf("resume outcome: %s, %q, %v", resumed.State, resumed.Message, err)
	}
}

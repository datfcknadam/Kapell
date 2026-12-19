package workflow

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"testing"

	"kapell/internal/domain"
	"kapell/internal/workspace"
)

func TestRuntimeCapabilityAndExecutionContract(t *testing.T) {
	read := providerRuntime{id: "chatgpt-plan/responses", provider: testPlanProvider{run: func(r domain.Request) (domain.Response, error) {
		return domain.Response{Text: r.Prompt}, nil
	}}}
	if read.Capabilities().Write || read.ID() != "chatgpt-plan/responses" {
		t.Fatal("read runtime capabilities")
	}
	if _, err := read.Execute(t.Context(), domain.ExecutionRequest{Provider: domain.Request{Write: true}}, nil); err == nil {
		t.Fatal("read runtime accepted a write")
	}
	res, err := read.Execute(t.Context(), domain.ExecutionRequest{Provider: domain.Request{Prompt: "fixture"}}, nil)
	if err != nil || res.Response.Text != "fixture" {
		t.Fatal(res, err)
	}
	if !(nativeRuntime{}).Capabilities().Write || !(localRuntime{}).Capabilities().Commands {
		t.Fatal("native or local capabilities missing")
	}
}

func TestUndoPreservesOriginalWorktreeAndChecksFingerprint(t *testing.T) {
	e, repo := setup(t)
	cfg := domain.Config{ContextBytes: 8192, Providers: map[string]domain.ProviderConfig{
		"codex": {Kind: "codex", Transport: "app-server"},
	}, Workflow: []domain.Step{{Role: "implementer", Provider: "codex"}, {Role: "tester", Provider: "local"}},
		Checks: [][]string{{"grep", "-q", "edited", "tracked.txt"}}}
	e.registry = func(map[string]domain.ProviderConfig, string) (map[string]domain.Provider, error) {
		return map[string]domain.Provider{"codex": testPlanProvider{
			caps: domain.Capabilities{Filesystem: true, Commands: true, Write: true},
			run: func(r domain.Request) (domain.Response, error) {
				err := os.WriteFile(filepath.Join(r.Directory, "tracked.txt"), []byte("edited\n"), 0600)
				if err == nil {
					err = os.WriteFile(filepath.Join(r.Directory, "added.txt"), []byte("preserve this\n"), 0600)
				}
				return domain.Response{Text: "done", Model: r.Model}, err
			},
		}}, nil
	}
	task, err := e.New(t.Context(), repo, "Edit tracked.txt", cfg)
	if err != nil {
		t.Fatal(err)
	}
	task, err = e.Run(t.Context(), task.ID, Options{})
	if err != nil || task.State != "completed" {
		t.Fatal(task.State, err)
	}
	archive := task.Worktree
	if err := e.Undo(t.Context(), task.ID, "stale-fingerprint"); err == nil {
		t.Fatal("undo accepted stale review")
	}
	snapshot, err := workspace.Changes(t.Context(), archive, task.Revision, false)
	if err != nil {
		t.Fatal(err)
	}
	if err := e.Undo(t.Context(), task.ID, snapshot.Fingerprint); err != nil {
		t.Fatal(err)
	}
	task, err = e.Store.Get(task.ID)
	if err != nil || task.Worktree == archive || task.Decisions[len(task.Decisions)-1].ArchivedWorktree != archive {
		t.Fatal("undo did not retain the original worktree", task.Decisions, err)
	}
	newSnapshot, err := workspace.Changes(t.Context(), task.Worktree, task.Revision, false)
	archivedContent, readErr := os.ReadFile(filepath.Join(archive, "added.txt"))
	if err != nil || newSnapshot.FileCount != 0 || readErr != nil || string(archivedContent) != "preserve this\n" {
		t.Fatal("undo lost changes or did not restore base", newSnapshot.FileCount, err, readErr)
	}
}

func TestFailureKindsRetainPrimaryCause(t *testing.T) {
	for _, test := range []struct {
		err  error
		kind string
	}{
		{errTaskTimeBudget, "budget"},
		{domain.LimitError{}, "provider_quota"},
		{context.DeadlineExceeded, "timeout"},
		{ErrUserCancelled, "cancelled"},
		{domain.UnavailableError{Reason: "Codex could not reach the provider"}, "network"},
		{domain.RuntimeError{Kind: "protocol", Reason: "invalid JSON"}, "protocol"},
		{errors.New("other runtime problem"), "runtime_error"},
	} {
		var attempt domain.Attempt
		recordFailure(&attempt, test.err)
		if attempt.FailureKind != test.kind || attempt.Failure == "" {
			t.Errorf("%v: %+v", test.err, attempt)
		}
	}
}

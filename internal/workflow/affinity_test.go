package workflow

import (
	"kapell/internal/domain"
	"testing"
)

func TestAffineSession(t *testing.T) {
	input, cached := int64(100000), int64(95000)
	task := domain.Task{ID: "task", Repo: "/repo", Revision: "head", Worktree: "/state/worktrees/task", Config: domain.Config{Workflow: []domain.Step{{Role: "implementer"}, {Role: "reviewer"}, {Role: "fixer"}}},
		Attempts: []domain.Attempt{{Step: 0, Provider: "codex", Model: "model", Session: "thread", After: "tree", Effort: "medium", Transport: "app-server", Status: "succeeded", Usage: domain.Usage{Input: &input, Cached: &cached}, ContextBytes: 5000}}}
	if got := affineSession(&task, 2, "codex", "model", "medium", "tree", 5000); got != "thread" {
		t.Fatalf("expected same thread, got %q", got)
	}
	for _, args := range []struct {
		model, effort, tree string
		size                int
	}{
		{"model", "medium", "outside-edit", 5000}, {"other", "medium", "tree", 5000}, {"model", "high", "tree", 5000}, {"model", "medium", "tree", 64 << 10},
	} {
		if got := affineSession(&task, 2, "codex", args.model, args.effort, args.tree, args.size); got != "" {
			t.Fatalf("reused incompatible thread for %+v", args)
		}
	}
	cached = 1000
	if got := affineSession(&task, 2, "codex", "model", "medium", "tree", 5000); got != "" {
		t.Fatal("reused inefficient thread")
	}
}

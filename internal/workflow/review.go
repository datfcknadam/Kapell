package workflow

import (
	"context"
	"errors"
	"fmt"
	"path/filepath"
	"time"

	"kapell/internal/domain"
	"kapell/internal/workspace"
)

func (e Engine) Review(ctx context.Context, id, outcome, reviewedFingerprint string) error {
	if outcome != "accepted" && outcome != "rejected" {
		return errors.New("invalid review outcome")
	}
	owner := uuid()
	if err := e.Store.Claim(id, owner); err != nil {
		return err
	}
	defer e.Store.Release(id, owner)
	t, err := e.Store.Get(id)
	if err != nil {
		return err
	}
	if t.DirectWorkspace {
		return errors.New("project changes are already in the working directory")
	}
	if !t.Terminal() || outcome == "accepted" && t.State != "completed" {
		return errors.New("accept a completed task or reject a terminal task")
	}
	if n := len(t.Decisions); n > 0 && t.Decisions[n-1].Turn == len(t.Turns) && t.Decisions[n-1].Outcome == "undone" {
		return errors.New("task changes were archived by undo")
	}
	fingerprint := ""
	if outcome == "accepted" && t.Worktree != "" {
		snap, err := workspace.Changes(ctx, t.Worktree, t.Revision, false, t.DirectoryBaseline)
		if err != nil {
			return err
		}
		fingerprint = snap.Fingerprint
		if fingerprint != reviewedFingerprint || (t.FinalFingerprint != "" && fingerprint != t.FinalFingerprint) {
			return errors.New("inspect the finished worktree before accepting it")
		}
		if t.SelfHosting {
			if err := workspace.SelfChanges(ctx, t.Worktree, t.Revision); err != nil {
				return err
			}
		}
	}
	t.Decisions = append(t.Decisions, domain.ReviewDecision{Outcome: outcome, At: time.Now(), Fingerprint: fingerprint, Turn: len(t.Turns)})
	e.log(&t, fmt.Sprintf("user %s task result", outcome))
	return e.Store.Save(&t, owner)
}

// Undo creates a clean worktree for the saved revision and keeps the original
// worktree as an archive. No tracked or untracked user changes are deleted.
func (e Engine) Undo(ctx context.Context, id, reviewedFingerprint string) error {
	owner := uuid()
	if err := e.Store.Claim(id, owner); err != nil {
		return err
	}
	defer e.Store.Release(id, owner)
	t, err := e.Store.Get(id)
	if err != nil {
		return err
	}
	if t.DirectWorkspace {
		return errors.New("undo is available only for isolated workspaces")
	}
	if !t.Terminal() || t.Worktree == "" {
		return errors.New("undo requires a terminal task with a worktree")
	}
	snap, err := workspace.Changes(ctx, t.Worktree, t.Revision, false, t.DirectoryBaseline)
	if err != nil {
		return err
	}
	if snap.FileCount == 0 {
		return errors.New("the task worktree is already clean")
	}
	if reviewedFingerprint == "" || snap.Fingerprint != reviewedFingerprint ||
		t.FinalFingerprint != "" && snap.Fingerprint != t.FinalFingerprint {
		return errors.New("inspect the finished worktree before undo")
	}
	restored := filepath.Join(e.Dir, "worktrees", t.ID+"-undo-"+uuid()[:8])
	if t.Revision == workspace.DirectoryRevision {
		err = workspace.RestoreDirectory(ctx, t.Worktree, restored)
	} else {
		err = workspace.Prepare(ctx, t.Repo, t.Revision, restored)
	}
	if err != nil {
		return err
	}
	clean, err := workspace.Changes(ctx, restored, t.Revision, false)
	if err != nil || clean.FileCount != 0 {
		return fmt.Errorf("new worktree at %s could not be verified clean: %v", restored, err)
	}
	// Recheck the archive immediately before updating the task's state.
	archive, err := workspace.Changes(ctx, t.Worktree, t.Revision, false, t.DirectoryBaseline)
	if err != nil || archive.Fingerprint != snap.Fingerprint {
		return fmt.Errorf("original worktree changed during undo; clean worktree retained at %s", restored)
	}
	t.Decisions = append(t.Decisions, domain.ReviewDecision{Outcome: "undone", At: time.Now(),
		Fingerprint: snap.Fingerprint, Turn: len(t.Turns), ArchivedWorktree: t.Worktree})
	t.Worktree, t.FinalFingerprint = restored, clean.Fingerprint
	zero := 0
	t.ChangedFileCount, t.Handoff.ChangedFiles = &zero, nil
	t.Message = "Changes archived; clean worktree restored."
	e.log(&t, t.Message)
	if err := e.Store.Save(&t, owner); err != nil {
		return fmt.Errorf("could not save undo; both worktrees retained, including %s: %w", restored, err)
	}
	return nil
}

func (e Engine) RecordSelfTests(id string, result domain.SelfTestRun) error {
	owner := uuid()
	if err := e.Store.Claim(id, owner); err != nil {
		return err
	}
	defer e.Store.Release(id, owner)
	t, err := e.Store.Get(id)
	if err != nil {
		return err
	}
	t.SelfTests = append(t.SelfTests, result)
	return e.Store.Save(&t, owner)
}

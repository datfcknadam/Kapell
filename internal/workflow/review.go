package workflow

import (
	"context"
	"errors"
	"fmt"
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
	if !t.Terminal() || outcome == "accepted" && t.State != "completed" {
		return errors.New("accept a completed task or reject a terminal task")
	}
	fingerprint := ""
	if outcome == "accepted" && t.Worktree != "" {
		snap, err := workspace.Changes(ctx, t.Worktree, t.Revision, false)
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

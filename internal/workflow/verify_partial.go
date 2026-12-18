package workflow

import (
	"context"
	"errors"
	"time"

	"kapell/internal/domain"
)

// VerifyPartial runs the existing local verification on retained work, without
// accepting the interrupted step or advancing the workflow. The lease excludes
// another runtime from concurrently modifying the task.
func (e Engine) VerifyPartial(ctx context.Context, id string) (domain.Result, error) {
	owner := uuid()
	if err := e.Store.Claim(id, owner); err != nil {
		return domain.Result{}, err
	}
	defer e.Store.Release(id, owner)
	task, err := e.Store.Get(id)
	if err != nil {
		return domain.Result{}, err
	}
	if task.Terminal() || task.Worktree == "" {
		return domain.Result{}, errors.New("no pending worktree to verify")
	}
	var interrupted bool
	for _, a := range task.Attempts {
		if a.Status == "interrupted_write" || (a.Status == "running" && a.Step >= 0 && a.Step < len(task.Config.Workflow) && task.Config.Workflow[a.Step].Writes()) {
			interrupted = true
			break
		}
	}
	if !interrupted {
		return domain.Result{}, errors.New("no interrupted write to verify")
	}
	var tester *domain.Step
	for i := range task.Config.Workflow {
		if task.Config.Workflow[i].Role == "tester" {
			tester = &task.Config.Workflow[i]
			break
		}
	}
	if tester == nil || len(task.Config.Checks) == 0 {
		return domain.Result{}, errors.New("no configured local checks")
	}
	ctx, cancel := context.WithCancel(ctx)
	done := make(chan struct{})
	go func() {
		defer close(done)
		ticker := time.NewTicker(time.Second)
		defer ticker.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-ticker.C:
				stopped, err := e.Store.Renew(ctx, id, owner)
				if stopped || err != nil {
					cancel()
					return
				}
			}
		}
	}()
	defer func() { cancel(); <-done }()
	stopped, err := e.Store.Renew(ctx, id, owner)
	if err != nil {
		return domain.Result{}, err
	}
	if stopped {
		return domain.Result{}, ErrUserCancelled
	}
	result := checks(ctx, &task, *tester)
	return result, ctx.Err()
}

package workflow

import (
	"context"
	"errors"
	"fmt"
	"time"

	"kapell/internal/domain"
	"kapell/internal/workspace"
)

type providerRuntime struct {
	id       string
	provider domain.Provider
}

func (r providerRuntime) ID() string { return r.id }
func (r providerRuntime) Capabilities() domain.Capabilities {
	return r.provider.Capabilities()
}
func (r providerRuntime) Execute(ctx context.Context, req domain.ExecutionRequest, events domain.EventSink) (domain.ExecutionResult, error) {
	if req.Provider.Write && !r.Capabilities().Write {
		return domain.ExecutionResult{}, errors.New("runtime cannot write")
	}
	if events == nil {
		events = func(domain.ProviderEvent) {}
	}
	response, err := r.provider.Run(ctx, req.Provider, events)
	return domain.ExecutionResult{Response: response}, err
}

type localRuntime struct{}

func (localRuntime) ID() string { return "local" }
func (localRuntime) Capabilities() domain.Capabilities {
	return domain.Capabilities{Filesystem: true, Commands: true}
}
func (localRuntime) Execute(ctx context.Context, req domain.ExecutionRequest, _ domain.EventSink) (domain.ExecutionResult, error) {
	if req.Task == nil {
		return domain.ExecutionResult{}, errors.New("local verification requires a task")
	}
	if req.Task.Automatic && req.Task.Kind == domain.KindLargestFile {
		started := time.Now()
		probe, cancel := context.WithTimeout(ctx, timeout(req.Step, req.Task.Config.Resources))
		defer cancel()
		file, err := workspace.FindLargestFile(probe)
		result := domain.Result{DurationMS: time.Since(started).Milliseconds(), Passed: err == nil}
		if err != nil {
			result.Text, result.CheckFailure = workspace.Clean(err.Error()), "unavailable"
		} else {
			result.Text = workspace.Clean(fmt.Sprintf("Largest accessible regular file (logical size):\n%s\n%d bytes (%.3f GiB)\nLocal disk mounts checked: %d\nFilesystem traversal/stat error messages: %d",
				file.Path, file.Bytes, float64(file.Bytes)/(1<<30), file.Mounts, file.ErrorMessages))
		}
		return domain.ExecutionResult{Verification: result}, ctx.Err()
	}
	result := checks(ctx, req.Task, req.Step)
	return domain.ExecutionResult{Verification: result}, ctx.Err()
}

type nativeRuntime struct{ engine Engine }

func (nativeRuntime) ID() string { return "native" }
func (nativeRuntime) Capabilities() domain.Capabilities {
	return domain.Capabilities{Filesystem: true, Commands: true, Write: true}
}
func (r nativeRuntime) Execute(ctx context.Context, req domain.ExecutionRequest, _ domain.EventSink) (domain.ExecutionResult, error) {
	if req.Task == nil || req.Task.Native == nil || req.Checkpoint == nil {
		return domain.ExecutionResult{}, errors.New("native runtime requires a task and checkpoint")
	}
	state, message, err := r.engine.runNative(ctx, req.Task, req.Checkpoint)
	return domain.ExecutionResult{State: state, Message: message}, err
}

package domain

import "context"

// A runtime executes a selected stage. The workflow retains task ownership,
// checkpoints, routing, provider budgets and authorization.
type Runtime interface {
	ID() string
	Capabilities() Capabilities
	Execute(context.Context, ExecutionRequest, EventSink) (ExecutionResult, error)
}

type EventSink func(ProviderEvent)

type ExecutionRequest struct {
	Provider   Request
	Task       *Task
	Step       Step
	Checkpoint func() error
}

type ExecutionResult struct {
	Response     Response
	Verification Result
	State        string
	Message      string
}

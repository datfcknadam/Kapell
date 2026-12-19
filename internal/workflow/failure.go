package workflow

import (
	"context"
	"errors"
	"io"
	"net"
	"os/exec"
	"strings"

	"kapell/internal/domain"
	"kapell/internal/workspace"
)

func failureKind(err error) string {
	var quota domain.LimitError
	var runtime domain.RuntimeError
	var exit *exec.ExitError
	var network net.Error
	var unavailable domain.UnavailableError
	switch {
	case errors.Is(err, errTaskTimeBudget):
		return "budget"
	case errors.Is(err, ErrUserCancelled), errors.Is(err, context.Canceled):
		return "cancelled"
	case errors.Is(err, context.DeadlineExceeded):
		return "timeout"
	case errors.As(err, &quota):
		return "provider_quota"
	case errors.As(err, &runtime):
		return runtime.Kind
	case errors.As(err, &exit), errors.Is(err, io.ErrUnexpectedEOF):
		return "runtime_process"
	case errors.As(err, &network):
		return "network"
	case errors.As(err, &unavailable):
		reason := strings.ToLower(unavailable.Reason)
		switch {
		case strings.Contains(reason, "network"), strings.Contains(reason, "reach the provider"), strings.Contains(reason, "dns"):
			return "network"
		case strings.Contains(reason, "permission"), strings.Contains(reason, "sandbox"), strings.Contains(reason, "eperm"):
			return "permission"
		default:
			return "provider_unavailable"
		}
	default:
		return "runtime_error"
	}
}

func recordFailure(a *domain.Attempt, err error) {
	if err != nil {
		a.FailureKind = failureKind(err)
		a.Failure = workspace.Limit(workspace.Clean(err.Error()), 300)
	}
}

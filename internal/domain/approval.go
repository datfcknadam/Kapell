package domain

import (
	"context"
	"slices"
)

type ApprovalDecision string

const (
	ApproveOnce    ApprovalDecision = "accept"
	ApproveSession ApprovalDecision = "acceptForSession"
	Decline        ApprovalDecision = "decline"
	CancelApproval ApprovalDecision = "cancel"
)

type ApprovalRequest struct {
	Kind, Provider, Worktree string
	Details                  string
	Choices                  []ApprovalDecision
}

func (r ApprovalRequest) Allows(decision ApprovalDecision) bool {
	return slices.Contains(r.Choices, decision)
}

// The handler waits for a decision on this particular request. A cancelled
// context must never produce a grant.
type ApprovalHandler func(context.Context, ApprovalRequest) ApprovalDecision

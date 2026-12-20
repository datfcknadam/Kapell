package workflow

import (
	"context"
	"errors"
	"time"

	"kapell/internal/domain"
	"kapell/internal/workspace"
)

// OptimizeBackground performs one finite scheduled cycle. Zero interval permits
// local analysis only. A durable reservation enforces the rolling allowance.
func (e Engine) OptimizeBackground(ctx context.Context, cfg domain.Config, interval time.Duration) (check domain.OptimizationBackgroundCheck, err error) {
	if interval < 0 || (interval > 0 && interval < 24*time.Hour) {
		return check, errors.New("background advisor interval must be zero or at least 24h")
	}
	defer func() {
		check.CheckedAt = time.Now()
		if err != nil {
			check.Reason = workspace.Clean(err.Error())
		}
		err = errors.Join(err, e.Store.SaveOptimizationBackgroundCheck(check))
	}()
	report, err := e.OptimizationReport(ctx, cfg)
	if err != nil {
		return check, err
	}
	check.Observations, check.Cohorts = report.Observations, report.Cohorts
	check.EvidenceID, check.Ready = report.EvidenceID, report.Ready
	check.Active, check.Reason = report.ActiveAtAnalysis, report.Reason
	if !report.Ready {
		return check, nil
	}
	if interval == 0 || report.Shadow {
		check.Reason = "local analysis only: background advisor disabled or routing in shadow mode"
		return check, nil
	}
	cycle, err := e.optimizeReport(ctx, cfg, report, 1, true, interval)
	check.Active, check.Reason = cycle.State.Active, cycle.Report.Reason
	if cycle.Run != nil {
		check.RunID, check.RunState = cycle.Run.ID, cycle.Run.State
		if cycle.Run.Reason != "" && cycle.Report.Reason == report.Reason {
			check.Reason = cycle.Run.Reason
		}
	}
	return check, err
}

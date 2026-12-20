package storage

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"kapell/internal/domain"
)

const optimizationHistoryLimit = 1024

// OptimizationEvidence uses the same first-pass attribution as AdaptiveHistory.
// The newer half of each cohort is held out from the advisor.
func (s *Store) OptimizationEvidence(ctx context.Context) ([]domain.OptimizationEvidence, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT payload FROM tasks
		WHERE json_extract(CAST(payload AS TEXT),'$.automatic') = 1
		AND json_array_length(CAST(payload AS TEXT),'$.attempts') > 0
		ORDER BY rowid DESC LIMIT ?`, optimizationHistoryLimit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	type observation struct {
		attempt domain.Attempt
		passed  bool
	}
	groups := map[domain.ModelCohort][]observation{}
	for rows.Next() {
		var payload []byte
		var task domain.Task
		if err := rows.Scan(&payload); err != nil {
			return nil, err
		}
		if err := json.Unmarshal(payload, &task); err != nil {
			return nil, err
		}
		cohort, a, verified, ok := firstPassObservation(task)
		if ok {
			groups[cohort] = append(groups[cohort], observation{attempt: a, passed: verified})
		}
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	result := make([]domain.OptimizationEvidence, 0, len(groups))
	for cohort, observations := range groups {
		train, holdout := map[[4]string]domain.ModelEvidence{}, map[[4]string]domain.ModelEvidence{}
		for i, o := range observations {
			partition := train
			if i < len(observations)/2 {
				partition = holdout
			}
			addModelEvidence(partition, o.attempt, o.passed)
		}
		result = append(result, domain.OptimizationEvidence{Cohort: cohort, Train: sortedModelEvidence(train), Holdout: sortedModelEvidence(holdout)})
	}
	slices.SortFunc(result, func(a, b domain.OptimizationEvidence) int {
		left, _ := json.Marshal(a.Cohort)
		right, _ := json.Marshal(b.Cohort)
		return strings.Compare(string(left), string(right))
	})
	return result, nil
}

func (s *Store) OptimizationState() (domain.OptimizationState, error) {
	var state domain.OptimizationState
	err := s.db.QueryRow("SELECT active, previous FROM optimization_state WHERE singleton=1").Scan(&state.Active, &state.Previous)
	return state, err
}

func (s *Store) OptimizationRun(id string) (domain.OptimizationRun, error) {
	var run domain.OptimizationRun
	var payload []byte
	if err := s.db.QueryRow("SELECT payload FROM optimization_runs WHERE id=?", id).Scan(&payload); err != nil {
		return run, err
	}
	return run, json.Unmarshal(payload, &run)
}

func (s *Store) ReserveOptimization(run domain.OptimizationRun) (bool, error) {
	payload, err := json.Marshal(run)
	if err != nil {
		return false, err
	}
	res, err := s.db.Exec("INSERT OR IGNORE INTO optimization_runs(id, payload) VALUES(?, ?)", run.ID, payload)
	if err != nil {
		return false, err
	}
	n, err := res.RowsAffected()
	return n == 1, err
}

// ReserveBackgroundOptimization commits the evidence reservation and rolling
// advisor allowance in one statement, even across processes or a crash.
func (s *Store) ReserveBackgroundOptimization(run *domain.OptimizationRun, interval time.Duration) (bool, error) {
	if interval < 24*time.Hour {
		return false, errors.New("background advisor interval must be at least 24h")
	}
	now := time.Now()
	run.BackgroundReservedAt = now.UnixMilli()
	payload, err := json.Marshal(run)
	if err != nil {
		return false, err
	}
	res, err := s.db.Exec(`INSERT OR IGNORE INTO optimization_runs(id, payload)
		SELECT ?, ? WHERE NOT EXISTS (SELECT 1 FROM optimization_runs
		WHERE json_extract(CAST(payload AS TEXT),'$.background_reserved_at') > ?)
		AND NOT EXISTS (SELECT 1 FROM tasks WHERE owner<>'' AND expires>?)`,
		run.ID, payload, now.Add(-interval).UnixMilli(), now.UnixMilli())
	if err != nil {
		return false, err
	}
	n, err := res.RowsAffected()
	return n == 1, err
}

func (s *Store) LastBackgroundAdvisor() (time.Time, error) {
	var last int64
	err := s.db.QueryRow(`SELECT COALESCE(MAX(json_extract(CAST(payload AS TEXT),'$.background_reserved_at')),0) FROM optimization_runs`).Scan(&last)
	if last == 0 || err != nil {
		return time.Time{}, err
	}
	return time.UnixMilli(last), nil
}

func (s *Store) SaveOptimizationBackgroundCheck(check domain.OptimizationBackgroundCheck) error {
	payload, err := json.Marshal(check)
	if err != nil {
		return err
	}
	_, err = s.db.Exec(`INSERT INTO optimization_background(singleton, checked_at, payload) VALUES(1,?,?)
		ON CONFLICT(singleton) DO UPDATE SET checked_at=excluded.checked_at,payload=excluded.payload
		WHERE excluded.checked_at>=optimization_background.checked_at`, check.CheckedAt.UnixMilli(), payload)
	return err
}

func (s *Store) OptimizationBackgroundCheck() (domain.OptimizationBackgroundCheck, error) {
	var check domain.OptimizationBackgroundCheck
	var payload []byte
	err := s.db.QueryRow(`SELECT payload FROM optimization_background WHERE singleton=1`).Scan(&payload)
	if errors.Is(err, sql.ErrNoRows) {
		return check, nil
	}
	if err != nil {
		return check, err
	}
	return check, json.Unmarshal(payload, &check)
}

func (s *Store) SaveOptimizationRun(run domain.OptimizationRun) error {
	payload, err := json.Marshal(run)
	if err != nil {
		return err
	}
	return requireRow(s.db.Exec(`UPDATE optimization_runs SET payload=? WHERE id=? AND json_extract(CAST(payload AS TEXT),'$.state')='reserved'`, payload, run.ID))
}

// ActivateOptimization compares the active generation atomically with the
// candidate's recorded predecessor. A concurrent promotion cannot be lost.
func (s *Store) ActivateOptimization(id string) error {
	run, err := s.OptimizationRun(id)
	if err != nil {
		return err
	}
	if run.State != "validated" || len(run.Rules) == 0 || len(run.EffectiveRules) == 0 {
		return fmt.Errorf("optimization %s has no validated rules", id)
	}
	state, err := s.OptimizationState()
	if err != nil || state.Active == id {
		return err
	}
	if state.Active != run.ExpectedActive {
		return errors.New("active optimization changed; prepare a new candidate")
	}
	return requireRow(s.db.Exec("UPDATE optimization_state SET previous=active, active=? WHERE singleton=1 AND active=?", id, run.ExpectedActive))
}

func (s *Store) RollbackOptimization() error {
	result, err := s.db.Exec("UPDATE optimization_state SET active=previous, previous=active WHERE singleton=1 AND (active!='' OR previous!='')")
	if err != nil {
		return err
	}
	n, err := result.RowsAffected()
	if err == nil && n == 0 {
		return errors.New("no optimization to roll back")
	}
	return err
}

func (s *Store) ActiveOptimizationRule(cohort domain.ModelCohort) (domain.OptimizationRule, bool, error) {
	var payload []byte
	err := s.db.QueryRow(`SELECT r.payload FROM optimization_state s JOIN optimization_runs r ON r.id=s.active WHERE s.singleton=1`).Scan(&payload)
	if errors.Is(err, sql.ErrNoRows) {
		return domain.OptimizationRule{}, false, nil
	}
	if err != nil {
		return domain.OptimizationRule{}, false, err
	}
	var run domain.OptimizationRun
	if err := json.Unmarshal(payload, &run); err != nil {
		return domain.OptimizationRule{}, false, err
	}
	if run.State == "validated" {
		for _, rule := range run.EffectiveRules {
			if rule.Cohort == cohort {
				return rule, true, nil
			}
		}
	}
	return domain.OptimizationRule{}, false, nil
}

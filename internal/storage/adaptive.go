package storage

import (
	"encoding/json"
	"slices"
	"strings"

	"kapell/internal/domain"
)

// AdaptiveHistory reads persisted terminal tasks, including compatible saved
// R21 tasks. No separate feedback writes or counters can be duplicated on resume.
func (s *Store) AdaptiveHistory(exclude string, cohort domain.ModelCohort) ([]domain.ModelEvidence, error) {
	encoded, err := json.Marshal(cohort)
	if err != nil {
		return nil, err
	}
	rows, err := s.db.Query(`SELECT payload FROM tasks WHERE id != ?
		AND (json_extract(CAST(payload AS TEXT),'$.attempts[0].routing_cohort') = ?
		AND (json_extract(CAST(payload AS TEXT),'$.state') IN ('completed','failed') OR json_array_length(CAST(payload AS TEXT),'$.turns') > 1
		OR (json_extract(CAST(payload AS TEXT),'$.state') = 'waiting_for_user'
		AND json_extract(CAST(payload AS TEXT),'$.native.single_pass') = 1
		AND json_extract(CAST(payload AS TEXT),'$.attempts[0].validation_passed') = 0))
		OR (json_extract(CAST(payload AS TEXT),'$.state') IN ('completed','failed')
		AND json_extract(CAST(payload AS TEXT),'$.kind') = ?
		AND json_extract(CAST(payload AS TEXT),'$.complexity') = ?
		AND json_extract(CAST(payload AS TEXT),'$.repo') = ?
		AND json_array_length(CAST(payload AS TEXT),'$.turns') = 1
		AND json_extract(CAST(payload AS TEXT),'$.turns[0].execution_mode') = ?))
		ORDER BY rowid DESC LIMIT 512`, exclude, string(encoded), cohort.Kind, cohort.Complexity, cohort.Repository, cohort.Mode)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	groups := map[[4]string]domain.ModelEvidence{}
	for rows.Next() {
		var payload []byte
		var task domain.Task
		if err := rows.Scan(&payload); err != nil {
			return nil, err
		}
		if err := json.Unmarshal(payload, &task); err != nil {
			return nil, err
		}
		actual, a, verified, ok := firstPassObservation(task)
		if !ok || actual != cohort {
			continue
		}
		addModelEvidence(groups, a, verified)

	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	return sortedModelEvidence(groups), nil
}

func sortedModelEvidence(groups map[[4]string]domain.ModelEvidence) []domain.ModelEvidence {
	result := make([]domain.ModelEvidence, 0, len(groups))
	for _, m := range groups {
		result = append(result, m)
	}
	slices.SortFunc(result, func(a, b domain.ModelEvidence) int {
		return strings.Compare(a.Provider+"\x00"+a.Transport+"\x00"+a.Model+"\x00"+a.Effort,
			b.Provider+"\x00"+b.Transport+"\x00"+b.Model+"\x00"+b.Effort)
	})
	return result
}

// firstPassObservation is the single attribution rule for live routing and
// self-optimization. Both consumers exclude unverified or ambiguous records.
func firstPassObservation(task domain.Task) (domain.ModelCohort, domain.Attempt, bool, bool) {
	if len(task.Attempts) == 0 {
		return domain.ModelCohort{}, domain.Attempt{}, false, false
	}
	a := task.Attempts[0]
	cohort, ok := domain.SavedFirstPassCohort(&task)
	if !ok || a.SessionReused || a.ContextBytes <= 0 || domain.IsAstra(a.Model) ||
		!domain.NamedModel(a.Model) || a.ReportedModel != a.Model ||
		a.ReportedEffort != "" && a.ReportedEffort != a.Effort || domain.AutomaticEffortLevel(a.Effort) < 0 {
		return cohort, a, false, false
	}
	provider := task.Config.Providers[a.Provider].Kind
	if !(provider == "codex" && (a.Transport == "app-server" || a.Transport == "exec") ||
		provider == "chatgpt-plan" && a.Transport == "responses") {
		return cohort, a, false, false
	}
	verified, attributable := firstPassOutcome(task, a)
	return cohort, a, verified, attributable
}

func addModelEvidence(groups map[[4]string]domain.ModelEvidence, a domain.Attempt, verified bool) {
	key := [4]string{a.Provider, a.Model, a.Transport, a.Effort}
	m := groups[key]
	m.Provider, m.Model, m.Transport, m.Effort = key[0], key[1], key[2], key[3]
	m.Samples++
	if verified {
		m.Verified++
	}
	if u := a.Usage; u.Scope != "thread_total" && u.Input != nil && u.Output != nil && *u.Input >= 0 && *u.Output >= 0 {
		m.TokenSamples++
		m.Tokens += *u.Input + *u.Output
		m.InputTokens += *u.Input
		m.OutputTokens += *u.Output
		if u.Cached != nil && *u.Cached >= 0 && *u.Cached <= *u.Input {
			m.CacheSamples++
			m.CachedTokens += *u.Cached
			m.UncachedTokens += *u.Input - *u.Cached
		} else if u.Uncached != nil && *u.Uncached >= 0 && *u.Uncached <= *u.Input {
			m.CacheSamples++
			m.UncachedTokens += *u.Uncached
			m.CachedTokens += *u.Input - *u.Uncached
		}
		if u.Reasoning != nil && *u.Reasoning >= 0 && *u.Reasoning <= *u.Output {
			m.ReasoningSamples++
			m.ReasoningTokens += *u.Reasoning
		}
	}
	if u := a.Usage; u.Scope != "thread_total" && u.ModelResponses != nil && *u.ModelResponses >= 0 {
		m.ResponseSamples++
		m.ModelResponses += *u.ModelResponses
	}
	if a.DurationMS > 0 {
		m.LatencySamples++
		m.LatencyMS += a.DurationMS
	}
	groups[key] = m
}

func firstPassOutcome(t domain.Task, a domain.Attempt) (verified, attributable bool) {
	completed := t.State == "completed"
	singlePassFailure := len(t.Turns) == 1 && t.State == "waiting_for_user" &&
		t.Turns[0].Mode == domain.ExecutionNative && t.Native != nil && t.Native.SinglePass && a.Validation != nil && !*a.Validation
	if len(t.Turns) == 1 && !completed && t.State != "failed" && !singlePassFailure {
		return false, false
	}
	attempts := len(t.Attempts)
	if len(t.Turns) > 1 {
		// New turns only follow a completed turn. Its dispatch cohort is frozen,
		// and later attempts and feedback cannot change its observation.
		completed = true
		attempts = 0
		for _, attempt := range t.Attempts {
			if attempt.Step < t.Turns[1].Start {
				attempts++
			}
		}
	}
	for _, event := range t.Events {
		if event.Attempt != nil && *event.Attempt == 0 && strings.Contains(event.Message, " approval requested · ") {
			// Human approval delays and decisions are not model performance.
			return false, false
		}
	}
	decision := ""
	for i := len(t.Decisions) - 1; i >= 0; i-- {
		if t.Decisions[i].Turn == 1 {
			decision = t.Decisions[i].Outcome
			break
		}
	}
	if decision == "undone" {
		return false, false
	}
	if t.Turns[0].Mode == domain.ExecutionFast {
		if attempts != 1 || !completed || a.Status != "succeeded" {
			return false, false
		}
		return decision == "accepted", decision == "accepted" || decision == "rejected"
	}
	if a.Status == "no_progress" || a.Status == "validation_failed" || a.Status == "succeeded" && a.Validation != nil && !*a.Validation {
		return false, true
	}
	if attempts != 1 || !completed || a.Status != "succeeded" || a.Validation == nil || !*a.Validation {
		return false, false
	}
	return decision != "rejected", true
}

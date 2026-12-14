package workflow

import (
	"encoding/json"
	"errors"
	"slices"

	"kapell/internal/domain"
)

func replaceWorkflow(t *domain.Task, steps []domain.Step) error {
	next := 0
	for i := range t.Results {
		next = max(next, i+1)
	}
	for _, attempt := range t.Attempts {
		next = max(next, attempt.Step+1)
	}
	if len(steps) < next || !slices.Equal(steps[:next], t.Config.Workflow[:next]) {
		return errors.New("workflow update must preserve started steps")
	}
	if next > 0 && next < len(steps) && next < len(t.Config.Workflow) {
		group := t.Config.Workflow[next-1].Parallel
		if group != "" && (group == steps[next].Parallel || group == t.Config.Workflow[next].Parallel) {
			return errors.New("workflow update cannot change an active parallel group")
		}
	}
	cfg := t.Config
	cfg.Workflow = steps
	if err := cfg.Validate(); err != nil {
		return err
	}
	t.Config = cfg
	return nil
}

func (e Engine) Queue(id string, steps []domain.Step) error {
	t, err := e.Store.Get(id)
	if err != nil {
		return err
	}
	if t.Native != nil {
		return errors.New("native execution has a fixed workflow")
	}
	if t.Terminal() {
		return errors.New("task has already finished")
	}
	if err := replaceWorkflow(&t, steps); err != nil {
		return err
	}
	data, err := json.Marshal(steps)
	if err != nil {
		return err
	}
	return e.Store.Queue(id, data)
}

func (e Engine) applyQueued(t *domain.Task, owner string) error {
	data, err := e.Store.Queued(t.ID)
	if err != nil || len(data) == 0 {
		return err
	}
	var steps []domain.Step
	if err := json.Unmarshal(data, &steps); err != nil {
		return err
	}
	if err := replaceWorkflow(t, steps); err != nil {
		e.log(t, "workflow update rejected: "+err.Error())
	} else {
		e.log(t, "applied queued workflow update")
	}
	return e.Store.ApplyQueued(t, owner, data)
}

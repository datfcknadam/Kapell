package workflow

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"

	"kapell/internal/domain"
	"kapell/internal/workspace"
)

const r13ResultSchema = `{"type":"object","properties":{"verdict":{"type":"string","enum":["PASS","FAIL"]},"summary":{"type":"string"}},"required":["verdict","summary"],"additionalProperties":false}`

type r13Review struct {
	Verdict string `json:"verdict"`
	Summary string `json:"summary"`
}

func r13ParseReview(text string) (r13Review, error) {
	var result r13Review
	text = strings.TrimSpace(text)
	if line, rest, ok := strings.Cut(text, "\n"); ok && (strings.TrimSpace(line) == "```json" || strings.TrimSpace(line) == "```") && strings.HasSuffix(rest, "\n```") {
		text = strings.TrimSuffix(rest, "\n```")
	}
	if !json.Valid([]byte(text)) {
		return result, errors.New("expected a structured review result")
	}
	fields := json.NewDecoder(strings.NewReader(text))
	open, _ := fields.Token()
	if open != json.Delim('{') {
		return result, errors.New("expected a structured review object")
	}
	seen := map[string]bool{}
	for fields.More() {
		keyToken, _ := fields.Token()
		key, _ := keyToken.(string)
		var dest *string
		switch key {
		case "verdict":
			dest = &result.Verdict
		case "summary":
			dest = &result.Summary
		}
		if dest == nil || seen[key] || fields.Decode(dest) != nil {
			return result, errors.New("invalid or duplicate structured review fields")
		}
		seen[key] = true
	}
	result.Summary = strings.Join(strings.Fields(result.Summary), " ")
	if (result.Verdict != "PASS" && result.Verdict != "FAIL") || result.Summary == "" || len(result.Summary) > 400 || len(result.stored()) > 780 {
		return result, errors.New("invalid review verdict or summary")
	}
	return result, nil
}

func (r r13Review) stored() string {
	data, _ := json.Marshal(r)
	return string(data) + "\nVERDICT: " + r.Verdict
}

func r13FinalReview(task domain.Task) (r13Review, error) {
	for i := len(task.Config.Workflow) - 1; i >= 0; i-- {
		step, result := task.Config.Workflow[i], task.Results[i]
		if step.Role == "reviewer" && result.Passed && !result.Skipped {
			line, _, _ := strings.Cut(result.Text, "\n")
			return r13ParseReview(line)
		}
	}
	return r13Review{}, errors.New("no completed valid review in the task")
}

type r13StageRecord struct {
	RawText     string          `json:"raw_structured_response,omitempty"`
	Index       int             `json:"workflow_step"`
	Fingerprint string          `json:"worktree_fingerprint,omitempty"`
	Scenario    string          `json:"scenario_id"`
	Stage       string          `json:"stage_id"`
	TaskID      string          `json:"task_id,omitempty"`
	Provider    string          `json:"provider"`
	Model       string          `json:"model"`
	State       string          `json:"state"`
	Response    domain.Response `json:"response"`
}

type r13Checkpoint struct {
	Version      int              `json:"version"`
	Run          r13Validation    `json:"run"`
	Model        string           `json:"codex_model"`
	Stages       []r13StageRecord `json:"stages"`
	LegacyReview bool             `json:"legacy_review_missing"`
	Fingerprint  string           `json:"s2_worktree_fingerprint,omitempty"`
}

func r13WriteJSON(path string, value any) error {
	data, err := json.MarshalIndent(value, "", "  ")
	if err != nil {
		return err
	}
	f, err := os.CreateTemp(filepath.Dir(path), ".r13-checkpoint-")
	if err != nil {
		return err
	}
	defer os.Remove(f.Name())
	if _, err := f.Write(append(data, '\n')); err != nil {
		f.Close()
		return err
	}
	if err := f.Sync(); err != nil {
		f.Close()
		return err
	}
	if err := f.Close(); err != nil {
		return err
	}
	return os.Rename(f.Name(), path)
}

func (v *r13Validation) save() error {
	if v.checkpointDir == "" {
		return nil
	}
	return r13WriteJSON(filepath.Join(v.checkpointDir, "checkpoint.json"), r13Checkpoint{
		Version: 1, Run: *v, Model: v.codexModel, Stages: v.stages, LegacyReview: v.legacyReview, Fingerprint: v.fingerprint,
	})
}

func r13Load(dir string) (r13Validation, error) {
	var c r13Checkpoint
	data, err := os.ReadFile(filepath.Join(dir, "checkpoint.json"))
	if err != nil {
		return r13Validation{}, err
	}
	if err := json.Unmarshal(data, &c); err != nil || c.Version != 1 {
		return r13Validation{}, errors.New("invalid R13 checkpoint")
	}
	v := c.Run
	if !slices.Contains((domain.RoutingPolicy{}).Preferred(), c.Model) || v.Profile != "economy" || v.TurnCeiling != r13Ceiling || v.turnsUsed() > v.TurnCeiling {
		return r13Validation{}, errors.New("R13 checkpoint violates the existing routing policy or budget")
	}
	v.checkpointDir, v.codexModel, v.stages, v.legacyReview, v.fingerprint = dir, c.Model, c.Stages, c.LegacyReview, c.Fingerprint
	return v, nil
}

func (v *r13Validation) lookup(name string) *r13Scenario {
	for _, s := range v.Scenarios {
		if s.Name == name {
			return s
		}
	}
	return nil
}

func (v *r13Validation) turnsUsed() int {
	total := 0
	for _, s := range v.Scenarios {
		total += len(s.Calls)
	}
	return total
}

func (v *r13Validation) completed(name string) bool {
	s := v.lookup(name)
	return s != nil && (s.State == "completed" || s.State == "passed")
}

func (v *r13Validation) stagesRemaining() (int, bool) {
	remaining := 0
	if v.legacyReview {
		remaining++
	} else if s := v.lookup("S2"); s != nil && !v.completed("S2") &&
		slices.ContainsFunc(v.stages, func(stage r13StageRecord) bool {
			return stage.Scenario == "S2" && stage.Provider == chatGPTPlan && stage.State == "invalid"
		}) {
		remaining++
	} else if !v.completed("S2") {
		s := v.lookup("S2")
		if s == nil {
			remaining = 5
		} else {
			remaining = max(0, 5-len(s.Calls))
		}
	}
	if s := v.lookup("S1"); !v.completed("S1") && (s == nil || len(s.Calls) == 0) {
		remaining++
	}
	for _, name := range []string{"S3", "S4"} {
		if s := v.lookup(name); !v.completed(name) && (s == nil || len(s.Calls) == 0) {
			remaining++
		}
	}
	return remaining, v.legacyReview || slices.ContainsFunc(v.stages, func(stage r13StageRecord) bool {
		return stage.Scenario == "S2" && stage.State == "invalid" && strings.Contains(stage.Stage, "reviewer")
	}) && !v.completed("S2")
}

var r13TaskID = regexp.MustCompile(`^[a-f0-9]{8}(?:-[a-f0-9]{4}){3}-[a-f0-9]{12}$`)

func r13ReadLegacy(dir string) (r13Validation, error) {
	var v r13Validation
	data, err := os.ReadFile(filepath.Join(dir, "report.json"))
	if err != nil {
		return v, err
	}
	if err := json.Unmarshal(data, &v); err != nil {
		return v, err
	}
	s1, s2, s3 := v.lookup("S1"), v.lookup("S2"), v.lookup("S3")
	if v.Profile != "economy" || v.TurnCeiling != r13Ceiling || s1 == nil || s2 == nil || s3 == nil ||
		!v.completed("S1") || !v.completed("S2") || s2.TestsPassed == nil || !*s2.TestsPassed ||
		s2.Diff == "" || s2.DiffOmitted || !r13TaskID.MatchString(s2.TaskID) ||
		len(s1.Calls) != 1 || len(s2.Calls) != 3 || v.turnsUsed() != 4 ||
		s3.Failure != "S3 needs one review marker from S2; continuation was not sent" {
		return v, errors.New("legacy report does not establish a completed S1/S2 with an unsent S3")
	}
	for i, role := range []string{"planner", "implementer", "reviewer"} {
		call := s2.Calls[i]
		if call.Role != role || call.Status != "completed" || call.Fallback || call.ReportedEffort != r13Effort ||
			!slices.Contains((domain.RoutingPolicy{}).Preferred(), call.ActualModel) {
			return v, errors.New("legacy S2 does not establish three permitted completed calls")
		}
	}
	if s2.Calls[1].Transport != "app-server" {
		return v, errors.New("legacy implementation transport is not app-server")
	}
	v.checkpointDir, v.codexModel, v.legacyReview = dir, s2.Calls[1].ActualModel, true
	v.Origin = "Legacy R13 report: original review text and temporary SQLite were unavailable. Recovery uses the recorded diff and original Kapell task ID."
	return v, nil
}

func (v *r13Validation) importLegacy(ctx context.Context, e Engine, repo string, cfg domain.Config) (domain.Task, error) {
	s := v.lookup("S2")
	task, err := e.newTask(ctx, repo, "", r13Objective, uuid(), cfg)
	if err != nil {
		return task, err
	}
	task.ID, task.Handoff.TaskID = s.TaskID, s.TaskID
	task.Worktree = filepath.Join(e.Dir, "worktrees", task.ID)
	if err := workspace.Prepare(ctx, repo, task.Revision, task.Worktree); err != nil {
		return task, err
	}
	patch, err := os.CreateTemp(e.Dir, "legacy-*.patch")
	if err != nil {
		return task, err
	}
	defer os.Remove(patch.Name())
	_, err = patch.WriteString(s.Diff)
	closeErr := patch.Close()
	if err = errors.Join(err, closeErr); err != nil {
		return task, err
	}
	if _, err := workspace.Git(ctx, task.Worktree, "apply", "--include=value.go", "--", patch.Name()); err != nil {
		return task, err
	}
	diff, omitted := r13Diff(ctx, task.Worktree, task.Revision)
	if omitted || diff != s.Diff {
		return task, errors.New("legacy fixture diff did not reconstruct exactly")
	}
	if _, err := workspace.Check(ctx, task.Worktree, cfg.Checks[0]); err != nil {
		return task, errors.New("restored fixture did not pass the independent tests")
	}
	task.Config.Workflow = append([]domain.Step(nil), cfg.Workflow[:4]...)
	task.Config.Workflow[3].Model = s.Calls[2].ActualModel
	task.Results[0] = domain.Result{Passed: true, Text: "Planning completed in the original run; its text is unavailable."}
	task.Results[1] = domain.Result{Passed: true, Text: "The original edit was restored from the recorded fixture diff."}
	snapshot, err := workspace.Changes(ctx, task.Worktree, task.Revision, false)
	if err != nil {
		return task, err
	}
	task.Results[2] = domain.Result{Passed: true, Text: "Independent fixture tests passed on the restored diff.", Fingerprint: snapshot.Fingerprint}
	return e.createAuto(task, "code_editing", 1)
}

func (v *r13Validation) refreshChecks(ctx context.Context, e Engine, task *domain.Task, check []string, allowReview bool) error {
	owner := uuid()
	if err := e.Store.Claim(task.ID, owner); err != nil {
		return err
	}
	defer e.Store.Release(task.ID, owner)
	for i := range task.Attempts {
		a := &task.Attempts[i]
		if a.Status != "running" {
			continue
		}
		for j := len(v.stages) - 1; j >= 0; j-- {
			record := v.stages[j]
			if record.TaskID != task.ID || record.Index != a.Step || record.Model != a.Model || record.Provider != a.Provider {
				continue
			}
			switch record.State {
			case "completed":
				if task.Config.Workflow[a.Step].Writes() {
					snap, err := workspace.Changes(ctx, task.Worktree, task.Revision, false)
					if err != nil || record.Fingerprint == "" || snap.Fingerprint != record.Fingerprint || a.Before == snap.Fingerprint {
						return errors.New("checkpoint cannot verify the interrupted write; no model was called")
					}
					a.After = snap.Fingerprint
				}
				resp := record.Response
				a.ReportedModel, a.ReportedEffort, a.Usage, a.Session = resp.Model, resp.Effort, resp.Usage, resp.Session
				a.Authorization, a.TerminalEvent, a.Status = resp.Authorization, resp.TerminalEvent, "succeeded"
				complete(task, a.Step, workspace.Clean(resp.Text))
			case "invalid":
				a.Status, a.Failure = "failed", "provider response did not match the structured result contract"
			default:
				return errors.New("checkpoint contains a dispatched turn without a verified outcome; it will not be retried")
			}
			break
		}
	}
	task.Config.Checks = [][]string{check}
	if allowReview && task.State != "completed" {
		for i := range task.Attempts {
			a := &task.Attempts[i]
			if a.Status == "failed" && task.Config.Workflow[a.Step].Role == "reviewer" && !task.Results[a.Step].Passed {
				task.Config.Workflow[a.Step].Attempts = 2
				task.Config.Workflow[a.Step].Model = a.Model
				task.State = "pending"
			}
		}
	}
	return e.Store.Save(task, owner)
}

func (v *r13Validation) requireResumeBudget() error {
	remaining, _ := v.stagesRemaining()
	if remaining+v.turnsUsed() > v.TurnCeiling {
		return fmt.Errorf("R13 resume would exceed the original %d-turn budget", v.TurnCeiling)
	}
	return nil
}

func r13SameReview(text string, want r13Review) bool {
	got, err := r13ParseReview(text)
	return err == nil && got == want
}

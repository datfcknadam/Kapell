package native

import (
	"strings"
	"testing"

	"kapell/internal/domain"
)

func TestGraphFindsGoDependenciesAndRequiredBudget(t *testing.T) {
	const settings = `package engine
import "example.invalid/repo/options"
func Evaluate(v options.Config) int {
	return transform(v).Value() + options.Bias
}
`
	dir, rev, snap := editRepo(t, map[string]string{
		"go.mod":    "module example.invalid/repo\n\ngo 1.26\n",
		"engine.go": settings,
		"transform.go": `package engine
import "example.invalid/repo/options"
type result struct { n int }
func transform(v options.Config) result { return result{n: v.Base} }
func (r result) Value() int { return r.n }
`,
		"options/options.go": "package options\ntype Config struct { Base int }\nconst Bias = 1\n",
		"engine_test.go":     "package engine\nimport \"testing\"\nimport \"example.invalid/repo/options\"\nfunc TestEvaluate(t *testing.T) { if Evaluate(options.Config{}) != 1 { t.Fail() } }\n",
	})
	r, err := openRepository(t.Context(), dir, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer r.root.Close()
	cfg := domain.NativeConfig{}.Defaults()
	task := &domain.Task{Worktree: dir, Revision: rev, Native: &domain.NativeState{Tools: map[string]int{}}, Handoff: domain.Handoff{Objective: "Fix Evaluate in engine.go."}}
	prompt, err := r.prompt(t.Context(), task, cfg, snap)
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{"func Evaluate", "func transform", "result) Value", "type result", "type Config", "const Bias", "func TestEvaluate", digest(settings)} {
		if !strings.Contains(prompt, want) {
			t.Errorf("prompt is missing %q:\n%s", want, prompt)
		}
	}
	cfg.Context.Max = 1260
	cfg.Context.Target = 900
	task.Native = &domain.NativeState{Tools: map[string]int{}}
	prompt, err = r.prompt(t.Context(), task, cfg, snap)
	if prompt != "" || err == nil || !strings.Contains(err.Error(), "required native context") {
		t.Fatalf("mandatory context was dropped silently: %s (%v)", prompt, err)
	}
	for _, decision := range task.Native.ContextDecisions {
		if decision.Required && !decision.Included && strings.Contains(decision.Reason, "budget") {
			return
		}
	}
	t.Fatal("expected a mandatory budget decision")
}

func TestProgressiveToolsAndBudgetUnits(t *testing.T) {
	dir, _, _ := editRepo(t, map[string]string{
		"go.mod":        "module example.invalid/fixture\n\ngo 1.22\n",
		"value.go":      "package fixture\ntype Bounds struct{Min int}\nfunc Clamp(n int,b Bounds) int{return max(n,b.Min)}\n",
		"value_test.go": "package fixture\nimport \"testing\"\nfunc TestClamp(t *testing.T){}\n",
	})
	r, err := openRepository(t.Context(), dir, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer r.root.Close()
	for _, tc := range []struct{ kind, symbol, want string }{
		{"read_signature", "Clamp", "signature only"}, {"read_type", "Bounds", "type Bounds"}, {"related_tests", "Clamp", "value_test.go:TestClamp"},
	} {
		got, err := r.symbolTool(t.Context(), domain.NativeRequest{Type: tc.kind, Path: "value.go", Symbol: tc.symbol})
		if err != nil || !strings.Contains(got.text, tc.want) || tc.kind == "read_signature" && strings.Contains(got.text, "return max(") {
			t.Fatalf("%s: %+v, %v", tc.kind, got, err)
		}
	}
	prompt := "é ✨ \n< test"
	b := promptBudget(prompt, 100)
	if b.RawBytes != len(prompt) || b.SerializedBytes <= b.RawBytes || b.UpperBound != estimate(prompt) ||
		b.EstimatedPrompt >= b.UpperBound || b.ReservedOutput != 0 || b.ActualInput != nil {
		t.Fatalf("mixed budget units: %+v", b)
	}
}

func TestTextTargetEligibility(t *testing.T) {
	dir, rev, _ := editRepo(t, map[string]string{
		"lib/value.py": "def calculate_limit(n):\n    return n\n",
		"lib/other.rb": "def duplicate\n  0\nend\n",
		"lib/other.py": "def duplicate():\n    return 0\n",
		"blob.data":    "binary\x00content",
		"Cargo.toml":   "[package]\nname = \"fixture\"\n",
	})
	for _, tc := range []struct {
		objective string
		eligible  bool
	}{
		{"Fix calculate_limit", true},
		{"Fix lib/value.py", true},
		{"Fix duplicate", false},
		{"Fix blob.data", false},
		{"Fix Cargo.toml", false},
	} {
		t.Run(tc.objective, func(t *testing.T) {
			result := Probe(t.Context(), dir, rev, tc.objective, domain.NativeConfig{}.Defaults(), false)
			if result.Eligible != tc.eligible {
				t.Fatalf("eligibility=%+v", result)
			}
		})
	}
}

func TestR23ContextEvidenceAndStablePrefix(t *testing.T) {
	dir, rev, snap := editRepo(t, map[string]string{
		"go.mod":    "module example.invalid/fixture\ngo 1.26\n",
		"value.go":  "package fixture\nfunc Clamp(n int) int { return n }\n",
		"extra.txt": "first requested evidence\n",
		"other.txt": "second requested evidence\n",
	})
	r, err := openRepository(t.Context(), dir, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer r.root.Close()
	cfg := domain.NativeConfig{}.Defaults()
	s := &domain.NativeState{Tools: map[string]int{}}
	task := &domain.Task{Worktree: dir, Revision: rev, Native: s, Handoff: domain.Handoff{Objective: "Fix Clamp in value.go."}}
	first := domain.NativeRequest{Type: "read_file", Path: "extra.txt"}
	second := domain.NativeRequest{Type: "read_file", Path: "other.txt"}
	s.Requests = []domain.NativeRequest{first}
	prompt, err := r.prompt(t.Context(), task, cfg, snap)
	if err != nil || !strings.Contains(prompt, "first requested evidence") {
		t.Fatalf("first evidence missing: %v", err)
	}
	s.Requests = []domain.NativeRequest{second}
	more, err := r.prompt(t.Context(), task, cfg, snap)
	if err != nil || !strings.Contains(more, "first requested evidence") || !strings.Contains(more, "second requested evidence") {
		t.Fatalf("progressive evidence lost: %v", err)
	}
	if len(s.Delivered) != 2 || len(s.Requests) != 0 {
		t.Fatalf("delivered context was not checkpointed: %+v", s.Delivered)
	}
	s.Diagnosis = "new validation failure"
	diagnostic, err := r.prompt(t.Context(), task, cfg, snap)
	if err != nil || !strings.HasSuffix(diagnostic, "new validation failure") || !strings.HasPrefix(diagnostic, instructions) {
		t.Fatalf("diagnostic broke stable prefix: %v", err)
	}
	s.Requests = []domain.NativeRequest{first}
	if _, err := r.prompt(t.Context(), task, cfg, snap); err == nil || !strings.Contains(err.Error(), "previously delivered") {
		t.Fatalf("duplicate request should stop: %v", err)
	}
	s.Requests = nil
	snap.Fingerprint = "different checkpoint"
	if _, err := r.prompt(t.Context(), task, cfg, snap); err != nil || len(s.Delivered) != 0 {
		t.Fatalf("old evidence was retained after checkpoint change: %v", err)
	}
}

package classify

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"

	"kapell/internal/domain"
)

const valid = `{"intent":"repository_search","complexity":"trivial","scope":"single_symbol","requires_edit":false,"requires_context":true,"risk":"low","capabilities":["read"]}`

func TestTaskProfileValidation(t *testing.T) {
	profile, err := parse(valid)
	if err != nil || profile.Intent != domain.IntentRepositorySearch || !profile.RequiresContext || profile.RequiresEdit {
		t.Fatalf("%#v %v", profile, err)
	}
	for _, bad := range []string{
		"{}", "null", valid + "{}", valid[:len(valid)-1], valid + strings.Repeat(" ", 1024),
		strings.Replace(valid, "repository_search", "codex", 1),
		strings.Replace(valid, "trivial", "low; rm", 1),
		strings.Replace(valid, "single_symbol", "anywhere", 1),
		strings.Replace(valid, "true", "null", 1),
		strings.Replace(valid, "false", `"false"`, 1),
		strings.Replace(valid, `"requires_edit":false,`, "", 1),
		`{"intent":"bugfix",` + valid[1:],
		`{"suggested_checks":["touch marker"],` + valid[1:],
	} {
		if _, err := parse(bad); !errors.Is(err, ErrInvalid) {
			t.Errorf("accepted %q", bad)
		}
	}
}

func TestClassificationContext(t *testing.T) {
	input := ClassificationContext{Objective: "А почему здесь ошибка?", Previous: "Fix the Clamp function"}
	c := LLMClassifier{InputBudget: 1500, Infer: func(_ context.Context, prompt string, schema json.RawMessage) (string, error) {
		for _, want := range []string{"А почему здесь ошибка?", "Fix the Clamp function"} {
			if !strings.Contains(prompt, want) {
				t.Errorf("missing %q", want)
			}
		}
		if strings.Contains(prompt, "hidden-secret") || len(prompt)+len(schema) > 1500 {
			t.Error("unsafe or oversized classification context")
		}
		return valid, nil
	}}
	if _, err := c.Classify(t.Context(), input); err != nil {
		t.Fatal(err)
	}
	c.Infer = func(context.Context, string, json.RawMessage) (string, error) {
		t.Fatal("called inference for an inadmissible prompt")
		return "", nil
	}
	input.Objective = "Why is this broken?\n-----BEGIN PRIVATE KEY-----\nprivate-key-data"
	if _, err := c.Classify(t.Context(), input); !errors.Is(err, ErrSensitive) {
		t.Fatal(err)
	}
	input.Objective = strings.Repeat("а", 1500)
	if _, err := c.Classify(t.Context(), input); !errors.Is(err, ErrInputBudget) {
		t.Fatal(err)
	}
}

func TestClassificationDropsSensitivePreviousRequest(t *testing.T) {
	c := LLMClassifier{InputBudget: 1500, Infer: func(_ context.Context, prompt string, _ json.RawMessage) (string, error) {
		if strings.Contains(prompt, `"previous_request":`) || strings.Contains(prompt, "key-data") {
			t.Fatal("sent a sensitive prior request")
		}
		return valid, nil
	}}
	if _, err := c.Classify(t.Context(), ClassificationContext{
		Objective: "А где он объявлен?", Previous: "-----BEGIN PRIVATE KEY-----\nkey-data",
	}); err != nil {
		t.Fatal(err)
	}
}

func TestSemanticDecoderRejectsToolDemandOnTextAndUnknownReferences(t *testing.T) {
	const base = `{"action":"repeat_operation","target_turn":7,"intent":"testing","complexity":"low","scope":"repository","risk":"low","capabilities":["verify","command"]}`
	ops := []Operation{{Turn: 7, Action: domain.ActionVerify}}
	p, err := parseSemantic(base, ops)
	if err != nil || p.Action != domain.ActionRepeat || p.TargetTurn != 7 {
		t.Fatalf("semantic profile=%+v err=%v", p, err)
	}
	for _, invalid := range []string{
		strings.Replace(base, `"target_turn":7`, `"target_turn":8`, 1),
		strings.Replace(strings.Replace(base, `"repeat_operation"`, `"answer"`, 1), `"target_turn":7`, `"target_turn":0`, 1),
		strings.Replace(base, `"target_turn":7`, `"target_turn":7,"target_turn":7`, 1),
	} {
		if _, err := parseSemantic(invalid, ops); !errors.Is(err, ErrInvalid) {
			t.Fatalf("accepted invalid semantic result %q", invalid)
		}
	}
}

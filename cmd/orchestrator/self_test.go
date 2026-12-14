package main

import (
	"bytes"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"kapell/internal/domain"
	"kapell/internal/workflow"
)

func TestSelfReleaseRetainsRunningBinary(t *testing.T) {
	dir := t.TempDir()
	add := func(contents string) string {
		t.Helper()
		temp := filepath.Join(dir, "temp")
		if err := os.WriteFile(temp, []byte(contents), 0500); err != nil {
			t.Fatal(err)
		}
		digest, err := selfDigest(temp)
		if err != nil {
			t.Fatal(err)
		}
		if err := os.Rename(temp, selfBinary(dir, digest)); err != nil {
			t.Fatal(err)
		}
		return digest
	}
	old, next := add("stable"), add("candidate")
	if err := activateSelf(dir, old, "", io.Discard); err != nil {
		t.Fatal(err)
	}
	stable := filepath.Join(dir, "current", "kapell")
	running, err := os.Open(stable)
	if err != nil {
		t.Fatal(err)
	}
	defer running.Close()

	cmd := command()
	if err := manageSelf(cmd, workflow.Engine{}, dir, "rollback", "", "", []string{old}); err == nil {
		t.Fatal("rollback succeeded without a previous version")
	}
	if err := writeSelfJSON(filepath.Join(dir, "candidate.json"), selfCandidate{Digest: next}); err != nil {
		t.Fatal(err)
	}
	if err := manageSelf(cmd, workflow.Engine{}, dir, "promote", "", "", []string{next}); err == nil {
		t.Fatal("promote succeeded without validated source")
	}
	current, err := os.ReadFile(stable)
	if err != nil || string(current) != "stable" {
		t.Fatalf("stable after rejection = %q, %v", current, err)
	}
	if err := activateSelf(dir, next, old, io.Discard); err != nil {
		t.Fatal(err)
	}
	current, err = os.ReadFile(stable)
	if err != nil || string(current) != "candidate" {
		t.Fatalf("active after promotion = %q, %v", current, err)
	}
	retained, err := io.ReadAll(running)
	if err != nil || string(retained) != "stable" {
		t.Fatalf("existing handle = %q, %v", retained, err)
	}
	cmd.SetOut(&bytes.Buffer{})
	if err := manageSelf(cmd, workflow.Engine{}, dir, "rollback", "", "", []string{old}); err != nil {
		t.Fatal(err)
	}
	current, err = os.ReadFile(stable)
	if err != nil || string(current) != "stable" {
		t.Fatalf("active after rollback = %q, %v", current, err)
	}
}

func TestTUIShowsRouteAndObservedQuota(t *testing.T) {
	input, used := int64(11), 24
	task := domain.Task{State: "testing", Turns: []domain.Turn{{Mode: domain.ExecutionDirect, Reason: "explicit execution mode"}},
		Escalations: []domain.Escalation{{Reason: "validation failed"}},
		Attempts: []domain.Attempt{{Provider: "codex", Model: "gpt-6-sol", Transport: "app-server", Effort: "low",
			Status: "succeeded", Usage: domain.Usage{Input: &input}, QuotaBefore: &domain.Quota{Scope: domain.QuotaAccount,
				Windows: map[string]domain.QuotaWindow{"primary": {UsedPercent: &used}}}}}}
	frame := buildFrame([]domain.Task{task}, 0, "usage")
	for _, want := range []string{"direct", "explicit execution mode", "validation failed", "tester", "gpt-6-sol", "app-server", "low", "Provider turns 1", "input 11", "output unknown", "24%"} {
		if !strings.Contains(frame, want) {
			t.Errorf("missing %q in frame:\n%s", want, frame)
		}
	}
}

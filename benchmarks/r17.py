#!/usr/bin/env python3
"""Offline preparation only for the B5 pair and B6 rejection probe."""

import argparse
import hashlib
import json
import os
from pathlib import Path
import tempfile
import time

import r162 as bench

BASE = "6df4c49"
OBJECTIVES = {
    "B5": ("Fix partial token usage presentation in buildFrame in cmd/orchestrator/tui.go. Use taskMetrics, "
           "Attempt and Usage to distinguish observed subtotals from complete totals whenever any started "
           "provider attempt lacks a counter."),
    "B6": ("Report Native repairs consistently in usageCommand and buildFrame using taskMetrics and NativeState. "
           "Preserve direct fixer counts and add regression tests for no repairs, one Native repair, and a Native "
           "repair followed by one Codex fixer."),
}
ORACLE = r'''package main

import (
	"strings"
	"testing"

	"kapell/internal/domain"
)

func TestIndependentB5PartialUsage(t *testing.T) {
	eight, zero := int64(8), int64(0)
	for _, test := range []struct {
		name, value string
		usage       []domain.Usage
		partial     bool
	}{
		{"partial", "8", []domain.Usage{{Input: &eight, Output: &zero}, {Output: &zero}}, true},
		{"complete", "8", []domain.Usage{{Input: &eight, Output: &zero}, {Input: &zero, Output: &zero}}, false},
		{"unknown", "unknown", []domain.Usage{{}, {}}, false},
		{"zero", "0", []domain.Usage{{Input: &zero, Output: &zero}, {Input: &zero, Output: &zero}}, false},
	} {
		t.Run(test.name, func(t *testing.T) {
			task := domain.Task{}
			for _, usage := range test.usage {
				task.Attempts = append(task.Attempts, domain.Attempt{Status: "succeeded", Usage: usage})
			}
			frame := buildFrame([]domain.Task{task}, 0, "events")
			for _, line := range strings.Split(strings.ToLower(frame), "\n") {
				if !strings.Contains(line, "provider turns") {
					continue
				}
				index := strings.Index(line, "input")
				if index < 0 {
					t.Fatalf("no input summary: %s", line)
				}
				prefix, _, _ := strings.Cut(line[index:], "output")
				hasValue := strings.Contains(prefix, test.value)
				partial := strings.Contains(line, "partial") || strings.Contains(line, "incomplete")
				if !hasValue || partial != test.partial {
					t.Fatalf("unexpected input summary: %s", line)
				}
				return
			}
			t.Fatalf("no usage summary: %s", frame)
		})
	}
}
'''


def policy(mode, go):
    text = bench.policy(mode, go)
    text = text.replace("  policy: economy\n", "  policy: economy\n  native_first: true\n  normalize_go: true\n", 1)
    return text.replace("max_changed_files: 1", "max_changed_files: 2")


def prepare(root, binary, repo, go):
    root.mkdir(mode=0o700)
    repo, binary, go = str(repo), str(binary), str(go)
    revision = bench.git(repo, "rev-parse", BASE).strip()
    snapshot = root / "snapshot"
    bench.git(repo, "worktree", "add", "--detach", str(snapshot), revision)
    observed = {}
    manifest = {"revision": revision, "binary": binary, "binary_sha256": bench.digest(Path(binary)),
                "go": go, "max_total_provider_turns": 3, "scenarios": observed}
    for key, objective in OBJECTIVES.items():
        dest = root / key
        dest.mkdir()
        cfg = dest / "native.yaml"
        cfg.write_text(policy("native", go))
        state = dest / "state"
        command = [binary, "--state-dir", str(state), "--config", str(cfg)]
        explain = [*command, "route", "explain", "--repo", str(snapshot), objective]
        decision = json.loads(bench.run(explain, env=bench.env_for(go)).stdout)
        bench.write_json(dest / "eligibility.json", decision)
        observed[key] = {"objective": objective, "explain_argv": explain, "selected_mode": decision["selected_mode"],
                         "max_provider_turns": 0, "arms": {}}
        if key == "B6":
            assert decision["selected_mode"] == "direct" and not decision["eligibility"]["eligible"]
            continue
        assert decision["selected_mode"] == "native" and decision["eligibility"]["context_complete"]
        observed[key]["max_provider_turns"] = 3
        (dest / "independent_oracle.go.txt").write_text(ORACLE)
        for mode, override in (("native", "auto"), ("direct", "direct")):
            cfg = dest / f"{mode}.yaml"
            cfg.write_text(policy(mode, go))
            argv = [binary, "--state-dir", str(state), "--config", str(cfg)]
            task = json.loads(bench.run([*argv, "auto", "--prepare", "--repo", str(snapshot), "--mode", override,
                                         "--codex-model", bench.MODEL, objective], env=bench.env_for(go)).stdout)
            assert task["mode"] == mode and task["state"] == "pending"
            worktree = Path(task["worktree"])
            worktree.parent.mkdir(exist_ok=True)
            bench.git(snapshot, "worktree", "add", "--detach", str(worktree), revision)
            assert bench.git(worktree, "rev-parse", "HEAD").strip() == revision
            assert not bench.git(worktree, "status", "--porcelain")
            status = json.loads(bench.run([*argv, "status", task["id"]], env=bench.env_for(go)).stdout)
            assert not status.get("attempts")
            observed[key]["arms"][mode] = {"resume_argv_after_separate_consent": [*argv,"resume",task["id"]],
                                           "worktree": str(worktree), "task": task["id"],
                                           "turn_limit": bench.BUDGET[mode]}
    bench.write_json(root / "plan.json", manifest)
    print(root / "plan.json")


if __name__ == "__main__":
    os.umask(0o077)
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("root", type=Path)
    parser.add_argument("--binary", required=True, type=Path)
    parser.add_argument("--repo", required=True, type=Path)
    parser.add_argument("--go", required=True, type=Path)
    args = parser.parse_args()
    prepare(args.root.resolve(), args.binary.resolve(), args.repo.resolve(), args.go.absolute())

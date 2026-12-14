#!/usr/bin/env python3
"""Prepare or explicitly run one R16.3 comparison, B2 or real Kapell B4."""

import argparse
import os
from pathlib import Path
import shutil
import subprocess
import tarfile
import tempfile
import time
import json

import r162 as bench

B4_REVISION = "6df4c4987133528e40656e4f32e6b150ca73959db5"
B4_OBJECTIVE = (
    "Fix partial quota display in buildFrame in cmd/orchestrator/tui.go. A missing window in "
    "QuotaAfter can retain its QuotaBefore snapshot when explicitly labelled previous. Preserve observed "
    "zero and reset times. Only edit tui.go and focused TUI tests. Inspect only this worktree."
)
B4_ORACLE = r'''package main

import (
	"strings"
	"testing"
	"time"
	"kapell/internal/domain"
)

func TestIndependentR163Quota(t *testing.T) {
	zero, prior, oldPrimary := 0, 42, 17
	reset := time.Date(2026, 12, 14, 12, 0, 0, 0, time.UTC)
	before := &domain.Quota{State: "available", Windows: map[string]domain.QuotaWindow{
		"primary": {UsedPercent: &oldPrimary}, "secondary": {UsedPercent: &prior, ResetsAt: reset},
	}}
	after := &domain.Quota{State: "available", Windows: map[string]domain.QuotaWindow{
		"primary": {UsedPercent: &zero},
	}}
	for _, tc := range []struct {
		windows *domain.Quota
		secondary string
		previous bool
	}{
		{after, "42%", true},
		{&domain.Quota{State: "available", Windows: map[string]domain.QuotaWindow{
			"primary": {UsedPercent: &zero}, "secondary": {},
		}}, "unknown", false},
	} {
		task := domain.Task{Attempts: []domain.Attempt{{QuotaBefore: before, QuotaAfter: tc.windows}}}
		frame := buildFrame([]domain.Task{task}, 0, "usage")
		var primary, secondary string
		for _, line := range strings.Split(frame, "\n") {
			line = strings.ToLower(line)
			if strings.Contains(line, "primary") { primary = line }
			if strings.Contains(line, "secondary") { secondary = line }
		}
		if !strings.Contains(primary, "0%") || strings.Contains(primary, "17%") ||
			strings.Contains(primary, "previous") {
			t.Errorf("current primary must show the observed zero: %q", primary)
		}
		if !strings.Contains(secondary, tc.secondary) || strings.Contains(secondary, "previous") != tc.previous {
			t.Errorf("wrong secondary line: %q", secondary)
		}
		if tc.previous && !strings.Contains(secondary, strings.ToLower(reset.Local().Format(time.RFC3339))) {
			t.Errorf("previous secondary reset is missing: %q", secondary)
		}
	}
}
'''


def prepare(args):
    root, source = args.root, args.source.resolve()
    root.mkdir(mode=0o700)
    go, binary = str(args.go.absolute()), str(args.binary.resolve())
    if args.scenario == "B2":
        head = bench.git(source, "rev-parse", "HEAD").strip()
        paths = bench.git(source, "ls-tree", "-r", "--name-only", head).splitlines()
        assert paths == ["go.mod", "value.go", "value_test.go"] and bench.git(source, "rev-list", "--all").split() == [head]
        for name, content in bench.FIXTURES["B2"]["files"].items():
            assert bench.git(source, "show", head + ":" + name) == content
        objective = bench.FIXTURES["B2"]["objective"]
        symbols = bench.FIXTURES["B2"]["required_symbols"]
    else:
        head, objective = bench.git(source, "rev-parse", B4_REVISION).strip(), B4_OBJECTIVE
        paths = bench.git(source, "ls-tree", "-r", "--name-only", head).splitlines()
        assert "cmd/orchestrator/tui.go" in paths
        symbols = ["cmd/orchestrator/tui.go:buildFrame", "internal/domain/domain.go:Quota",
                   "internal/domain/domain.go:QuotaWindow", "cmd/orchestrator/self_test.go:TestTUIShowsRouteAndObservedQuota"]
    # New detached worktrees share the same historical commit. B4 uses the
    # original Git repository, including existing history.
    checkout = root / "snapshot"
    bench.git(source, "worktree", "add", "--detach", str(checkout), head)
    case = {"scenario": args.scenario, "head": head, "objective": objective, "tracked_files": paths,
            "required_symbols": symbols, "arms": {}, "go": go, "binary": binary,
            "binary_sha256": bench.digest(Path(binary)), "runner_sha256": bench.digest(Path(__file__)),
            "helper_sha256": bench.digest(Path(bench.__file__)), "codex": shutil.which("codex", path=bench.env_for(go)["PATH"]),
            "build": bench.run([go, "version", "-m", binary], env=bench.env_for(go)).stdout.strip()}
    assert case["codex"]
    report = root / "report"
    report.mkdir()
    state = root / "state"
    for mode, turns in bench.BUDGET.items():
        cfg = report / f"{mode}.yaml"
        text = bench.policy(mode, go)
        if args.scenario == "B4":
            text = text.replace("max_changed_files: 1", "max_changed_files: 2")
        cfg.write_text(text)
        command = [binary, "--state-dir", str(state)]
        p = json.loads(bench.run([*command, "--config", str(cfg), "auto", "--prepare", "--repo",
                                  str(checkout), "--mode", mode, "--codex-model", bench.MODEL,
                                  objective], env=bench.env_for(go)).stdout)
        tree = Path(p["worktree"])
        tree.parent.mkdir(exist_ok=True)
        started = time.monotonic_ns()
        bench.git(source, "worktree", "add", "--detach", str(tree), head)
        case["arms"][mode] = {"task": p["id"], "worktree": str(tree), "turn_limit": turns,
                              "worktree_create_ns": time.monotonic_ns() - started,
                              "resume_argv": [*command, "resume", p["id"]],
                              "status_argv": [*command, "status", p["id"]],
                              "policy_sha256": bench.digest(cfg)}
    bench.write_json(report / "plan.json", case)
    print(bench.digest(report / "plan.json"))


def preflight(args):
    path = args.root / "report/plan.json"
    assert args.confirm_plan == bench.digest(path), "confirmation must name the exact plan SHA-256"
    case = json.loads(path.read_text())
    assert args.scenario == case["scenario"] and bench.digest(Path(case["binary"])) == case["binary_sha256"]
    assert bench.digest(Path(__file__)) == case["runner_sha256"] and bench.digest(Path(bench.__file__)) == case["helper_sha256"]
    for mode, arm in case["arms"].items():
        tree = arm["worktree"]
        assert bench.git(tree, "rev-parse", "HEAD").strip() == case["head"] and not bench.git(tree, "status", "--porcelain")
        assert bench.digest(path.parent / f"{mode}.yaml") == arm["policy_sha256"]
        task = json.loads(bench.run(arm["status_argv"], env=bench.env_for(case["go"])).stdout)
        assert not task.get("attempts") and task["state"] == "pending" and task["handoff"]["objective"] == case["objective"]
        assert task["config"]["resources"]["max_turns"] == bench.BUDGET[mode]
        assert task["config"]["resources"]["max_effort"] == "low"
        assert bool(task.get("self_hosting")) == (args.scenario == "B4")
    return case


def b4_quality(tree, case, go, mode, report):
    changed = set(bench.git(tree, "diff", "--name-only", case["head"], "--").splitlines())
    changed.update(bench.git(tree, "ls-files", "--others", "--exclude-standard").splitlines())
    expected = "cmd/orchestrator/tui.go"
    scope = expected in changed and len(changed) <= 2 and all(
        (name == expected or name.startswith("cmd/orchestrator/") and name.endswith("_test.go"))
        and (tree / name).is_file() and not (tree / name).is_symlink() for name in changed
    )
    output = bench.git(tree, "diff", "--no-ext-diff", case["head"], "--")
    for name in sorted(changed):
        if scope and name not in case["tracked_files"]:
            output += bench.run(["git", "diff", "--no-index", "--", "/dev/null", name], tree, check=False).stdout
    (report / f"{mode}.diff").write_text(bench.safe(output))
    result = {"changed_paths": sorted(changed), "diff_bytes": len(output.encode()), "scope_passed": scope}
    result["external"] = bench.check_go(go, tree, report / f"{mode}.external.log")
    if not scope:
        return result
    with tempfile.TemporaryDirectory(prefix="kapell-private-oracle-", dir=report) as tmp:
        scratch = Path(tmp)
        upstream = subprocess.Popen(["git", "-C", str(tree), "archive", case["head"]], stdout=subprocess.PIPE)
        with tarfile.open(fileobj=upstream.stdout, mode="r|") as archive:
            for member in archive:
                if not member.isfile() or not (scratch / member.name).resolve().is_relative_to(scratch):
                    continue
                dest = scratch / member.name
                dest.parent.mkdir(parents=True, exist_ok=True)
                with archive.extractfile(member) as content, dest.open("wb") as file:
                    shutil.copyfileobj(content, file)
        upstream.stdout.close()
        if upstream.wait():
            raise RuntimeError("could not export B4 for local oracle")
        for name in changed:
            shutil.copyfile(tree / name, scratch / name)
        (scratch / "cmd/orchestrator/r163_independent_test.go").write_text(B4_ORACLE)
        oracle = bench.check_go(go, scratch, report / f"{mode}.oracle.log",
                                ["test", "-count=1", "-v", "./cmd/orchestrator", "-run", "^TestIndependentR163Quota$"])
        result["oracle"] = oracle
        result["oracle_passed"] = oracle["passed"]
    return result


def launch(mode, case, report):
    if case["scenario"] == "B2":
        return bench.launch(mode, "B2", case, case["go"], report)
    arm, go = case["arms"][mode], case["go"]
    started = time.monotonic()
    proc = bench.run(arm["resume_argv"], env=bench.env_for(go, trace=True), check=False)
    wall = time.monotonic() - started
    (report / f"{mode}.resume.stdout.log").write_text(bench.safe(proc.stdout))
    (report / f"{mode}.resume.stderr.log").write_text(bench.safe(proc.stderr))
    state = bench.scrub(json.loads(bench.run(arm["status_argv"], env=bench.env_for(go)).stdout))
    bench.write_json(report / f"{mode}.status.json", state)
    quality = b4_quality(Path(arm["worktree"]), case, go, mode, report)
    attempts = [a for a in state.get("attempts") or [] if a["status"] != "not_started"]
    provider = ("chatgpt-plan", "responses") if mode == "native" else ("codex", "app-server")
    policy_ok = len(attempts) <= arm["turn_limit"] and all(
        (a["provider"], a["transport"]) == provider and a["model"] == bench.MODEL and a["effort"] == "low"
        and a.get("reported_model") in (None, "", bench.MODEL) and a.get("reported_effort") in (None, "", "low")
        for a in attempts)
    result = {"scenario": "B4", "mode": mode, "wall_s": wall, "state": state["state"], "returncode": proc.returncode,
              "attempts": attempts, "provider_turns": len(attempts), "policy_ok": policy_ok, "quality": quality,
              "usage": bench.totals(attempts), "profile": bench.scrub(bench.profile(proc.stderr, case, arm["worktree_create_ns"])),
              "successful": bool(policy_ok and attempts and proc.returncode == 0 and state["state"] == "completed"
                                 and quality["external"]["passed"] and quality.get("oracle_passed"))}
    bench.write_json(report / f"{mode}.measurements.json", result)
    return result


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("action", choices=["prepare", "verify", "live"])
    parser.add_argument("scenario", choices=["B2", "B4"])
    parser.add_argument("root", type=Path)
    parser.add_argument("--source", type=Path)
    parser.add_argument("--go", type=Path)
    parser.add_argument("--binary", type=Path)
    parser.add_argument("--confirm-plan")
    args = parser.parse_args()
    args.root = args.root.resolve()
    os.umask(0o077)
    if args.action == "prepare":
        if not (args.source and args.go and args.binary):
            parser.error("prepare requires --source, --go and --binary")
        prepare(args)
        return
    case = preflight(args)
    if args.action == "verify":
        print(f'{args.scenario}: verified both pending worktrees at {case["head"]}')
        return
    assert (args.root / "state/auth").is_dir(), "existing authorization is required"
    assert shutil.which("codex", path=bench.env_for(case["go"])["PATH"]) == case["codex"]
    report = args.root / "report"
    with (report / "live.started").open("x") as marker:
        marker.write(args.confirm_plan + "\n")
    results = {}
    try:
        for mode in bench.BUDGET:
            result = launch(mode, case, report)
            results[mode] = result
            if bench.stop_for_transport(result):
                break
    finally:
        bench.write_json(report / "live.summary.json", results)


if __name__ == "__main__":
    main()

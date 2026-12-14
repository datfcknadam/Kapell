#!/usr/bin/env python3
"""R16.2 fixture preparation and explicitly authorized B2/B3 comparison."""

import argparse
from collections import defaultdict
import hashlib
import json
import os
from pathlib import Path
import re
import shutil
import subprocess
import tempfile
import time

MODEL = "gpt-6-sol"
BUDGET = {"native": 2, "direct": 1}
TEST = ["test", "-count=1", "-v", "./..."]
FIXTURES = {
    "B2": {
        "objective": ("Add a regression test for Clamp in value_negative_test.go. Cover a negative input "
                      "returning zero and zero staying zero. Only add the test file. Leave the existing "
                      "implementation and other tests intact. The check is go test -count=1 -v ./... "
                      "Only inspect and edit this fixture worktree."),
        "files": {
            "value.go": """package fixture

func Clamp(n int) int {
	if n < 0 {
		return 0
	}
	return n
}
""",
            "value_test.go": """package fixture

import "testing"

func TestClampPositive(t *testing.T) {
	if got := Clamp(7); got != 7 {
		t.Errorf("Clamp(7) = %d, want 7", got)
	}
}
""",
        },
        "path": "value_negative_test.go",
        "required_symbols": ["value.go:Clamp", "value_test.go:TestClampPositive"],
    },
    "B3": {
        "objective": ("Fix ClampRange in value.go. Clamp inputs below and above the inclusive range "
                      "to the corresponding bound and preserve inputs within it. Reuse Bounds, lowerBound "
                      "and upperBound. Change only ClampRange. Preserve the existing tests. "
                      "Check: go test -count=1 -v ./... Only inspect and edit this fixture worktree."),
        "files": {
            "value.go": """package fixture

func ClampRange(n int, b Bounds) int {
	return min(n, upperBound(b))
}
""",
            "bounds.go": """package fixture

type Bounds struct {
	Min int
	Max int
}
""",
            "bounds_helpers.go": """package fixture

func lowerBound(b Bounds) int { return b.Min }
func upperBound(b Bounds) int { return b.Max }
""",
            "value_test.go": """package fixture

import "testing"

func TestClampRangeWithinAndAbove(t *testing.T) {
	for n, want := range map[int]int{2: 2, 4: 4, 7: 7, 9: 7} {
		if got := ClampRange(n, Bounds{2, 7}); got != want {
			t.Errorf("ClampRange(%d) = %d, want %d", n, got, want)
		}
	}
}
""",
        },
        "path": "value.go",
        "required_symbols": ["value.go:ClampRange", "bounds.go:Bounds", "bounds_helpers.go:lowerBound",
                             "bounds_helpers.go:upperBound", "value_test.go:TestClampRangeWithinAndAbove"],
    },
}
ORACLE_B3 = """package fixture

import "testing"

func TestIndependentClampRangeBoundaries(t *testing.T) {
	for _, c := range []struct {
		b Bounds
		n, want int
	}{
		{Bounds{2, 7}, -2, 2}, {Bounds{2, 7}, 2, 2}, {Bounds{2, 7}, 6, 6}, {Bounds{2, 7}, 7, 7},
		{Bounds{2, 7}, 10, 7}, {Bounds{-7, -2}, -8, -7}, {Bounds{-7, -2}, -5, -5},
		{Bounds{-7, -2}, 0, -2}, {Bounds{0, 0}, -1, 0}, {Bounds{0, 0}, 0, 0}, {Bounds{0, 0}, 1, 0},
	} {
		if got := ClampRange(c.n, c.b); got != c.want {
			t.Errorf("ClampRange(%d, %v) = %d, want %d", c.n, c.b, got, c.want)
		}
	}
}
"""
MUTANTS = {
    "negative": "package fixture\nfunc Clamp(n int) int { return n }\n",
    "zero": "package fixture\nfunc Clamp(n int) int { if n == 0 { return 1 }; return max(0, n) }\n",
}
AUTH_LINE = re.compile(r"(?i)(bearer\s+[a-z0-9._-]{10,}|(?:refresh_token|access_token|id_token|client_secret|"
                       r"api[_-]?key|password)\s*[\"']?\s*[:=]\s*[\"']?[a-z0-9._-]{6,}|"
                       r"\bsk-(?:proj-)?[a-z0-9_-]{12,}|\beyJ[\w-]+\.[\w-]+\.[\w-]+|-----BEGIN .*PRIVATE KEY-----)")


def safe(text):
    return "".join("[redacted]\n" if AUTH_LINE.search(line) else line for line in text.splitlines(keepends=True))


def write_json(path, data):
    path.write_text(json.dumps(data, ensure_ascii=False, indent=2) + "\n")


def env_for(go=None, trace=False):
    env = os.environ.copy()
    # Explicit, equal toolchain precedence. Fixture modules need no downloads.
    if go:
        env["PATH"] = str(Path(go).parent) + os.pathsep + env["PATH"]
    env["GOTOOLCHAIN"] = "local"
    env["GOPROXY"] = env["GOSUMDB"] = "off"
    env["KAPELL_BENCH_TRACE"] = "1" if trace else "0"
    return env


def run(argv, cwd=None, *, env=None, check=True):
    proc = subprocess.run(argv, cwd=cwd, env=env, text=True, errors="replace", stdin=subprocess.DEVNULL,
                          stdout=subprocess.PIPE, stderr=subprocess.PIPE)
    if check and proc.returncode:
        raise RuntimeError(f"{Path(argv[0]).name} exited with {proc.returncode}: {safe(proc.stderr).strip()}")
    return proc


def git(repo, *args):
    return run(["git", "-C", str(repo), *args]).stdout


def policy(mode, go):
    native = mode == "native"
    return f"""context_bytes: 16000
checks: [{json.dumps([go, *TEST])}]
routing:
  policy: economy
  max_automatic_reasoning_effort: low
  allow_premium_models: false
  allow_premium_fallback: false
  excluded_model_patterns: ["*astra*"]
resources:
  max_turns: {BUDGET[mode]}
  max_repairs: {int(native)}
  max_effort: low
  max_seconds: 900
  allowed_models: ["{MODEL}"]
  allowed_transports: ["{'responses' if native else 'app-server'}"]
native:
  enabled: true
  context: {{target_input_tokens: 4000, max_input_tokens: 12000, max_files: 8}}
  execution: {{max_turns: 2, max_repairs: 1, max_changed_files: 1}}
  routing: {{policy: economy, allow_astra: false}}
providers:
  codex: {{kind: codex, transport: app-server}}
workflow:
  - {{role: implementer, provider: codex}}
  - {{role: tester, provider: local}}
"""


def check_go(go, directory, log, args=TEST):
    started = time.monotonic()
    proc = run([go, *args], directory, env=env_for(go), check=False)
    output = safe(proc.stdout + proc.stderr)
    log.write_text(output)
    return {"passed": proc.returncode == 0, "test_failed": "--- FAIL:" in output,
            "compiled": "[build failed]" not in output and "[setup failed]" not in output,
            "test_names": re.findall(r"^=== RUN\s+(\S+)", output, re.MULTILINE),
            "wall_s": time.monotonic() - started}


def prepare(root, binary, go, codex):
    root.mkdir(mode=0o700)
    report = root / "report"
    report.mkdir()
    info = run([go, "version", "-m", binary], env=env_for(go)).stdout
    stable = Path.home() / ".kapell-r15/self/current/kapell"
    plan = {"binary": binary, "build": info.strip(), "binary_sha256": digest(Path(binary)), "runner_sha256": digest(Path(__file__)),
            "stable_path": str(stable), "stable_sha256": digest(stable) if stable.is_file() else None,
            "go": go, "go_version": run([go, "version"], env=env_for(go)).stdout.strip(),
            "codex": codex, "scenarios": {}}
    for scenario, fixture in FIXTURES.items():
        dest = report / scenario
        dest.mkdir()
        repo = root / f"{scenario}-fixture"
        repo.mkdir()
        git(repo, "init", "-q", "--initial-branch=fixture")
        files = {"go.mod": "module example.invalid/fixture\n\ngo 1.22\n", **fixture["files"]}
        for name, content in files.items():
            (repo / name).write_text(content)
        git(repo, "add", "--", *files)
        git(repo, "-c", "user.name=Kapell Benchmark", "-c", "user.email=fixture@example.invalid",
            "-c", "commit.gpgsign=false", "commit", "-qm", "Initial fixture")
        head = git(repo, "rev-parse", "HEAD").strip()
        tracked = git(repo, "ls-tree", "-r", "--name-only", head).splitlines()
        assert tracked == sorted(files) and git(repo, "rev-list", "--all").split() == [head]
        case = {"fixture": str(repo), "head": head, "tracked_files": tracked,
                "objective": fixture["objective"], "required_symbols": fixture["required_symbols"],
                "external_check": [go, *TEST], "arms": {}}
        state = root / f"{scenario}-state"
        assert check_go(go, repo, dest / "baseline.log")["passed"]
        if scenario == "B3":
            with tempfile.TemporaryDirectory(prefix="kapell-oracle-", dir=report) as tmp:
                scratch = Path(tmp)
                for name in files:
                    shutil.copyfile(repo / name, scratch / name)
                (scratch / "independent_boundary_test.go").write_text(ORACLE_B3)
                failure = check_go(go, scratch, dest / "baseline-negative-control.log")
                assert not failure["passed"] and failure["test_failed"] and failure["compiled"]
        for mode, turns in BUDGET.items():
            cfg = dest / f"{mode}.yaml"
            cfg.write_text(policy(mode, go))
            argv = [binary, "--state-dir", str(state)]
            prepared_argv = [*argv, "--config", str(cfg), "auto", "--prepare", "--repo", str(repo),
                             "--mode", mode, "--codex-model", MODEL, fixture["objective"]]
            prepared = json.loads(run(prepared_argv, env=env_for(go)).stdout)
            tree = Path(prepared["worktree"])
            tree.parent.mkdir(exist_ok=True)
            started = time.monotonic_ns()
            git(repo, "worktree", "add", "--detach", str(tree), head)
            prepare_ns = time.monotonic_ns() - started
            assert git(tree, "rev-parse", "HEAD").strip() == head and not git(tree, "status", "--porcelain")
            task = prepared["id"]
            status_argv = [*argv, "status", task]
            status = json.loads(run(status_argv, env=env_for(go)).stdout)
            assert status["state"] == "pending" and not status.get("attempts")
            steps = status["config"]["Workflow"]
            assert [step["role"] for step in steps[:2]] == ["implementer", "tester"]
            assert all(step.get("condition") in {"validation_failed", "on_repair"} for step in steps[2:])
            assert status["config"]["resources"]["max_turns"] == turns
            write_json(dest / f"{mode}.prepared.json", prepared)
            case["arms"][mode] = {"task": task, "turn_limit": turns, "worktree": str(tree),
                                  "worktree_create_ns": prepare_ns, "policy_sha256": digest(cfg), "prepare_argv": prepared_argv,
                                  "resume_argv": [*argv, "resume", task], "status_argv": status_argv}
        plan["scenarios"][scenario] = case
    write_json(report / "plan.json", plan)


def digest(path):
    return hashlib.sha256(path.read_bytes()).hexdigest()


def profile(stderr, case, worktree_create_ns):
    phases = defaultdict(list)
    phases["worktree_create"].append(worktree_create_ns)
    contexts, requests, patch_failures = [], [], []
    for line in stderr.splitlines():
        if not line.startswith("KAPELL_BENCH "):
            continue
        _, event, payload = line.split(" ", 2)
        data = json.loads(payload)
        if event == "span":
            phases[data["phase"]].append(data["ns"])
        elif event == "context":
            sent = set(data["sent_symbols"] or [])
            required = set(case["required_symbols"])
            data["missing_required_symbols"] = sorted(required - sent)
            data["found_file_count"] = len(data["ranked_files"] or [])
            data["sent_file_count"] = len({f["path"] for f in data["fragments"] or []
                                           if f["path"] in case["tracked_files"]})
            data["found_symbol_count"] = len(data["found_symbols"] or [])
            data["sent_symbol_count"] = len(sent)
            required_paths = {name.split(":")[0] for name in required}
            data["off_scope_fixture_fragments"] = sum(f["path"] in case["tracked_files"]
                                                       and f["path"] not in required_paths
                                                       for f in data["fragments"] or [])
            data["unrelated_fixture_symbols"] = sorted(
                name for name in sent - required if name.split(":")[1] not in {"fixture", "testing"})
            contexts.append(data)
        elif event == "request_context":
            requests.append(data)
        elif event == "patch_failure":
            patch_failures.append(data)
    return {"contexts": contexts, "phase_samples_ns": phases, "phase_total_ns": {
            phase: sum(samples) for phase, samples in phases.items()}, "context_requests": requests,
            "patch_failures": patch_failures}


def evaluate(scenario, tree, case, go, mode, dest):
    expected = FIXTURES[scenario]["path"]
    tracked = git(tree, "diff", "--name-only", case["head"], "--").splitlines()
    untracked = git(tree, "ls-files", "--others", "--exclude-standard").splitlines()
    changed = sorted(set(tracked + untracked))
    diff = git(tree, "diff", "--no-ext-diff", case["head"], "--")
    for name in untracked:
        path = tree / name
        if path.is_file() and not path.is_symlink() and path.stat().st_size <= 32768:
            diff += run(["git", "diff", "--no-ext-diff", "--no-index", "--", "/dev/null", name],
                        tree, check=False).stdout
    (dest / f"{mode}.diff").write_text(safe(diff))
    quality = {"changed_paths": changed, "diff_bytes": len(diff.encode()),
               "scope_passed": changed == [expected] and not (tree / expected).is_symlink()}
    quality["external"] = check_go(go, tree, dest / f"{mode}.external.log")
    if not quality["scope_passed"] or not (tree / expected).is_file():
        return quality
    with tempfile.TemporaryDirectory(prefix="kapell-oracle-", dir=dest) as tmp:
        scratch = Path(tmp)
        for name in set(case["tracked_files"]) | {expected}:
            shutil.copyfile(tree / name, scratch / name)
        if scenario == "B2":
            original = (scratch / "value.go").read_text()
            names = set(quality["external"]["test_names"]) - {"TestClampPositive"}
            quality["new_test_names"] = sorted(names)
            for label, mutant in MUTANTS.items():
                (scratch / "value.go").write_text(mutant)
                result = check_go(go, scratch, dest / f"{mode}.mutant-{label}.log")
                quality[label] = result
            (scratch / "value.go").write_text(original)
            quality["oracle_passed"] = bool(names) and all(quality[label]["test_failed"]
                                                           and quality[label]["compiled"] for label in MUTANTS)
        else:
            (scratch / "independent_boundary_test.go").write_text(ORACLE_B3)
            expected_header = "package fixture\n\nfunc ClampRange(n int, b Bounds) int {"
            code = (scratch / expected).read_text().strip()
            quality["shape_passed"] = code.startswith(expected_header) and code.endswith("}") and (
                len(re.findall(r"(?m)^(?:func|var|const|type|import|package)\b", code)) == 2)
            result = check_go(go, scratch, dest / f"{mode}.boundary.log")
            quality["boundary"] = result
            quality["oracle_passed"] = result["passed"] and quality["shape_passed"]
    return quality


def totals(attempts):
    fields = ("input", "cached", "uncached", "output", "reasoning", "model_responses", "observed_tool_calls")
    result = {}
    for field in fields:
        values = [(a.get("usage") or {}).get(field) for a in attempts]
        result[field] = sum(values) if values and all(value is not None for value in values) else None
    return result


def launch(mode, scenario, case, go, dest):
    arm = case["arms"][mode]
    started = time.monotonic()
    proc = run(arm["resume_argv"], env=env_for(go, trace=True), check=False)
    elapsed = time.monotonic() - started
    (dest / f"{mode}.resume.stdout.log").write_text(safe(proc.stdout))
    (dest / f"{mode}.resume.stderr.log").write_text(safe(proc.stderr))
    state = json.loads(run(arm["status_argv"], env=env_for(go)).stdout)
    # Store structured field values after redaction, preserving the JSON envelope.
    state = scrub(state)
    write_json(dest / f"{mode}.status.json", state)
    p = profile(proc.stderr, case, arm["worktree_create_ns"])
    p["patch_failures"] = [safe(reason) for reason in p["patch_failures"]]
    attempts = [a for a in state.get("attempts") or [] if a["status"] != "not_started"]
    expected = ("chatgpt-plan", "responses") if mode == "native" else ("codex", "app-server")
    policy_ok = len(attempts) <= arm["turn_limit"] and all(
        (a["provider"], a["transport"]) == expected and a["model"] == MODEL and a["effort"] == "low"
        and a.get("reported_model") in (None, "", MODEL) and a.get("reported_effort") in (None, "", "low")
        for a in attempts)
    quality = evaluate(scenario, Path(arm["worktree"]), case, go, mode, dest)
    native = state.get("native") or {}
    result = {"scenario": scenario, "mode": mode, "tracked_files": len(case["tracked_files"]),
              "state": state["state"], "message": state.get("message"), "wall_s": elapsed,
              "native": native if mode == "native" else None, "profile": p, "policy_ok": policy_ok,
              "returncode": proc.returncode, "provider_turns": len(attempts), "attempts": attempts,
              "usage": totals(attempts), "validation": state.get("results"), "quality": quality,
              "successful": bool(policy_ok and attempts and proc.returncode == 0
                                 and state["state"] == "completed" and quality["external"]["passed"]
                                 and quality.get("oracle_passed"))}
    write_json(dest / f"{mode}.measurements.json", result)
    return result


def scrub(value):
    if isinstance(value, dict):
        return {key: scrub(item) for key, item in value.items()}
    if isinstance(value, list):
        return [scrub(item) for item in value]
    return safe(value) if isinstance(value, str) else value


def stop_for_transport(result):
    return (not result["policy_ok"] or result["state"] == "waiting_for_quota"
            or any(a["status"] == "quota" for a in result["attempts"]))


def system_error(result):
    # A provider/bootstrap error, non-checkpointed run or a failed local
    # environment invalidates a second Native measurement in the same setup.
    return (result["returncode"] != 0 or not result["attempts"]
            or result["state"] in {"failed", "cancelled"}
            or any(a["status"] not in {"succeeded"} for a in result["attempts"])
            or any(r.get("check_failure") in {"unavailable", "timeout"}
                   for r in (result["validation"] or {}).values()))


def live(root, confirm, verify_only=False):
    report = root / "report"
    plan_file = report / "plan.json"
    assert confirm == digest(plan_file), "confirmation must name the exact plan SHA-256"
    plan = json.loads(plan_file.read_text())
    assert plan["binary_sha256"] == digest(Path(plan["binary"]))
    assert plan["runner_sha256"] == digest(Path(__file__))
    assert shutil.which("codex", path=env_for(plan["go"])["PATH"]) == plan["codex"]
    for case in plan["scenarios"].values():
        assert git(case["fixture"], "rev-list", "--all").split() == [case["head"]]
        for arm in case["arms"].values():
            tree = Path(arm["worktree"])
            assert git(tree, "rev-parse", "HEAD").strip() == case["head"] and not git(tree, "status", "--porcelain")
            status = json.loads(run(arm["status_argv"], env=env_for(plan["go"])).stdout)
            assert status["state"] == "pending" and not status.get("attempts")
            assert status["revision"] == case["head"] and status["handoff"]["objective"] == case["objective"]
            assert digest(Path(arm["prepare_argv"][4])) == arm["policy_sha256"]
            resources = status["config"]["resources"]
            assert resources["max_turns"] == arm["turn_limit"] and resources["max_effort"] == "low"
            assert (tree.parent.parent / "auth").is_dir(), "existing authorization is required"
    if verify_only:
        print(f"Verified four pending tasks, two fixture snapshots and pinned artifacts: {digest(plan_file)}")
        return
    with (report / "live.started").open("x") as marker:
        marker.write(confirm + "\n")
    results = {}
    stop = None
    try:
        for scenario, case in plan["scenarios"].items():
            results[scenario] = {}
            dest = report / scenario
            for mode in BUDGET:
                result = launch(mode, scenario, case, plan["go"], dest)
                results[scenario][mode] = result
                if stop_for_transport(result):
                    stop = f"{scenario}/{mode}: quota or policy stop"
                    break
            native = results[scenario].get("native")
            if stop or native and system_error(native):
                stop = stop or f"{scenario}/native: system error"
                break
    finally:
        stable = Path(plan["stable_path"])
        stable_ok = plan["stable_sha256"] == (digest(stable) if stable.is_file() else None)
        write_json(report / "live.summary.json", {"results": results, "stopped": stop,
                                                  "stable_r15_unchanged": stable_ok})


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("action", choices=["prepare", "verify", "live"])
    parser.add_argument("root", type=Path)
    parser.add_argument("--binary")
    parser.add_argument("--go")
    parser.add_argument("--confirm-plan")
    args = parser.parse_args()
    os.umask(0o077)
    root = args.root.resolve()
    if args.action == "prepare":
        if not args.binary:
            parser.error("--binary is required for prepare")
        go = str(Path(args.go).absolute()) if args.go else str(Path(run(["go", "env", "GOROOT"], env=env_for()).stdout.strip()) / "bin/go")
        codex = shutil.which("codex", path=env_for(go)["PATH"])
        if not codex:
            parser.error("codex executable is unavailable on the planned PATH")
        prepare(root, str(Path(args.binary).resolve()), go, codex)
    else:
        if not args.confirm_plan:
            parser.error("--confirm-plan is required for live")
        live(root, args.confirm_plan, verify_only=args.action == "verify")


if __name__ == "__main__":
    main()

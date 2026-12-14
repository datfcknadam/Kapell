#!/usr/bin/env python3
"""Compare Kapell workflows on isolated, identically graded Go fixtures."""

import argparse
import json
import os
from pathlib import Path
import re
import shutil
import shlex
import signal
import subprocess
import tempfile
import time

from fixtures import CASES


def capture(args, cwd, timeout=180, stdin=None, env=None):
    if not shutil.which(args[0], path=(env or os.environ).get("PATH")):
        return 127, "", "executable missing"
    try:
        with subprocess.Popen(args, cwd=cwd, stdin=subprocess.PIPE, stdout=subprocess.PIPE,
                              stderr=subprocess.PIPE, text=True, env=env,
                              start_new_session=True) as process:
            try:
                out, err = process.communicate(stdin, timeout=timeout)
                return process.returncode, out, err
            except subprocess.TimeoutExpired:
                os.killpg(process.pid, signal.SIGTERM)
                try:
                    out, _ = process.communicate(timeout=10)
                except subprocess.TimeoutExpired:
                    os.killpg(process.pid, signal.SIGKILL)
                    out, _ = process.communicate()
                return 124, out, "timed out"
    except OSError:
        return 126, "", "could not launch subprocess"


def json_object(text):
    try:
        return json.loads(text)
    except json.JSONDecodeError:
        return {}


def run_checked(args, cwd):
    env = None
    if args[0] == "git":
        args = ["git", "-c", "core.hooksPath=" + os.devnull, *args[1:]]
        env = dict(os.environ, GIT_CONFIG_NOSYSTEM="1", GIT_CONFIG_GLOBAL=os.devnull)
    code, stdout, stderr = capture(args, cwd, env=env)
    if code != 0:
        raise RuntimeError(f"{args[0]} failed: {stderr}")
    return stdout.strip()


def fixture(root, case):
    repo = root / "fixture"
    repo.mkdir()
    (repo / "go.mod").write_text("module benchmark\n\ngo 1.26\n")
    for name, source in case.sources.items():
        (repo / name).write_text("package benchmark\n\n" + source)
    if case.tests:
        (repo / "benchmark_test.go").write_text('package benchmark\n\nimport "testing"\n\n' + case.tests)
    run_checked(["gofmt", "-w", "."], repo)
    run_checked(["git", "init", "-q"], repo)
    run_checked(["git", "add", "."], repo)
    run_checked(
        ["git", "-c", "user.name=Benchmark",
         "-c", "user.email=fixture@example.invalid", "commit", "-qm", "identical fixture"], repo,
    )
    return repo, run_checked(["git", "rev-parse", "HEAD"], repo)


def test_go(case, tree):
    return capture([*case.checks, "-count=1"], tree, timeout=90)


def grade(case, repo, worktree):
    if not worktree or not Path(worktree).is_dir():
        return "missing worktree"
    tree = Path(worktree)
    protected = ("go.mod", "benchmark_test.go") if case.tests else ("go.mod", "clamp.go")
    for name in protected:
        candidate = tree / name
        if not candidate.is_file() or candidate.is_symlink() or candidate.read_bytes() != (repo / name).read_bytes():
            return "protected file changed"
    code, out, err = test_go(case, tree)
    if code:
        if code in (124, 126, 127) or any(
            x in out + err for x in ("requires cgo", "operation not permitted", "go: downloading go")
        ):
            return "local test unavailable"
        return "go test failed"
    if case.mutants:
        tests = sorted(tree.glob("*_test.go"))
        if not tests or any(test.is_symlink() for test in tests):
            return "missing unit tests"
        with tempfile.TemporaryDirectory(prefix="kapell-mutant-") as directory:
            mutant_tree = Path(directory)
            shutil.copyfile(repo / "go.mod", mutant_tree / "go.mod")
            for test in tests:
                shutil.copyfile(test, mutant_tree / test.name)
            source = mutant_tree / "clamp.go"
            shutil.copyfile(repo / "clamp.go", source)
            if test_go(case, mutant_tree)[0]:
                return "new tests require changes outside the test files"
            for mutant in case.mutants:
                source.write_text("package benchmark\n\n" + mutant)
                code, out, _ = test_go(case, mutant_tree)
                if code != 1 or not re.search(r"^--- FAIL: Test", out, re.M):
                    return "unit tests did not reject a mutant by assertion"
    if case.shared_helper:
        for name in ("label.go", "lookup.go", "normalize.go"):
            path = tree / name
            if not path.is_file() or path.is_symlink():
                return "normalization helper missing"
            source = path.read_text()
            if not re.search(r"\bnormalize\s*\(", source):
                return "normalization helper is not shared"
            if name != "normalize.go" and re.search(r"\b(?:ToLower|TrimSpace)\s*\(", source):
                return "duplication remains"
    return "passed"


def direct(root, repo, revision, case, model, effort):
    tree = root / "direct"
    started = time.monotonic()
    run_checked(["git", "worktree", "add", "--detach", str(tree), revision], repo)
    keys = ("PATH", "HOME", "USERPROFILE", "SYSTEMROOT", "TMPDIR", "TEMP", "TMP", "LANG", "LC_ALL",
            "CODEX_HOME", "XDG_CONFIG_HOME", "XDG_DATA_HOME", "XDG_RUNTIME_DIR", "DBUS_SESSION_BUS_ADDRESS")
    env = {key: os.environ[key] for key in keys if key in os.environ}
    code, auth, diagnostic = capture(["codex", "login", "status"], tree, timeout=10, env=env)
    if code or "Logged in using ChatGPT" not in auth + diagnostic:
        return {"state": "unavailable", "category": "provider", "reason": "ChatGPT login unavailable",
                "seconds": round(time.monotonic() - started, 2), "success": False, "calls": 0}
    args = ["codex", "-a", "never", "-c", 'model_provider="openai"',
            "-c", "sandbox_workspace_write.network_access=false",
            "-c", "sandbox_workspace_write.exclude_tmpdir_env_var=true",
            "-c", "sandbox_workspace_write.exclude_slash_tmp=true",
            "-c", 'web_search="disabled"', "-c", "mcp_servers={}", "-c", "notify=[]",
            "-c", 'shell_environment_policy.inherit="none"',
            "-c", 'shell_environment_policy.include_only=["PATH"]',
            "-c", "allow_login_shell=false", "--disable", "hooks", "--disable", "apps",
            "--disable", "plugins", "exec", "--ignore-user-config", "--json", "--sandbox", "workspace-write"]
    args += ["--model", model, "-c", "model_reasoning_effort=" + json.dumps(effort)]
    code, out, err = capture(args + ["-"], tree, timeout=120, stdin=case.objective + "\n", env=env)
    elapsed = time.monotonic() - started
    events = [json_object(line) for line in out.splitlines()]
    turn = next((e for e in events if e.get("type") == "turn.completed"), None)
    (root / "direct.log").write_text(out + "\n" + err)
    oracle = grade(case, repo, tree)
    final_answer = any(e.get("type") == "item.completed" and
                       e.get("item", {}).get("type") == "agent_message" and
                       e["item"].get("phase") in (None, "final_answer") and
                       e["item"].get("text", "").strip() for e in events)
    done = code == 0 and turn is not None and final_answer and not any(
        e.get("type") == "turn.failed" for e in events)
    usage = (turn or {}).get("usage") or {}
    input_tokens, cached = usage.get("input_tokens"), usage.get("cached_input_tokens")
    if isinstance(input_tokens, int) and isinstance(cached, int) and 0 <= cached <= input_tokens:
        usage["uncached_input_tokens"] = input_tokens - cached
    denied = any("Operation not permitted" in line and "could not create PATH aliases" not in line
                 for line in err.splitlines())
    denied = denied and not done
    category = "environment" if denied else ("provider" if not done else "validation")
    return {"state": "completed" if done else "failed", "success": done and oracle == "passed",
            "category": None if done and oracle == "passed" else category,
            "reason": "Codex startup denied (EPERM)" if denied else None, "validation": oracle,
            "seconds": round(elapsed, 2), "requested_model": model,
            "usage": {"codex": usage} if turn else None, "transport": "exec",
            "effort": effort, "session_reused": False,
            "calls": 1, "observed_turns": sum(e.get("type") == "turn.started" for e in events),
            "context_bytes": len(case.objective.encode()) + 1, "retries": 0, "fixes": 0}


def step(role, provider, condition=None):
    result = dict(role=role, provider=provider, max_attempts=1, timeout_seconds=90)
    if condition:
        result["condition"] = condition
    return result


def workflow(planner, implementer):
    return [step("planner", planner), step("implementer", implementer), step("tester", "local"),
            step("reviewer", planner), step("fixer", implementer, "review_failed"),
            step("reviewer", planner, "on_repair"), step("tester", "local")]


def quota_snapshot(prefix, repo, enabled):
    if not enabled:
        return "unknown"
    _, out, _ = capture(prefix + ["doctor"], repo, timeout=45)
    codex = json_object(out).get("providers", {}).get("codex", {})
    return {"state": codex.get("quota", {}).get("state", "unknown"), "windows": codex.get("quota_windows")}


def orchestrated(root, repo, executable, variant, steps, case, model, quota, transport="exec", effort=None):
    directory = root / variant
    directory.mkdir()
    codex = {"kind": "codex", "transport": transport}
    codex["models"] = [{"id": model, "efforts": [effort]}]
    steps = [dict(s, model=model) if s["provider"] == "codex" else s for s in steps]
    policy = {
        "routing": {"policy": "balanced", "preferred_models": [model], "max_automatic_reasoning_effort": effort},
        "context_bytes": 8000,
        "providers": {"codex": codex, "chatgpt": {"kind": "chatgpt"}, "ollama": {"kind": "ollama"}},
        "workflow": steps,
        "checks": [list(case.checks)],
    }
    (directory / "config.yaml").write_text(json.dumps(policy))
    prefix = [executable, "--state-dir", str(directory)]
    before = quota_snapshot(prefix, repo, quota)
    started = time.monotonic()
    code, out, err = capture(prefix + ["run", "--repo", str(repo), case.objective], repo, timeout=720)
    elapsed = time.monotonic() - started
    (directory / "execution.log").write_text(out + "\n" + err)
    result = json_object(out)
    task_id = result.get("id")
    if not task_id:
        match = re.search(r"^Task ([\w-]+)$", err, re.M)
        task_id = match.group(1) if match else None
    after = quota_snapshot(prefix, repo, quota)
    metrics, detail = {}, {}
    if task_id:
        _, info, _ = capture(prefix + ["usage", task_id], repo, timeout=15)
        metrics = json_object(info)
        _, info, _ = capture(prefix + ["status", task_id], repo, timeout=15)
        detail = json_object(info)
    attempts = detail.get("attempts") or []
    workflow_steps = detail.get("config", {}).get("workflow") or []
    state = result.get("state") or detail.get("state") or "runner_error"
    reason = result.get("message") or detail.get("message") or ("timed out" if code == 124 else None)
    oracle = grade(case, repo, result.get("worktree") or detail.get("worktree"))
    ok = state == "completed" and code == 0 and oracle == "passed"
    category = "unknown"
    if variant.endswith("_smoke"):
        checks = (detail.get("results") or {})
        write = attempts[0] if attempts else {}
        ok = (ok and write.get("status") == "succeeded" and bool(write.get("session"))
              and write.get("usage", {}).get("input", 0) > 0
              and bool(checks.get("0", {}).get("text"))
              and checks.get("1", {}).get("passed") is True
              and (repo / "clamp.go").read_text() != (Path(detail["worktree"]) / "clamp.go").read_text())
    if ok:
        category = None
    elif code == 124 or oracle == "local test unavailable" or any(mark in (reason or "") for mark in ("local permissions", "(EPERM)")):
        category = "environment"
    elif state == "runner_error":
        category = "orchestrator"
    elif variant == "chatgpt_codex" and state == "waiting_for_user":
        category = "provider"
        reason = "ChatGPT automatic SIWC connection unavailable. Manual handoff is pending."
    elif state in ("waiting_for_user", "waiting_for_quota") or any(a.get("failure") for a in attempts):
        category = "provider" if not any(a.get("status") == "validation_failed" for a in attempts) else "unknown"
    elif state == "completed" or oracle == "protected file changed":
        category = "validation"
    return {"state": state, "task": task_id, "reason": reason, "validation": oracle,
            "success": ok, "category": category, "exit_code": code, "seconds": round(elapsed, 2),
            "calls": metrics.get("total", {}).get("automated_calls"),
            "observed_turns": sum(event["message"].endswith(" turn.started")
                                  for event in (detail.get("events") or [])),
            "context_bytes": metrics.get("total", {}).get("observed_context_bytes"),
            "usage": metrics.get("providers"), "retries": metrics.get("retries"),
            "attempts": [{k: attempt.get(k) for k in ("provider", "transport", "model", "reported_model", "effort", "reported_effort",
                         "session_reused", "duration_ms", "status", "usage", "failure")} for attempt in attempts],
            "fixes": sum(workflow_steps[a["step"]]["role"] == "fixer" for a in attempts
                         if workflow_steps and a.get("status") != "not_started"),
            "codex_quota_before": before, "codex_quota_after": after}


def recover(root, repo, executable, case, model, effort):
    directory = root / "recovery"
    directory.mkdir()
    codex = shutil.which("codex")
    if not codex:
        return {"success": False, "reason": "Codex executable missing"}
    marker, wrapper = directory / "enable-codex", directory / "codex"
    wrapper.write_text(
        "#!/bin/sh\n"
        'case " $* " in *" exec "*)\n'
        f"  if ! test -f {shlex.quote(str(marker))}; then\n"
        "    printf '%s\\n' 'Error: injected Operation not permitted' >&2\n"
        "    exit 1\n"
        "  fi;;\nesac\n"
        f'exec {shlex.quote(codex)} "$@"\n'
    )
    wrapper.chmod(0o700)
    provider = {"kind": "codex", "command": str(wrapper)}
    provider["models"] = [{"id": model, "efforts": [effort]}]
    policy = {"context_bytes": 8000, "providers": {"codex": provider},
              "routing": {"policy": "balanced", "max_automatic_reasoning_effort": effort},
              "workflow": [dict(step("implementer", "codex"), model=model), step("tester", "local")],
              "checks": [list(case.checks)]}
    (directory / "config.yaml").write_text(json.dumps(policy))
    prefix = [executable, "--state-dir", str(directory)]
    _, out, err = capture(prefix + ["run", "--repo", str(repo), case.objective], repo)
    (directory / "initial.log").write_text(out + "\n" + err)
    first = json_object(out)
    task_id = first.get("id")
    if not task_id or first.get("state") != "waiting_for_user" or "local permissions" not in first.get("message", ""):
        return {"success": False, "initial": first, "reason": "injected outage was not observed"}
    marker.touch()
    code, out, err = capture(prefix + ["resume", task_id], repo)
    (directory / "resume.log").write_text(out + "\n" + err)
    resumed = json_object(out)
    validation = grade(case, repo, resumed.get("worktree"))
    return {"success": code == 0 and resumed.get("state") == "completed" and validation == "passed"
            and resumed.get("id") == task_id and resumed.get("worktree") == first.get("worktree"),
            "initial": first, "resumed": resumed, "validation": validation}


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("--orchestrator", required=True, help="path to compiled orchestrator")
    parser.add_argument("--output", help="new directory for fixtures, logs and results")
    parser.add_argument("--task", choices=(*CASES, "all"), default="bug")
    parser.add_argument("--codex-model", default="gpt-6-sol",
                        choices=("gpt-5.6-luna", "gpt-6-luna", "gpt-6-sol", "gpt-6.2-sol"),
                        help="use one economy model for all live runs")
    parser.add_argument("--codex-effort", choices=("minimal", "low", "medium"), default="low", help="select reasoning effort for the Go bug comparison")
    parser.add_argument("--smoke", choices=("exec", "app-server", "both"), help="run only the end-to-end Go bug smoke")
    parser.add_argument("--matrix", action="store_true", help="authorize one run per selected live strategy")
    parser.add_argument("--quota", action="store_true", help="take Codex quota snapshots outside measured time")
    parser.add_argument("--ollama-pair", action="store_true", help="also try Ollama planning/review with Codex edits")
    parser.add_argument("--recovery", action="store_true", help="inject a startup failure and resume the bug task with real Codex")
    opts = parser.parse_args()
    if opts.codex_effort != "low" and opts.task != "bug":
        parser.error("--codex-effort is supported for --task bug")
    if opts.smoke and opts.matrix:
        parser.error("choose either --smoke or --matrix")
    if not opts.matrix and not opts.smoke:
        if opts.task != "bug" or opts.recovery or opts.ollama_pair:
            parser.error("multiple strategies require explicit --matrix")
        opts.smoke = "exec"
    if opts.smoke and (opts.task != "bug" or opts.recovery or opts.ollama_pair):
        parser.error("--smoke uses the bug fixture and its own workflow")
    if opts.recovery and opts.task not in ("bug", "all"):
        parser.error("--recovery requires --task bug or all")
    os.umask(0o077)
    executable = str(Path(opts.orchestrator).resolve(strict=True))
    root = Path(opts.output).resolve() if opts.output else Path(tempfile.mkdtemp(prefix="kapell-bench-"))
    if opts.output:
        root.mkdir()
    variants = {"direct": None, "compact_codex": [step("implementer", "codex"), step("tester", "local")],
                "chatgpt_codex": workflow("chatgpt", "codex"), "automatic": workflow("auto", "auto")}
    if opts.ollama_pair:
        variants["ollama_codex"] = workflow("ollama", "codex")
    smoke_transports = {}
    if opts.smoke:
        transports = ("exec", "app-server") if opts.smoke == "both" else (opts.smoke,)
        smoke_transports = {f"{t}_smoke": t for t in transports}
        variants = dict.fromkeys(smoke_transports, [step("implementer", "codex"), step("tester", "local")])
    ceiling = len(variants) if opts.smoke else (
        (1 + 1 + 5 + 5 + 5 * opts.ollama_pair) * (len(CASES) if opts.task == "all" else 1)
        + opts.recovery
    )
    print(f"Planned live inference requests: up to {ceiling} with {opts.codex_model}", flush=True)
    print(f"Artifacts: {root}", flush=True)
    preflight = {"context_bytes": 8000, "providers": {"codex": {"kind": "codex"}},
                 "workflow": [step("analyst", "codex")]}
    config = root / "preflight.json"
    config.write_text(json.dumps(preflight))
    code, out, _ = capture([executable, "--state-dir", str(root / "preflight-state"), "--config", str(config),
                            "models", "list", "--provider", "codex"], root, timeout=15)
    rows = json.loads(out) if code == 0 else []
    if not any(model["id"] == opts.codex_model and opts.codex_effort in (model.get("efforts") or [])
               for row in rows for model in (row.get("models") or [])):
        parser.exit(1, f"Codex catalog could not confirm {opts.codex_model} with {opts.codex_effort}; zero inference requests.\n")
    results = {}
    for name in CASES if opts.task == "all" else (opts.task,):
        case = CASES[name]
        directory = root / name
        directory.mkdir()
        standalone = [executable, "--state-dir", str(directory / "diagnostics")]
        repo, revision = fixture(directory, case)
        record = {"revision": revision, "baseline_validation": grade(case, repo, repo), "variants": {}}
        results[name] = record
        for variant, steps in variants.items():
            try:
                if steps is None:
                    before = quota_snapshot(standalone, repo, opts.quota)
                    result = direct(directory, repo, revision, case, opts.codex_model, opts.codex_effort)
                    result.update(codex_quota_before=before, codex_quota_after=quota_snapshot(standalone, repo, opts.quota))
                else:
                    result = orchestrated(directory, repo, executable, variant, steps, case, opts.codex_model,
                                          opts.quota, smoke_transports.get(variant, "exec"), opts.codex_effort)
            except (OSError, RuntimeError) as error:
                result = {"state": "runner_error", "success": False, "category": "environment", "reason": str(error)}
            record["variants"][variant] = result
            (root / "results.json").write_text(json.dumps(results, indent=2) + "\n")
            print(f"{name}/{variant} {result['state']} success={result['success']}", flush=True)
            if opts.smoke and not result["success"]:
                break
        if opts.recovery and name == "bug":
            record["recovery"] = recover(directory, repo, executable, case, opts.codex_model, opts.codex_effort)
            print(f"{name}/recovery success={record['recovery']['success']}", flush=True)
        (root / "results.json").write_text(json.dumps(results, indent=2) + "\n")
    successful = all(run["success"] for case in results.values() for run in case["variants"].values())
    if opts.recovery:
        successful = successful and results["bug"]["recovery"]["success"]
    return 0 if successful else 1


if __name__ == "__main__":
    raise SystemExit(main())

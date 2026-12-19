#!/usr/bin/env python3
"""Verify an interactive approval round trip using a local app-server fixture."""

import json
import os
from pathlib import Path
import shlex
import subprocess
import sys
import tempfile
import time

sys.dont_write_bytecode = True

from tui_ux_smoke import Terminal, saved_task


def fixture():
    if "login" in sys.argv:
        print("Logged in using ChatGPT")
        return
    model = {"id": "gpt-6-sol", "model": "gpt-6-sol", "isDefault": True,
             "supportedReasoningEfforts": [{"reasoningEffort": "low"}, {"reasoningEffort": "medium"}]}

    def emit(message):
        print(json.dumps(message), flush=True)

    def reply(request, result):
        emit({"id": request["id"], "result": result})

    def event(method, **params):
        emit({"method": method, "params": {"threadId": "fixture-thread", **params}})

    for line in sys.stdin:
        request = json.loads(line)
        if "method" not in request:
            assert request["id"] == "fixture-approval"
            decision = request["result"]["decision"]
            if decision == "cancel":
                return
            if decision in ("accept", "acceptForSession"):
                Path("approved-extra.txt").write_text("approved action\n")
            Path("marker.txt").write_text("KAPELL_SMOKE_OK\n")
            event("item/completed", turnId="fixture-turn", item={
                "type": "agentMessage", "phase": "final_answer",
                "text": "Permission decision: " + decision,
            })
            event("turn/completed", turn={"id": "fixture-turn", "status": "completed"})
            continue
        method = request["method"]
        if method == "initialize":
            reply(request, {})
        elif method == "model/list":
            reply(request, {"data": [model]})
        elif method == "account/rateLimits/read":
            reset = int(time.time()) + 3600
            reply(request, {"rateLimits": {"primary": {"usedPercent": 22, "windowDurationMins": 300, "resetsAt": reset}}})
        elif method in ("thread/start", "thread/resume"):
            assert request["params"]["approvalPolicy"] == "on-request"
            assert request["params"]["approvalsReviewer"] == "user"
            reply(request, {"model": "gpt-6-sol", "approvalPolicy": "on-request", "approvalsReviewer": "user",
                            "thread": {"id": "fixture-thread"}})
        elif method == "turn/start":
            assert request["params"]["approvalPolicy"] == "on-request"
            reply(request, {"turn": {"id": "fixture-turn"}})
            event("turn/started", turn={"id": "fixture-turn"})
            emit({"id": "fixture-approval", "method": "item/commandExecution/requestApproval", "params": {
                "threadId": "fixture-thread", "turnId": "fixture-turn", "itemId": "fixture-command",
                "command": "go test ./... -count=1", "cwd": str(Path.cwd()),
                "reason": "The Go build cache requires additional access.",
            }})


def setup(root):
    repo, state = root/"repo", root/"state"
    repo.mkdir(parents=True)
    subprocess.run(["git", "init", "-q", str(repo)], check=True)
    subprocess.run(["git", "-C", str(repo), "-c", "user.name=Fixture",
                    "-c", "user.email=fixture@example.invalid", "commit", "-q", "--allow-empty", "-m", "fixture"], check=True)
    adapter = root/"codex-approval"
    adapter.write_text(f"#!/bin/sh\nexec {shlex.quote(sys.executable)} {shlex.quote(str(Path(__file__).resolve()))} --fixture \"$@\"\n")
    adapter.chmod(0o700)
    config = root/"config.yaml"
    config.write_text(f"""execution_mode: direct
approval_policy: on-request
context_bytes: 16000
providers:
  codex: {{kind: codex, command: {adapter}, transport: app-server}}
workflow:
  - {{role: implementer, provider: codex}}
  - {{role: tester, provider: local}}
checks:
  - [grep, -qx, KAPELL_SMOKE_OK, marker.txt]
""")
    return repo, state, config


def run(binary, output):
    output.mkdir(parents=True, exist_ok=True)
    with tempfile.TemporaryDirectory(prefix="kapell-approval-") as directory:
        for mode, keys, expected in (("allow", "1\r", "accept"), ("session", "2\r", "acceptForSession"),
                                     ("deny", "\r", "decline"), ("cancel", "4\r", "cancel")):
            repo, state, config = setup(Path(directory)/mode)
            term = Terminal(binary, repo, state, config, cols=120, rows=40)
            try:
                term.expect("Enter send")
                term.paste("Create marker.txt containing KAPELL_SMOKE_OK.")
                term.expect("Create marker.txt")
                term.send("\r")
                elapsed = term.expect("Permission required", timeout=15)
                term.expect("go test ./... -count=1")
                term.expect("❯ 3. Deny and let the agent continue")
                pending = saved_task(state)
                assert pending["message"] == "Waiting for permission decision"
                assert not any("approval decision" in e["message"] for e in pending["events"])
                if mode == "allow":
                    term.snapshot(output, "permission-card", "Permission required")
                    term.paste("1")
                    term.expect("❯ 3. Deny and let the agent continue")
                term.send(keys)
                term.expect("Cancelled" if mode == "cancel" else "Execution completed", timeout=20)
                task = saved_task(state)
                assert any(f"approval decision · {expected}" in event["message"] for event in task["events"]), task["events"]
                assert (Path(task["worktree"])/"approved-extra.txt").exists() == (mode in ("allow", "session"))
                assert task["state"] == ("cancelled" if mode == "cancel" else "completed")
                print(f"{mode}: approval card {elapsed:.1f} ms, decision and task state recorded", flush=True)
            finally:
                term.close()
    print("Approval prompt, exact decision, deny fallback, cancel and audit passed")


if __name__ == "__main__":
    if "--fixture" in sys.argv:
        fixture()
    else:
        run(Path(sys.argv[1]).resolve(), Path(sys.argv[2]).resolve())

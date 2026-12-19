#!/usr/bin/env python3
"""Measure a real Kapell PTY with an isolated, long-running Codex fixture."""
import argparse
import errno
import fcntl
import json
import os
from pathlib import Path
import pty
import select
import signal
import shlex
import subprocess
import sys
import tempfile
import termios
import time
import struct


def fixture():
    def emit(msg):
        print(json.dumps(msg), flush=True)

    if "login" in sys.argv:
        print("Logged in using ChatGPT")
    elif "app-server" in sys.argv:
        model = {"id": "gpt-6-sol", "model": "gpt-6-sol", "isDefault": True,
                 "supportedReasoningEfforts": [{"reasoningEffort": "medium"}]}
        reset = int(time.time()) + 3600
        limits = {"primary": {"usedPercent": 22, "windowDurationMins": 300, "resetsAt": reset},
                  "secondary": {"usedPercent": 58, "windowDurationMins": 10080, "resetsAt": reset}}
        for line in sys.stdin:
            req = json.loads(line)
            if "id" not in req:
                continue
            result = {"model/list": {"data": [model]},
                      "account/rateLimits/read": {"rateLimits": limits}}
            emit({"id": req["id"], "result": result.get(req["method"], {})})
    elif "exec" in sys.argv:
        sys.stdin.read()
        emit({"type": "thread.started", "thread_id": "mock-thread"})
        emit({"type": "turn.started"})
        sys.stderr.write("stderr fixture\n" * 16000)
        sys.stderr.flush()
        mode = Path(sys.argv[sys.argv.index("--fixture") + 1]).name
        retry_flag = Path(sys.argv[sys.argv.index("--fixture") + 1]).with_suffix(".retry")
        first_retry = mode == "codex-retry" and not retry_flag.exists()
        if first_retry:
            retry_flag.touch()
        Path("marker.txt").write_text("partial work\n" if first_retry else "KAPELL_SMOKE_OK\n")
        time.sleep(2)
        Path(sys.argv[sys.argv.index("--fixture") + 1]).with_suffix(".event-time").write_text(str(time.monotonic_ns()))
        emit({"type": "item.started", "item": {"type": "command_execution", "command": "Inspect fixture worktree"}})
        if first_retry:
            emit({"type": "turn.failed", "error": {"message": "fixture runtime stopped"}})
            sys.exit(1)
        if mode == "codex-success" or mode == "codex-retry":
            time.sleep(5)
            emit({"type": "item.completed", "item": {"type": "command_execution", "command": "Inspect fixture worktree"}})
            emit({"type": "item.started", "item": {"type": "command_execution", "command": "List fixture files"}})
            emit({"type": "item.completed", "item": {"type": "command_execution", "command": "List fixture files"}})
            emit({"type": "item.completed", "item": {"type": "agent_message", "phase": "commentary", "text": "The fixture is ready for verification."}})
            emit({"type": "item.started", "item": {"type": "file_change", "changes": [{"path": "marker.txt"}]}})
            emit({"type": "item.completed", "item": {"type": "file_change", "changes": [{"path": "marker.txt"}]}})
            emit({"type": "item.completed", "item": {"type": "agent_message",
                "text": "## Implementation\n- Created **marker.txt**.\n\n| Check | Result |\n| --- | --- |\n| Content | Ready for local verification |\n\n```text\nKAPELL_SMOKE_OK\n```"}})
            emit({"type": "turn.completed", "usage": {"input_tokens": 12400, "output_tokens": 2800}})
        elif mode == "codex-interrupt":
            time.sleep(2)
            emit({"type": "turn.failed", "error": {"message": "usage limit reached"}})
            sys.exit(1)
        else:
            time.sleep(600)


def run(binary, recording, duration):
    with tempfile.TemporaryDirectory(prefix="kapell-activity-") as root:
        base = Path(root)
        state, repo = base / "state", base / "repo"
        repo.mkdir()
        subprocess.run(["git", "init", "-q"], cwd=repo, check=True)
        subprocess.run(["git", "-c", "user.name=Fixture", "-c", "user.email=fixture@example.invalid",
                        "commit", "-q", "--allow-empty", "-m", "Fixture"], cwd=repo, check=True)
        runtime = base / "codex-fixture"
        runtime.write_text(f'#!/bin/sh\nexec {shlex.quote(sys.executable)} {shlex.quote(str(Path(__file__).resolve()))} --fixture "$0" "$@"\n')
        runtime.chmod(0o700)
        config = base / "config.yaml"
        config.write_text(f"""execution_mode: direct
context_bytes: 16000
providers:
  codex: {{kind: codex, command: {runtime}, transport: exec}}
workflow:
  - {{role: implementer, provider: codex}}
  - {{role: tester, provider: local}}
checks:
  - [grep, -qx, KAPELL_SMOKE_OK, marker.txt]
""")
        pid, fd = pty.fork()
        if pid == 0:
            os.chdir(repo)
            os.environ.update(TERM="xterm-256color", NO_COLOR="1")
            os.execv(binary, [binary, "--state-dir", str(state), "--config", str(config)])

        capture = bytearray()

        def resize(width, height):
            fcntl.ioctl(fd, termios.TIOCSWINSZ, struct.pack("HHHH", height, width, 0, 0))

        def expect(needle, timeout=15):
            offset = len(capture)
            start = time.monotonic()
            deadline = start + timeout
            while needle not in capture[offset:]:
                left = deadline - time.monotonic()
                if left <= 0 or not select.select([fd], [], [], max(0, left))[0]:
                    raise AssertionError(f"missing {needle!r}")
                capture.extend(os.read(fd, 65536))
            return (time.monotonic() - start) * 1000

        def send(data):
            os.write(fd, data)

        def exit_tui():
            send(b"\x03")
            end = time.monotonic() + 10
            while time.monotonic() < end and select.select([fd], [], [], max(0, end-time.monotonic()))[0]:
                try:
                    capture.extend(os.read(fd, 65536))
                except OSError as exc:
                    if exc.errno != errno.EIO:
                        raise
                    break
            assert os.waitpid(pid, os.WNOHANG) == (pid, 0), "Kapell did not exit cleanly"

        try:
            resize(135, 45)
            expect(b"Enter send")
            request = b"Create marker.txt containing KAPELL_SMOKE_OK.\n" + b"Keep the edit isolated.\n" * 70 + b"End of request."
            send(b"\x1b[200~" + request + b"\x1b[201~")
            expect(f"[{len(request.decode())} chars]".encode())
            send(b"\r")
            expect(b"Enter waits for current task")
            expect(b"Shell command")
            event_ns = int(runtime.with_suffix(".event-time").read_text())
            print(f"Runtime event to PTY {(time.monotonic_ns() - event_ns) / 1e6:.1f} ms", flush=True)
            assert b"5h 78%" in capture and b"Week 42%" in capture
            recording.with_suffix(".running.ansi").write_bytes(capture)
            send(b"\x10")
            print(f"Palette latency {expect(b'Keyboard shortcuts'):.1f} ms", flush=True)
            send(b"request\r")
            expect(b"Keep the edit isolated.")
            send(b"\x1b[6~\x1b[6~")
            expect(b"End of request.")
            send(b"\x1b[5~")
            expect(b"Keep the edit isolated.")
            send(b"\x1b")
            time.sleep(.15)
            resize(110, 36)
            expect(b"Elapsed")
            send(b"\x10")
            expect(b"Keyboard shortcuts")
            send(b"usage\r")
            expect(b"Provider quota remaining")
            recording.with_suffix(".usage.ansi").write_bytes(capture)
            send(b"\x1b")
            expect(b"No recent activity", 40)
            elapsed = time.monotonic() - event_ns / 1e9
            until = time.monotonic() + max(0, duration-elapsed)
            while time.monotonic() < until:
                expect(b"Elapsed", 3)
            print(f"Observed active for {time.monotonic() - event_ns / 1e9:.1f} s", flush=True)
            send(b"\x03")
            print(f"Cancellation reaction {expect(b'Cancel'):.1f} ms", flush=True)
            if b"Cancelled" not in capture[-5000:]:
                expect(b"Cancelled")
            artifacts = list(state.glob("worktrees/*/marker.txt"))
            assert len(artifacts) == 1 and artifacts[0].read_text() == "KAPELL_SMOKE_OK\n"
            exit_tui()
            drafts = list(state.glob("drafts/*.txt"))
            assert len(drafts) == 1 and drafts[0].read_text() == ""
        finally:
            recording.write_bytes(capture)
            try:
                os.kill(pid, signal.SIGKILL)
                os.waitpid(pid, 0)
            except ProcessLookupError:
                pass
            os.close(fd)


if __name__ == "__main__":
    if "--fixture" in sys.argv:
        fixture()
    else:
        parser = argparse.ArgumentParser(description=__doc__)
        parser.add_argument("binary", type=Path)
        parser.add_argument("recording", type=Path)
        parser.add_argument("--duration", type=int, default=300)
        args = parser.parse_args()
        run(args.binary.resolve(), args.recording, args.duration)

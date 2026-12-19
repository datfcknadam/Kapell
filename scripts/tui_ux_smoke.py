#!/usr/bin/env python3
"""Exercise real Kapell PTYs with isolated provider fixtures and capture rendered frames.

Pillow is optional: without it, the same assertions and ANSI recordings run.
"""
import argparse
import errno
import fcntl
import json
import os
from pathlib import Path
import pty
import re
import select
import shlex
import shutil
import signal
import sqlite3
import struct
import subprocess
import sys
import tempfile
import termios
import time
import unicodedata

ANSI = re.compile(r"\x1b\][^\x07]*?(?:\x07|\x1b\\)|\x1b\[[0-?]*[ -/]*[@-~]|\x1b.|[^\x1b]", re.S)


class Screen:
    """Replay the cursor and SGR sequences emitted by Bubble Tea."""
    def __init__(self, data, cols, rows, light=False):
        self.cols, self.rows = cols, rows
        self.bg, self.fg = ("#fafafa", "#202124") if light else ("#191d27", "#e5e7eb")
        self.cells = [[(" ", self.fg, self.bg, False)] * cols for _ in range(rows)]
        self.row = self.col = 0
        fg, bg, bold, reverse = self.fg, self.bg, False, False
        for match in ANSI.finditer(data.decode("utf-8", "replace")):
            token = match.group()
            if token.startswith("\x1b]"):
                continue
            if token.startswith("\x1b["):
                code, params = token[-1], token[2:-1]
                if params.startswith(("?", ">", "=")):
                    continue
                try:
                    values = [int(x or "0") for x in params.split(";")]
                except ValueError:
                    continue
                n = values[0] or 1
                if code in "Hf":
                    self.row = min(rows-1, n-1)
                    self.col = min(cols-1, (values[1] or 1)-1 if len(values)>1 else 0)
                elif code == "A":
                    self.row = max(0, self.row-n)
                elif code == "B":
                    self.row = min(rows-1, self.row+n)
                elif code == "C":
                    self.col = min(cols-1, self.col+n)
                elif code == "D":
                    self.col = max(0, self.col-n)
                elif code == "G":
                    self.col = min(cols-1, n-1)
                elif code == "K":
                    start, end = (0, cols) if values[0] == 2 else ((0, self.col+1) if values[0] == 1 else (self.col, cols))
                    self.cells[self.row][start:end] = [(" ", self.fg, self.bg, False)] * (end-start)
                elif code == "J" and values[0] == 2:
                    self.cells = [[(" ", self.fg, self.bg, False)] * cols for _ in range(rows)]
                elif code == "m":
                    i = 0
                    while i < len(values):
                        v = values[i]
                        if v == 0:
                            fg, bg, bold, reverse = self.fg, self.bg, False, False
                        elif v == 1:
                            bold = True
                        elif v == 22:
                            bold = False
                        elif v == 7:
                            reverse = True
                        elif v == 27:
                            reverse = False
                        elif v == 39:
                            fg = self.fg
                        elif v == 49:
                            bg = self.bg
                        elif v in (38, 48) and i+4 < len(values) and values[i+1] == 2:
                            color = "#%02x%02x%02x" % tuple(values[i+2:i+5])
                            if v == 38:
                                fg = color
                            else:
                                bg = color
                            i += 4
                        elif v in (38, 48) and i+2 < len(values) and values[i+1] == 5:
                            color = self.color256(values[i+2])
                            if v == 38:
                                fg = color
                            else:
                                bg = color
                            i += 2
                        i += 1
                continue
            if token == "\r":
                self.col = 0
            elif token == "\n":
                self.row = min(rows-1, self.row+1)
            elif token == "\b":
                self.col = max(0, self.col-1)
            elif len(token) == 1 and ord(token) >= 32 and self.col < cols:
                color, background = (bg, fg) if reverse else (fg, bg)
                self.cells[self.row][self.col] = (token, color, background, bold)
                self.col += 2 if unicodedata.east_asian_width(token) in "WF" else 1

    @staticmethod
    def color256(n):
        if 16 <= n <= 231:
            n -= 16
            steps = (0, 95, 135, 175, 215, 255)
            return "#%02x%02x%02x" % (steps[n//36], steps[n//6%6], steps[n%6])
        if n >= 232:
            return "#%02x%02x%02x" % ((8+(n-232)*10,)*3)
        return ("#000000", "#cc3333", "#33cc66", "#dbb84a", "#5080db", "#a879d8", "#33b5c2", "#dddddd",
                "#555555", "#f87171", "#4ade80", "#fbbf24", "#93c5fd", "#a78bfa", "#67e8f9", "#ffffff")[n]

    def text(self):
        return "\n".join("".join(c[0] for c in row).rstrip() for row in self.cells)

    def save(self, path):
        path.with_suffix(".txt").write_text(self.text()+"\n")
        try:
            from PIL import Image, ImageDraw, ImageFont
        except ImportError:
            return
        font_path = "/System/Library/Fonts/Menlo.ttc"
        font = ImageFont.truetype(font_path, 15)
        bold = ImageFont.truetype(font_path, 15, index=1)
        cw, lh, pad = round(font.getlength("M")), 22, 16
        im = Image.new("RGB", (self.cols*cw+pad*2, self.rows*lh+pad*2), self.bg)
        draw = ImageDraw.Draw(im)
        for y, row in enumerate(self.cells):
            for x, (char, fg, bg, strong) in enumerate(row):
                px, py = pad+x*cw, pad+y*lh
                if bg != self.bg:
                    draw.rectangle((px, py, px+cw-1, py+lh-1), fill=bg)
                if char != " ":
                    draw.text((px, py+2), char, fill=fg, font=bold if strong else font)
        im.save(path.with_suffix(".png"))


class Terminal:
    def __init__(self, binary, repo, state, config, cols=120, rows=40, light=False, no_color=False):
        self.cols, self.rows, self.light = cols, rows, light
        self.capture = bytearray()
        self.frame_start = 0
        self.replied = False
        self.pid, self.fd = pty.fork()
        if self.pid == 0:
            os.chdir(repo)
            os.environ.update(TERM="xterm-256color", COLORTERM="truecolor")
            os.environ.pop("NO_COLOR", None)
            if no_color:
                os.environ["NO_COLOR"] = "1"
            os.execv(binary, [str(binary), "--state-dir", str(state), "--config", str(config)])
        self.resize(cols, rows)

    def send(self, value):
        os.write(self.fd, value.encode() if isinstance(value, str) else value)

    def resize(self, cols, rows):
        self.cols, self.rows = cols, rows
        fcntl.ioctl(self.fd, termios.TIOCSWINSZ, struct.pack("HHHH", rows, cols, 0, 0))

    def pump(self, seconds=.1):
        if select.select([self.fd], [], [], seconds)[0]:
            try:
                self.capture.extend(os.read(self.fd, 65536))
            except OSError as err:
                if err.errno != errno.EIO:
                    raise
                return False
            if not self.replied and b"\x1b[6n" in self.capture and b"11;?" in self.capture:
                rgb = "fafa/fafa/fafa" if self.light else "1919/1d1d/2727"
                self.send(f"\x1b]11;rgb:{rgb}\x1b\\\x1b[1;1R")
                self.replied = True
        return True

    def screen(self):
        # ClearScreen gives a complete, standalone frame for the current geometry.
        start = max(self.frame_start, self.capture.rfind(b"\x1b[2J"))
        return Screen(self.capture[start:], self.cols, self.rows, self.light)

    def expect(self, needle, timeout=15):
        start = time.monotonic()
        while time.monotonic()-start < timeout:
            self.pump()
            if needle in self.screen().text():
                return (time.monotonic()-start)*1000
        raise AssertionError(f"Missing {needle!r}:\n{self.screen().text()}")

    def snapshot(self, directory, name, needle):
        self.frame_start = len(self.capture)
        self.send(b"\x0c")
        self.expect(needle)
        self.expect("Tokens ↑")
        self.pump(.15)
        frame = self.screen()
        # A late resize redraw can arrive in more than one PTY read.
        deadline = time.monotonic() + 3
        while (needle not in frame.text() or "Tokens ↑" not in frame.text()) and time.monotonic() < deadline:
            self.pump(.15)
            frame = self.screen()
        assert needle in frame.text(), frame.text()
        assert "Tokens ↑" in frame.text(), frame.text()
        assert "[38;" not in frame.text() and "[0m" not in frame.text(), frame.text()
        path = directory/name
        frame.save(path)
        path.with_suffix(".ansi").write_bytes(self.capture[max(self.frame_start, self.capture.rfind(b"\x1b[2J")):])

    def command(self, name):
        self.send(b"\x10")
        self.expect("Navigate")
        self.send(name.removeprefix("/")+"\r")

    def paste(self, value):
        self.send("\x1b[200~"+value+"\x1b[201~")

    def close(self):
        try:
            self.send(b"\x03")
            end = time.monotonic()+5
            while time.monotonic()<end:
                self.pump(.1)
                if os.waitpid(self.pid, os.WNOHANG)[0]:
                    return
            self.send(b"\x03")
            end = time.monotonic()+5
            while time.monotonic()<end:
                self.pump(.1)
                if os.waitpid(self.pid, os.WNOHANG)[0]:
                    return
            raise AssertionError("TUI did not exit")
        finally:
            try:
                os.kill(self.pid, signal.SIGKILL)
                os.waitpid(self.pid, 0)
            except (ProcessLookupError, ChildProcessError):
                pass
            os.close(self.fd)


def repo_fixture(root, mode):
    repo, state = root/"Kapell-fixture", root/"state"
    repo.mkdir(parents=True)
    subprocess.run(["git","init","-q"],cwd=repo,check=True)
    subprocess.run(["git","-c","user.name=Fixture","-c","user.email=fixture@example.invalid","commit","-q","--allow-empty","-m","fixture"],cwd=repo,check=True)
    runtime = root/mode
    fixture = Path(__file__).with_name("tui_activity_smoke.py").resolve()
    runtime.write_text(f"#!/bin/sh\nexec {shlex.quote(sys.executable)} {shlex.quote(str(fixture))} --fixture \"$0\" \"$@\"\n")
    runtime.chmod(0o700)
    config = root/"config.yaml"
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
    return repo, state, config


def saved_task(state):
    with sqlite3.connect(state/"state.db") as db:
        return json.loads(db.execute("SELECT payload FROM tasks ORDER BY rowid DESC LIMIT 1").fetchone()[0])


def run(binary, output):
    output.mkdir(parents=True,exist_ok=True)
    with tempfile.TemporaryDirectory(prefix="kapell-ux-") as tmp:
        base=Path(tmp)
        repo,state,config=repo_fixture(base/"success","codex-success")
        term=Terminal(binary,repo,state,config)
        try:
            print(f"Startup frame {term.expect('Enter send'):.0f} ms",flush=True)
            term.snapshot(output,"01-first-launch","Describe your next task")
            term.send("/us")
            term.expect("/usage")
            term.snapshot(output,"02-command-palette","/usage")
            term.send("\t\r")
            term.expect("Provider quota remaining")
            term.snapshot(output,"03-limits","Provider quota remaining")
            term.send("\x1b")
            term.expect("Start a conversation")
            term.command("/config")
            term.expect("Time limit (seconds)")
            term.snapshot(output,"03a-settings","Settings · new conversations")
            term.send("\r\x151800\r\x13")
            term.expect("Settings saved")
            assert "max_seconds: 1800" in config.read_text()
            request="Create marker.txt containing KAPELL_SMOKE_OK.\n"+"Keep the edit isolated.\n"*70+"End of request."
            term.paste(request)
            term.expect(f"[{len(request)} chars]")
            term.send("\r")
            term.expect("Shell command")
            term.snapshot(output,"04-active-long-request","End of request.")
            term.send("\x1b[<64;10;12M"*4)
            term.expect("History ")
            term.send("\x1b[1;5H")
            term.expect("Create marker.txt containing KAPELL_SMOKE_OK.")
            term.send("\x1b[1;5F")
            term.expect("End of request.")
            term.resize(100,30)
            term.snapshot(output,"active-100x30","Shell command")
            term.resize(120,40)
            term.snapshot(output,"active-120x40","Shell command")
            term.command("/request")
            term.expect("Keep the edit isolated.")
            term.snapshot(output,"05-full-request","Keep the edit isolated.")
            term.send("\x1b[6~\x1b[6~")
            term.expect("End of request.")
            term.send("\x1b")
            term.expect("Execution completed",timeout=30)
            term.expect("+1 / -0 lines")
            term.snapshot(output,"06-completion","Execution completed")
            assert "Checks passed" in term.screen().text()
            assert "+1 / -0 lines" in term.screen().text(),term.screen().text()
            task = saved_task(state)
            assert task["turns"][0]["objective"]==request
            assert any(event.get("text") == "The fixture is ready for verification." for event in task["events"])
            assert any("Inspect fixture worktree" in event["message"] for event in task["events"])
            term.send("\x07")
            term.expect("▸ 2 shell commands")
            term.expect("Operations ·")
            term.snapshot(output,"06a-operations-collapsed","▸ 2 shell commands")
            term.send("\r")
            term.expect("▾ 2 shell commands")
            term.expect("List fixture files")
            term.snapshot(output,"06b-operations-expanded","List fixture files")
            term.send("\r")
            term.expect("▸ 2 shell commands")
            term.send("\x1b\x1b[1;5F")
            term.expect("Execution completed")
            for cols,rows in ((80,24),(100,30),(120,40),(160,50),(200,60)):
                term.resize(cols,rows)
                term.snapshot(output,f"size-{cols}x{rows}","Describe your next task")
                assert "Tokens" in term.screen().text()
        finally:
            term.close()
        repo,state,config=repo_fixture(base/"interrupt","codex-interrupt")
        term=Terminal(binary,repo,state,config)
        try:
            term.expect("Enter send")
            term.paste(request)
            term.send("\r")
            term.expect("Execution interrupted",timeout=30)
            term.snapshot(output,"07-interrupted","Execution interrupted")
            term.send("\r")
            term.expect("New file")
            term.command("/resume")
            term.expect("Execution interrupted")
            term.send("\x1b[B\r")
            term.expect("Local verification passed",timeout=20)
            term.snapshot(output,"08-partial-verification","Local verification passed")
            assert saved_task(state)["attempts"][0]["status"]=="interrupted_write"
            term.command("/limits")
            term.expect("Settings · current conversation")
            term.snapshot(output,"08a-task-limits","Time limit (seconds)")
            term.send("\r\x153600\r\x13")
            term.expect("Settings saved")
            assert saved_task(state)["config"]["resources"]["max_seconds"]==3600
            assert saved_task(state)["attempts"][0]["status"]=="interrupted_write"
            term.command("/resume")
            term.expect("Accept partial result")
            term.send("\x1b[B\r")
            term.expect("Enter confirm")
            term.snapshot(output,"09-confirm-accept","Enter confirm")
            term.send("\r")
            term.expect("Execution completed",timeout=30)
            assert saved_task(state)["attempts"][0]["status"]=="accepted"
        finally:
            term.close()
        for mode,action,downs,expected in (("codex-retry","Retry interrupted stage",3,"Execution completed"),
                                             ("codex-interrupt","Cancel task",4,"Execution cancelled")):
            repo,state,config=repo_fixture(base/action.replace(" ","-"),mode)
            term=Terminal(binary,repo,state,config)
            try:
                term.expect("Enter send")
                term.paste(request)
                term.send("\r")
                term.expect("Execution interrupted",timeout=30)
                term.send("\x1b[B"*downs+"\r")
                term.expect("Enter confirm")
                assert saved_task(state)["attempts"][0]["status"]=="interrupted_write"
                term.send("\r")
                term.expect(expected,timeout=30)
                task=saved_task(state)
                assert task["state"]==("completed" if mode=="codex-retry" else "cancelled"),task["state"]
                assert Path(task["worktree"],"marker.txt").read_text()=="KAPELL_SMOKE_OK\n"
                if mode=="codex-retry":
                    assert task["attempts"][0]["status"]=="retry_authorized"
            finally:
                term.close()
        repo,state,config=repo_fixture(base/"error","codex-success")
        term=Terminal(binary,repo,state,config.with_name("missing.yaml"),cols=100,rows=30,light=True)
        try:
            term.expect("Enter send")
            term.paste("Preserve my rejected draft: тест")
            term.send("\r")
            term.expect("Request not submitted")
            term.snapshot(output,"10-error-light","Request not submitted")
            assert "Preserve my rejected draft: тест" in term.screen().text()
        finally:
            term.close()
        assert next((state/"drafts").glob("*.txt")).read_text()=="Preserve my rejected draft: тест"
        repo,state,config=repo_fixture(base/"failed-conversation","codex-success")
        local_config="""execution_mode: local
context_bytes: 16000
routing:
  classifier:
    mode: off
providers:
  mock: {kind: mock}
workflow:
  - {role: tester, provider: local}
checks:
  - [sh, -c, 'exit 1']
"""
        config.write_text(local_config)
        long_draft="## Proposed roadmap\n"+"строка длинного текста\n"*300+"draft-end-marker"
        term=Terminal(binary,repo,state,config)
        try:
            term.expect("Enter send")
            term.paste("Run configured checks")
            term.send("\r")
            term.expect("Execution failed")
            failed_id=saved_task(state)["id"]
            term.paste(long_draft)
            term.expect(f"[{len(long_draft)} chars]")
        finally:
            term.close()
        draft_path=next((state/"drafts").glob("*.txt"))
        assert draft_path.read_text()==long_draft
        config.write_text(local_config.replace("[sh, -c, 'exit 1']","[git, diff, --check]"))
        term=Terminal(binary,repo,state,config)
        try:
            term.expect("Enter new conversation")
            term.expect("draft-end-marker")
            term.send("\x01")
            term.expect("Draft selected")
            term.snapshot(output,"10a-draft-selected","Draft selected")
            term.send("\x7f")
            print(f"Select all + Backspace cleared multiline draft in {term.expect('Describe your next task'):.1f} ms",flush=True)
        finally:
            term.close()
        assert draft_path.read_text()==""
        term=Terminal(binary,repo,state,config)
        try:
            term.expect("Describe your next task")
            term.paste(long_draft)
            term.expect(f"[{len(long_draft)} chars]")
            term.send("\x15")
            print(f"Ctrl+U cleared multiline draft in {term.expect('Describe your next task'):.1f} ms",flush=True)
            term.paste("Run configured checks")
            term.send("\r")
            term.expect("Execution completed",timeout=30)
            new_task=saved_task(state)
            assert new_task["id"]!=failed_id and len(new_task["turns"])==1
            with sqlite3.connect(state/"state.db") as db:
                previous=json.loads(db.execute("SELECT payload FROM tasks WHERE id=?",(failed_id,)).fetchone()[0])
            assert previous["state"]=="failed"
            term.snapshot(output,"10b-new-after-failure","Execution completed")
        finally:
            term.close()
        assert draft_path.read_text()==""
        repo,state,config=repo_fixture(base/"no-color","codex-success")
        term=Terminal(binary,repo,state,config,no_color=True,cols=80,rows=24)
        try:
            term.expect("Enter send")
            term.snapshot(output,"11-no-color","Describe your next task")
            assert b"\x1b[38;" not in term.capture and b"\x1b[48;" not in term.capture
        finally:
            term.close()
        if sys.platform == "darwin":
            repo,state,config=repo_fixture(base/"workspace-selection","codex-success")
            branch=repo.parent/"next worktree"
            subprocess.run(["git","-C",str(repo),"worktree","add","-b","next",str(branch)],check=True,stdout=subprocess.DEVNULL,stderr=subprocess.DEVNULL)
            tools=repo.parent/"tools"
            tools.mkdir()
            copied=tools/"clipboard.txt"
            (tools/"pbcopy").write_text(f"#!/bin/sh\ncat > {shlex.quote(str(copied))}\n")
            (tools/"pbcopy").chmod(0o700)
            git=shutil.which("git")
            (tools/"git").write_text(f'#!/bin/sh\ncase " $* " in *" rev-parse --verify HEAD "*) sleep 1;; esac\nexec {shlex.quote(git)} "$@"\n')
            (tools/"git").chmod(0o700)
            previous_path=os.environ["PATH"]
            try:
                os.environ["PATH"]=str(tools)+os.pathsep+previous_path
                term=Terminal(binary,repo,state,config)
            finally:
                os.environ["PATH"]=previous_path
            try:
                term.expect("Source Git worktree")
                term.send("\x1b[B")
                term.expect("❯ next@")
                term.send("\r")
                term.expect("next@")
                term.expect("Start a conversation")
                frame=term.screen().text().splitlines()
                phrase="Start a conversation"
                row=next(i for i,s in enumerate(frame) if phrase in s)
                col=frame[row].index(phrase)+1
                term.send(f"\x1b[<0;{col};{row+1}M\x1b[<32;{col+len(phrase)-1};{row+1}M\x1b[<0;{col+len(phrase)-1};{row+1}m")
                deadline=time.monotonic()+3
                while not copied.exists() and time.monotonic()<deadline:
                    term.pump()
                assert copied.read_text()==phrase, "mouse selection did not copy visible text"
                request="Create marker.txt containing KAPELL_SMOKE_OK.\n"+"Keep the edit isolated.\n"*70+"End of request."
                term.paste(request)
                term.expect(f"[{len(request)} chars]")
                term.send("\r")
                latency=term.expect("Submitting request…",timeout=1)
                term.expect("Describe your next task…",timeout=1)
                print(f"Enter to pending history {latency:.1f} ms; mouse copy and branch selection passed",flush=True)
                term.expect("Execution completed",timeout=30)
                task=saved_task(state)
                assert Path(task["repo"])==branch.resolve()
                assert task["revision"]==subprocess.check_output(["git","-C",str(branch),"rev-parse","HEAD"],text=True).strip()
                term.send("\x1b[1;5H")
                term.expect("Create marker.txt containing KAPELL_SMOKE_OK.")
                frame=term.screen().text().splitlines()
                first=request.splitlines()[0]
                row=next(i for i,s in enumerate(frame) if first in s)
                col=frame[row].index(first)+1
                term.send(f"\x1b[<0;{col};{row+1}M")
                term.send("\x1b[<65;40;12M"*20)
                term.expect("End of request.")
                frame=term.screen().text().splitlines()
                last=request.splitlines()[-1]
                row=next(i for i,s in enumerate(frame) if last in s)
                col=frame[row].index(last)+len(last)
                term.send(f"\x1b[<32;{col};{row+1}M\x1b[<0;{col};{row+1}m")
                deadline=time.monotonic()+3
                while copied.read_text()!=request and time.monotonic()<deadline:
                    term.pump()
                assert copied.read_text()==request, f"scroll selection changed text: {copied.read_text()[:100]!r}"
                print("Mouse selection across history pages passed",flush=True)
                term.send("\x1b")
            finally:
                term.close()
    print("PTY settings, task limits, mouse and keyboard history, preserved agent messages, completion, recovery, cancellation, rejected draft, monochrome and five layouts passed")


if __name__=="__main__":
    parser=argparse.ArgumentParser(description=__doc__)
    parser.add_argument("binary",type=Path)
    parser.add_argument("output",type=Path)
    args=parser.parse_args()
    run(args.binary.resolve(),args.output.resolve())

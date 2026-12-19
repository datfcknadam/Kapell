"""Exercise a built Kapell binary through a real terminal and retain the recording."""
import errno
import fcntl
import os
from pathlib import Path
import pty
import select
import signal
import struct
import sys
import tempfile
import termios
import time

binary, recording = sys.argv[1:]
with tempfile.TemporaryDirectory(prefix="kapell-tui-") as state:
    pid, fd = pty.fork()
    if pid == 0:
        os.environ.update(TERM="xterm-256color", NO_COLOR="1")
        os.execv(binary, [binary, "--state-dir", state, "tui", "--repo", os.getcwd()])
    capture = bytearray()

    def resize(columns, rows):
        fcntl.ioctl(fd, termios.TIOCSWINSZ, struct.pack("HHHH", rows, columns, 0, 0))

    def wait_for(needle, start=0):
        deadline = time.monotonic() + 8
        while needle not in capture[start:]:
            left = deadline - time.monotonic()
            if left <= 0 or not select.select([fd], [], [], max(0, left))[0]:
                raise AssertionError(f"missing {needle!r}")
            capture.extend(os.read(fd, 65536))

    try:
        resize(80, 24)
        started = time.monotonic()
        wait_for(b"Enter send")
        print(f"First composer frame: {(time.monotonic() - started)*1000:.0f} ms")
        for columns, rows in [(100, 30), (120, 40), (160, 50), (80, 24)]:
            resize(columns, rows)
        paste = "/exit\nUnicode: тест\n" + "\n" * 2048 + "paste-end-marker"
        marker = f"[{len(paste)} chars]".encode()
        os.write(fd, b"\x1b[200~" + paste.encode() + b"\x1b[201~")
        wait_for(marker)
        previous = len(capture)
        second_paste = "x" * 1200
        os.write(fd, b" \x1b[200~" + second_paste.encode() + b"\x1b[201~")
        wait_for(f"[{len(second_paste)} chars]".encode(), previous)
        previous = len(capture)
        os.write(fd, b"\x7fafter-delete")
        wait_for(b"after-delete", previous)
        previous = len(capture)
        os.write(fd, b"\x10")
        wait_for(b"Keyboard shortcuts", previous)
        os.write(fd, b"\x1b")
        time.sleep(0.2)
        os.write(fd, b"\x03")
        while select.select([fd], [], [], 2)[0]:
            try:
                chunk = os.read(fd, 65536)
            except OSError as err:
                if err.errno == errno.EIO:
                    break
                raise
            if not chunk:
                break
            capture.extend(chunk)
        _, code = os.waitpid(pid, 0)
        assert code == 0 and b"\x1b[?1049l" in capture
        drafts = list(Path(state).glob("drafts/*.txt"))
        assert len(drafts) == 1
        assert drafts[0].read_text() == paste + " after-delete"
        print("Compact bracketed paste, atomic deletion, Unicode, command palette, draft recovery and terminal restoration passed")
    finally:
        try:
            os.kill(pid, signal.SIGTERM)
        except ProcessLookupError:
            pass
        with open(recording, "wb") as file:
            file.write(capture)
        os.close(fd)

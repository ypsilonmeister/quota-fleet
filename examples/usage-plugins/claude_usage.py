#!/usr/bin/env python3
"""Quota-fleet usage plugin for Claude Code CLI.

Spawns `claude --ax-screen-reader` in a PTY without detaching process groups
(no setsid / pty.fork / start_new_session=True), sends `/usage`, waits for the
Usage panel to finish loading/refreshing in a lightweight stdlib-only virtual
screen buffer, and outputs the quota-fleet plugin contract JSON.
"""
import fcntl
import hashlib
import json
import os
import pty
import re
import select
import shutil
import signal
import struct
import subprocess
import sys
import termios
import time
from datetime import datetime, timedelta, timezone
from typing import Any, Dict, Optional

DEFAULT_TIMEOUT_SEC = 8.0
MONTHS = {
    m: i
    for i, m in enumerate(
        ["Jan", "Feb", "Mar", "Apr", "May", "Jun", "Jul", "Aug", "Sep", "Oct", "Nov", "Dec"],
        1,
    )
}


def resolve_bin(env_name: str, default_rel: str, cmd_name: str) -> str:
    override = os.environ.get(env_name, "").strip()
    if override:
        return os.path.expanduser(override)
    candidate = os.path.expanduser(default_rel)
    if os.path.exists(candidate):
        return candidate
    found = shutil.which(cmd_name)
    return found if found else candidate


def resolve_timeout(env_name: str) -> float:
    for key in (env_name, "USAGE_PLUGIN_TIMEOUT"):
        raw = os.environ.get(key, "").strip()
        if raw:
            try:
                val = float(raw)
                if val > 0:
                    return val
            except ValueError:
                pass
    return DEFAULT_TIMEOUT_SEC


def compute_account_fp(state_dir: str) -> str:
    home = os.environ.get("HOME") or os.path.expanduser("~")
    uid = str(os.getuid())
    sdp = os.path.realpath(state_dir) if os.path.isdir(state_dir) else state_dir
    payload = f"{uid}|{home}|{sdp}".encode("utf-8")
    return hashlib.sha256(payload).hexdigest()[:32]


def terminate_proc(proc: Optional[subprocess.Popen]) -> None:
    if proc is None or proc.poll() is not None:
        return
    try:
        proc.terminate()
    except OSError:
        return
    try:
        proc.wait(timeout=0.5)
        return
    except subprocess.TimeoutExpired:
        pass
    try:
        proc.kill()
    except OSError:
        pass
    try:
        proc.wait(timeout=1.0)
    except Exception:
        pass


class VirtualScreen:
    """Minimal stdlib-only ANSI/VT virtual screen buffer for TUI scraping."""

    def __init__(self, cols: int = 200, rows: int = 60) -> None:
        self.cols = cols
        self.rows = rows
        self.buf = [[" "] * cols for _ in range(rows)]
        self.row = 0
        self.col = 0
        self._state = "text"
        self._esc_buf = ""

    def _scroll_up(self) -> None:
        self.buf.pop(0)
        self.buf.append([" "] * self.cols)

    def _newline(self) -> None:
        if self.row + 1 >= self.rows:
            self._scroll_up()
        else:
            self.row += 1

    def _put_char(self, ch: str) -> None:
        if self.col >= self.cols:
            self.col = 0
            self._newline()
        self.buf[self.row][self.col] = ch
        self.col += 1

    def _handle_csi(self, params_raw: str, final: str) -> None:
        cleaned = params_raw.lstrip("?>=!")
        parts = [int(p) if p.isdigit() else 0 for p in cleaned.split(";")] if cleaned else []

        def p(idx: int, default: int = 1) -> int:
            if idx < len(parts) and parts[idx] > 0:
                return parts[idx]
            return default

        if final == "A":
            self.row = max(0, self.row - p(0, 1))
        elif final == "B":
            self.row = min(self.rows - 1, self.row + p(0, 1))
        elif final == "C":
            self.col = min(self.cols - 1, self.col + p(0, 1))
        elif final == "D":
            self.col = max(0, self.col - p(0, 1))
        elif final == "G":
            self.col = min(self.cols - 1, max(0, p(0, 1) - 1))
        elif final in ("H", "f"):
            self.row = min(self.rows - 1, max(0, p(0, 1) - 1))
            self.col = min(self.cols - 1, max(0, p(1, 1) - 1))
        elif final == "J":
            mode = parts[0] if parts else 0
            if mode in (2, 3):
                self.buf = [[" "] * self.cols for _ in range(self.rows)]
            elif mode == 0:
                for c in range(self.col, self.cols):
                    self.buf[self.row][c] = " "
                for r in range(self.row + 1, self.rows):
                    self.buf[r] = [" "] * self.cols
            elif mode == 1:
                for r in range(0, self.row):
                    self.buf[r] = [" "] * self.cols
                for c in range(0, self.col + 1):
                    self.buf[self.row][c] = " "
        elif final == "K":
            mode = parts[0] if parts else 0
            if mode == 0:
                for c in range(self.col, self.cols):
                    self.buf[self.row][c] = " "
            elif mode == 1:
                for c in range(0, self.col + 1):
                    self.buf[self.row][c] = " "
            elif mode == 2:
                self.buf[self.row] = [" "] * self.cols

    def feed(self, text: str) -> None:
        for ch in text:
            if self._state == "text":
                if ch == "\x1b":
                    self._state = "esc"
                    self._esc_buf = ""
                elif ch == "\r":
                    self.col = 0
                elif ch == "\n":
                    self._newline()
                elif ch == "\b":
                    self.col = max(0, self.col - 1)
                elif ch == "\t":
                    next_stop = ((self.col // 8) + 1) * 8
                    self.col = min(self.cols - 1, next_stop)
                elif ch >= " ":
                    self._put_char(ch)
            elif self._state == "esc":
                if ch == "[":
                    self._state = "csi"
                    self._esc_buf = ""
                elif ch == "]":
                    self._state = "osc"
                    self._esc_buf = ""
                elif ch in ("(", ")", "*", "+"):
                    self._state = "charset"
                else:
                    self._state = "text"
            elif self._state == "charset":
                self._state = "text"
            elif self._state == "csi":
                if "@" <= ch <= "~":
                    self._handle_csi(self._esc_buf, ch)
                    self._state = "text"
                    self._esc_buf = ""
                else:
                    self._esc_buf += ch
            elif self._state == "osc":
                if ch == "\x07":
                    self._state = "text"
                elif ch == "\x1b":
                    self._state = "osc_esc"
            elif self._state == "osc_esc":
                if ch == "\\":
                    self._state = "text"
                else:
                    self._state = "osc"

    def text(self) -> str:
        return "\n".join("".join(row).rstrip() for row in self.buf)


def parse_reset(
    text: Optional[str],
    now: Optional[datetime] = None,
    local_tz: Any = None,
) -> Optional[str]:
    if not text:
        return None
    if local_tz is None:
        local_tz = datetime.now().astimezone().tzinfo
    if now is None:
        now = datetime.now(local_tz)
    t = re.sub(r"\s*\([^)]*\)\s*$", "", text.strip())
    m = re.match(r"(\w{3})\s+(\d{1,2}),\s*(\d{1,2})(?::(\d{2}))?\s*([aApP][mM])", t)
    if m:
        mon = MONTHS.get(m.group(1)[:3].title())
        if mon is None:
            return None
        hh = int(m.group(3)) % 12 + (12 if m.group(5).lower() == "pm" else 0)
        dt = datetime(now.year, mon, int(m.group(2)), hh, int(m.group(4) or 0), tzinfo=local_tz)
        if dt < now - timedelta(days=3):
            dt = dt.replace(year=now.year + 1)
        return dt.astimezone(timezone.utc).strftime("%Y-%m-%dT%H:%M:%SZ")
    m = re.match(r"(\d{1,2})(?::(\d{2}))?\s*([aApP][mM])", t)
    if m:
        hh = int(m.group(1)) % 12 + (12 if m.group(3).lower() == "pm" else 0)
        dt = datetime(now.year, now.month, now.day, hh, int(m.group(2) or 0), tzinfo=local_tz)
        if dt < now - timedelta(hours=1):
            dt += timedelta(days=1)
        return dt.astimezone(timezone.utc).strftime("%Y-%m-%dT%H:%M:%SZ")
    return None


def parse_usage_panel(
    panel: str,
    account_fp: str,
    now: Optional[datetime] = None,
    local_tz: Any = None,
) -> Dict[str, Any]:
    def grab(label: str) -> Optional[tuple[float, Optional[str]]]:
        i = panel.find(label)
        if i < 0:
            return None
        rest = panel[i + len(label) : i + len(label) + 600]
        m = re.search(r"(\d+(?:\.\d+)?)\s*%\s*used", rest)
        if not m:
            return None
        used = float(m.group(1))
        rem = max(0.0, min(100.0, 100.0 - used))
        pct: float = int(rem) if rem.is_integer() else round(rem, 4)
        rm = re.search(r"Resets\s+([^\n]+)", rest)
        reset_at = parse_reset(rm.group(1), now=now, local_tz=local_tz) if rm else None
        return pct, reset_at

    short_g = grab("Current session")
    weekly_g = grab("Current week")
    if weekly_g is None and short_g is None:
        raise ValueError("usage sections not parsed from panel")

    return {
        "weekly_remaining_pct": weekly_g[0] if weekly_g is not None else None,
        "short_remaining_pct": short_g[0] if short_g is not None else None,
        "reset_at": weekly_g[1] if weekly_g is not None else None,
        "short_reset_at": short_g[1] if short_g is not None else None,
        "account_fp": account_fp,
        "granularity": "integer_percent",
    }


def pump(master_fd: int, screen: VirtualScreen, duration_s: float) -> bool:
    got_data = False
    end = time.monotonic() + duration_s
    while time.monotonic() < end:
        wait = max(0.0, min(0.15, end - time.monotonic()))
        r, _, _ = select.select([master_fd], [], [], wait)
        if not r:
            continue
        try:
            data = os.read(master_fd, 65536)
        except OSError:
            break
        if data:
            got_data = True
            screen.feed(data.decode("utf-8", "replace"))
    return got_data


def wait_for(master_fd: int, screen: VirtualScreen, pred: Any, deadline: float) -> bool:
    while time.monotonic() < deadline:
        pump(master_fd, screen, min(0.25, max(0.05, deadline - time.monotonic())))
        if pred(screen.text()):
            return True
    return pred(screen.text())


def main() -> int:
    claude_bin = resolve_bin("CLAUDE_BIN", "~/.local/bin/claude", "claude")
    probe_dir = os.path.expanduser(os.environ.get("CLAUDE_PROBE_DIR", "").strip() or "~/.claude-usage-probe/work")
    os.makedirs(probe_dir, exist_ok=True)
    config_dir = os.path.expanduser(os.environ.get("CLAUDE_CONFIG_DIR", "").strip() or "~/.claude")
    account_fp = compute_account_fp(config_dir)
    timeout = resolve_timeout("CLAUDE_PROBE_TIMEOUT")

    holder: Dict[str, Optional[subprocess.Popen]] = {"proc": None}

    def on_signal(signum: int, _frame: Any) -> None:
        terminate_proc(holder["proc"])
        sys.exit(128 + signum)

    signal.signal(signal.SIGTERM, on_signal)
    signal.signal(signal.SIGHUP, on_signal)

    master_fd, slave_fd = pty.openpty()
    try:
        fcntl.ioctl(slave_fd, termios.TIOCSWINSZ, struct.pack("HHHH", 60, 200, 0, 0))
        # Do NOT call setsid / start_new_session=True so the child remains in our process group.
        proc = subprocess.Popen(
            [claude_bin, "--ax-screen-reader"],
            stdin=slave_fd,
            stdout=slave_fd,
            stderr=slave_fd,
            cwd=probe_dir,
            close_fds=True,
        )
        holder["proc"] = proc
    except OSError as exc:
        os.close(slave_fd)
        os.close(master_fd)
        print(f"claude_usage: failed to launch {claude_bin}: {exc}", file=sys.stderr)
        return 127 if isinstance(exc, FileNotFoundError) else 126

    os.close(slave_fd)
    os.set_blocking(master_fd, False)
    screen = VirtualScreen(cols=200, rows=60)
    deadline = time.monotonic() + timeout

    panel = ""
    try:
        ready = wait_for(
            master_fd,
            screen,
            lambda t: "trust" in t.lower() or 'Try "' in t,
            deadline,
        )
        if not ready:
            print(f"claude_usage: timed out waiting for claude prompt\n{screen.text()}", file=sys.stderr)
            return 1

        if "trust" in screen.text().lower():
            os.write(master_fd, b"y\r")
            if not wait_for(master_fd, screen, lambda t: 'Try "' in t, deadline):
                print(f"claude_usage: prompt did not appear after trust approval\n{screen.text()}", file=sys.stderr)
                return 1

        os.write(master_fd, b"/usage\r")
        ok = wait_for(
            master_fd,
            screen,
            lambda t: "% used" in t and "Loading usage data" not in t and "Refreshing usage" not in t,
            deadline,
        )
        # Allow any trailing redraw chunks to settle briefly without exceeding deadline.
        if ok and time.monotonic() < deadline:
            pump(master_fd, screen, min(0.35, max(0.0, deadline - time.monotonic())))
        panel = screen.text()
        if not ok:
            print(f"claude_usage: usage panel did not finish rendering\n{panel}", file=sys.stderr)
            return 1
    finally:
        try:
            os.write(master_fd, b"\x03/exit\r")
        except OSError:
            pass
        terminate_proc(holder["proc"])
        try:
            os.close(master_fd)
        except OSError:
            pass

    try:
        result = parse_usage_panel(panel, account_fp)
    except Exception as exc:
        print(f"claude_usage: {exc}\n{panel}", file=sys.stderr)
        return 1

    print(json.dumps(result))
    return 0


if __name__ == "__main__":
    sys.exit(main())

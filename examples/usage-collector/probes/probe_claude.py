#!/usr/bin/env python3
"""Claude usage probe (runs ON Ubuntu, fed to the pyte venv python via stdin).

Screen-reading probe: opens the official Claude Code CLI in a pty, issues
the built-in /usage command and parses the rendered Usage panel. No
credential files are read and no usage API is called. Output (stdout, one
JSON line), shaped like the old API probe so collect.py is unchanged:
  {"five_hour": {"utilization": %, "resets_at": iso|null},
   "seven_day": {"utilization": %, "resets_at": iso|null}}
The panel prints reset times without seconds or year, in the host's local
timezone; years are inferred (a date well in the past means next year).
When a window has not started the panel may omit the Resets line, which
maps to resets_at=null (collect.py treats that as a fresh window only
when utilization is 0).
"""
import os, pty, re, sys, json, time, fcntl, select, struct, termios, subprocess
from datetime import datetime, timedelta
import pyte

BASE = os.path.expanduser(os.environ.get("CLAUDE_PROBE_DIR", "~/.claude-usage-probe/work"))
os.makedirs(BASE, exist_ok=True)
CLAUDE = os.path.expanduser(os.environ.get("CLAUDE_BIN", "~/.local/bin/claude"))
LOCAL_TZ = datetime.now().astimezone().tzinfo
MONTHS = {m: i for i, m in enumerate(
    ["Jan", "Feb", "Mar", "Apr", "May", "Jun",
     "Jul", "Aug", "Sep", "Oct", "Nov", "Dec"], 1)}


def fail(msg, screen_text=""):
    print(f"claude-usage-probe: {msg}", file=sys.stderr)
    if screen_text:
        print(screen_text, file=sys.stderr)
    sys.exit(1)


def parse_reset(text):
    if not text:
        return None
    now = datetime.now(LOCAL_TZ)
    t = re.sub(r"\s*\([^)]*\)\s*$", "", text.strip())
    m = re.match(r"(\w{3})\s+(\d{1,2}),\s*(\d{1,2})(?::(\d{2}))?\s*([aApP][mM])", t)
    if m:
        mon = MONTHS[m.group(1)[:3].title()]
        hh = int(m.group(3)) % 12 + (12 if m.group(5).lower() == "pm" else 0)
        dt = datetime(now.year, mon, int(m.group(2)), hh,
                      int(m.group(4) or 0), tzinfo=LOCAL_TZ)
        if dt < now - timedelta(days=3):
            dt = dt.replace(year=now.year + 1)
        return dt.isoformat(timespec="seconds")
    m = re.match(r"(\d{1,2})(?::(\d{2}))?\s*([aApP][mM])", t)
    if m:
        hh = int(m.group(1)) % 12 + (12 if m.group(3).lower() == "pm" else 0)
        dt = datetime(now.year, now.month, now.day, hh,
                      int(m.group(2) or 0), tzinfo=LOCAL_TZ)
        if dt < now - timedelta(hours=1):
            dt += timedelta(days=1)
        return dt.isoformat(timespec="seconds")
    return None


master, slave = pty.openpty()
fcntl.ioctl(slave, termios.TIOCSWINSZ, struct.pack("HHHH", 60, 200, 0, 0))
proc = subprocess.Popen([CLAUDE], stdin=slave, stdout=slave, stderr=slave,
                        cwd=BASE, close_fds=True)
os.close(slave)
os.set_blocking(master, False)
screen = pyte.Screen(200, 60)
stream = pyte.Stream(screen)


def text():
    return "\n".join(screen.display)


def pump(seconds):
    end = time.time() + seconds
    while time.time() < end:
        r, _, _ = select.select([master], [], [], 0.3)
        for fd in r:
            try:
                data = os.read(fd, 65536)
            except OSError:
                data = b""
            if data:
                stream.feed(data.decode("utf-8", "replace"))


def wait_for(pred, timeout_s):
    end = time.time() + timeout_s
    while time.time() < end:
        pump(0.5)
        if pred(text()):
            return True
    return pred(text())


panel = ""
try:
    ready = wait_for(lambda t: "trust" in t.lower() or "Try \"" in t, 40)
    if not ready:
        fail("claude did not start", text())
    if "trust" in text().lower():
        # The trust dialog defaults to "No, exit"; move down to Yes.
        os.write(master, b"\x1b[B")
        pump(0.6)
        os.write(master, b"\r")
        if not wait_for(lambda t: "Try \"" in t, 40):
            fail("prompt did not appear after trust accept", text())
    os.write(master, b"/usage")
    pump(0.8)
    os.write(master, b"\r")
    ok = wait_for(lambda t: "% used" in t, 40)
    pump(1.5)
    panel = text()
    if not ok:
        fail("usage panel did not render", panel)
finally:
    try:
        os.write(master, b"\x03")
        os.write(master, b"/exit\r")
    except OSError:
        pass
    pump(1)
    if proc.poll() is None:
        proc.terminate()
        try:
            proc.wait(timeout=5)
        except Exception:
            proc.kill()


def grab(label):
    i = panel.find(label)
    if i < 0:
        return None
    rest = panel[i + len(label): i + len(label) + 600]
    m = re.search(r"(\d+(?:\.\d+)?)\s*%\s*used", rest)
    if not m:
        return None
    rm = re.search(r"Resets\s+([^\n]+)", rest)
    return {"utilization": float(m.group(1)),
            "resets_at": parse_reset(rm.group(1)) if rm else None}


out = {}
for key, label in (("five_hour", "Current session"), ("seven_day", "Current week")):
    g = grab(label)
    if g is not None:
        out[key] = g
if "seven_day" not in out:
    fail("weekly section not parsed", panel)
print(json.dumps(out))

#!/usr/bin/env python3
"""Codex usage probe (runs ON Ubuntu, fed to the pyte venv python via stdin).

Screen-reading probe: opens the official Codex CLI in a pty, issues the
built-in /status command and parses the rendered rate-limit lines. No
credential files are read and no usage API is called. Runs on any host
where the Codex CLI is logged in to the account (the numbers are the
account's, not the machine's). Output (stdout, one JSON line), shaped
like the old API probe so collect.py is unchanged:
  {"rate_limit": {"primary_window":   {"used_percent": %, "reset_at": epoch},
                  "secondary_window": {"used_percent": %, "reset_at": epoch}}}
The panel prints "% left" and reset times without seconds or year, in the
host's local timezone; years are inferred as in the Claude probe. Panel
reset times are minute-precision (observed within a minute of the API).
"""
import os, pty, re, sys, json, time, fcntl, select, struct, termios, subprocess
from datetime import datetime, timedelta
import pyte

BASE = os.path.expanduser(os.environ.get("CODEX_PROBE_DIR", "~/.codex-usage-probe/work"))
os.makedirs(BASE, exist_ok=True)
CODEX = os.path.expanduser(os.environ.get("CODEX_BIN", "~/.local/bin/codex"))
LOCAL_TZ = datetime.now().astimezone().tzinfo
MONTHS = {m: i for i, m in enumerate(
    ["Jan", "Feb", "Mar", "Apr", "May", "Jun",
     "Jul", "Aug", "Sep", "Oct", "Nov", "Dec"], 1)}


def fail(msg, screen_text=""):
    print(f"codex-usage-probe: {msg}", file=sys.stderr)
    if screen_text:
        print(screen_text, file=sys.stderr)
    sys.exit(1)


def parse_reset(text):
    now = datetime.now(LOCAL_TZ)
    m = re.match(r"(\d{1,2}):(\d{2})\s*([aApP][mM])(?:\s+on\s+(\d{1,2})\s+(\w{3}))?",
                 text.strip())
    if not m:
        return None
    hh = int(m.group(1)) % 12 + (12 if m.group(3).lower() == "pm" else 0)
    if m.group(4):
        mon = MONTHS[m.group(5)[:3].title()]
        dt = datetime(now.year, mon, int(m.group(4)), hh, int(m.group(2)),
                      tzinfo=LOCAL_TZ)
        if dt < now - timedelta(days=3):
            dt = dt.replace(year=now.year + 1)
    else:
        dt = datetime(now.year, now.month, now.day, hh, int(m.group(2)),
                      tzinfo=LOCAL_TZ)
        if dt < now - timedelta(hours=1):
            dt += timedelta(days=1)
    return int(dt.timestamp())


master, slave = pty.openpty()
fcntl.ioctl(slave, termios.TIOCSWINSZ, struct.pack("HHHH", 60, 200, 0, 0))
# check_for_update_on_startup=false: the self-updater shells out to npm
# and kills the TUI when npm is not on PATH; a probe must not update (or
# die trying). Passed as a -c override so the user's config is untouched.
proc = subprocess.Popen([CODEX, "-c", "check_for_update_on_startup=false"],
                        stdin=slave, stdout=slave, stderr=slave,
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
    started = wait_for(lambda t: "trust" in t.lower() or "codex" in t.lower(), 40)
    if not started:
        fail("codex did not start", text())
    if "trust" in text().lower():
        os.write(master, b"\r")
        pump(2.5)
    os.write(master, b"/status")
    pump(0.8)
    os.write(master, b"\r")
    ok = wait_for(lambda t: "limit:" in t and "% left" in t, 40)
    pump(1.5)
    panel = text()
    if not ok:
        fail("status panel did not render", panel)
finally:
    try:
        os.write(master, b"\x03")
        pump(0.5)
        os.write(master, b"\x03")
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
    m = re.search(re.escape(label) + r"\s*\[[^\]]*\]\s*(\d+(?:\.\d+)?)% left \(resets ([^)]+)\)",
                  panel)
    if not m:
        return None
    reset = parse_reset(m.group(2))
    if reset is None:
        return None
    return {"used_percent": round(100 - float(m.group(1))), "reset_at": reset}


primary = grab("5h limit:")
secondary = grab("Weekly limit:")
if primary is None or secondary is None:
    fail("rate-limit lines not parsed", panel)
print(json.dumps({"rate_limit": {"primary_window": primary,
                                 "secondary_window": secondary}}))

#!/usr/bin/env python3
"""Antigravity usage probe (reference implementation).

Runs where the Antigravity (agy) CLI is logged in. Requires the pyte
package (pip install pyte). Environment: AGY_BIN (path to the agy
binary), AGY_PROBE_DIR (a scratch folder the CLI may treat as a
workspace; the probe accepts its first-run trust prompt there).

Opens the official agy CLI in a pty, issues the built-in /usage command and
reads the rendered "Models & Quota" panel. No credential files are read and
no quota API is called from this script: the numbers are the ones the client
itself displays. Output (stdout, one JSON line):
  {"buckets": {"gemini-weekly": {"remainingFraction": f, "resetTime": isoZ},
               "gemini-5h": {...}, "3p-weekly": {...}, "3p-5h": {...}}}
matching the shape collect.py's adapt_panel_buckets() consumes.
When a bucket is full the panel shows no countdown ("Quota available"); the
reset is then approximated as now + the full window length.
"""
import os, pty, re, sys, json, time, fcntl, select, struct, termios, subprocess
from datetime import datetime, timedelta, timezone
import pyte

BASE = os.path.expanduser(os.environ.get("AGY_PROBE_DIR", "~/.agy-usage-probe"))
os.makedirs(BASE, exist_ok=True)
AGY = os.path.expanduser(os.environ.get("AGY_BIN", "~/.local/bin/agy"))


def fail(msg, screen_text=""):
    print(f"agy-usage-probe: {msg}", file=sys.stderr)
    if screen_text:
        print(screen_text, file=sys.stderr)
    sys.exit(1)


master, slave = pty.openpty()
fcntl.ioctl(slave, termios.TIOCSWINSZ, struct.pack("HHHH", 48, 160, 0, 0))
proc = subprocess.Popen([AGY], stdin=slave, stdout=slave, stderr=slave,
                        cwd=BASE, close_fds=True)
os.close(slave)
os.set_blocking(master, False)
screen = pyte.Screen(160, 48)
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
    # A first run in a new folder shows the workspace trust prompt with
    # "Yes, I trust this folder" pre-selected; accept it (this is the
    # user's own dedicated probe folder) and agy remembers the choice.
    trusted = wait_for(lambda t: "for shortcuts" in t
                       or "Do you trust the contents of this project?" in t, 40)
    if not trusted:
        fail("agy did not reach the prompt or the trust dialog", text())
    if "Do you trust the contents of this project?" in text():
        os.write(master, b"\r")
        if not wait_for(lambda t: "for shortcuts" in t, 40):
            fail("agy prompt did not appear after trust accept", text())
    os.write(master, b"\x1b")  # dismiss the announcement banner if present
    pump(0.5)
    os.write(master, b"/usage\r")
    ok = wait_for(lambda t: "Models & Quota" in t and "GEMINI MODELS" in t
                  and "CLAUDE AND GPT MODELS" in t, 40)
    panel = text()
    if not ok:
        fail("quota panel did not render", panel)
finally:
    try:
        os.write(master, b"/quit\r")
    except OSError:
        pass
    pump(1)
    if proc.poll() is None:
        proc.terminate()
        try:
            proc.wait(timeout=5)
        except Exception:
            proc.kill()


def grab(section, label):
    i = section.find(label)
    if i < 0:
        return None
    # Stop at the next limit line: a full bucket has no countdown and must
    # not pick up the following bucket's values.
    rest = section[i + len(label):].split("Limit Remaining", 1)[0]
    m = re.search(r"(\d+(?:\.\d+)?)\s*%", rest)
    if not m:
        return None
    frac = float(m.group(1)) / 100.0
    rm = re.search(r"Refreshes in ([0-9a-z ]+)", rest)
    return frac, (rm.group(1).strip() if rm else None)


def reset_from(refresh, period):
    now = datetime.now(timezone.utc)
    if refresh is None:
        return now + period
    d = re.search(r"(\d+)d\b", refresh)
    h = re.search(r"(\d+)h\b", refresh)
    mi = re.search(r"(\d+)m\b", refresh)
    return now + timedelta(days=int(d.group(1)) if d else 0,
                           hours=int(h.group(1)) if h else 0,
                           minutes=int(mi.group(1)) if mi else 0)


gi = panel.find("GEMINI MODELS")
ci = panel.find("CLAUDE AND GPT MODELS")
if gi < 0 or ci < 0 or ci < gi:
    fail("group headers missing", panel)
groups = {"gemini": panel[gi:ci], "3p": panel[ci:]}
buckets = {}
for prefix, section in groups.items():
    wk = grab(section, "Weekly Limit Remaining")
    if wk is None:
        fail(f"{prefix} weekly not parsed", panel)
    buckets[f"{prefix}-weekly"] = {
        "remainingFraction": wk[0],
        "resetTime": reset_from(wk[1], timedelta(days=7)).strftime("%Y-%m-%dT%H:%M:%SZ")}
    fh = grab(section, "Five Hour Limit Remaining")
    if fh is not None:
        buckets[f"{prefix}-5h"] = {
            "remainingFraction": fh[0],
            "resetTime": reset_from(fh[1], timedelta(hours=5)).strftime("%Y-%m-%dT%H:%M:%SZ")}
print(json.dumps({"buckets": buckets}))

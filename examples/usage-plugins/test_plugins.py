"""Unit and process-cleanup tests for examples/usage-plugins/*.py."""
import importlib.util
import json
import os
import re
import signal
import subprocess
import sys
import tempfile
import textwrap
import time
import unittest
from datetime import datetime, timedelta, timezone
from pathlib import Path

PLUGINS_DIR = Path(__file__).resolve().parent
PROBE_CLAUDE_PATH = PLUGINS_DIR.parent / "usage-collector" / "probes" / "probe_claude.py"

sys.path.insert(0, str(PLUGINS_DIR))
import agy_usage  # noqa: E402
import claude_usage  # noqa: E402
import codex_usage  # noqa: E402


def load_probe_claude_parse_reset():
    """Extract parse_reset from probe_claude.py without importing pyte or running its top-level PTY."""
    src = PROBE_CLAUDE_PATH.read_text(encoding="utf-8")
    m = re.search(
        r"(MONTHS = \{.*?)\n\n\nmaster, slave = pty\.openpty\(\)",
        src,
        re.DOTALL,
    )
    if not m:
        raise AssertionError("could not extract parse_reset from probe_claude.py")
    ns = {
        "re": re,
        "datetime": datetime,
        "timedelta": timedelta,
        "LOCAL_TZ": timezone(timedelta(hours=9)),
    }
    exec(m.group(1), ns)
    return ns["parse_reset"]


class PluginUnitTests(unittest.TestCase):
    def test_agy_parse_buckets(self):
        doc = {
            "status": "SUCCESS",
            "command": {
                "name": "usage",
                "data": {
                    "groups": [
                        {
                            "name": "Gemini Models",
                            "buckets": [
                                {
                                    "id": "gemini-weekly",
                                    "remaining_fraction": 0.9572628140449524,
                                    "reset_time": "2026-12-19T23:04:43Z",
                                },
                                {
                                    "id": "gemini-5h",
                                    "remaining_fraction": 0.8551760911941528,
                                    "reset_time": "2026-12-13T03:59:58Z",
                                },
                            ],
                        },
                        {
                            "name": "Claude and GPT models",
                            "buckets": [
                                {"id": "3p-weekly", "remaining_fraction": 1},
                                {"id": "3p-5h", "remaining_fraction": 0.5, "reset_time": "2026-12-13T05:00:00Z"},
                            ],
                        },
                    ]
                },
            },
        }
        gemini = agy_usage.parse_agy_usage_json(doc, "gemini", "fp123")
        self.assertAlmostEqual(gemini["weekly_remaining_pct"], 95.7263, places=4)
        self.assertAlmostEqual(gemini["short_remaining_pct"], 85.5176, places=4)
        self.assertEqual(gemini["reset_at"], "2026-12-19T23:04:43Z")
        self.assertEqual(gemini["short_reset_at"], "2026-12-13T03:59:58Z")
        self.assertEqual(gemini["account_fp"], "fp123")
        self.assertEqual(gemini["granularity"], "fractional")

        tp = agy_usage.parse_agy_usage_json(doc, "3p", "fp123")
        self.assertEqual(tp["weekly_remaining_pct"], 100.0)
        self.assertIsNone(tp["reset_at"])
        self.assertEqual(tp["short_remaining_pct"], 50.0)
        self.assertEqual(tp["short_reset_at"], "2026-12-13T05:00:00Z")
        self.assertEqual(tp["granularity"], "fractional")

    def test_codex_window_duration_assignment_and_swapped_order(self):
        normal = {
            "rateLimits": {
                "primary": {"usedPercent": 100, "windowDurationMins": 300, "resetsAt": 1797143092},
                "secondary": {"usedPercent": 27, "windowDurationMins": 10080, "resetsAt": 1797652849},
            }
        }
        res = codex_usage.parse_rate_limits_result(normal, "cfp")
        self.assertEqual(res["short_remaining_pct"], 0)
        self.assertEqual(res["weekly_remaining_pct"], 73)
        self.assertEqual(res["granularity"], "integer_percent")
        self.assertEqual(res["account_fp"], "cfp")
        self.assertEqual(res["short_reset_at"], "2026-12-13T06:24:52Z")
        self.assertEqual(res["reset_at"], "2026-12-19T04:00:49Z")

        # Swapped: primary has 10080 mins (weekly), secondary has 300 mins (short).
        swapped = {
            "rateLimits": {
                "primary": {"usedPercent": 27, "windowDurationMins": 10080, "resetsAt": 1797652849},
                "secondary": {"usedPercent": 40, "windowDurationMins": 300, "resetsAt": 1797143092},
            }
        }
        res_swapped = codex_usage.parse_rate_limits_result(swapped, "cfp")
        self.assertEqual(res_swapped["weekly_remaining_pct"], 73)
        self.assertEqual(res_swapped["short_remaining_pct"], 60)
        self.assertEqual(res_swapped["reset_at"], "2026-12-19T04:00:49Z")
        self.assertEqual(res_swapped["short_reset_at"], "2026-12-13T06:24:52Z")

        # Fallback when windowDurationMins is omitted.
        no_mins = {
            "rateLimits": {
                "primary": {"usedPercent": 15, "resetsAt": 1797143092},
                "secondary": {"usedPercent": 10, "resetsAt": 1797652849},
            }
        }
        res_fb = codex_usage.parse_rate_limits_result(no_mins, "cfp")
        self.assertEqual(res_fb["short_remaining_pct"], 85)
        self.assertEqual(res_fb["weekly_remaining_pct"], 90)

    def test_claude_virtual_screen_and_probe_claude_parity(self):
        # Simulate claude --ax-screen-reader initial draw + cursor-up + line-erase refresh.
        raw_ansi = (
            "Current session\r\n"
            "61% used\r\n"
            "Resets 2:20pm (Asia/Tokyo) · 2h 49m of 5h\r\n"
            "Current week (all models)\r\n"
            "5% used\r\n"
            "Resets Dec 17, 8pm (Asia/Tokyo) · day 3 of 7\r\n"
            "\x1b[5A\r\x1b[2K62% used\r\n"
            "\x1b[2B\r\x1b[2K6% used\r\n"
        )
        screen = claude_usage.VirtualScreen(cols=200, rows=60)
        screen.feed(raw_ansi)
        panel = screen.text()

        tz = timezone(timedelta(hours=9))
        now = datetime.now(tz)
        parsed = claude_usage.parse_usage_panel(panel, "clfp", now=now, local_tz=tz)
        self.assertEqual(parsed["short_remaining_pct"], 38)
        self.assertEqual(parsed["weekly_remaining_pct"], 94)
        self.assertEqual(parsed["granularity"], "integer_percent")
        self.assertEqual(parsed["account_fp"], "clfp")

        # Compare against probe_claude.py parse_reset on identical reset text.
        probe_parse_reset = load_probe_claude_parse_reset()
        for reset_line, key in (
            ("2:20pm (Asia/Tokyo)", "short_reset_at"),
            ("Dec 17, 8pm (Asia/Tokyo)", "reset_at"),
        ):
            expected_iso = probe_parse_reset(reset_line)
            expected_utc = datetime.fromisoformat(expected_iso).astimezone(timezone.utc).strftime("%Y-%m-%dT%H:%M:%SZ")
            self.assertEqual(parsed[key], expected_utc)


class PluginSubprocessAndCleanupTests(unittest.TestCase):
    def setUp(self):
        self.tmp = tempfile.TemporaryDirectory()
        self.addCleanup(self.tmp.cleanup)
        self.dir = Path(self.tmp.name)

    def _write_exe(self, name: str, body: str) -> Path:
        p = self.dir / name
        p.write_text(textwrap.dedent(body), encoding="utf-8")
        p.chmod(0o755)
        return p

    def _wait_pid_gone(self, pid: int, timeout_s: float = 3.0) -> bool:
        end = time.monotonic() + timeout_s
        while time.monotonic() < end:
            try:
                os.kill(pid, 0)
            except ProcessLookupError:
                return True
            except PermissionError:
                return False
            time.sleep(0.05)
        return False

    def test_agy_pool_selection_and_cleanup_on_timeout_and_sigterm(self):
        pid_file = self.dir / "agy.pid"
        fake_agy = self._write_exe(
            "fake_agy.py",
            f"""#!/usr/bin/env python3
import json, os, sys, time
with open({str(pid_file)!r}, "w") as f:
    f.write(str(os.getpid()))
if os.environ.get("MODE") == "hang":
    time.sleep(30)
print(json.dumps({{
    "command": {{"data": {{"groups": [{{"buckets": [
        {{"id": "gemini-weekly", "remaining_fraction": 0.90, "reset_time": "2026-12-19T23:04:43Z"}},
        {{"id": "gemini-5h", "remaining_fraction": 0.80, "reset_time": "2026-12-13T04:00:00Z"}},
        {{"id": "3p-weekly", "remaining_fraction": 0.70, "reset_time": "2026-12-19T23:04:43Z"}},
        {{"id": "3p-5h", "remaining_fraction": 0.60, "reset_time": "2026-12-13T04:00:00Z"}}
    ]}}]}}}}
}}))
""",
        )
        env = os.environ.copy()
        env["AGY_BIN"] = str(fake_agy)
        env["QF_POOL"] = "agy-3p"
        env["AGY_STATE_DIR"] = str(self.dir)
        out = subprocess.check_output([str(PLUGINS_DIR / "agy_usage.py")], env=env, text=True)
        parsed = json.loads(out)
        self.assertEqual(parsed["weekly_remaining_pct"], 70.0)
        self.assertEqual(parsed["short_remaining_pct"], 60.0)
        self.assertEqual(parsed["granularity"], "fractional")
        self.assertTrue(self._wait_pid_gone(int(pid_file.read_text())))

        # Self-timeout cleanup
        pid_file.unlink()
        env["MODE"] = "hang"
        env["USAGE_PLUGIN_TIMEOUT"] = "0.4"
        res = subprocess.run([str(PLUGINS_DIR / "agy_usage.py")], env=env, capture_output=True, text=True)
        self.assertNotEqual(res.returncode, 0)
        self.assertTrue(self._wait_pid_gone(int(pid_file.read_text())), "agy child survived self-timeout")

        # SIGTERM cleanup
        pid_file.unlink()
        env["USAGE_PLUGIN_TIMEOUT"] = "10"
        p = subprocess.Popen([str(PLUGINS_DIR / "agy_usage.py")], env=env, stdout=subprocess.PIPE, stderr=subprocess.PIPE)
        for _ in range(40):
            if pid_file.exists():
                break
            time.sleep(0.05)
        self.assertTrue(pid_file.exists())
        p.send_signal(signal.SIGTERM)
        p.wait(timeout=3)
        p.stdout.close()
        p.stderr.close()
        self.assertTrue(self._wait_pid_gone(int(pid_file.read_text())), "agy child survived SIGTERM")

    def test_codex_e2e_and_cleanup(self):
        pid_file = self.dir / "codex.pid"
        fake_codex = self._write_exe(
            "fake_codex.py",
            f"""#!/usr/bin/env python3
import json, os, sys, time
with open({str(pid_file)!r}, "w") as f:
    f.write(str(os.getpid()))
if os.environ.get("MODE") == "hang":
    time.sleep(30)
for line in sys.stdin:
    msg = json.loads(line)
    if msg.get("method") == "initialize":
        sys.stdout.write(json.dumps({{"id": msg["id"], "result": {{}}}}) + "\\n")
        sys.stdout.flush()
    elif msg.get("method") == "account/rateLimits/read":
        sys.stdout.write(json.dumps({{"method": "remoteControl/status/changed", "params": {{}}}}) + "\\n")
        sys.stdout.write(json.dumps({{"id": msg["id"], "result": {{"rateLimits": {{
            "primary": {{"usedPercent": 25, "windowDurationMins": 300, "resetsAt": 1797143092}},
            "secondary": {{"usedPercent": 10, "windowDurationMins": 10080, "resetsAt": 1797652849}}
        }}}}}}) + "\\n")
        sys.stdout.flush()
""",
        )
        env = os.environ.copy()
        env["CODEX_BIN"] = str(fake_codex)
        env["CODEX_HOME"] = str(self.dir)
        out = subprocess.check_output([str(PLUGINS_DIR / "codex_usage.py")], env=env, text=True)
        parsed = json.loads(out)
        self.assertEqual(parsed["short_remaining_pct"], 75)
        self.assertEqual(parsed["weekly_remaining_pct"], 90)
        self.assertEqual(parsed["granularity"], "integer_percent")
        self.assertTrue(self._wait_pid_gone(int(pid_file.read_text())))

        pid_file.unlink()
        env["MODE"] = "hang"
        env["USAGE_PLUGIN_TIMEOUT"] = "0.4"
        res = subprocess.run([str(PLUGINS_DIR / "codex_usage.py")], env=env, capture_output=True, text=True)
        self.assertNotEqual(res.returncode, 0)
        self.assertTrue(self._wait_pid_gone(int(pid_file.read_text())), "codex child survived self-timeout")

    def test_claude_pty_and_cleanup(self):
        pid_file = self.dir / "claude.pid"
        fake_claude = self._write_exe(
            "fake_claude.py",
            f"""#!/usr/bin/env python3
import os, sys, time
with open({str(pid_file)!r}, "w") as f:
    f.write(str(os.getpid()))
if os.environ.get("MODE") == "hang":
    sys.stdout.write("Do you trust this folder?\\r\\n")
    sys.stdout.flush()
    time.sleep(30)
sys.stdout.write("Do you trust the contents?\\r\\n")
sys.stdout.flush()
buf = ""
while "y" not in buf:
    ch = sys.stdin.read(1)
    if not ch:
        sys.exit(0)
    buf += ch
sys.stdout.write('Try "edit foo"\\r\\n')
sys.stdout.flush()
buf = ""
while "/usage" not in buf:
    ch = sys.stdin.read(1)
    if not ch:
        sys.exit(0)
    buf += ch
sys.stdout.write("Loading usage data...\\r\\n")
sys.stdout.flush()
time.sleep(0.05)
sys.stdout.write(
    "\\x1b[2J\\x1b[H"
    "Current session\\r\\n"
    "18% used\\r\\n"
    "Resets 2:20pm (Asia/Tokyo)\\r\\n"
    "Current week (all models)\\r\\n"
    "4% used\\r\\n"
    "Resets Dec 17, 8pm (Asia/Tokyo)\\r\\n"
)
sys.stdout.flush()
time.sleep(5)
""",
        )
        env = os.environ.copy()
        env["CLAUDE_BIN"] = str(fake_claude)
        env["CLAUDE_PROBE_DIR"] = str(self.dir / "work")
        env["CLAUDE_CONFIG_DIR"] = str(self.dir)
        env["TERM"] = "dumb"
        out = subprocess.check_output([str(PLUGINS_DIR / "claude_usage.py")], env=env, text=True)
        parsed = json.loads(out)
        self.assertEqual(parsed["short_remaining_pct"], 82)
        self.assertEqual(parsed["weekly_remaining_pct"], 96)
        self.assertEqual(parsed["granularity"], "integer_percent")
        self.assertTrue(self._wait_pid_gone(int(pid_file.read_text())))

        # Self-timeout cleanup
        pid_file.unlink()
        env["MODE"] = "hang"
        env["CLAUDE_PROBE_TIMEOUT"] = "0.4"
        res = subprocess.run([str(PLUGINS_DIR / "claude_usage.py")], env=env, capture_output=True, text=True)
        self.assertNotEqual(res.returncode, 0)
        self.assertTrue(self._wait_pid_gone(int(pid_file.read_text())), "claude child survived self-timeout")

        # SIGTERM cleanup
        pid_file.unlink()
        env["CLAUDE_PROBE_TIMEOUT"] = "10"
        p = subprocess.Popen([str(PLUGINS_DIR / "claude_usage.py")], env=env, stdout=subprocess.PIPE, stderr=subprocess.PIPE)
        for _ in range(40):
            if pid_file.exists():
                break
            time.sleep(0.05)
        self.assertTrue(pid_file.exists())
        p.send_signal(signal.SIGTERM)
        p.wait(timeout=3)
        p.stdout.close()
        p.stderr.close()
        self.assertTrue(self._wait_pid_gone(int(pid_file.read_text())), "claude child survived SIGTERM")


if __name__ == "__main__":
    unittest.main()

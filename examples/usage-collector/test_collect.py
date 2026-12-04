"""Fixed-clock tests of collect.py: python3 -m unittest discover -s examples/usage-collector"""
import contextlib
import io
import json
import os
import subprocess
import sys
import tempfile
import unittest
from datetime import datetime, timedelta, timezone
from unittest import mock

sys.path.insert(0, os.path.dirname(os.path.abspath(__file__)))
import collect  # noqa: E402

T0 = datetime(2026, 11, 26, 20, 30, 0, tzinfo=timezone.utc)
FIXTURE = os.path.join(os.path.dirname(os.path.abspath(__file__)), "..", "..",
                       "internal", "quota", "testdata", "collector_v1.json")


def ts(delta=timedelta()):
    return (T0 + delta).isoformat()


def claude(used=0, resets=None, week=38.4):
    return {"seven_day": {"utilization": week, "resets_at": ts(timedelta(days=5))},
            "five_hour": {"utilization": used, "resets_at": resets}}


def codex(used=37, reset=timedelta(hours=2)):
    return {"rate_limit": {
        "primary_window": {"used_percent": used, "reset_at": (T0 + reset).timestamp()},
        "secondary_window": {"used_percent": 38, "reset_at": (T0 + timedelta(days=4)).timestamp()}}}


def panel(order=("gemini", "3p"), short=True):
    values = {"gemini": (0.944, 0.795), "3p": (0.004, 1.0)}
    buckets = {}
    for prefix in order:
        weekly, five = values[prefix]
        buckets[f"{prefix}-weekly"] = {"remainingFraction": weekly, "resetTime": "2026-12-03T00:00:00Z"}
        if short:
            buckets[f"{prefix}-5h"] = {"remainingFraction": five, "resetTime": "2026-11-26T23:00:00Z"}
    return {"buckets": buckets}


SERVICES = [
    {"key": "claude", "type": "oauth_usage", "command": ["claude"]},
    {"key": "codex", "type": "codex_usage", "command": ["codex"]},
    {"key": "antigravity", "type": "panel_buckets", "command": ["antigravity"],
     "main_prefix": "gemini", "alt_prefix": "3p"},
]


class CollectorTest(unittest.TestCase):
    def setUp(self):
        tmp = tempfile.TemporaryDirectory()
        self.addCleanup(tmp.cleanup)
        self.dir = tmp.name
        self.cfg = {"timezone": "+00:00", "output": "usage.json", "services": SERVICES,
                    "v1": {"output": "v1.json",
                           "ratio": {"file": "ratio.json", "max_age_seconds": 3600}}}
        self.probes = {"claude": claude(), "codex": codex(), "antigravity": panel()}
        self.now = T0

    def path(self, name):
        return os.path.join(self.dir, name)

    def write(self, name, doc):
        with open(self.path(name), "w") as fp:
            json.dump(doc, fp)

    def read(self, name):
        with open(self.path(name)) as fp:
            return json.load(fp)

    def run_probe(self, cmd, stdin_text=None, timeout=180):
        value = self.probes[cmd[0]]
        if isinstance(value, BaseException):
            raise value
        if isinstance(value, subprocess.CompletedProcess):
            return value
        return subprocess.CompletedProcess(cmd, 0, json.dumps(value), "")

    def collect(self, exit_code=None, clock=None):
        self.write("config.json", self.cfg)
        self.log = io.StringIO()
        with mock.patch.object(collect, "CONFIG_PATH", self.path("config.json")), \
                mock.patch.object(collect, "run", self.run_probe), \
                mock.patch.object(collect, "current_time",
                                  clock or (lambda tz: self.now.astimezone(tz))), \
                contextlib.redirect_stdout(io.StringIO()), \
                contextlib.redirect_stderr(self.log):
            if exit_code is None:
                collect.main()
            else:
                with self.assertRaises(SystemExit) as caught:
                    collect.main()
                self.assertEqual(caught.exception.code, exit_code)

    def pools(self):
        return self.read("v1.json")["pools"]

    def test_both_formats_from_one_cycle(self):
        calls = []
        original = self.run_probe

        def counting(cmd, stdin_text=None, timeout=180):
            calls.append(cmd[0])
            return original(cmd)
        self.run_probe = counting
        self.collect()
        self.assertEqual(sorted(calls), ["antigravity", "claude", "codex"])
        legacy, pools = self.read("usage.json"), self.pools()
        flat = legacy["flat"]
        for pool, pct, sub in (("claude", flat["claudePercent"], flat["claudeSub"]),
                               ("codex", flat["codexPercent"], flat["codexSub"]),
                               ("agy-gemini", flat["antigravityPercent"], flat["antigravitySub"]),
                               ("agy-3p", flat["antigravityAltPercent"], flat["antigravityAltSub"])):
            self.assertEqual(pools[pool]["weekly"]["remaining_percent"], pct)
            self.assertEqual(f"5h {pools[pool]['short']['remaining_percent']}%", sub)
        self.assertEqual([pools[p]["weekly"]["remaining_percent"] for p in
                          ("claude", "codex", "agy-gemini", "agy-3p")], [62, 62, 94, 0])
        self.assertNotIn("v1", legacy)

    def test_without_v1_block_only_legacy_is_written(self):
        del self.cfg["v1"]
        self.collect()
        self.assertTrue(os.path.exists(self.path("usage.json")))
        self.assertFalse(os.path.exists(self.path("v1.json")))

    def test_short_windows(self):
        for probe, want in (
                (claude(used=0), 100),
                (claude(used=100, resets=ts(timedelta(hours=1))), 0),
                (claude(used=80, resets=ts(timedelta(seconds=-1))), 100),
                (claude(used=80, resets=ts()), 100),
                (claude(used=80, resets=ts(timedelta(seconds=1))), 20),
                (claude(used=7), 93),
                (claude(used=None), None),
                (claude(used=110), None),
                ({"seven_day": claude()["seven_day"]}, None)):
            self.probes["claude"] = probe
            self.collect()
            short = self.pools()["claude"]["short"]
            self.assertEqual(short and short["remaining_percent"], want, probe)
        self.probes["antigravity"] = panel(short=False)
        self.cfg["services"] = [SERVICES[0], SERVICES[1],
                                {**SERVICES[2], "v1_alt_short_applicable": False}]
        self.collect()
        self.assertIsNone(self.pools()["agy-gemini"]["short"])
        self.assertEqual(self.pools()["agy-3p"]["short"], {"applicable": False})

    def test_error_codes_and_no_raw_output(self):
        secret = "SECRET-TOKEN"
        cases = {
            "probe_timeout": subprocess.TimeoutExpired("x", 1),
            "probe_command_failed": subprocess.CompletedProcess([], 3, "", secret),
            "probe_invalid_output": subprocess.CompletedProcess([], 0, secret, ""),
            "probe_parse_failed": claude(week=secret),
            "probe_missing_pool": {"five_hour": {}},
            "probe_invalid_timestamp": {"seven_day": {"utilization": 1, "resets_at": secret}},
            "probe_failed": RuntimeError(secret),
        }
        for code, probe in {**cases, "probe_command_failed": FileNotFoundError(secret)}.items():
            self.probes["claude"] = probe
            self.collect()
            self.assertEqual(self.pools()["claude"]["error"], code)
        for code, probe in cases.items():
            self.probes["claude"] = probe
            self.collect()
            self.assertEqual(self.pools()["claude"]["error"], code)
            with open(self.path("v1.json")) as fp:
                self.assertNotIn(secret, fp.read())
        self.probes["claude"] = subprocess.CompletedProcess([], 0, "\n", "")
        self.collect()
        self.assertEqual(self.pools()["claude"]["error"], "probe_invalid_output")

    def test_failure_keeps_previous_observation_then_recovers(self):
        self.collect()
        first = self.pools()
        self.now = T0 + timedelta(minutes=15)
        self.probes["antigravity"] = {"buckets": {"gemini-weekly": panel()["buckets"]["gemini-weekly"]}}
        for _ in range(2):
            self.collect()
            for pool in ("agy-gemini", "agy-3p"):
                got = self.pools()[pool]
                self.assertEqual((got["status"], got["error"]), ("error", "probe_missing_pool"))
                for key in ("measured_at", "weekly", "short"):
                    self.assertEqual(got[key], first[pool][key])
        self.probes["antigravity"] = panel()
        self.collect()
        self.assertEqual(self.pools()["agy-3p"]["status"], "ok")
        self.assertEqual(self.pools()["agy-3p"]["measured_at"], "2026-11-26T20:45:00+00:00")

    def test_timestamps(self):
        # Each reading of the clock is 90s after the previous one.
        ticks = iter(range(100))
        self.collect(clock=lambda tz: (T0 + timedelta(seconds=90 * next(ticks))).astimezone(tz))
        doc = self.read("v1.json")
        stamps = [p["measured_at"] for p in doc["pools"].values()]
        self.assertTrue(all(s <= doc["generated_at"] for s in stamps))
        self.assertGreater(doc["generated_at"], min(stamps))
        # The clock steps back: neither the fresh nor the cached value survives.
        self.probes["codex"] = subprocess.TimeoutExpired("x", 1)
        self.now = T0 - timedelta(hours=1)
        self.collect()
        got = self.pools()["codex"]
        self.assertEqual(got["error"], "probe_invalid_timestamp")
        self.assertIsNone(got["measured_at"])
        self.assertIsNone(got["weekly"])
        readings = iter([T0, T0 + timedelta(seconds=5)])
        self.probes = {"claude": claude(), "codex": codex(), "antigravity": panel()}
        self.collect(clock=lambda tz: next(readings, T0).astimezone(tz))
        got = self.pools()["claude"]
        self.assertEqual((got["error"], got["measured_at"]), ("probe_invalid_timestamp", None))

    def test_ratios(self):
        def item(value, source="initial", age=0):
            return {"weekly_ratio_percent": value, "weekly_ratio_source": source,
                    "updated_at": ts(timedelta(seconds=-age))}

        def got(pool):
            short = self.pools()[pool]["short"]
            return short.get("weekly_ratio_percent"), short.get("weekly_ratio_source")

        self.write("ratio.json", {"pools": {"claude": item(10), "codex": item(16),
                                            "agy-gemini": item(15), "agy-3p": item(12.5, "measured")}})
        self.collect()
        self.assertEqual([got(p) for p in ("claude", "codex", "agy-gemini", "agy-3p")],
                         [(10, "initial"), (16, "initial"), (15, "initial"), (12.5, "measured")])
        self.write("ratio.json", {"pools": {"claude": item(11.5, "measured")}})
        self.collect()
        self.assertEqual(got("claude"), (11.5, "measured"))
        self.assertEqual(got("codex"), (None, None))
        for bad in (item(0), item(101), item("10"), item(True), item(float("nan")),
                    item(10, "config"), item(10, age=3601), item(10, age=-120),
                    {"weekly_ratio_percent": 10}, "x"):
            self.write("ratio.json", {"pools": {"claude": bad, "codex": item(16)}})
            self.collect()
            self.assertEqual((got("claude"), got("codex")), ((None, None), (16, "initial")), bad)
        for content in ("{", "[]"):
            with open(self.path("ratio.json"), "w") as fp:
                fp.write(content)
            self.collect()
            self.assertEqual(got("codex"), (None, None))

    def test_bad_v1_config_keeps_legacy(self):
        for services in (
                SERVICES + [{"key": "extra", "type": "codex_usage", "command": ["codex"]}],
                SERVICES + [{"key": "extra", "type": "codex_usage", "command": ["codex"], "v1_pool": "codex"}],
                [{**SERVICES[2], "main_prefix": None}],
                [{**SERVICES[2], "main_prefix": "3p"}]):
            self.cfg["services"] = services
            self.probes["antigravity"] = panel()
            self.collect(exit_code=1)
            self.assertTrue(os.path.exists(self.path("usage.json")))
            self.assertFalse(os.path.exists(self.path("v1.json")))
        self.cfg["services"] = SERVICES
        self.cfg["v1"]["output"] = "usage.json"
        self.collect(exit_code=1)
        self.assertIn("services", self.read("usage.json"))

    def test_bad_ratio_config_omits_only_ratios(self):
        sent = self.path("sent.json")
        self.cfg["v1"]["publish"] = {"command": [
            sys.executable, "-c",
            "import sys; open(sys.argv[1], 'wb').write(sys.stdin.buffer.read())", sent]}
        self.write("ratio.json", {"pools": {"claude": {
            "weekly_ratio_percent": 10, "weekly_ratio_source": "initial", "updated_at": ts()}}})
        good = {"file": "ratio.json", "max_age_seconds": 3600}
        for minute, bad in enumerate((
                {**good, "max_age_seconds": 0}, {**good, "max_age_seconds": "3600"},
                {**good, "max_age_seconds": True}, {**good, "max_age_seconds": float("nan")},
                {"file": "ratio.json"}, {**good, "file": 1}, {"max_age_seconds": 3600},
                {}, [], False, "ratio.json"), start=1):
            self.cfg["v1"]["ratio"] = bad
            self.now = T0 + timedelta(minutes=minute)
            self.collect()
            doc = self.read("v1.json")
            self.assertEqual(doc["generated_at"], self.now.isoformat(), bad)
            self.assertEqual(doc["pools"]["claude"]["status"], "ok", bad)
            self.assertNotIn("weekly_ratio_percent", doc["pools"]["claude"]["short"], bad)
            self.assertEqual(self.read("sent.json"), doc, bad)
            self.assertIn("[warn] v1.ratio", self.log.getvalue(), bad)

    def test_main_prefix_ignores_bucket_order(self):
        self.probes["antigravity"] = panel(order=("3p", "gemini"))
        self.collect()
        self.assertEqual(self.pools()["agy-gemini"]["weekly"]["remaining_percent"], 94)
        self.assertEqual(self.pools()["agy-3p"]["weekly"]["remaining_percent"], 0)

    def test_publish_sends_the_local_bytes(self):
        sent = self.path("sent.json")
        self.cfg["v1"]["publish"] = {"command": [
            sys.executable, "-c",
            "import sys; open(sys.argv[1], 'wb').write(sys.stdin.buffer.read())", sent]}
        self.cfg["publish"] = {"command": [self.path("no-such-command")]}
        self.collect()
        with open(sent, "rb") as a, open(self.path("v1.json"), "rb") as b:
            self.assertEqual(a.read(), b.read())

    def test_go_fixture(self):
        self.probes["codex"] = subprocess.TimeoutExpired("x", 1)
        self.write("ratio.json", {"pools": {"claude": {
            "weekly_ratio_percent": 10, "weekly_ratio_source": "initial", "updated_at": ts()}}})
        self.collect()
        with open(self.path("v1.json")) as got:
            content = got.read()
        if os.environ.get("UPDATE_FIXTURE"):
            with open(FIXTURE, "w") as fp:
                fp.write(content)
        with open(FIXTURE) as want:
            self.assertEqual(content, want.read())


if __name__ == "__main__":
    unittest.main()

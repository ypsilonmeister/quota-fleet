#!/usr/bin/env python3
"""Collect AI subscription usage numbers into a single usage.json.

Reads per-service usage from small "probe" commands (see probes/), normalizes
the numbers, and writes one JSON document that dashboards and widgets can
consume. Optionally publishes the document (GitHub Gist, or any command that
accepts JSON on stdin).

Design notes:
- Credentials never leave the machine that owns them. A probe runs where the
  login lives (locally, or on a remote host via ssh) and returns only usage
  numbers as JSON on stdout.
- On any per-service failure the previous values are kept and marked stale.
  A dashboard should show stale entries dimmed rather than dropping them.

Configuration: see config.example.json. Every service declares a probe
command (argv list) and an adapter type that understands the probe's JSON:

- "oauth_usage":   {"five_hour": {"utilization": %, "resets_at": iso|null},
                    "seven_day": {"utilization": %, "resets_at": iso}}
- "codex_usage":   {"rate_limit": {"primary_window":   {"used_percent": %, "reset_at": epoch},
                                   "secondary_window": {"used_percent": %, "reset_at": epoch}}}
- "panel_buckets": {"buckets": {"<name>-weekly": {"remainingFraction": 0..1, "resetTime": iso},
                                 "<name>-5h": {...}, ...}}
  The first "-weekly" bucket is the service's main line unless
  "main_prefix" names it; a second weekly bucket (prefix configurable via
  "alt_prefix") becomes the "alt" line.

Window semantics (the part that bites):
Subscription "5 hour windows" do not roll on their own. The usage source
keeps returning the *expired* window (past reset time, old utilization)
until the service is used again, and right after a rollover it may report
no reset time with utilization=0. Both cases mean "allowance is full,
window not started". If you render the raw values, your dashboard shows a
dead window's leftovers forever.
- Expired window: oauth_usage and codex_usage report a fresh 100% line
  with no reset time.
- Unstarted window (oauth_usage): resets_at=null is reported as 100% only
  when utilization is explicitly 0. With utilization above 0 the measured
  value is kept. A missing window or non-numeric utilization yields an
  empty sub line; 100% is never made up from missing data.
Schema v1 (optional): a "v1" block in the config additionally writes a
Schema v1 snapshot (docs/23-usage-snapshot.md) from the same probe results,
to its own file and publish command. See README.md.

Relative "output", "stdin_file", "v1.output" and "v1.ratio.file" paths in
the config are resolved against the config file's directory.
"""
import json
import os
import re
import stat
import subprocess
import sys
import tempfile
from datetime import datetime, timezone, timedelta

HERE = os.path.dirname(os.path.abspath(__file__))
CONFIG_PATH = os.environ.get("AI_USAGE_CONFIG", os.path.join(HERE, "config.json"))


def load_config():
    with open(CONFIG_PATH) as fp:
        cfg = json.load(fp)
    tz_name = cfg.get("timezone", "+09:00")
    sign = 1 if tz_name.startswith("+") else -1
    hh, mm = tz_name[1:].split(":")
    cfg["_tz"] = timezone(sign * timedelta(hours=int(hh), minutes=int(mm)))
    cfg.setdefault("output", os.path.join(HERE, "usage.json"))
    base = os.path.dirname(os.path.abspath(CONFIG_PATH))

    def resolve(path):
        return os.path.join(base, os.path.expanduser(path))

    cfg["output"] = resolve(cfg["output"])
    v1 = cfg.get("v1")
    if isinstance(v1, dict):
        if isinstance(v1.get("output"), str) and v1["output"]:
            v1["output"] = resolve(v1["output"])
        ratio = v1.get("ratio")
        if isinstance(ratio, dict) and isinstance(ratio.get("file"), str):
            ratio["file"] = resolve(ratio["file"])
    for svc in cfg["services"]:
        if svc.get("stdin_file"):
            svc["stdin_file"] = resolve(svc["stdin_file"])
    return cfg


def run(cmd, stdin_text=None, timeout=180):
    return subprocess.run(cmd, input=stdin_text, capture_output=True,
                          text=True, timeout=timeout)


def countdown_text(reset_dt, now):
    secs = (reset_dt - now).total_seconds()
    if secs <= 0:
        return "soon"
    if secs >= 24 * 3600:
        return f"{int(secs // (24 * 3600))}d"
    if secs >= 3600:
        return f"{int(secs // 3600)}h"
    return f"{max(1, int(secs // 60))}m"


def make_iso(tz):
    def iso(dt):
        return dt.astimezone(tz).isoformat(timespec="seconds")
    return iso


class ProbeError(RuntimeError):
    """A probe failure with the diagnostic code published in Schema v1.
    The message stays on stderr and never enters a snapshot."""

    def __init__(self, code, message):
        super().__init__(message)
        self.code = code


def error_code(exc):
    if isinstance(exc, ProbeError):
        return exc.code
    if isinstance(exc, (KeyError, TypeError, ValueError, AttributeError,
                        IndexError, ArithmeticError)):
        return "probe_parse_failed"
    return "probe_failed"


def parse_time(value):
    try:
        if isinstance(value, str):
            return datetime.fromisoformat(value.replace("Z", "+00:00"))
        return datetime.fromtimestamp(value, tz=timezone.utc)
    except (TypeError, ValueError, OverflowError, OSError):
        raise ProbeError("probe_invalid_timestamp", "unreadable reset time")


def require(mapping, key):
    if not isinstance(mapping, dict):
        raise ProbeError("probe_parse_failed", f"expected an object with {key}")
    if mapping.get(key) is None:
        raise ProbeError("probe_missing_pool", f"no {key} in probe output")
    return mapping[key]


def run_probe(svc):
    """Run the service's probe command and return its parsed JSON output.
    The probe prints one JSON document; the last non-empty stdout line is
    used so probes may log progress on earlier lines or stderr."""
    stdin_text = None
    try:
        if svc.get("stdin_file"):
            with open(svc["stdin_file"]) as fp:
                stdin_text = fp.read()
        r = run(svc["command"], stdin_text=stdin_text,
                timeout=svc.get("timeout", 180))
    except subprocess.TimeoutExpired:
        raise ProbeError("probe_timeout", "probe timed out")
    except UnicodeError:
        raise ProbeError("probe_invalid_output", "probe output is not text")
    except OSError as e:
        raise ProbeError("probe_command_failed", f"probe did not start: {e}")
    if r.returncode != 0:
        raise ProbeError("probe_command_failed",
                         f"probe exited {r.returncode}: {r.stderr[:200]}")
    try:
        line = next(l for l in reversed(r.stdout.splitlines()) if l.strip())
        return json.loads(line)
    except (StopIteration, ValueError, RecursionError):
        raise ProbeError("probe_invalid_output", "probe printed no JSON")


# ---------------- adapters: probe JSON -> normalized entry -------------------

def adapt_oauth_usage(data, now, iso):
    wk = require(data, "seven_day")
    reset = parse_time(wk["resets_at"])
    entry = {"remainingPercent": round(100 - wk["utilization"]),
             "resetAt": iso(reset)}
    # Always set the sub line, otherwise the merge in main() keeps the
    # previous window's stale values.
    entry["subText"] = ""
    entry["subResetAt"] = ""
    fh = data.get("five_hour") or {}
    used = fh.get("utilization")
    if isinstance(used, bool) or not isinstance(used, (int, float)):
        # No observation (e.g. the probe could not parse the section):
        # leave the sub line empty rather than inventing a value.
        return entry
    fh_reset = (parse_time(fh["resets_at"])
                if fh.get("resets_at") else None)
    if fh_reset is not None and fh_reset <= now:
        # Expired window: the source keeps returning the dead window
        # until the service is used again, but the allowance has
        # already reset. Report a fresh, unstarted window.
        entry["subText"] = "5h 100%"
        return entry
    # Without a reset time, utilization=0 (an unstarted window) reads as
    # 100%; any other value is kept as measured.
    entry["subText"] = f"5h {round(100 - used)}%"
    if fh_reset is not None:
        entry["subResetAt"] = iso(fh_reset)
    return entry


def adapt_codex_usage(data, now, iso):
    rl = require(data, "rate_limit")
    wk, fh = require(rl, "secondary_window"), rl["primary_window"]
    reset = parse_time(wk["reset_at"])
    fh_reset = parse_time(fh["reset_at"])
    entry = {"remainingPercent": 100 - wk["used_percent"], "resetAt": iso(reset)}
    if fh_reset <= now:
        # Expired window: same normalization as in adapt_oauth_usage.
        entry["subText"] = "5h 100%"
        entry["subResetAt"] = ""
    else:
        entry["subText"] = f"5h {100 - fh['used_percent']}%"
        entry["subResetAt"] = iso(fh_reset)
    return entry


def adapt_panel_buckets(data, now, iso, svc):
    buckets = require(data, "buckets")
    weekly_keys = [k for k in buckets if k.endswith("-weekly")]
    if not weekly_keys:
        raise ProbeError("probe_missing_pool",
                         "no *-weekly bucket in probe output")
    main_key = weekly_keys[0]
    if svc.get("main_prefix"):
        main_key = f"{svc['main_prefix']}-weekly"
        if main_key not in buckets:
            raise ProbeError("probe_missing_pool",
                             f"no {main_key} bucket in probe output")
    prefix = main_key[: -len("-weekly")]
    weekly = buckets[main_key]
    wreset = parse_time(weekly["resetTime"])
    entry = {"remainingPercent": round(weekly["remainingFraction"] * 100),
             "resetAt": iso(wreset), "subText": "", "subResetAt": ""}
    fh = buckets.get(f"{prefix}-5h")
    if fh is not None:
        fh_reset = parse_time(fh["resetTime"])
        entry["subText"] = f"5h {round(fh['remainingFraction'] * 100)}%"
        entry["subResetAt"] = iso(fh_reset)
    alt_prefix = svc.get("alt_prefix")
    if alt_prefix:
        tpw = buckets.get(f"{alt_prefix}-weekly")
        if tpw is None:
            # Fail the service so the previous alt values are marked stale
            # instead of passing as a fresh measurement.
            raise ProbeError("probe_missing_pool",
                             f"no {alt_prefix}-weekly bucket in probe output")
        tpw_reset = parse_time(tpw["resetTime"])
        entry["altPercent"] = round(tpw["remainingFraction"] * 100)
        entry["altResetAt"] = iso(tpw_reset)
        entry["altCountdownText"] = countdown_text(tpw_reset, now)
        entry["altSubText"] = ""
        entry["altSubResetAt"] = ""
        tpf = buckets.get(f"{alt_prefix}-5h")
        if tpf is not None:
            tpf_reset = parse_time(tpf["resetTime"])
            entry["altSubText"] = f"5h {round(tpf['remainingFraction'] * 100)}%"
            entry["altSubResetAt"] = iso(tpf_reset)
    return entry


ADAPTERS = {"oauth_usage": adapt_oauth_usage, "codex_usage": adapt_codex_usage}


def collect_service(svc, now, iso):
    data = run_probe(svc)
    if svc["type"] == "panel_buckets":
        return adapt_panel_buckets(data, now, iso, svc)
    return ADAPTERS[svc["type"]](data, now, iso)


def reset_text(iso_str, with_date):
    """Format an ISO reset timestamp for display: 'M/D HH:MM' for the main
    (weekly) window, 'HH:MM' for the 5h window. '' when absent/unparseable."""
    if not iso_str:
        return ""
    try:
        dt = datetime.fromisoformat(iso_str)
    except Exception:
        return ""
    if with_date:
        return f"{dt.month}/{dt.day} {dt:%H:%M}"
    return f"{dt:%H:%M}"


# ---------------- Schema v1 ----------------------------------------------------

# Legacy service key -> (main pool, alt pool), as the Legacy parser maps them.
V1_DEFAULT_POOLS = {"claude": ("claude", None), "codex": ("codex", None),
                    "antigravity": ("agy-gemini", "agy-3p")}
V1_RATIO_SOURCES = ("initial", "measured")


def v1_targets(svc):
    """The service's v1 pools as (pool, line, short_applicable) tuples."""
    default_main, default_alt = V1_DEFAULT_POOLS.get(svc["key"], (None, None))
    targets = [(svc.get("v1_pool", default_main), "main",
                svc.get("v1_short_applicable", True))]
    if svc["type"] == "panel_buckets" and svc.get("alt_prefix"):
        targets.append((svc.get("v1_alt_pool", default_alt), "alt",
                        svc.get("v1_alt_short_applicable", True)))
    return targets


def check_v1_config(cfg):
    """Return the problems that make the v1 configuration unusable."""
    v1 = cfg["v1"]
    if not isinstance(v1, dict) or not isinstance(v1.get("output"), str) \
            or not v1["output"]:
        return ["v1.output is required"]
    problems = []
    if os.path.realpath(v1["output"]) == os.path.realpath(cfg["output"]):
        problems.append("v1.output must differ from output")
    if not isinstance(v1.get("publish") or {}, dict):
        problems.append("v1.publish must be an object")
    seen = set()
    for svc in cfg["services"]:
        if svc["type"] == "panel_buckets" and svc.get("alt_prefix") \
                and svc.get("main_prefix") in (None, "", svc["alt_prefix"]):
            # Bucket order must not decide which pool is which.
            problems.append(f"service {svc['key']}: set main_prefix to the "
                            "main bucket group (not alt_prefix)")
        for pool, line, applicable in v1_targets(svc):
            where = f"service {svc['key']} ({line})"
            if not isinstance(pool, str) or not pool or pool != pool.strip():
                field = "v1_pool" if line == "main" else "v1_alt_pool"
                problems.append(f"{where}: no pool assigned, set {field}")
            elif pool in seen:
                problems.append(f"{where}: pool {pool} is assigned twice")
            else:
                seen.add(pool)
            if not isinstance(applicable, bool):
                problems.append(f"{where}: short applicability must be boolean")
    return problems


def percent_int(value):
    """value as an integer 0..100, or None."""
    if type(value) not in (int, float) or not 0 <= value <= 100 \
            or value != int(value):
        return None
    return int(value)


def v1_observation(entry, line, applicable):
    """(weekly, short) from a freshly adapted Legacy entry, so both formats
    share one rounding and window normalization."""
    names = (("remainingPercent", "resetAt", "subText", "subResetAt")
             if line == "main" else
             ("altPercent", "altResetAt", "altSubText", "altSubResetAt"))
    pct, reset, sub, sub_reset = (entry.get(n) for n in names)
    pct = percent_int(pct)
    if pct is None:
        raise ProbeError("probe_parse_failed", "weekly remaining is not 0..100")
    weekly = {"remaining_percent": pct, "reset_at": reset or None}
    if not applicable:
        return weekly, {"applicable": False}
    m = re.fullmatch(r"5h (\d+)%", sub or "")
    if not m or int(m.group(1)) > 100:
        return weekly, None
    return weekly, {"remaining_percent": int(m.group(1)),
                    "reset_at": sub_reset or None, "window": "5h"}


def v1_collect(svc, fresh, failure, measured_at):
    """Per-pool results of one service for this cycle. The pools of a service
    fail together, like the Legacy entry they come from."""
    targets = v1_targets(svc)
    code = None
    observed = {}
    if failure is None:
        try:
            for pool, line, applicable in targets:
                observed[pool] = v1_observation(fresh, line, applicable)
        except Exception as e:
            code = error_code(e)
    else:
        code = error_code(failure)
    return {pool: {"code": code, "applicable": applicable,
                   "measured_at": None if code else measured_at,
                   "observed": None if code else observed[pool]}
            for pool, line, applicable in targets}


def aware_time(value):
    try:
        dt = datetime.fromisoformat(value.replace("Z", "+00:00"))
    except (AttributeError, ValueError):
        return None
    return dt if dt.tzinfo else None


def cached_observation(old, applicable):
    """(measured_at, weekly, short) of a previous v1 entry, or None."""
    try:
        measured = aware_time(old["measured_at"])
        pct = percent_int(old["weekly"]["remaining_percent"])
        reset = old["weekly"].get("reset_at")
        if measured is None or pct is None \
                or (reset is not None and aware_time(reset) is None):
            return None
        weekly = {"remaining_percent": pct, "reset_at": reset}
        if not applicable:
            return measured, weekly, {"applicable": False}
        short = old.get("short") or {}
        sub = percent_int(short.get("remaining_percent"))
        sub_reset = short.get("reset_at")
        if sub is None or (sub_reset is not None
                           and aware_time(sub_reset) is None):
            return measured, weekly, None
        return measured, weekly, {"remaining_percent": sub,
                                  "reset_at": sub_reset, "window": "5h"}
    except (KeyError, TypeError, AttributeError):
        return None


def load_ratios(cfg, now):
    """Usable ratios by pool from the estimator's file. Bad settings and
    anything missing, stale, invalid or of unknown origin only omit ratios;
    collection goes on."""
    spec = cfg["v1"].get("ratio")
    if spec is None:
        return {}
    age = spec.get("max_age_seconds") if isinstance(spec, dict) else None
    if not isinstance(spec, dict) or not isinstance(spec.get("file"), str) \
            or type(age) not in (int, float) or not age > 0:
        print("[warn] v1.ratio needs file and max_age_seconds > 0; "
              "ratios omitted", file=sys.stderr)
        return {}
    try:
        with open(spec["file"]) as fp:
            pools = json.load(fp)["pools"]
        items = list(pools.items())
    except Exception as e:
        print(f"[warn] v1 ratio file unusable: {type(e).__name__}",
              file=sys.stderr)
        return {}
    ratios = {}
    for pool, item in items:
        try:
            value = item["weekly_ratio_percent"]
            source = item["weekly_ratio_source"]
            updated = aware_time(item["updated_at"])
            age = (now - updated).total_seconds()
            if type(value) in (int, float) and 0 < value <= 100 \
                    and source in V1_RATIO_SOURCES \
                    and -60 <= age <= spec["max_age_seconds"]:
                ratios[pool] = {"weekly_ratio_percent": value,
                                "weekly_ratio_source": source}
                continue
        except Exception:
            pass
        print(f"[warn] v1 ratio omitted for {pool!r}", file=sys.stderr)
    return ratios


def load_previous_v1(path):
    try:
        with open(path) as fp:
            pools = json.load(fp)["pools"]
        return pools if isinstance(pools, dict) else {}
    except Exception:
        return {}


def build_v1(results, previous, ratios, tz, clock):
    """Assemble the snapshot. generated_at is stamped here, after every probe,
    and no measured_at may be later than it."""
    iso = make_iso(tz)
    generated = clock(tz).replace(microsecond=0)
    pools = {}
    for pool, result in results.items():
        code = result["code"]
        if code is None:
            observation = (result["measured_at"].replace(microsecond=0),
                           *result["observed"])
        else:
            observation = cached_observation(previous.get(pool),
                                             result["applicable"])
        if observation and observation[0] > generated:
            # The clock stepped back or the cache is from the future.
            observation, code = None, "probe_invalid_timestamp"
        entry = {"status": "ok"} if code is None else {"status": "error",
                                                       "error": code}
        if observation:
            measured, weekly, short = observation
            entry["measured_at"] = iso(measured)
        else:
            weekly = None
            short = None if result["applicable"] else {"applicable": False}
            entry["measured_at"] = None
        if short and result["applicable"]:
            short = {**short, **ratios.get(pool, {})}
        entry["weekly"] = weekly
        entry["short"] = short
        pools[pool] = entry
    return {"schema_version": 1, "generated_at": iso(generated),
            "collector": {"name": "usage-collector-sample"}, "pools": pools}


# ---------------- publishing ---------------------------------------------------

def write_atomic(path, content):
    """Replace path with content via a temp file in the same directory."""
    target = os.path.realpath(path)
    try:
        mode = stat.S_IMODE(os.stat(target).st_mode)
    except FileNotFoundError:
        mode = 0o644
    fd, tmp = tempfile.mkstemp(dir=os.path.dirname(target),
                               prefix=f".{os.path.basename(target)}.")
    try:
        with os.fdopen(fd, "w", encoding="utf-8") as fp:
            fp.write(content)
        os.chmod(tmp, mode)
        os.replace(tmp, target)
    finally:
        if os.path.exists(tmp):
            os.unlink(tmp)


def publish_command(cmd, content, label):
    # Any command that accepts the JSON document on stdin: scp wrapper,
    # ssh 'cat > file', an HTTP PUT, ...
    try:
        r = subprocess.run(cmd, input=content.encode(),
                           capture_output=True, timeout=120)
    except (OSError, subprocess.TimeoutExpired) as e:
        print(f"[warn] {label} failed: {type(e).__name__}", file=sys.stderr)
        return
    if r.returncode != 0:
        print(f"[warn] {label} failed: {r.stderr[:300]!r}", file=sys.stderr)



def publish(doc, cfg):
    content = json.dumps(doc, ensure_ascii=False, indent=1)
    pub = cfg.get("publish") or {}
    gist_id = pub.get("gist_id")
    if gist_id:
        try:
            payload = json.dumps(
                {"files": {"usage.json": {"content": content}}})
            pf = os.path.join(HERE, ".gist-payload.json")
            with open(pf, "w") as fp:
                fp.write(payload)
            r = run(["gh", "api", "--method", "PATCH", f"/gists/{gist_id}",
                     "--input", pf], timeout=60)
            if r.returncode != 0:
                print(f"[warn] gist patch failed: {r.stderr[:300]}",
                      file=sys.stderr)
        except (OSError, subprocess.TimeoutExpired) as e:
            # Never let the Legacy delivery stop the v1 delivery.
            print(f"[warn] gist patch failed: {type(e).__name__}",
                  file=sys.stderr)
    cmd = pub.get("command")
    if cmd:
        publish_command(cmd, content, "publish command")


# ---------------- main ---------------------------------------------------------

def current_time(tz):
    return datetime.now(tz)


def main():
    cfg = load_config()
    tz = cfg["_tz"]
    iso = make_iso(tz)
    now = current_time(tz)
    out_path = cfg["output"]
    prev = {}
    if os.path.exists(out_path):
        try:
            prev = json.load(open(out_path)).get("services", {})
        except Exception:
            prev = {}
    services, flat = {}, {}
    # Check the v1 mapping before probing. A bad v1 block disables only v1.
    v1_enabled = cfg.get("v1") is not None
    v1_failed = False
    if v1_enabled:
        for problem in check_v1_config(cfg):
            print(f"[error] v1 config: {problem}", file=sys.stderr)
            v1_enabled, v1_failed = False, True
    v1_results = {}
    for svc in cfg["services"]:
        key = svc["key"]
        entry = dict(prev.get(key, {}))
        fresh, failure = None, None
        try:
            fresh = collect_service(svc, now, iso)
            reset_dt = datetime.fromisoformat(fresh["resetAt"])
            entry.update(fresh)
            entry["countdownText"] = countdown_text(reset_dt, now)
            entry["stale"] = False
            entry["fetchedAt"] = iso(now)
        except Exception as e:
            failure = e
            entry["stale"] = True
            entry.setdefault("remainingPercent", None)
            entry.setdefault("countdownText", "—")
            print(f"[warn] {key}: {type(e).__name__}: {e}", file=sys.stderr)
        if v1_enabled:
            v1_results.update(v1_collect(svc, fresh, failure,
                                         current_time(tz)))
        entry["label"] = svc.get("label", key.upper())
        services[key] = entry
        flat[f"{key}Percent"] = entry.get("remainingPercent")
        flat[f"{key}Countdown"] = entry.get("countdownText")
        flat[f"{key}Sub"] = entry.get("subText", "")
        flat[f"{key}ResetText"] = reset_text(entry.get("resetAt"), True)
        flat[f"{key}SubResetText"] = reset_text(entry.get("subResetAt"), False)
        if "altPercent" in entry:
            flat[f"{key}AltPercent"] = entry.get("altPercent")
            flat[f"{key}AltCountdown"] = entry.get("altCountdownText")
            flat[f"{key}AltSub"] = entry.get("altSubText", "")
            flat[f"{key}AltResetText"] = reset_text(entry.get("altResetAt"), True)
            flat[f"{key}AltSubResetText"] = reset_text(entry.get("altSubResetAt"), False)
    doc = {"updatedAt": iso(now), "updatedText": now.strftime("Updated %m/%d %H:%M"),
           "services": services, "flat": flat}
    write_atomic(out_path, json.dumps(doc, ensure_ascii=False, indent=1))
    v1_content = None
    if v1_enabled:
        try:
            path = cfg["v1"]["output"]
            previous = load_previous_v1(path)
            ratios = load_ratios(cfg, current_time(tz))
            v1_doc = build_v1(v1_results, previous, ratios, tz, current_time)
            v1_content = json.dumps(v1_doc, ensure_ascii=False, indent=1,
                                    allow_nan=False) + "\n"
            write_atomic(path, v1_content)
        except Exception as e:
            print(f"[error] v1 snapshot not written: {type(e).__name__}: {e}",
                  file=sys.stderr)
            v1_content, v1_failed = None, True
    publish(doc, cfg)
    if v1_content is not None:
        # The same bytes as the local file: generated_at is never re-stamped.
        cmd = (cfg["v1"].get("publish") or {}).get("command")
        if cmd:
            publish_command(cmd, v1_content, "v1 publish command")
    print(json.dumps(doc, ensure_ascii=False))
    if v1_failed:
        sys.exit(1)


if __name__ == "__main__":
    main()

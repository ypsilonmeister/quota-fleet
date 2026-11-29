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
  The first "-weekly" bucket is the service's main line; a second weekly
  bucket (prefix configurable via "alt_prefix") becomes the "alt" line.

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
Relative "output" and "stdin_file" paths in the config are resolved
against the config file's directory.
"""
import json
import os
import subprocess
import sys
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


def run_probe(svc):
    """Run the service's probe command and return its parsed JSON output.
    The probe prints one JSON document; the last non-empty stdout line is
    used so probes may log progress on earlier lines or stderr."""
    stdin_text = None
    if svc.get("stdin_file"):
        with open(svc["stdin_file"]) as fp:
            stdin_text = fp.read()
    r = run(svc["command"], stdin_text=stdin_text,
            timeout=svc.get("timeout", 180))
    if r.returncode != 0:
        raise RuntimeError(f"probe exited {r.returncode}: {r.stderr[:200]}")
    line = next(l for l in reversed(r.stdout.splitlines()) if l.strip())
    return json.loads(line)


# ---------------- adapters: probe JSON -> normalized entry -------------------

def adapt_oauth_usage(data, now, iso):
    wk = data["seven_day"]
    reset = datetime.fromisoformat(wk["resets_at"])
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
    fh_reset = (datetime.fromisoformat(fh["resets_at"])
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
    rl = data["rate_limit"]
    wk, fh = rl["secondary_window"], rl["primary_window"]
    reset = datetime.fromtimestamp(wk["reset_at"], tz=timezone.utc)
    fh_reset = datetime.fromtimestamp(fh["reset_at"], tz=timezone.utc)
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
    buckets = data["buckets"]
    weekly_keys = [k for k in buckets if k.endswith("-weekly")]
    if not weekly_keys:
        raise RuntimeError("no *-weekly bucket in probe output")
    main_key = weekly_keys[0]
    prefix = main_key[: -len("-weekly")]
    weekly = buckets[main_key]
    wreset = datetime.fromisoformat(weekly["resetTime"].replace("Z", "+00:00"))
    entry = {"remainingPercent": round(weekly["remainingFraction"] * 100),
             "resetAt": iso(wreset), "subText": "", "subResetAt": ""}
    fh = buckets.get(f"{prefix}-5h")
    if fh is not None:
        fh_reset = datetime.fromisoformat(fh["resetTime"].replace("Z", "+00:00"))
        entry["subText"] = f"5h {round(fh['remainingFraction'] * 100)}%"
        entry["subResetAt"] = iso(fh_reset)
    alt_prefix = svc.get("alt_prefix")
    if alt_prefix:
        tpw = buckets.get(f"{alt_prefix}-weekly")
        if tpw is None:
            # Fail the service so the previous alt values are marked stale
            # instead of passing as a fresh measurement.
            raise RuntimeError(f"no {alt_prefix}-weekly bucket in probe output")
        tpw_reset = datetime.fromisoformat(
            tpw["resetTime"].replace("Z", "+00:00"))
        entry["altPercent"] = round(tpw["remainingFraction"] * 100)
        entry["altResetAt"] = iso(tpw_reset)
        entry["altCountdownText"] = countdown_text(tpw_reset, now)
        entry["altSubText"] = ""
        entry["altSubResetAt"] = ""
        tpf = buckets.get(f"{alt_prefix}-5h")
        if tpf is not None:
            tpf_reset = datetime.fromisoformat(
                tpf["resetTime"].replace("Z", "+00:00"))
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


# ---------------- publishing ---------------------------------------------------

def publish(doc, cfg):
    content = json.dumps(doc, ensure_ascii=False, indent=1)
    pub = cfg.get("publish") or {}
    gist_id = pub.get("gist_id")
    if gist_id:
        payload = json.dumps({"files": {"usage.json": {"content": content}}})
        pf = os.path.join(HERE, ".gist-payload.json")
        with open(pf, "w") as fp:
            fp.write(payload)
        r = run(["gh", "api", "--method", "PATCH", f"/gists/{gist_id}",
                 "--input", pf], timeout=60)
        if r.returncode != 0:
            print(f"[warn] gist patch failed: {r.stderr[:300]}", file=sys.stderr)
    cmd = pub.get("command")
    if cmd:
        # Any command that accepts the JSON document on stdin: scp wrapper,
        # ssh 'cat > file', an HTTP PUT, ...
        r = subprocess.run(cmd, input=content.encode(),
                           capture_output=True, timeout=120)
        if r.returncode != 0:
            print(f"[warn] publish command failed: {r.stderr[:300]!r}",
                  file=sys.stderr)


# ---------------- main ---------------------------------------------------------

def main():
    cfg = load_config()
    tz = cfg["_tz"]
    iso = make_iso(tz)
    now = datetime.now(tz)
    out_path = cfg["output"]
    prev = {}
    if os.path.exists(out_path):
        try:
            prev = json.load(open(out_path)).get("services", {})
        except Exception:
            prev = {}
    services, flat = {}, {}
    for svc in cfg["services"]:
        key = svc["key"]
        entry = dict(prev.get(key, {}))
        try:
            fresh = collect_service(svc, now, iso)
            reset_dt = datetime.fromisoformat(fresh["resetAt"])
            entry.update(fresh)
            entry["countdownText"] = countdown_text(reset_dt, now)
            entry["stale"] = False
            entry["fetchedAt"] = iso(now)
        except Exception as e:
            entry["stale"] = True
            entry.setdefault("remainingPercent", None)
            entry.setdefault("countdownText", "—")
            print(f"[warn] {key}: {type(e).__name__}: {e}", file=sys.stderr)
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
    with open(out_path, "w") as fp:
        json.dump(doc, fp, ensure_ascii=False, indent=1)
    publish(doc, cfg)
    print(json.dumps(doc, ensure_ascii=False))


if __name__ == "__main__":
    main()

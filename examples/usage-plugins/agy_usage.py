#!/usr/bin/env python3
"""Quota-fleet usage plugin for Antigravity (agy).

Runs `agy usage --json` and emits the quota-fleet plugin contract JSON to stdout.
Uses Python 3 standard library only and ensures any spawned child process is
terminated and reaped on exit, timeout, or SIGTERM/SIGHUP.
"""
import hashlib
import json
import os
import shutil
import signal
import subprocess
import sys
import time
from typing import Any, Dict, Optional

DEFAULT_TIMEOUT_SEC = 8.0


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


def resolve_bucket_prefix() -> str:
    explicit = os.environ.get("AGY_BUCKET_PREFIX", "").strip()
    if explicit:
        return explicit
    pool = os.environ.get("QF_POOL", "").strip().lower()
    if pool == "agy-3p" or pool.endswith("-3p"):
        return "3p"
    return "gemini"


def parse_agy_usage_json(doc: Dict[str, Any], prefix: str, account_fp: str) -> Dict[str, Any]:
    groups = (
        doc.get("command", {}).get("data", {}).get("groups")
        or doc.get("data", {}).get("groups")
        or doc.get("groups")
        or []
    )
    buckets: Dict[str, Dict[str, Any]] = {}
    if isinstance(groups, list):
        for group in groups:
            if not isinstance(group, dict):
                continue
            for bucket in group.get("buckets") or []:
                if not isinstance(bucket, dict):
                    continue
                bid = bucket.get("id") or bucket.get("bucket_id") or bucket.get("name")
                if isinstance(bid, str) and bid:
                    buckets[bid] = bucket

    def extract(bucket_key: str) -> tuple[Optional[float], Optional[str]]:
        b = buckets.get(bucket_key)
        if not isinstance(b, dict):
            return None, None
        rf = b.get("remaining_fraction")
        if rf is None:
            rf = b.get("remainingFraction")
        pct: Optional[float] = None
        if isinstance(rf, (int, float)) and not isinstance(rf, bool):
            pct = round(max(0.0, min(100.0, float(rf) * 100.0)), 4)
        reset = b.get("reset_time") or b.get("resetTime")
        reset_str = str(reset) if isinstance(reset, str) and reset.strip() else None
        return pct, reset_str

    weekly_pct, reset_at = extract(f"{prefix}-weekly")
    short_pct, short_reset_at = extract(f"{prefix}-5h")
    if weekly_pct is None and short_pct is None:
        raise ValueError(f"no remaining_fraction found for prefix {prefix!r}")

    return {
        "weekly_remaining_pct": weekly_pct,
        "short_remaining_pct": short_pct,
        "reset_at": reset_at,
        "short_reset_at": short_reset_at,
        "account_fp": account_fp,
        "granularity": "fractional",
    }


def main() -> int:
    agy_bin = resolve_bin("AGY_BIN", "~/.local/bin/agy", "agy")
    timeout = resolve_timeout("AGY_PROBE_TIMEOUT")
    prefix = resolve_bucket_prefix()
    state_dir = os.path.expanduser(
        os.environ.get("AGY_STATE_DIR", "").strip()
        or "~/.gemini/antigravity-cli/conversations"
    )
    account_fp = compute_account_fp(state_dir)

    holder: Dict[str, Optional[subprocess.Popen]] = {"proc": None}

    def on_signal(signum: int, _frame: Any) -> None:
        terminate_proc(holder["proc"])
        sys.exit(128 + signum)

    signal.signal(signal.SIGTERM, on_signal)
    signal.signal(signal.SIGHUP, on_signal)

    try:
        proc = subprocess.Popen(
            [agy_bin, "usage", "--json"],
            stdin=subprocess.DEVNULL,
            stdout=subprocess.PIPE,
            stderr=subprocess.PIPE,
            text=True,
            close_fds=True,
        )
        holder["proc"] = proc
        stdout, stderr = proc.communicate(timeout=timeout)
    except subprocess.TimeoutExpired:
        terminate_proc(holder["proc"])
        print(f"agy_usage: timed out after {timeout:.1f}s", file=sys.stderr)
        return 1
    except OSError as exc:
        print(f"agy_usage: failed to launch {agy_bin}: {exc}", file=sys.stderr)
        return 127 if isinstance(exc, FileNotFoundError) else 126
    finally:
        terminate_proc(holder["proc"])

    if proc.returncode != 0:
        detail = (stderr or "").strip()
        print(f"agy_usage: agy exited with code {proc.returncode}: {detail}", file=sys.stderr)
        return 1

    try:
        doc = json.loads(stdout)
        result = parse_agy_usage_json(doc, prefix, account_fp)
    except Exception as exc:
        print(f"agy_usage: parse error: {exc}", file=sys.stderr)
        return 1

    print(json.dumps(result))
    return 0


if __name__ == "__main__":
    sys.exit(main())

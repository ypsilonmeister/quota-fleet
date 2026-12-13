#!/usr/bin/env python3
"""Quota-fleet usage plugin for Codex CLI.

Runs `codex app-server --stdio` and calls JSON-RPC `initialize` -> `initialized` ->
`account/rateLimits/read`. Assigns short/weekly windows by `windowDurationMins`
(`<= 360` -> short, `>= 1440` -> weekly; fallback to primary/secondary only when
`windowDurationMins` is missing).

Uses Python 3 standard library only and ensures any spawned child process is
terminated and reaped on exit, timeout, or SIGTERM/SIGHUP.
"""
import hashlib
import json
import os
import select
import shutil
import signal
import subprocess
import sys
import time
from datetime import datetime, timezone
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


def format_reset_epoch(val: Any) -> Optional[str]:
    if isinstance(val, (int, float)) and not isinstance(val, bool):
        return datetime.fromtimestamp(float(val), tz=timezone.utc).strftime("%Y-%m-%dT%H:%M:%SZ")
    if isinstance(val, str) and val.strip():
        return val.strip()
    return None


def remaining_from_used(used: Any) -> Optional[float]:
    if not isinstance(used, (int, float)) or isinstance(used, bool):
        return None
    rem = max(0.0, min(100.0, 100.0 - float(used)))
    if rem.is_integer():
        return int(rem)
    return round(rem, 4)


def parse_rate_limits_result(result: Dict[str, Any], account_fp: str) -> Dict[str, Any]:
    limits = result.get("rateLimits")
    if not isinstance(limits, dict):
        raise ValueError("missing rateLimits in response")

    primary = limits.get("primary")
    secondary = limits.get("secondary")

    short_win: Optional[Dict[str, Any]] = None
    weekly_win: Optional[Dict[str, Any]] = None

    for key, win in (("primary", primary), ("secondary", secondary)):
        if not isinstance(win, dict):
            continue
        mins = win.get("windowDurationMins")
        if isinstance(mins, (int, float)) and not isinstance(mins, bool):
            if mins <= 360 and short_win is None:
                short_win = win
            elif mins >= 1440 and weekly_win is None:
                weekly_win = win
        else:
            if key == "primary" and short_win is None:
                short_win = win
            elif key == "secondary" and weekly_win is None:
                weekly_win = win

    weekly_pct: Optional[float] = None
    reset_at: Optional[str] = None
    if isinstance(weekly_win, dict):
        used = weekly_win.get("usedPercent")
        if used is None:
            used = weekly_win.get("used_percent")
        weekly_pct = remaining_from_used(used)
        reset_at = format_reset_epoch(weekly_win.get("resetsAt") or weekly_win.get("reset_at"))

    short_pct: Optional[float] = None
    short_reset_at: Optional[str] = None
    if isinstance(short_win, dict):
        used = short_win.get("usedPercent")
        if used is None:
            used = short_win.get("used_percent")
        short_pct = remaining_from_used(used)
        short_reset_at = format_reset_epoch(short_win.get("resetsAt") or short_win.get("reset_at"))

    if weekly_pct is None and short_pct is None:
        raise ValueError("no window usedPercent found in rateLimits")

    return {
        "weekly_remaining_pct": weekly_pct,
        "short_remaining_pct": short_pct,
        "reset_at": reset_at,
        "short_reset_at": short_reset_at,
        "account_fp": account_fp,
        "granularity": "integer_percent",
    }


def read_jsonrpc_response(
    stdout_fd: int,
    buf: bytearray,
    target_id: int,
    deadline: float,
) -> Dict[str, Any]:
    while True:
        nl = buf.find(b"\n")
        if nl >= 0:
            line = bytes(buf[:nl]).decode("utf-8", "replace").strip()
            del buf[: nl + 1]
            if not line:
                continue
            try:
                msg = json.loads(line)
            except json.JSONDecodeError:
                continue
            if isinstance(msg, dict) and msg.get("id") == target_id:
                return msg
            continue

        remaining = deadline - time.monotonic()
        if remaining <= 0:
            raise TimeoutError(f"timed out waiting for JSON-RPC response id={target_id}")
        ready, _, _ = select.select([stdout_fd], [], [], min(remaining, 0.25))
        if not ready:
            continue
        try:
            chunk = os.read(stdout_fd, 65536)
        except BlockingIOError:
            continue
        if not chunk:
            raise EOFError(f"app-server closed stdout before id={target_id}")
        buf.extend(chunk)


def send_jsonrpc(proc: subprocess.Popen, payload: Dict[str, Any]) -> None:
    assert proc.stdin is not None
    raw = (json.dumps(payload) + "\n").encode("utf-8")
    proc.stdin.write(raw)
    proc.stdin.flush()


def main() -> int:
    codex_bin = resolve_bin("CODEX_BIN", "~/.local/bin/codex", "codex")
    timeout = resolve_timeout("CODEX_PROBE_TIMEOUT")
    codex_home = os.path.expanduser(os.environ.get("CODEX_HOME", "").strip() or "~/.codex")
    account_fp = compute_account_fp(codex_home)

    holder: Dict[str, Optional[subprocess.Popen]] = {"proc": None}

    def on_signal(signum: int, _frame: Any) -> None:
        terminate_proc(holder["proc"])
        sys.exit(128 + signum)

    signal.signal(signal.SIGTERM, on_signal)
    signal.signal(signal.SIGHUP, on_signal)

    try:
        proc = subprocess.Popen(
            [codex_bin, "app-server", "--stdio"],
            stdin=subprocess.PIPE,
            stdout=subprocess.PIPE,
            stderr=subprocess.PIPE,
            bufsize=0,
            close_fds=True,
        )
        holder["proc"] = proc
    except OSError as exc:
        print(f"codex_usage: failed to launch {codex_bin}: {exc}", file=sys.stderr)
        return 127 if isinstance(exc, FileNotFoundError) else 126

    try:
        assert proc.stdout is not None
        stdout_fd = proc.stdout.fileno()
        os.set_blocking(stdout_fd, False)
        buf = bytearray()
        deadline = time.monotonic() + timeout

        send_jsonrpc(
            proc,
            {
                "jsonrpc": "2.0",
                "id": 1,
                "method": "initialize",
                "params": {"clientInfo": {"name": "quota-fleet-usage-plugin", "version": "1.0"}},
            },
        )
        init_resp = read_jsonrpc_response(stdout_fd, buf, 1, deadline)
        if "error" in init_resp:
            raise RuntimeError(f"initialize failed: {init_resp['error']}")

        send_jsonrpc(proc, {"jsonrpc": "2.0", "method": "initialized", "params": {}})
        send_jsonrpc(proc, {"jsonrpc": "2.0", "id": 2, "method": "account/rateLimits/read", "params": {}})
        rl_resp = read_jsonrpc_response(stdout_fd, buf, 2, deadline)
        if "error" in rl_resp:
            raise RuntimeError(f"account/rateLimits/read failed: {rl_resp['error']}")

        result = parse_rate_limits_result(rl_resp.get("result") or {}, account_fp)
    except TimeoutError as exc:
        print(f"codex_usage: {exc}", file=sys.stderr)
        return 1
    except Exception as exc:
        stderr_tail = ""
        if proc.stderr is not None:
            try:
                os.set_blocking(proc.stderr.fileno(), False)
                stderr_tail = proc.stderr.read().decode("utf-8", "replace").strip()
            except Exception:
                pass
        msg = f"codex_usage: {exc}"
        if stderr_tail:
            msg += f" ({stderr_tail})"
        print(msg, file=sys.stderr)
        return 1
    finally:
        if proc.stdin is not None:
            try:
                proc.stdin.close()
            except OSError:
                pass
        terminate_proc(proc)

    print(json.dumps(result))
    return 0


if __name__ == "__main__":
    sys.exit(main())

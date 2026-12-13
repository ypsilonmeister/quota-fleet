# Usage Plugins for `quota-fleet`

External quota-measurement plugins invoked by `quota-fleet` at job start (`QF_BOUNDARY=start`) and job exit (`QF_BOUNDARY=end`) when a pool sets `usage_plugin`.

These scripts live outside the `quota-fleet` binary and can be updated or replaced without rebuilding or redeploying `quota-fleet`.

## Configuration (`fleet.yaml`)

```yaml
pools:
  agy-gemini:
    weekly_hours: 168
    usage_plugin: "/opt/quota-fleet/plugins/agy_usage.py"
  codex:
    weekly_hours: 168
    usage_plugin: "/opt/quota-fleet/plugins/codex_usage.py"
  claude:
    weekly_hours: 168
    usage_plugin: "/opt/quota-fleet/plugins/claude_usage.py"
```

## Deployment & Host Placement

1. `pools.<name>.usage_plugin` is executed via `sh -c` on `job.Host` (both local and SSH worker hosts).
2. Deploy the plugin scripts to the **exact same path** on every execution host that runs jobs for that pool and ensure execute permissions (`chmod +x`):

   ```bash
   for host in worker-1 worker-2; do
     ssh "$host" "mkdir -p /opt/quota-fleet/plugins"
     scp examples/usage-plugins/*.py "$host:/opt/quota-fleet/plugins/"
     ssh "$host" "chmod +x /opt/quota-fleet/plugins/*.py"
   done
   ```

3. Verify the plugin directly on each host before enabling it in `fleet.yaml`:

   ```bash
   QF_POOL=agy-gemini QF_JOB_ID=1 QF_AGENT=agy QF_MODEL=gemini-3.1-pro QF_HOST=local QF_BOUNDARY=start \
     /opt/quota-fleet/plugins/agy_usage.py
   ```

4. If a plugin is missing (`exit 127`) or not executable (`exit 126`) on a worker host, `quota-fleet` does **not** fail the job; it records `status: "error"`, `error: "plugin_exec_error"` (along with the trailing 512 bytes of `stderr`) on `usage_start` / `usage_end` and proceeds normally.

## Python Dependencies

- The initial scripts in `examples/usage-plugins/*.py` use the **Python 3 standard library only** (`pyte` is not required and they work under `TERM=dumb`).
- If you deploy custom screen-scraping plugins (for example adapted from `examples/usage-collector/probes/`), packages such as `pyte` are a **plugin-side dependency**: install them in the target host's Python environment / virtualenv and point the plugin script's shebang (e.g. `#!/opt/quota-fleet/venv/bin/python3`) to it.

## Plugin Contract

### Environment Variables (`fleet` -> plugin)

| Variable | Description |
|---|---|
| `QF_POOL` | Resolved pool name (`agy_usage.py` uses `agy-3p` -> `3p`, otherwise `gemini`) |
| `QF_JOB_ID` | Numeric job ID |
| `QF_AGENT` | `job.Agent` |
| `QF_MODEL` | `job.Model` |
| `QF_HOST` | `job.Host` |
| `QF_BOUNDARY` | `"start"` or `"end"` |

### Stdout JSON Contract (plugin -> `fleet`)

Exit code `0` with a single JSON object on stdout (max 64 KiB):

```json
{
  "weekly_remaining_pct": 95.73,
  "short_remaining_pct": 85.52,
  "reset_at": "2026-12-19T23:04:43Z",
  "short_reset_at": "2026-12-13T03:59:58Z",
  "account_fp": "9f86d081884c7d659a2feaa0c55ad015",
  "granularity": "fractional"
}
```

- All fields are optional (`null` or omitted when unavailable), except at least one of `weekly_remaining_pct` or `short_remaining_pct` must be a valid number (`0`..`100`) for `status: "ok"`.
- `granularity`: `"fractional"`, `"integer_percent"`, or omitted/`""`.

### Timeout & Child Process Cleanup

- `quota-fleet` enforces a 10-second command timeout (`DefaultUsagePluginTimeout = 10s`).
- Plugins must enforce a shorter self-timeout (`USAGE_PLUGIN_TIMEOUT=8`, `< 10s`), avoid detaching process groups (`setsid` / `start_new_session=True`), and terminate + reap any spawned child processes in `finally` and `SIGTERM`/`SIGHUP` handlers so no orphan processes remain.

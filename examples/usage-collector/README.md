# usage-collector (sample)

A working sample of a usage snapshot producer for quota-fleet's Quota
Gate: it collects the remaining quota of several AI coding subscriptions
and writes a snapshot file in the **Legacy format** (`updatedAt` /
`services`). Read it with `quota.usage_format: legacy` in `fleet.yaml`.
With a `v1` config block it also writes Schema v1 (`schema_version: 1`,
[docs/23](../../docs/23-usage-snapshot.md)) to a [second file](#schema-v1-output).

**This is a reference sample, not a supported component.** It is one way
to produce the snapshot; the fleet's contract is the file format, and any
producer that writes a format the fleet reads works.

## How it works

Each service is measured by a small *probe* and normalized by an adapter:

- Probes are **screen-reading**: they drive the vendor's official CLI in
  a pty and parse the usage panel the CLI itself renders (Claude Code
  `/usage`, Codex `/status`, Antigravity `/usage`). No credential files
  are read and no usage API is called.
- `collect.py` merges the results into one snapshot. On a per-service
  failure it keeps the previous values and marks them stale.
- Short (5h) windows: `oauth_usage` and `codex_usage` report an expired
  window as a fresh 100% line, never as the dead window's leftovers.
  `oauth_usage` also reports 100% for a window without a reset time, but
  only when its utilization is explicitly 0; a missing window or value
  leaves the 5h line empty. While weekly quota remains, Legacy mode then
  reports the pool as `short_window_null`, which `enforce` does not hold
  on by itself. `panel_buckets` passes through what the probe reports.

## Files

- `collect.py` — the collector. Services are declared in config as a
  probe command plus an adapter type.
- `probes/` — the three screen-reading probes (JSON contract with the
  collector). Require `pyte` (`pip install pyte`) and the CLIs logged in.
- `config.example.json` — copy to `config.json` and edit the commands
  (typically `ssh <host> /path/to/venv/bin/python -` with the probe as
  `stdin_file`). Relative `output` and `stdin_file` paths are resolved
  against the config file's directory.

## Schema v1 output

```json
"v1": {
  "output": "./usage-v1.json",
  "publish": {"command": ["ssh", "fleet-host", "/path/to/atomic_deploy.sh", "-",
                          "/var/lib/quota-fleet/usage-v1.json", "/path/to/quota-fleet"]},
  "ratio": {"file": "./ratio.json", "max_age_seconds": 7200}
}
```

Remove the `v1` block to write Legacy only.

- Both formats come from one probe run. `v1.output` must differ from
  `output`. `v1.publish.command` receives the local file's exact bytes;
  to resend, send that file again rather than collecting again. Deliver
  through [`atomic_deploy.sh`](../usage-generator/atomic_deploy.sh),
  which validates, rejects older generations and renames atomically.
- Pools: `claude` → `claude`, `codex` → `codex`, `antigravity` →
  `agy-gemini` (main) and `agy-3p` (alt). Other service keys need
  `v1_pool` (and `v1_alt_pool` with `alt_prefix`). A panel service with
  `alt_prefix` also needs `main_prefix`. Set `v1_short_applicable: false`
  (`v1_alt_short_applicable`) for a pool without a short window. A bad
  mapping skips v1, still writes Legacy, and exits `1`.
- A failed pool is `status: "error"` with a fixed diagnostic code (never
  probe output) and keeps the last values and `measured_at` of the
  previous v1 file, or `null` if there are none. The main and alt pools
  of one service fail together.
- `v1.ratio` (optional) is read each cycle. The ratio estimator, which
  is not part of this repository, owns the values and their origin:

  ```json
  {"pools": {"claude": {"weekly_ratio_percent": 10,
                        "weekly_ratio_source": "initial",
                        "updated_at": "2026-11-26T20:00:00Z"}}}
  ```

  `weekly_ratio_source` is `initial` or `measured`; the keys are v1 pool
  names. Write the file atomically. An entry that is missing, invalid or
  older than `max_age_seconds` is left out of the snapshot. Pools whose
  short window is missing or not applicable carry no ratio.
- Invalid `v1.ratio` settings (no `file`, or `max_age_seconds` not a
  number above 0) only warn and omit all ratios. v1 is still written and
  published, and the settings alone do not change the exit code.

Switching `serve` to v1: [docs/23 §8](../../docs/23-usage-snapshot.md#8-moving-the-sample-collector-to-schema-v1).

Tests: `python3 -m unittest discover -s examples/usage-collector`.

## Caveats

- Panel reset times are minute-precision and shown in the host's local
  timezone; the probes infer the year for dates.
- Screen reading depends on the CLIs' panel layout. A vendor UI refresh
  can break a parser; only the probe needs fixing when that happens.
- Codex's probe passes `-c check_for_update_on_startup=false` because
  the self-updater shells out to npm and kills the TUI when npm is
  absent.

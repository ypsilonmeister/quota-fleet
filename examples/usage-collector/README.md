# usage-collector (sample)

A working sample of a usage snapshot producer for quota-fleet's Quota
Gate: it collects the remaining quota of several AI coding subscriptions
and writes a snapshot file in the **Legacy format** (`updatedAt` /
`services`). Read it with `quota.usage_format: legacy` in `fleet.yaml`.
It does **not** write the Schema v1 (`schema_version: 1`) defined in
[docs/23](../../docs/23-usage-snapshot.md), so `usage_format: v1` rejects
it.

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

## Caveats

- Panel reset times are minute-precision and shown in the host's local
  timezone; the probes infer the year for dates.
- Screen reading depends on the CLIs' panel layout. A vendor UI refresh
  can break a parser; only the probe needs fixing when that happens.
- Codex's probe passes `-c check_for_update_on_startup=false` because
  the self-updater shells out to npm and kills the TUI when npm is
  absent.

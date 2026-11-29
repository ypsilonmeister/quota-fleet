# usage-collector (sample)

A working sample of a usage snapshot producer for quota-fleet's Quota
Gate: it collects the remaining quota of several AI coding subscriptions
and writes the snapshot file described in docs/23.

**This is a reference sample, not a supported component.** It is one way
to produce the snapshot; the fleet's contract is the file format, and any
producer that writes it works.

## How it works

Each service is measured by a small *probe* and normalized by an adapter:

- Probes are **screen-reading**: they drive the vendor's official CLI in
  a pty and parse the usage panel the CLI itself renders (Claude Code
  `/usage`, Codex `/status`, Antigravity `/usage`). No credential files
  are read and no usage API is called.
- `collect.py` merges the results into one snapshot. On a per-service
  failure it keeps the previous values and marks them stale. Short
  windows are normalized: an expired or not-yet-started window is
  reported as a fresh 100% line, never as the dead window's leftovers.

## Files

- `collect.py` — the collector. Services are declared in config as a
  probe command plus an adapter type.
- `probes/` — the three screen-reading probes (JSON contract with the
  collector). Require `pyte` (`pip install pyte`) and the CLIs logged in.
- `config.example.json` — copy to `config.json` and edit the commands
  (typically `ssh <host> /path/to/venv/bin/python -` with the probe as
  `stdin_file`).

## Caveats

- Panel reset times are minute-precision and shown in the host's local
  timezone; the probes infer the year for dates.
- Screen reading depends on the CLIs' panel layout. A vendor UI refresh
  can break a parser; only the probe needs fixing when that happens.
- Codex's probe passes `-c check_for_update_on_startup=false` because
  the self-updater shells out to npm and kills the TUI when npm is
  absent.

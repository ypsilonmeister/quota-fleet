# quota-fleet

quota-fleet is a Go program that queues jobs for **coding-agent CLIs** (such as
Claude Code and Codex) on machines you own, launches them, checks finished jobs
against their acceptance criteria, and can hold new jobs while a **flat-rate
subscription quota** pool is measured as exhausted.

This repository holds the implementation and its design documents, including the
operating rules for an implement → review → fix pipeline.

> **Vendor terms:** agents run through each vendor's official CLI, under your own
> logged-in account. quota-fleet does not switch accounts or reuse CLI login
> credentials. Use it within each vendor's terms.
>
> Unofficial personal project, not affiliated with Anthropic, OpenAI, or Google.
>
> Most design docs in `docs/` are written in Japanese (01–05 and 23 are English).

![quota-fleet web UI dashboard: job counts by status, quota per pool with one pool exhausted, running jobs, held jobs and recent deliveries](docs/images/ui-dashboard.png)

<sub>The real web UI of a local `quota-fleet serve`, filled with sample data:
`runtime.adapter: mock` (no agent is launched), made-up jobs and hosts, and a
synthetic usage snapshot.</sub>

In one night, in the private deployment that preceded this
implementation, two chains stalled when a provider's short quota window
emptied mid-run — the coordinator had to move the remaining links to a
different agent family by hand. quota-fleet's answer is the Quota Gate:
when a pool is measured exhausted, new jobs are **held**, not failed, and
released automatically when the pool recovers.

**Who this is for:** you run coding agents on several flat-rate plans at
once; you have lost overnight runs to a quota window emptying; or you want
a mechanism — not a babysitting human, and not another AI manager — to
absorb quota shocks. If you mostly work interactively on a single plan,
you probably do not need it.

<details>
<summary>Jobs page, chain view (same sample data)</summary>

![quota-fleet web UI jobs page in chain view, showing parent and child jobs with their status, agent and host](docs/images/ui-jobs.png)

</details>

## How it fits together

```mermaid
flowchart TD
    COORD["Coordinator / CLI / UI / MCP<br/>jobs (all); chains (API / CLI)"]
    SNAP["Usage snapshot file<br/>(external, optional)"]
    GATE["Quota Gate<br/>optional; off by default"]
    STORE[("SQLite job store<br/>jobs, held jobs, outbox")]
    DISP["Dispatcher<br/>polls outbox"]
    SIG["Signal file<br/>append-only audit log"]
    LAUNCH["Launcher<br/>claims queued jobs"]
    subgraph HOSTS["Worker hosts (SSH / local)"]
        AGENT["Agent CLI"]
    end
    SHEP["Shepherd<br/>collects, evaluates, delivers"]
    CHAIN["Chain Driver<br/>advances chain runs"]
    REC["Reconciler<br/>recovers or reports stuck work"]

    COORD -->|POST /jobs, POST /chains| GATE
    SNAP -->|read by| GATE
    GATE -->|queue, or hold when enforced| STORE
    STORE -->|pending outbox| DISP
    DISP -->|append| SIG
    DISP -->|wake in-process| LAUNCH
    LAUNCH -->|claim by CAS| STORE
    LAUNCH -->|launch| AGENT
    SHEP -->|inspect & collect results| AGENT
    SHEP -->|record done / failed| STORE
    CHAIN -->|read finished steps| STORE
    CHAIN -->|register next step| GATE
    REC -->|patrol & recover| STORE
```

`quota-fleet serve` runs the HTTP API, Quota Gate, Dispatcher, Launcher,
Shepherd, Chain Driver, and Reconciler in one process. The Quota Gate is off by
default and holds jobs only with `gate_mode: enforce` (using an external usage
snapshot and/or [reactive cooldown](docs/03-quota-gate.md#reactive-pool-cooldown));
`quota-fleet job create` calls `POST /jobs` (going through the gate) by default,
and only bypasses it when `--direct` is passed. For the conceptual architecture
and how the current binary differs from it, see
[docs/01](docs/01-architecture.md#differences-in-the-current-implementation)
(and [docs/06](docs/06-implementation-design.md) for the implementation
design).

## Case study

The design was extracted from a private deployment that develops
[clipboard-translator](https://github.com/ypsilonmeister/clipboard-translator)
and shipped its v0.11.0 release. These facts describe that deployment, which
preceded the Go implementation here ([full case study](docs/05-case-study.md)):

- Across the v0.11.0 release cycle (16–19 November 2026), the pipeline
  processed 55 pull requests for that repository (PRs #201–#273), every one
  of them merged. Each was implemented by one agent family, reviewed by
  another, and merged by the maintainer.
- In one night, two chains lost their gate jobs when a provider's short quota
  window emptied. The coordinator moved the remaining links to a different agent
  family instead of restarting the tickets. This incident is why the Quota Gate
  holds jobs instead of letting them fail.
- The maintainer's hands-on work in that release cycle was choosing an icon, one
  manual verification on a real device, confirming two semantic decisions on pull
  requests, merging, and giving the release go.

Articles by the maintainer (in Japanese):

- [AIに実装させ、別のAIにレビューさせる。最後に判断するのは人間。](https://qiita.com/ypsilonmeister/items/16837183d6fc14d84cf3)
  — review as a pipeline step (10 December 2026)
- [Claude Codeの利用枠を計算資源として扱うジョブスケジューラを作った](https://qiita.com/ypsilonmeister/items/c3fa78afc5f775be8f9e)
  — treating flat-rate quota as a compute resource (20 December 2026)

## Status

**Implemented and running in the maintainer's own deployment:** the
core runtime (job store,
Quota Gate hold/release, self-driving chain runs, web UI, MCP server,
scoped tokens) — the folded list below has the details. **In observation:**
pace-based pool ranking runs in shadow mode only; it has not diverged from
the current heuristic in measurement, and promotion is deferred until
cases with several simultaneously healthy pools accumulate
([#57](https://github.com/ypsilonmeister/quota-fleet/issues/57)).
**Not yet implemented:** Selector stage S3, and superseding held jobs.
Using a different model family for review is recommended but deliberately not
enforced ([#166](https://github.com/ypsilonmeister/quota-fleet/issues/166);
the enforcement proposal, [#61](https://github.com/ypsilonmeister/quota-fleet/issues/61),
was closed as superseded by that decision).

<details>
<summary>Full status</summary>

> Status: **active implementation**.
>
> Implemented:
>
> - **Core runtime** ([docs/06](docs/06-implementation-design.md)): SQLite job
>   store, HTTP API, Dispatcher/Launcher/Shepherd/Reconciler, SSH/local
>   adapter, Quota Gate (hold/release and
>   [reactive cooldown](docs/03-quota-gate.md#reactive-pool-cooldown)),
>   acceptance Evaluator, and file/webhook Notifier (code implemented;
>   production cut-over criteria in docs/06 are tracked separately).
> - **Rate-limit (429) requeue**
>   ([docs/03](docs/03-quota-gate.md#rate-limit-requeue); opt-in via
>   `quota.requeue.enabled: true`, default `false`; requires
>   `gate_mode: enforce` and cooldown on a configured pool): a claimed job whose
>   failed run is detected as a provider quota or rate-limit error goes back to
>   `queued` instead of `failed`. These retries are counted in
>   `rate_limit_retries`, separately from `attempts`, up to `max_retries`
>   (default 3) per job; the next hit fails the job. The only backoff is the
>   [pool cooldown](docs/03-quota-gate.md#reactive-pool-cooldown) (by default
>   5 minutes, doubling up to 60 minutes), and the job can move to a healthy
>   declared `alt_pools` entry. A chain run's publish step is not requeued
>   unless it sets `on_rate_limit: requeue`.
> - **Embedded web UI** at `/ui/` ([docs/07](docs/07-ui-and-mcp.md)): model
>   pick list and automatic pool derivation ([docs/11](docs/11-ui-models.md)).
> - **MCP server**: stdio (`quota-fleet mcp`, [docs/07](docs/07-ui-and-mcp.md))
>   and Streamable HTTP (`/mcp`, [docs/13](docs/13-mcp-http.md); enable with
>   `api.mcp_http: true`).
> - **Scoped API tokens** (`api.tokens`, [docs/12](docs/12-api-tokens.md)).
> - **Usage snapshot Schema v1** and `quota-fleet usage validate`
>   ([docs/23](docs/23-usage-snapshot.md); enabled with `quota.usage_format: v1`,
>   default `legacy`).
> - **Selector** ([docs/19](docs/19-selector.md);
>   `selector.mode: off | record | apply`, default `off`): fills unspecified
>   agent, model, and pool fields from role, weight, and quota health without
>   overriding explicit values.
> - **Self-driving chain runs** (Chain Driver, [docs/22](docs/22-chain-runs.md)):
>   `POST /chains` or `quota-fleet chain create` advances implement → review →
>   fix rounds automatically and publishes only on a valid `ok_to_merge`
>   verdict.
> - **Operator skills** ([skills/](skills/README.md)): Issue-writing and
>   chain-design guides for coordinators and agents (bundled only; not
>   auto-installed).
> - **Review gate** ([docs/18](docs/18-review-gate.md); opt-in via
>   `review_gate.enabled: true`): `POST /decision/review-verdict` calls Google's
>   Gemini Decision API (`gemini-decision-1`) to judge a review report as
>   `ok_to_merge` or `changes_needed` (requires an API key and an
>   `operate`-scoped token).
> - **Per-job reasoning effort** ([docs/21](docs/21-job-effort.md)): optional
>   `effort` (`low` | `medium` | `high` | `xhigh` | `max` for `claude`, plus
>   `ultra` | `persistent` for `codex`) on `POST /jobs` and MCP `create_job` for
>   `codex` and `claude` jobs.
> - **Agent version inventory** (`quota-fleet agents`,
>   [docs/08](docs/08-agent-versions.md)): probes versions across hosts with
>   drift detection (no automatic updates).
> - **Read-only environment diagnostics** (`quota-fleet doctor [--json]`):
>   inspects YAML config, permissions, disk capacity, SQLite header, usage
>   snapshot, optional features, timezone/clock, and (with explicit probe flags)
>   read-only live API and GitHub App metadata without modifying files, DB, or
>   credentials.
> - **Browser notifications** ([docs/14](docs/14-job-notifications.md)): live
>   job-completion alerts while the UI is open (`api.job_events: true`).
> - **Installable web UI (PWA)** ([docs/15](docs/15-pwa.md)): offline app shell
>   (requires HTTPS or localhost).
> - **Japanese and English web UI** ([docs/17](docs/17-i18n.md)): follows
>   browser language or user choice (CLI, API errors, and docs stay
>   untranslated).
> - **Web Push** ([docs/16](docs/16-web-push.md)): job-completion push alerts
>   with no UI tab open (`api.web_push: true`; HTTPS or localhost; iOS/iPadOS
>   16.4+ requires Home Screen installation).
> - **Host Gate** ([docs/24](docs/24-host-gate.md)): per-host availability and
>   claim limits. The default `host_gate.mode: report-only` only observes and
>   records; `enforce` applies it. `host_gate.prepare_retry` (default `false`)
>   is independent of the mode.
> - **GitHub state checks** ([docs/25](docs/25-state-checks.md); off by default,
>   enable with `state_checks.enabled: true`): a job that declares them is
>   `done` only if the observed GitHub state matches.
> - **Job explain** ([docs/26](docs/26-job-explain.md)):
>   `quota-fleet job explain`, also available over HTTP and MCP.
> - **Online SQLite backup** (`quota-fleet backup`, Linux only;
>   [backup and recovery](#sqlite-backup-and-recovery)).
> - **Launch preconditions**
>   ([docs/28-launch-preconditions](docs/28-launch-preconditions.md); on `main`,
>   not in v0.4.0; off by default, needs both `state_checks.enabled` and
>   `state_checks.preconditions_enabled`): checked just before a job starts.
> - **Change guard** ([docs/28-change-guard](docs/28-change-guard.md); on `main`,
>   not in v0.4.0; applies only when a job or chain declares it): limits changed
>   paths and size. It is a check at completion, not a sandbox.
> - **Superseding unstarted jobs** ([docs/20](docs/20-held-supersede.md); on
>   `main`, not in v0.4.0; applies only when a job sets `supersede_key`): a new
>   registration cancels older held, queued and waiting ones with the same key.
> - **Plan dry run** ([docs/27](docs/27-plan-dry-run.md); on `main`, not in
>   v0.4.0): `quota-fleet plan --dry-run`, a read-only snapshot that does not
>   predict future quota consumption.
> - **Inspection bundle** (`quota-fleet inspect`,
>   [docs/28-inspect-bundle](docs/28-inspect-bundle.md); on `main`, not in
>   v0.4.0; Linux only): collects what is recorded about one target. Masking of
>   secrets is not complete.
> - **Managed worktrees**
>   ([docs/28-managed-worktrees](docs/28-managed-worktrees.md); on `main`, not in
>   v0.4.0; opt-in per job or chain with `worktree_spec.managed: true`, Linux
>   workers only): cleanup is `off` by default.
>
> Not yet implemented:
>
> - Selector stage S3, assigning agents across a whole chain
>   ([docs/10](docs/10-selector.md), [docs/19](docs/19-selector.md)).
> - Chain Driver follow-ups: UI view for chain runs and Web Push for chain
>   notifications ([docs/22](docs/22-chain-runs.md)). (Session resume and
>   MCP chain operations have since shipped.)
> - Burn-down research jobs ([docs/03](docs/03-quota-gate.md)): design only.

</details>

## Quickstart

For a first-time, single-PC Docker Compose setup, follow the
[installation guide for agents](INSTALL_FOR_AGENTS.md).

The steps below run the server, so follow them on Linux (including Windows
WSL2). See [Supported OS boundaries](#supported-os-boundaries-v1) for what each
OS can do.

1. **Get the binary** (single static Go binary, `CGO_ENABLED=0`). Download a
   release archive or build from source.

   #### Download a binary (recommended)

   From [GitHub Releases](https://github.com/ypsilonmeister/quota-fleet/releases),
   download `checksums.txt` and the archive for your OS and architecture into a
   new, empty directory. `<version>` is the release tag without the leading `v`.

   | OS / architecture | Archive |
   |---|---|
   | Linux amd64 | `quota-fleet_<version>_linux_amd64.tar.gz` |
   | Linux arm64 | `quota-fleet_<version>_linux_arm64.tar.gz` |
   | macOS Intel | `quota-fleet_<version>_darwin_amd64.tar.gz` |
   | macOS Apple Silicon | `quota-fleet_<version>_darwin_arm64.tar.gz` |
   | Windows amd64 | `quota-fleet_<version>_windows_amd64.zip` |

   In that directory, verify the SHA-256 checksum and extract. On Linux (for
   arm64, replace `amd64` with `arm64`):
   ```bash
   sha256sum --ignore-missing -c checksums.txt &&
     tar -xzf quota-fleet_*_linux_amd64.tar.gz
   ```
   On macOS (for Intel, replace `arm64` with `amd64`):
   ```bash
   shasum -a 256 --ignore-missing -c checksums.txt &&
     tar -xzf quota-fleet_*_darwin_arm64.tar.gz
   ```
   On Windows (PowerShell):
   ```powershell
   $archive = Get-Item .\quota-fleet_*_windows_amd64.zip
   $line = Select-String -Path .\checksums.txt -SimpleMatch $archive.Name
   if ((Get-FileHash $archive -Algorithm SHA256).Hash -eq ($line.Line -split '\s+')[0]) {
     Expand-Archive -Path $archive -DestinationPath .
   } else {
     Write-Error 'Checksum mismatch: archive not extracted.'
   }
   ```
   The archive contains the `quota-fleet` binary (`quota-fleet.exe` on
   Windows), `README.md`, and `LICENSE`. Run the following steps from this
   directory. The `examples/` scripts and `docs/` files referred to below are
   not in the archive; get them from the
   [repository](https://github.com/ypsilonmeister/quota-fleet).

   #### Build from source

   With the Go version in `go.mod` or later, run this in a clone of the
   repository:
   ```bash
   CGO_ENABLED=0 go build -o quota-fleet ./cmd/quota-fleet
   ```
2. **Initialize and start the server**:
   ```bash
   ./quota-fleet init
   ```
   `quota-fleet init` writes a minimal `fleet.yaml` (mode `0600`) with a
   generated `instance_id`, API authentication enabled, and two named bearer
   tokens in `api.tokens` ([docs/12](docs/12-api-tokens.md)). Each token value
   is generated independently and written only to the config file.

   - `coordinator` has every scope (`read`, `register`, `operate`, `worker`,
     and `agents`).
   - `watch` has only the `read` scope.

   Existing configurations with a single `api.token` are still accepted.

   Run `init` from the directory you want to use as the local job root. It
   writes that directory and its `.quota-fleet` subdirectory to
   `hosts.local.workdir_root` and `state_dir` as absolute paths.

   Install and sign in to at least one supported agent CLI (`claude`, `codex`,
   or `agy`) before running jobs. Init adds only executables it finds on
   `PATH` and warns if it finds none. If you run `serve` as a systemd user
   service, include the CLI's directory in the service's `PATH`.

   The generated `evaluator.mode: typed-only` checks criteria such as
   `file_nonempty: result.txt` locally without a Gemini API key. To use
   free-form criteria, set the mode to `typed+decision` and make
   `GEMINI_API_KEY` available to `serve` (or set `evaluator.api_key`).

   Then start the server:
   ```bash
   ./quota-fleet serve
   ```
   `quota-fleet serve` prints a startup banner showing the active adapter, gate
   mode, evaluator mode, notifier, API auth status, and UI URL.
3. **Register your first job in the UI**:
   Open the UI URL shown in the startup banner (default
   `http://127.0.0.1:8737/ui/`), enter a named token from `api.tokens` (it needs
   `read` to view and `register` to create jobs), and create a job from the
   new-job form. You can also register jobs with the HTTP API or the CLI
   (`./quota-fleet job create --title "..."`). The CLI calls `POST /jobs` on
   the running server, where the configured Quota Gate and Selector apply.
   If the Gate holds the job, the CLI prints its `held_id` and reason. If the
   API is unreachable, the command exits with an error.

   The API URL comes from `--url`, `QUOTA_FLEET_API_URL`, or the HTTP address
   in `api.listen`, in that order (default `http://127.0.0.1:8737`).
   For named tokens, set `QUOTA_FLEET_TOKEN` to a token with the `register`
   scope; if it is unset, a legacy `api.token` is used. Use `--config` to
   select a different `fleet.yaml`. For an intentional local SQLite write,
   pass `--direct` (optionally with `--db`). The command prints a warning that
   this bypasses the Gate and Selector.

   To generate MCP client config snippets for AI clients, run
   `./quota-fleet mcp config`. The stdio snippets invoke `quota-fleet` by name,
   so to use them as generated, put the binary on the MCP client's `PATH`.
   Otherwise, pass its absolute path:
   ```bash
   ./quota-fleet mcp config --binary "$PWD/quota-fleet"
   ```
   The snippets read the token from `QUOTA_FLEET_TOKEN`. For a client that only
   inspects and registers jobs, set it to a named token with the `read` and
   `register` scopes.
4. **Enable the Quota Gate (Optional)**:
   Choose between two paths — or combine them:

   ### Path A — Minimal setup: Reactive Cooldown (no external collector)

   If you do not want to run a quota collector, enable
   [reactive pool cooldown](docs/03-quota-gate.md#reactive-pool-cooldown) and
   mark the pool `unmeasured: true`. When a failed agent run matches a quota or
   rate-limit error, `quota-fleet` pauses that pool with exponential backoff
   (holding new jobs or routing to an alternative pool, skipping queued jobs in
   the cooling pool, and running a single trial after expiry):

   ```yaml
   quota:
     gate_mode: enforce
     cooldown:
       enabled: true
       initial: 5m
       multiplier: 2.0
       max: 60m
       streak_reset_after: 2h
   pools:
     claude:
       unmeasured: true
       applies_to:
         - agent: claude
   ```

   When running with cooldown alone (no usage snapshot), configure an
   `unmeasured: true` pool for every agent you run so jobs for other agents are
   not held as unknown under `gate_mode: enforce`.

   Inspect or clear active cooldowns with:
   ```bash
   ./quota-fleet gate cooldowns
   ./quota-fleet gate cooldown clear claude
   ```
   See [docs/03-quota-gate.md#reactive-pool-cooldown](docs/03-quota-gate.md#reactive-pool-cooldown)
   for custom `rate_limit_patterns`, `rate_limit_exit_codes`, and per-pool
   overrides.

   ### Path B — Strict control: Schema v1 Snapshot (external collector)

   To hold jobs *before* a pool runs empty and release them automatically on
   measured recovery, supply a normalized JSON snapshot file (**Schema v1**,
   `schema_version: 1`) defined in
   [docs/23-usage-snapshot.md](docs/23-usage-snapshot.md). `quota-fleet` itself
   only reads and validates this file contract — it never stores or handles
   subscription credentials. (You can also enable reactive cooldown on measured
   pools; a newer healthy snapshot clears the cooldown immediately.)

   Minimal Schema v1 snapshot example:
   ```json
   {
     "schema_version": 1,
     "generated_at": "2026-11-26T20:30:12Z",
     "pools": {
       "demo-pool": {
         "status": "ok",
         "measured_at": "2026-11-26T20:30:10Z",
         "weekly": { "remaining_percent": 80, "reset_at": "2026-12-03T00:00:00Z" },
         "short":  { "remaining_percent": 60, "reset_at": "2026-11-27T01:30:00Z", "window": "5h" }
       }
     }
   }
   ```

   **Smoke-test with an arbitrary pool** (uncomment `pools:` and `quota:` in `fleet.yaml`, rename the pool `my-pool` to `demo-pool`, and keep `usage_format: "v1"` and `gate_mode: "dry-run"`):
   ```bash
   python3 examples/usage-generator/generate_sample.py \
     --pool demo-pool --weekly 80 --short 60 --out ./usage.json
   ./quota-fleet usage validate --file ./usage.json --config fleet.yaml --format v1
   ./quota-fleet gate check --config fleet.yaml --pool demo-pool
   ```
   > **Warning:** `examples/usage-generator/generate_sample.py` generates synthetic
   > data for **smoke-testing and configuration verification only**. Never use it
   > as operational input for `gate_mode: enforce`.

   #### See hold → release under `enforce` (synthetic data)

   The smoke test above stops at `dry-run`. To watch the Gate actually hold
   a job and release it on recovery, run the scripted demo from a
   repository clone (the binary must be in the current directory, or pass
   its path as an argument). It uses the mock runtime adapter — no agent
   CLI is launched — and a synthetic snapshot that first reports the pool
   at 0% and then at 80%/60%:

   ```bash
   examples/enforce-demo/run_demo.sh ./quota-fleet
   ```

   The script registers a job while the pool is exhausted and shows it
   held (`job held by Quota Gate`, `reason: exhausted:weekly,5h`), then
   regenerates the snapshot with a healthy pool and shows the held list
   emptying and the released job completing. All usage data in the demo is
   fabricated — never point `gate_mode: enforce` at a synthetic snapshot
   outside this demo.

   **Connecting real collection & public scope**:
   - Deploy snapshots from your collector host using exclusive locking and
     generation protection (`flock` + `quota-fleet usage validate --format v1 --check-deploy --reject-older-than "$DEST"` + atomic `mv`; see [`examples/usage-generator/atomic_deploy.sh`](examples/usage-generator/atomic_deploy.sh) and [docs/23-usage-snapshot.md](docs/23-usage-snapshot.md)).
   - Supported reference collectors are not included yet. The Phase 2 plan for this public
     repository, deferred until needed, covers a generic runner and an official
     CLI-based Antigravity (`agy`) probe (which carries PTY/TUI parsing
     maintenance). Probes that rely on private APIs
     (such as Claude / Codex) are out of scope for this public repository;
     operators supply their own external measurement script writing Schema v1.
   - For one example of a collection script (a reference sample, not a supported component; it writes the Legacy format and optionally Schema v1), see the [working sample](#working-sample-examplesusage-collector) below.
   - Before enabling `gate_mode: enforce`, measure end-to-end collect + sync
     latency over 24–48 hours to tune `quota.stale_after`, verify
     `quota-fleet usage validate --config fleet.yaml` exits `0`, and check
     failure diagnostics via `usage validate`, `gate check`, `gate held`, and
     `serve` logs (details in [docs/23-usage-snapshot.md](docs/23-usage-snapshot.md)).

   #### Working sample: `examples/usage-collector/`

   [`examples/usage-collector/`](examples/usage-collector/README.md) is a working
   snapshot producer: probes read the usage panels of the Claude Code, Codex, and
   Antigravity CLIs, and `collect.py` merges the results into one file. It is a
   reference implementation, not a supported component. The contract is the
   snapshot file format that `quota-fleet` reads
   ([docs/23](docs/23-usage-snapshot.md)), not this script.

   > These steps use the **Legacy format**: set `usage_format: "legacy"` for
   > `usage.json`. The example config also writes `usage-v1.json` (Schema v1);
   > see [Schema v1 output](examples/usage-collector/README.md#schema-v1-output).

   1. On the host where the CLIs are logged in, install `pyte` into a Python
      virtual environment (the probes need a Unix-like host):
      ```bash
      python3 -m venv ~/usage-venv
      ~/usage-venv/bin/pip install pyte
      ```
      (On Debian or Ubuntu, `venv` may require the `python3-venv` package.)
      The probes expect the CLIs at `~/.local/bin/claude`, `~/.local/bin/codex`,
      and `~/.local/bin/agy`. For other locations, see step 2.
   2. Copy the example config:
      ```bash
      cp examples/usage-collector/config.example.json examples/usage-collector/config.json
      ```
      In each `services` entry of `config.json`, edit `command`: replace
      `my-server` with your SSH destination and `/path/to/venv/bin/python` with
      the absolute path of the virtual environment's Python. If the CLIs are
      logged in on the collector host itself, drop SSH:
      `"command": ["/path/to/venv/bin/python", "-"]`. Remove the entries for CLIs
      you do not use.

      If a CLI is installed elsewhere, set `CLAUDE_BIN`, `CODEX_BIN`, or
      `AGY_BIN` in that service's `command`. Insert `env` and the assignment
      immediately before the Python path. With SSH, this puts them after the
      destination, so the variable is set on the host that runs the probe:
      ```json
      "command": ["ssh", "my-server", "env", "CLAUDE_BIN=/path/to/claude", "/path/to/venv/bin/python", "-"]
      ```
      Without SSH:
      ```json
      "command": ["env", "CLAUDE_BIN=/path/to/claude", "/path/to/venv/bin/python", "-"]
      ```
   3. Run the collector once:
      ```bash
      python3 examples/usage-collector/collect.py
      ```
      It writes `examples/usage-collector/usage.json` (the `output` key). A failed
      probe does not make the command fail: look for `[warn]` lines on stderr.
   4. Run it periodically, more often than `quota.stale_after` (default `45m`).
      For example, with cron (if `command` uses SSH, it must work there without an
      interactive prompt or your shell's SSH agent):
      ```cron
      */15 * * * * python3 /path/to/quota-fleet/examples/usage-collector/collect.py >/dev/null 2>>/path/to/collect.log
      ```
   5. Point `fleet.yaml` at the output and restart `quota-fleet serve`. Edit the
      existing `quota:` and `pools:` blocks if you already have them. A
      Claude-and-Codex example:
      ```yaml
      quota:
        usage_file: "/path/to/quota-fleet/examples/usage-collector/usage.json"
        usage_format: "legacy"
        gate_mode: "dry-run"
      pools:
        claude:
          applies_to: [{ agent: claude }]
        codex:
          applies_to: [{ agent: codex }]
      ```
      In the Legacy format the pool names are fixed: `claude`, `codex`,
      `agy-gemini`, and `agy-3p` (the last two come from the `antigravity`
      service). A measured pool must not have `unmeasured: true`. If `serve` runs
      on another host, deliver the file there (for example with
      `publish.command`, which receives the JSON on stdin) and point `usage_file`
      at that copy. Check the result:
      ```bash
      ./quota-fleet usage validate --config fleet.yaml
      ./quota-fleet gate check --config fleet.yaml --pool claude
      ```
      Make sure `usage validate` exits `0` before switching to `enforce`: in the
      Legacy format, `enforce` does not hold a pool that is missing from the file
      (for example, because its probe has never succeeded).

## Diagnostics (`quota-fleet doctor`)

`quota-fleet doctor` runs strictly read-only diagnostics for first-time setup
and day-to-day operations. By default it observes local state only (YAML
config, permissions, `state_dir` / `deliveries_dir` / `workdir_root` access and
disk space, SQLite 100-byte header and `-wal`/`-shm` sidecars, local CLI
presence, usage snapshot, optional features, and timezone/clock) without
opening SQLite directly, making network/SSH calls, launching agents, sending
notifications, or modifying any files.

```bash
# Default read-only local diagnostics (human-readable or stable schema_version: 1 JSON)
./quota-fleet doctor --config fleet.yaml
./quota-fleet doctor --config fleet.yaml --json

# Include live read-only HTTP API inspection (/ui/, /meta/readonly, /host-gate, /agents)
./quota-fleet doctor --config fleet.yaml --probe-api --json

# Combine explicit read-only probe flags (each bounded by --timeout, default 10s)
./quota-fleet doctor --config fleet.yaml --probe-hosts --probe-agents --probe-api --json
./quota-fleet doctor --config fleet.yaml --probe-github --json
```

Optional features that are disabled, unverified boundaries, and probes that
were not requested are reported as `SKIP` with a stable `reason_code` (never
fabricated as `PASS`). Secrets and raw free-text error fragments are never
printed.

### Exit codes (`usage validate` vs `doctor`)

| Exit code | `quota-fleet usage validate` | `quota-fleet doctor` (default) | `quota-fleet doctor --strict` |
|---|---|---|---|
| `0` | Healthy (`--check-deploy` also returns `0` for degraded-only) | `FAIL == 0` (may include `WARN` / `SKIP`) | `FAIL == 0` and `WARN == 0` |
| `1` | Hard error (`SeverityError`, deploy blocked) | `FAIL >= 1` or invalid CLI flags | `FAIL >= 1` or invalid CLI flags |
| `2` | **Degraded** (`SeverityDegraded`, e.g. stale snapshot) | *(unused)* | **`WARN >= 1` and `FAIL == 0`** |

## Inspecting a finished job

`quota-fleet inspect <job-id|chain-run-id|held-id>` (Linux only) lists what is recorded about
one target, and `--bundle` writes it to a local directory or archive. Nothing is changed or
uploaded. Masking of secrets is not complete: read every file before sharing a bundle.
See [docs/28-inspect-bundle.md](docs/28-inspect-bundle.md).

## Policy replay simulator (`quota-fleet simulate`)

`serve` records usage snapshot and cooldown changes, plus each job's request as it was before
the Selector and the Gate. Replay any recorded window read-only under alternative Gate,
Selector, alt-pool, threshold, or pace policies (`--pace-mode apply` for #57 evaluation):

```bash
quota-fleet simulate --last 7d --selector-mode apply --pace-mode apply --config fleet.yaml
```

The input history is **on by default** and kept for 90 days; turn it off with
`quota.history.enabled: false`. See [docs/29-simulate.md](docs/29-simulate.md).

## SQLite backup and recovery

On Linux, take an online snapshot while `serve` is running:

```bash
./quota-fleet backup --config fleet.yaml --keep 7
./quota-fleet doctor --config fleet.yaml
```

Backup uses `state_dir/fleet.db` by default. Use `--db PATH` on both commands
when overriding the database path, and pass the resolved target if the source
database is a symlink. The command keeps seven generations by default in the
owner-only sibling directory `<database-filename>.quota-fleet-backups`. Each
successful run prints the snapshot path and UTC completion time. Doctor reports
the latest generation under `db.backup` (`detail.last_backup_at` in JSON). Use
a separate destination for any existing systemd backup timer.

The backup includes committed data in the SQLite WAL. Allow disk space for the
new snapshot before rotation. SQLite holds a read snapshot during the copy, so
the WAL can grow if writes continue. If another backup holds the lock, retry
after it finishes.

To rehearse recovery, copy a published `.sqlite3` snapshot to `fleet.db` in
a fresh state directory. Use a separate config that points to that directory and
has the original `instance_id`. Run `serve` on a loopback address and check
`GET /jobs/{id}`, `GET /chains/{id}`, and `GET /gate/decisions`. Disable
external integrations and use terminal jobs and completed chains for the drill
so the restored instance has no work to run.

For in-place recovery, stop `serve` and set aside the current database and its
`-wal` and `-shm` sidecars, if present. Copy the selected snapshot to the
configured database path with owner-only permissions and ownership appropriate
for the runtime user. Restart `serve` with the matching `instance_id` and
verify the restored records. Keep the original snapshot in the backup directory.

## Run artifact retention

Run artifacts stored under `.fleet/runs/<job_id>/` are automatically compressed
and pruned by `quota-fleet serve` (or manually via `quota-fleet artifacts prune`).
Database records (jobs, chains, gate decisions, usage consumption) and the
`.fleet/runs/<job_id>/attempts/<nonce>/` layout are never modified.

Configure retention in `fleet.yaml`:

```yaml
artifacts:
  mode: enforce          # enforce (default) | report-only | off
  compress_after: 168h   # gzip logs after 7 days ("0" disables compression)
  keep_completed: 336h   # delete done/cancelled artifacts after 14 days
  keep_failed: 720h      # delete failed/stopped-chain artifacts after 30 days
  sweep_interval: 6h     # periodic sweep interval in serve
```

Manual run and inspection:

```bash
./quota-fleet artifacts prune --config fleet.yaml --dry-run
./quota-fleet artifacts prune --config fleet.yaml [--db PATH] [--json]
./quota-fleet doctor --config fleet.yaml
```

`quota-fleet doctor` reports the total run artifact size and last cleanup
timestamp under `storage.artifacts` (using `<state_dir>/artifact-retention.json`
and read-only local directory scanning).

## Supported OS boundaries (v1)

| OS | Release binary | `quota-fleet serve` and local worker execution |
|---|---|---|
| Linux amd64 / arm64 | Yes | Yes |
| macOS Intel / Apple Silicon | Yes | No: CLI and MCP client only |
| Windows amd64 | Yes | No: CLI and MCP client only |

- Windows **WSL2** counts as Linux: use the Linux archive there to run the
  server.
- On native macOS and Windows, the CLI and MCP client connect to a remote
  `quota-fleet serve` instance (native local `serve` is out of scope for v1).

## Why this exists

Hosted AI programmers charge per seat and per task. Meanwhile, most
developers already pay for flat-rate agent subscriptions (coding-agent CLIs
with weekly and rolling-window usage limits). Those limits are a *scheduling*
problem:

- A job sent to an exhausted pool fails, and the work is lost or must be
  babysat.
- A pool that resets with 40% left is money quietly evaporating.
- Several subscriptions, each with several model pools resetting at
  *different times*, cannot be juggled by a human.

This design treats subscription quotas as the compute substrate and builds
the missing control plane around them.

## The three pillars

1. **An asynchronous job substrate** ([architecture](docs/01-architecture.md),
   [job model](docs/02-job-model.md))
   Jobs live in a store that is the single source of truth. A signal file
   only *hints* that work exists; dispatchers, workers, a shepherd and a
   reconciler keep the queue moving even when individual pieces die, are
   duplicated, or lose messages. Claims are compare-and-swap; delivery is
   at-least-once; failed jobs are never retried automatically (the opt-in
   rate-limit requeue returns a job to `queued` instead of failing it).

2. **Quota-aware scheduling** ([quota gate](docs/03-quota-gate.md))
   Before a job is queued, the gate checks *measured* remaining quota for
   the pool that would run it. Exhausted pools do not fail jobs — jobs are
   **held** and released automatically when measurement shows recovery.
   Assignment prefers the pool whose weekly window expires soonest, so
   capacity is spent before it resets. The design also lets leftover capacity
   near a reset be burned on pre-approved, read-only research jobs (not yet
   implemented).

3. **A verification pipeline** ([conventions](docs/04-pipeline-conventions.md))
   These are the pipeline's operating rules. Every ticket is meant to run
   implementation → independent review (a *different model family* is
   recommended) → fixes by the *original implementer, resuming its session* →
   merge-ready, without
   returning to the human in between. Review findings must be reproduced
   before they are fixed. Judgment calls are parked on the pull request for
   merge time, not used as stop points. The human keeps exactly one job: the
   merge decision.
   The [Chain Driver](docs/22-chain-runs.md) automates the hand-offs: `serve`
   runs implement → review, branching on a verdict file written by the
   reviewer. A valid `ok_to_merge` leads to publish; `changes_needed` leads to
   fix → re-review. `max_rounds` caps the number of reviews (default 3), so
   there are at most `max_rounds - 1` fixes; if the last review still says
   `changes_needed`, the run stops with `max_rounds_exceeded` without
   publishing. A separate step budget, `max_steps = 2 × max_rounds + 1`, bounds
   the whole run. The driver also stops and reports when a step fails or the
   verdict is unusable. A fix resumes the implementer's session and a later
   review round resumes the reviewer's own, when agent, model and host match.
   It does not check that the reviewer is from a different model family. To
   follow that recommendation, choose each step's model accordingly; one agent
   can offer models from several families.

## What this is not

- Not another coding agent. The workers are existing agent CLIs (Claude
  Code, Codex, Gemini-based agents, …) launched as ordinary processes on
  ordinary machines.
- Not a hosted service. The design assumes a small fleet of machines you
  own, and one coordinator.
- Not pay-as-you-go optimisation. If you run on metered API keys, you do
  not need the quota gate; the job substrate and the pipeline conventions
  still apply.

## Repository layout

- `cmd/quota-fleet/` — CLI entrypoint (`init`, `serve`, `job`, `gate`, `usage validate`, `agents`, `chain`, `mcp`, `mcp config`, `config check`, `status`, `version`, `doctor`, `backup`, `artifacts`, `inspect`, `plan`, `worktree`)
- `examples/usage-generator/` — smoke-test Schema v1 snapshot generator (non-operational) and `flock` atomic deploy helper
- `examples/enforce-demo/` — scripted hold → release demonstration under `gate_mode: enforce` (synthetic data, mock adapter)
- `internal/` — store, config, API server, runtime, SSH/local adapter, quota gate, Selector, admission (Selector → gate), chain definitions and branching, evaluator, web UI, MCP server, Web Push, agent version and model probes
- `docs/01-architecture.md` — components and how they interact
- `docs/02-job-model.md` — job states, claims, chains, failure semantics
- `docs/03-quota-gate.md` — pools, the hold/release gate, burn-down jobs
- `docs/04-pipeline-conventions.md` — the implement/review/fix pipeline rules
- `docs/05-case-study.md` — the system in production: a real OSS release
- `docs/06-implementation-design.md` — standalone implementation specification
- `docs/07-ui-and-mcp.md` — embedded UI and MCP design (v2)
- `docs/08-agent-versions.md` — agent version inventory and drift notification
- `docs/09-ui-redesign.md` — web UI visual redesign notes
- `docs/10-selector.md` — automatic model selection design (S1 / S2 implemented, see docs/19; S3 not yet)
- `docs/11-ui-models.md` — UI model selection and automatic pool derivation
- `docs/12-api-tokens.md` — API token scopes and audit
- `docs/13-mcp-http.md` — MCP over Streamable HTTP
- `docs/14-job-notifications.md` — job completion browser notifications (SSE)
- `docs/15-pwa.md` — installable web UI (manifest, icons, app shell cache)
- `docs/16-web-push.md` — Web Push on job completion (VAPID keys, setup, iOS limits)
- `docs/17-i18n.md` — web UI internationalization (dictionary, how to add strings)
- `docs/18-review-gate.md` — review gate (Gemini Decision API verdict endpoint) and how to roll it out
- `docs/19-selector.md` — Selector implementation (modes, selection table, records)
- `docs/20-held-supersede.md` — `supersede_key`: cancel older unstarted jobs and holds of the same role
- `docs/21-job-effort.md` — per-job reasoning effort (`effort`: codex / claude)
- `docs/22-chain-runs.md` — self-driving chain runs
- `docs/24-host-gate.md` — Host Gate: per-host availability and claim limits
- `docs/25-state-checks.md` — GitHub state as an acceptance condition (`state_checks`)
- `docs/26-job-explain.md` — why a job or held item is where it is (`job explain`)
- `docs/27-plan-dry-run.md` — read-only fleet snapshot (`plan --dry-run`)
- `docs/28-launch-preconditions.md` — checks just before a job starts (`preconditions`)
- `docs/28-inspect-bundle.md` — `quota-fleet inspect` post-run inspection bundle
- `docs/29-simulate.md` — read-only policy replay simulator (`quota-fleet simulate`) and input history (`quota.history`)
- `docs/28-change-guard.md` — `change_guard`: allowed/forbidden paths and change-size limits checked against a saved base commit
- `docs/29-review-outcomes.md` — comparing review verdicts with what happened to the pull request (`chains.outcomes`)
- `docs/29-project-scheduling.md` — per-project concurrency limits and non-preemptive priority (off by default)
- `docs/23-usage-snapshot.md` — Schema v1 usage snapshot contract, validation CLI, and atomic deployment
- `docs/28-secret-scan.md` — secret scan at registration and before publish (on by default: `secret_scan.mode`)
- `docs/29-project-budget.md` — per-project weekly quota caps (`projects`, `quota.project_budget`), `GET /projects` and `quota-fleet projects`
- `docs/28-managed-worktrees.md` — fleet-allocated git worktrees (`worktree_spec.managed`) and their cleanup (off by default)

## License

MIT — see [LICENSE](LICENSE).

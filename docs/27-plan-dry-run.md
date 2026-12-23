# `quota-fleet plan --dry-run` (Issue #122)

`plan --dry-run` provides a read-only, deterministic snapshot of the fleet's current waiting/queued/claimed/held items, quota observations, reset windows, historical duration/usage references, and optional candidate admission dry-run evaluations.

It does **not** predict future quota consumption, promise completion times, reserve capacity, register jobs, update cooldowns, or run host probes.

## Interfaces

| Surface | Command / Endpoint / Tool | Scope | Notes |
|---|---|---|---|
| HTTP API | `GET /plan/dry-run[?history_limit=N]` | `read` | Fleet observations and historical reference only |
| HTTP API | `POST /plan/dry-run` | `read` | **Read-only POST exception** (see below); accepts `candidates` and optional `history_limit` |
| CLI | `quota-fleet plan --dry-run [--candidate <json> \| --candidate-file <path>] [--history-limit N] [--json] [--url URL] [--config fleet.yaml]` | `read` | Human-readable text by default, JSON with `--json` |
| MCP | `plan_dry_run` | `read` | Returns the same JSON schema (`schema_version: 1`) |

### `ScopeRead` Read-Only POST Exception

All other `POST` routes in quota-fleet require `register`, `worker`, or `operate` scope. `POST /plan/dry-run` is explicitly registered under `ScopeRead` because it performs zero mutations and exists solely to pass structured `candidates` arrays cleanly without URL length limits. A `read`-only token can call `GET /plan/dry-run` and `POST /plan/dry-run`, while write endpoints (`POST /jobs`, `POST /gate/held/{id}/release`, etc.) continue to return `403`.

## Single-Snapshot & Side-Effect Guarantees

- All database reads execute inside a single read-only SQLite transaction (`Store.WithPlanRead` / `PlanReader`).
- `Store.LoadCooldowns`, `Store.RecoverCooldowns`, and `Store.ReadCooldowns` (the non-transactional `readDB` wrapper) are never called.
- Usage snapshot is loaded at most once per request.
- Host gate mode and `prepare_retry` are captured once at request start and shared across `facts`, `active_load`, and `explainRead`.
- Effort host CLI probes are skipped; candidates with non-empty `effort` include `effort_host_probe_skipped` in `candidates[].uncertainties`.
- Static model launch lineage checks (`adapter.CheckModelLaunch(cfg, job)`) do execute, matching `POST /jobs`.

## Pace of scheduled pools

For a pool with a reserve `schedule` (see [03-quota-gate](03-quota-gate.md)),
`facts.pools[].pace` adds `profile` (`none` when nothing matches) and
`reserve_percent`, which is present even when it is `0`. Both are omitted for
pools without a schedule.

## Cooldown Semantics: `facts.pools` vs `candidates`

- **`facts.pools` and `facts.items` (`explainRead`)** evaluate with `PreserveCooldown: true`, reflecting persisted cooldown rows that remain active at `observed_at` (`cleared_at IS NULL` and `observed_at < active_until`) until a live path persists recovery. If the current usage snapshot satisfies `quota.SnapshotRecovered` for an active cooldown, the pool reports `cooldown.recovery_pending: true` and top-level `uncertainties` includes `cooldown_recovery_pending`. Expired uncleared cooldown rows are ignored and do not emit `cooldown_recovery_pending`.
- **`candidates`** evaluate with `PreserveCooldown: false` using the same pure admission functions (`internal/admission/pure.go`) as `POST /jobs`, applying `SnapshotRecovered` **in memory only** without clearing `pool_cooldowns`. `candidates[].uncertainties` includes `cooldown_recovery_pending` **only** when an active recoverable cooldown belongs to a pool consulted by that candidate's Selector or Gate decision.
- **Nullable missing quota fields**: in both `facts.pools` (`weekly_remaining_pct`) and `candidates[].gate.pools[].snapshot` (`weekly_remaining_percent`), an absent measurement (such as a v1 collector error with `weekly: null`) serializes as `null` rather than `0`, distinguishing missing data from an observed `0%`.
- Note on concurrency: live `RecoverCooldowns` clears cooldowns with a compare-and-set on `triggered_at`. If a concurrent re-trigger occurs during that race, live admission and `plan --dry-run` may momentarily differ (`guarantees_immediate_execution` is always `false`).

## Reference History Rules

- `history_limit`: count-based window of the most recent `status='done'` jobs ordered by `id DESC` (default `200`, valid range `1..1000`).
- **Requeued exclusion**: jobs with `attempts != 1` or any `signal_outbox` row where `src IN ('requeue', 'rate_limit_requeue', 'reset')` are excluded from both duration metrics and counted in `excluded.requeued`.
- **`execution_seconds`**: `end - claimed_at`, where `end` is `jobs.completed_at` (set once by `completeTx`, never overwritten by `MarkDelivered`), falling back for pre-migration rows only to a valid `usage_end.MeasuredAt` matching the claim nonce. `jobs.updated_at` is never used.
- **`queue_wait_seconds`**: `claimed_at - queued_at`, where `queued_at` is the earliest `signal_outbox` row for the job with `event='queued' AND src IN ('create', 'promote')`. This covers both direct `queued` jobs (including children whose parent was already `done`) and promoted waiting children.
- **Sample threshold**: `>= 3` returns `status: "ok"` with `min`/`p25`/`median`/`p75`/`max`; `1..2` returns `insufficient_history` with `null` stats; `0` returns `unmeasurable`.
- **`usage_consumption` (#108)**: uses the same overlap detection and sample selection as `GET /usage/consumption` ([docs/29](29-usage-consumption.md)). A job is left out if it was retried or its delta is not comparable (both counted in `non_comparable_count`), or if it overlaps another job on the same pool (`overlap_excluded_count`). Windows whose remaining value did not change are not samples. Status is `ok` only when at least 3 comparable samples exist for a window.

## Input Validation & Errors

- Unknown fields, invalid `role`/`weight`, `parent_id <= 0`, `history_limit` outside `1..1000`, `len(candidates) > 20`, or `len(alt_pools) > 16` return HTTP `400` with `{"code":"plan_invalid_input"}`.
- Domain rejections from `admission.DecidePure` (for example undefined pool under `v1` + `enforce`, review lineage errors, invalid effort) return HTTP `200` with the candidate's `outcome: "reject"` and `reject_reason`.
- Missing or unreadable usage snapshot returns HTTP `200` with `facts.snapshot.status: "error"` and `snapshot_unavailable` in `uncertainties`.
- Required DB read errors return HTTP `500` with `{"code":"plan_failed"}`.
- Non-JSON HTTP `404` responses are reported as `plan_unsupported` by CLI and MCP clients.

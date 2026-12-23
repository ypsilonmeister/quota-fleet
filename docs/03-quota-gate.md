# 03 — Quota gate

## Purpose

Agent subscriptions do not have one quota; they have **pools**. A single
provider may expose several pools (for example, one per model family), each
with its own weekly window and its own short rolling window (such as 5
hours), resetting at independent times. A job is always bound, through its
agent and model choice, to exactly one primary pool.

The gate has three jobs:

1. Never let a job fail just because its pool was empty at launch time.
2. Spend capacity before it expires.
3. Do both from **measurement**, never from estimates.

## Pools and measurement

- A collector periodically publishes a snapshot: per pool, the remaining
  percentage and reset time of the weekly window, and of the short window.
  See [docs/23-usage-snapshot.md](23-usage-snapshot.md) for the formal
  Schema v1 JSON contract, strict validation (`quota-fleet usage validate`),
  `quota.usage_format: legacy | v1`, and atomic deployment recipe.
- A measured pool can be **healthy** when its applicable windows have
  quota available. Which window blocked a pool is recorded (`weekly` /
  `short`). A reset time earlier than the evaluation time clears exhaustion
  for an observed `0%`. Negative remaining values accepted by Legacy stay
  exhausted ([docs/23](23-usage-snapshot.md#expired-windows-reset_at-in-the-past)).
- A stale measurement makes the affected measured candidate `unknown`.
  A pool configured with `unmeasured: true` can bypass snapshot checks.
  Eligibility for an unmeasured alternative and snapshot reads during release
  depend on the format and candidates
  ([docs/23](23-usage-snapshot.md#unmeasured-pools-in-registration-and-release)).

## Hold and release

Registration-time procedure for the coordinator:

1. Check the snapshot for the job's pool.
2. Healthy → register the job normally. (Assignment itself already prefers
   soon-expiring pools; see below.)
3. Exhausted → do **not** register. Write a *held entry* containing the
   full creation arguments, the idempotent `request_id`, the pool, any
   acceptable alternative pools, and the measured reset times. Report the
   job as held, not failed.

A periodic gatekeeper (15 minutes in the reference deployment):

- For each held entry, considers the entry's pool plus its declared
  alternative pools — alternatives are only those the coordinator judged
  acceptable at registration time; the gate never invents substitutions.
- Among healthy candidates it picks the pool whose **weekly reset is
  soonest**: capacity that is about to expire is spent first.
- Releases by creating the job with the stored arguments and `request_id`
  (idempotent, so a repeated release is harmless). The title stored in the
  entry is always included.
- A failed release stays held, records `last_error`, and is reported once —
  the same error is never reported twice.

## Project budgets

`quota.project_budget` caps a project's share of a pool's weekly window. A candidate pool over the
cap is unusable for that project (`blocked_by=project_budget`), like a cooling one. See
[29-project-budget.md](29-project-budget.md).

## Reactive pool cooldown

Enable cooldown per fleet with `quota.cooldown.enabled: true`. For a setup
without a usage collector, explicitly mark the relevant pools `unmeasured: true`.

```yaml
quota:
  gate_mode: enforce
  usage_format: v1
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

All cooldown settings can be overridden under `pools.<pool>.cooldown`. The
defaults are disabled, 5 minutes initially, a multiplier of 2, a 60-minute cap,
and streak reset after 2 hours past expiry. Set `streak_reset_after: 0` to keep
the streak until successful execution, snapshot recovery, or manual clear.

The Shepherd checks only failed agent runs with a nonzero exit code or an
unknown code plus an evaluator FAIL. It checks the last 30 lines and up to
4 KiB of stderr and the final report for agent-specific quota errors. For a
wrapper, set `agents.<agent>.rate_limit_patterns` to replace the built-in
regular expressions and `rate_limit_exit_codes` for dedicated positive exit
codes. The triggering job remains failed unless rate-limit requeue (below) is
enabled.

In `off` mode detection only logs a message. In `dry-run` it also persists
cooldown state and a `would_hold` decision. In `enforce` it holds new work or
routes it to an eligible alternative pool, skips already-queued jobs in the
cooling pool, and sends a report on entry or backoff escalation. SQLite
preserves the deadline and streak across restarts. Concurrent failures from
jobs already running at the trigger update diagnostics without increasing the
backoff. After expiry, the gate releases and claims at most one pending trial
per pool at a time. A successful trial resets the streak, while another quota
failure extends the wait. A trial that fails for another reason frees the slot
for the next queued or held job.

For measured pools, Schema v1 continues to hold on unknown or exhausted
measurements. A healthy measurement made strictly after the trigger clears the
cooldown immediately. A healthy measurement at or before the trigger leaves the
cooldown in effect.

The dashboard and `GET /meta` show cooldown per pool, and `GET /status` and
MCP `fleet_status` show active cooldowns. To inspect or clear local state, use
`quota-fleet gate cooldowns [--json]` or
`quota-fleet gate cooldown clear <pool>`. The dashboard clear action calls
`DELETE /gate/cooldowns/{pool}` with the `operate` scope. Clearing cooldown
still leaves the measured Gate rules in effect. Use `gate check --ignore-cooldown`
to inspect snapshot-only decisions.

## Rate-limit requeue

With `quota.requeue.enabled: true` (default `false`), a job whose run hit a
provider rate limit — the same detection as the cooldown above — goes back to
`queued` instead of `failed` (Issue #56). It requires `gate_mode: enforce` and
the pool's cooldown; otherwise the job fails as before (a warning is logged at
startup when requeue is enabled outside `enforce`).

```yaml
quota:
  requeue:
    enabled: true
    max_retries: 3            # automatic requeues per job; 0 disables
    stall_after: 6h           # report a requeued job still queued this long
    failover_alt_pools: true  # allow a healthy declared alt pool
pools:
  agy:
    requeue:
      max_retries: 6
```

All keys can be overridden under `pools.<pool>.requeue`. A pool that sets
`requeue.enabled: true` while its cooldown is disabled is a configuration error.

- The move `claimed → queued` is one transaction with the cooldown record.
  Waiting child jobs stay `waiting`; a chain run stays `running`. `attempts`
  is given back and the requeue is counted in `rate_limit_retries`.
- The wait is the pool cooldown: `retry_after` mirrors the cooldown deadline
  and is cleared when the cooldown is cleared (manually or by snapshot
  recovery). When a recognized provider error line includes an explicit
  retry-after time (for example, Codex `"try again at 8:05 PM"` or Claude
  `"resets 8pm (Asia/Tokyo)"`), minute-precision clock times are padded by 1m
  and the cooldown deadline is `max(parsed retry-after, configured backoff)`:
  it never waits less than `cooldown.initial` (or the escalated backoff on
  consecutive hits), and it can exceed `cooldown.max` (capped at 7d for trusted
  provider error lines with explicit dates or day/hour durations, and 24h for
  clock-only times or minute/second-only durations). Past, out-of-range, untrusted, or
  unparseable lines fall back to the configured cooldown backoff (default 5m to
  60m). Because the parsed deadline sets the pool cooldown, it also applies when
  the triggering job fails (e.g., `on_rate_limit: fail` or exhausted retries),
  and is still cleared early by snapshot recovery or manual cooldown clear.
  There is no separate per-job backoff.
- Before a requeued job is claimed again, the Gate is evaluated on the current
  usage snapshot and cooldowns, exactly as at admission. Exhausted, cooling,
  stale or unreadable (v1) pools keep it queued without spending a retry.
  The daemon always installs this check, so jobs requeued before requeue was
  switched off are still gated; in `enforce` a requeued job is never claimed
  without it. When a declared `alt_pools` entry is healthy, the job moves to it
  (same agent and model; the previous pool becomes an alternative, and the
  `retry_after` of the pool it left is cleared) and the decision is recorded in
  `gate_decisions`. The agent is never switched.
- After `max_retries` requeues the next rate limit fails the job with
  `rate limit retries exhausted (N/N)` and cancels its waiting descendants.
  A step of a chain run that is no longer running is cancelled instead.
- The workdir is kept. The prompt of a re-run starts with a short note that
  the previous run stopped on a rate limit and partial work may be present.
  On Windows, before a re-run the previous `agent.log` and `agent.err.log` in
  `.fleet/runs/<job_id>/` are renamed to `agent.retry-<n>.log`
  (`agent.err.retry-<n>.log`). On Linux every attempt writes its own
  `.fleet/runs/<job_id>/attempts/<nonce>/agent.log` and nothing is renamed
  (docs/24 "Launch fencing"). For a chain
  step, the verdict file (`.qf-chain/<run_id>/<seq>/verdict.json`) is removed.
  The step keeps its verdict nonce, so a verdict left by the interrupted run
  would otherwise be accepted.
- A requeue is not terminal: no delivery and no failure push. It sends the
  `pool_cooldown` report and a `job_rate_limit_requeued` report. The
  Reconciler reports `stale_claimed_requeued` and, after `stall_after`,
  `job_rate_limit_requeue_stalled` (report only).
- Per job (`POST /jobs`) or per chain step (`steps.<step>.on_rate_limit` in
  `POST /chains`), `on_rate_limit: fail` opts out. `on_rate_limit: requeue`
  does not enable requeue by itself — the configuration above is the only
  opt-in — but it lets the chain `publish` step be requeued, which by default
  is not, because a re-run could repeat pushes or PR creation.
- `GET /jobs` returns `rate_limit_retries`, `retry_after` and
  `on_rate_limit` when set; `GET /status` returns `rate_limit_requeued_count`.
  `POST /jobs/{id}/requeue` resets `rate_limit_retries`.

## Burn-down research jobs

Capacity that will reset unused is waste. Under standing operator policy,
the gate may spend it without asking each time, under all of these
conditions:

- The pool is healthy, its weekly reset is within 24 hours, and its weekly
  remainder is at least 40%.
- No held entry wants that pool. **Committed work always outranks
  burn-down.**
- At most one burn-down job per pool per weekly cycle, and at most one per
  gate run.
- The job belongs to a pre-approved category of **read-only research**
  (for example: deep-diving one open issue, drafting improvement proposals
  for a repository). It must not change code, push, open pull requests,
  post externally, or spend money. Its deliverable is a report.
- Topics rotate and are logged, so the same research is never run twice.

## Why this matters

Without the gate, a fleet run on subscriptions degrades to a human
watching dashboards and re-queueing jobs by hand at odd hours. With it,
"the pool resets Tuesday 09:00 with 48% left" stops being an anecdote and
becomes a scheduling input — and a job registered Friday night simply
starts when capacity returns, instead of dying at 01:30.

## Pace shadow (Issue #57)

Set `quota.pace.mode: shadow` to compare pool choices for Selector, Gate admission,
and held-job release. The default mode is `off`. Shadow preserves the actual job
assignment, Gate release order, and health decisions. The Selector selection
reason and Gate decision reason record candidate pace, weekly and 5-hour floor
status, tie-band membership, and active job count. Differences are marked
`pace_diff` in those reasons and logged by the server. In Selector record mode,
the `selected_*` fields show the shadow choice and the job executes with the
usual defaults.

Pace uses the weekly window (`pools.<name>.weekly_hours`, default 168). The
weekly soft floor is 2% and the 5-hour window contributes a 5% soft floor.
`pools.<name>.reserve_percent` defaults to 0. A reserve can raise the weekly
floor when more than two hours remain. `quota.pace.urgent_pace` defaults to
1.0 and `quota.pace.tie` to 0.20. During a held-job sweep the shadow load
starts from current waiting, queued, and claimed jobs. Each successful release
adds to the shadow pool's load for the following holds.

### Reserve schedule (Issue #121, shadow only)

A pool may replace `reserve_percent` by weekday and local time. The schedule is
read only by the pace shadow calculation: admission, holding, release and the
pool actually selected do not change, and nothing is computed while
`quota.pace.mode` is `off`.

```yaml
pools:
  claude:
    reserve_percent: 0          # used when no profile matches
    schedule:
      timezone: Asia/Tokyo      # IANA name; "Local" is rejected
      profiles:
        - {name: daytime, days: [mon, tue, wed, thu, fri], start: "09:00", end: "18:00", reserve_percent: 20}
        - {name: late-night, days: [fri], start: "23:00", end: "06:00", reserve_percent: 0}
```

- All fields are required. `name` matches `[a-z0-9_-]{1,32}`, is unique in the
  pool and is not `none`. `days` are `mon` to `sun`. Times are `HH:MM`; only
  `end` may be `24:00`, and a whole day is `00:00` to `24:00`.
- An interval includes `start` and excludes `end`. When `start` is later than
  `end` it crosses midnight and `days` names the day it starts on.
- Profiles of one pool must not overlap, including across Sunday to Monday.
  There is no priority rule.
- Times are wall-clock times. A time skipped by daylight saving does not occur;
  a repeated hour is judged by the same wall clock both times. The result
  depends only on the configuration, the evaluation time and the tzdata.
- Unknown keys inside `schedule` and its profiles (including `<<`) are
  rejected. Elsewhere unknown keys are still ignored, so a misspelled
  `schedule` key itself is not detected.
- The weekly floor is `max(2, reserve)`, waived within two hours of the reset
  as before. The 5-hour floor stays 5% and cannot be scheduled.
- Changes take effect when `serve` restarts.

Each candidate of a scheduled pool records `profile` (`none` when nothing
matches), `reserve` and `static_weekly_floored`, the weekly floor result under
the static `reserve_percent`. Profile names are kept in decision records and
inspect bundles, so do not put private information in them.

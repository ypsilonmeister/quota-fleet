# Project budgets (Issue #110)

A project can be capped to a share of a pool's weekly window. A project that reaches its cap is
held, not failed, and resumes by itself after the window resets. Running jobs are never stopped.

## Configuration

```yaml
quota:
  gate_mode: enforce
  project_budget:
    mode: shadow            # off (default) | shadow | enforce
projects:
  fleet:
    budgets:
      codex:  { weekly_percent: 30 }
      claude: { weekly_percent: 40 }
  blog: {}                  # no cap; only a name to attribute consumption to
```

`weekly_percent` is in points of the whole weekly window, not of what remains. There is no cap on
the short window.

`serve` refuses to start when a project name does not match `^[a-z0-9][a-z0-9._-]{0,63}$`,
`weekly_percent` is outside `(0, 100]`, a budgeted pool is missing from `pools` or has no
`usage_plugin`, `mode: enforce` is used without `gate_mode: enforce`, or `mode: shadow` with
`gate_mode: off`.

## Naming the project of a job

`POST /jobs` (`project`), `POST /chains` (top-level `project`, applied to every job step),
`quota-fleet job create --project`, the MCP `create_job` tool and
`scripts/register_chain_v2.py --project`.

- An explicit, undeclared project is rejected (400) for a new registration. A name listed in
  `scheduling.project_limits.max_claimed` counts as declared. With `project_budget.mode: off` and
  `scheduling.project_limits` configured, any well-formed label is accepted
  ([29-project-scheduling.md](29-project-scheduling.md)).
- Omitted, a job inherits its parent's project; with no parent it has none and no cap applies.
- A resumed chain keeps the project of the source run.
- The same `request_id` with a different project is a 409.
- Removing a project from `fleet.yaml` removes its cap; existing jobs, their children and running
  chains keep working.

Any caller allowed to register can name any declared project. This divides quota; it is not an
authorization boundary.

## How consumption is measured

The start and end measurements of the usage plugin are kept per attempt (`usage_intervals`, shared with `docs/29-usage-consumption.md`),
including retried attempts, whatever the mode. Per account, the drop between two neighbouring
measurements is shared by the attempts that ran in that interval, in proportion to the overlap.

| value | meaning |
|---|---|
| `used` | the share above; the cap is reached when `used >= weekly_percent` |
| `used_min` | intervals in which only this project ran |
| `used_max` | `used_min` plus everything consumed in intervals shared with other projects |
| `status` | `ok`, `partial` (some attempt lacks a measurement or its account is unclear), `no_data` (no measurement in the current window) |

`no_data` never blocks: measurements only come from running jobs. With several accounts, the
account where the project used most is the one judged. A window whose `reset_at` has passed counts
as zero without a new measurement.

`GET /projects` (scope `read`) and `quota-fleet projects [--json]` show these values, including
jobs without a project and consumption that happened while no tracked job ran. They work in every
mode.

## Enforcement (`mode: enforce`)

| where | behaviour |
|---|---|
| `POST /jobs`, next chain step | held with `project_budget: …`; a healthy `alt_pools` entry is used first |
| held release (periodic and manual) | same evaluation; a manual release does not override it |
| claim | a queued job over its cap is passed over and stays `queued`; others proceed |
| rate-limit requeue | part of the requeue verdict; rechecked at claim |
| agent change | judged with the new pool's budget; a way to move a blocked job |
| running jobs | untouched |

`job explain` reports a `project_budget` blocker whose `not_before` is the reset time.
`plan --dry-run` takes `project` on a candidate (inherited from `parent_id` when omitted).

In `shadow` nothing changes; when the caps would have changed a verdict, the gate decision reason
ends with `project_budget_shadow: would_hold …` or `would_select=…`. Claims are not recorded.

## Limits

- The cap is not a hard ceiling: jobs already claimed when it is reached run to the end.
- Manual use of the same account while a job runs is attributed to that job.
- Jobs claimed by external workers are not measured; their consumption may land on a measured job
  that ran at the same time.
- A job spanning a reset contributes nothing for that interval.
- If a provider resets earlier than announced, the block stays until the pool is measured again.
  Raise the cap and restart, or move the job to another pool.
- A queued job over its cap does not move to `alt_pools` by itself.
- `quota-fleet gate check` does not take a project; use `plan --dry-run`.

## Rollout and rollback

1. Run with `mode: off` and check that consumption appears in `GET /projects`.
2. Declare `projects`, send `project` when registering, and check it in the response (an older
   `serve` ignores the unknown key).
3. Observe `shadow` for at least one weekly window: the width `used_max - used_min`, the
   unspecified share, `status` and the number of `would_hold`.
4. Switch to `enforce` only if the width would not change the decisions.

To roll back, set `mode: off` and restart. An older binary ignores the new column, table and the
`project` of saved chain definitions and holds, so runs continue **without caps**; finish or cancel
them first if the cap matters.

# 02 — Job model

## States

`draft → queued → claimed → done | failed | cancelled`

Domain-specific display names, if any, are mapped onto these states in one
place; new state names are never invented per use case.

## Fields (from day one)

`status`, `claimed_at`, `claimed_by`, `attempts`, `last_error`,
`result_ref`, `delivered_at`, `cancel_requested`, `updated_at`, plus the
job payload: title, instructions, acceptance criteria, target agent, target
host, work directory, and an optional `parent_id`.

- **Title is mandatory.** A job without a human-readable title is
  indistinguishable in every list it appears in, and a registered job's
  title cannot be changed afterwards.
- **The signal never carries payload.** Instructions, file paths and any
  personal data stay in the store; the worker re-reads them after claiming.

## Creation and idempotency

- Every creation carries a unique, client-generated `request_id`.
  Re-creating with the same `request_id` returns the existing job
  unchanged, so a double click or a resend after an error can never
  register the same job twice.
- A new registration that holds a secret is refused before anything is
  written; a resend that an existing row answers is not ([docs/28](28-secret-scan.md)).
- Every action that moves a job into `queued` (submit, manual requeue,
  reset) emits a signal line. A job that enters `queued` silently sits
  still until an unrelated signal or the reconciler arrives.

The optional `project` and `priority` fields label a job for per-project limits and claim order; their resend rule is in [docs/29](29-project-scheduling.md).

## Claims and transitions

- Every status transition is a **compare-and-swap**: it writes only when
  the current status matches the expected one, and reports whether it
  wrote. The claim token *is* the worker identity for that run; later
  transitions present it.
- A job whose payload cannot be read or validated is moved to `failed`
  through the queued-state fail path. It must not stay `queued`, where it
  would block the head of the queue on every sweep.
- A manual requeue resets `attempts` to 0: the attempts cap guards
  automatic paths, not explicit human retries.

### Workspace holds for serve jobs

Serve launchers sharing a fleet database serialize jobs whose host, effective
workdir and declared branch match exactly. The workdir is either the explicit
path or the generated `workdir_root/job-<id>` path. The branch comes from
`worktree_spec.branch` or, for a job without a worktree, an explicit
`refs/heads/<branch>` in `target_ref`. Queued jobs and jobs held by the quota
Gate show a `workspace_conflict` blocker when a workspace hold applies.
External API workers can still claim jobs through their existing endpoint.

Serve records the hold before preparing the workspace. The owning attempt's
terminal database transition releases it. Rate-limit requeues and reset
operations also release the hold when they move the job from claimed to queued.
Holds for jobs that stay claimed persist across restarts.

Releasing a hold only changes the database. Before resetting a job or running
`quota-fleet job release-workspace <job-id> --hold-id <id>`, verify that the
owning attempt and its launch operation have stopped. For manual release, use
the owning job ID and hold ID shown in the blocker. The command releases the
hold and invalidates its claim if it is still current.

Before upgrading an existing deployment, stop the old launchers and let
their outstanding attempts finish before starting the new launchers.

A job or chain run with `worktree_spec.managed: true` gets a fleet-allocated
git worktree ([docs/28](28-managed-worktrees.md)). Its workspace hold uses the
allocation's branch, and external API workers cannot claim it.

### Change guard

A job may declare `change_guard` to bound the paths and the size of its changes.
Serve saves the checkout's HEAD before the first launch and, when the agent exits,
compares the commits, index, worktree and untracked files with it. A violation or
an inspection that cannot run fails the job, and a guarded job cannot move to
`done` without a pass of its current claim. It is a check at completion, not a
sandbox. See [docs/28-change-guard.md](28-change-guard.md).

## Chains

- A job may name a `parent_id`. Children wait until the parent completes.
- **A failed parent auto-cancels its waiting children.** Chains that must
  survive a parent failure are restructured explicitly by the coordinator,
  never left to chance.
- Typical chains are registered up front, at the moment the first job is
  created: implementation → review → gate (fix). The review job identifies
  its target commit itself when it starts, so the chain needs no human
  hand-off between links.

## Delivery

Delivery happens in a fixed order:

1. Mark the job complete, with `result_ref`.
2. Deliver the result to its destination.
3. Record `delivered_at`.

If step 1 fails, delivery stops: the job no longer belongs to this worker.
The reconciler reports `done` jobs whose `delivered_at` is missing.

## Signal format

One JSON object per line, appended as a single write of the stringified
JSON plus a newline:

`v, event_id, job_id, env, src, hop, ts, event`

- `event_id` is a fresh UUID per emit. Dispatchers key their seen-record on
  `event_id`, never on the job id — job ids are only unique inside one
  store and collide across copies.
- `env` carries the store's instance id, read from a meta row created in
  the production store. The dispatcher ignores lines for other instances.
  (Verify that sandbox copies do not carry the row: a full data copy
  carries the same instance id and defeats the marker.)
- The dispatcher parses each line strictly, drops lines that fail the
  field patterns, and ignores a trailing line without a newline — it may
  still be mid-write.
- A failed emit never fails the creating action; the reconciler recovers
  the job later.
- Optional self-continuation: a worker may emit one continuation signal,
  only if its run moved at least one job out of `queued`, with `hop`
  incremented and capped by the dispatcher.

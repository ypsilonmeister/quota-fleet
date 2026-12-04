# 23 — Usage snapshot contract (Schema v1)

This document defines the normalized JSON contract (**Schema v1**, `schema_version: 1`) read by the Quota Gate (`quota-fleet serve`, `quota-fleet gate check`, `quota-fleet gate release`) and validated by `quota-fleet usage validate`.

`quota-fleet` stays focused on the file contract and gate evaluation; credential handling and provider probing live outside the core binary so credentials never leave the machine that holds the subscription login.

## 1. Sample Schema v1 JSON

For one example of a collection script (a reference sample, not a supported component; it writes the Legacy format and, when configured with a `v1` block, also Schema v1), see [`examples/usage-collector/`](../examples/usage-collector/README.md).

```json
{
  "schema_version": 1,
  "generated_at": "2026-11-26T20:30:12Z",
  "collector": {
    "name": "quota-fleet-collector",
    "version": "1.0.0",
    "host": "collector-vm",
    "interval_seconds": 1800
  },
  "pools": {
    "claude": {
      "status": "ok",
      "measured_at": "2026-11-26T20:29:48Z",
      "weekly": {
        "remaining_percent": 100,
        "reset_at": "2026-12-03T11:00:00Z"
      },
      "short": {
        "remaining_percent": 100,
        "reset_at": null,
        "window": "5h"
      }
    },
    "codex": {
      "status": "error",
      "error": "probe_auth_expired",
      "measured_at": "2026-11-26T19:59:44Z",
      "weekly": {
        "remaining_percent": 62,
        "reset_at": "2026-12-01T05:54:42Z"
      },
      "short": {
        "remaining_percent": 63,
        "reset_at": "2026-11-26T22:54:25Z",
        "window": "5h"
      }
    },
    "agy-gemini": {
      "status": "ok",
      "measured_at": "2026-11-26T20:30:10Z",
      "weekly": {
        "remaining_percent": 94,
        "reset_at": "2026-12-03T09:29:03Z",
        "reset_at_approx": false
      },
      "short": {
        "remaining_percent": 79,
        "reset_at": "2026-11-26T23:29:03Z",
        "reset_at_approx": false,
        "window": "5h"
      }
    },
    "agy-3p": {
      "status": "ok",
      "measured_at": "2026-11-26T20:30:10Z",
      "weekly": {
        "remaining_percent": 0,
        "reset_at": "2026-12-02T08:24:03Z",
        "reset_at_approx": false
      },
      "short": null
    },
    "weekly-only-plan": {
      "status": "ok",
      "measured_at": "2026-11-26T20:30:11Z",
      "weekly": {
        "remaining_percent": 80,
        "reset_at": "2026-12-03T00:00:00Z"
      },
      "short": {
        "applicable": false
      }
    }
  }
}
```

## 2. Field specification and strict decoding

### Top-level fields

| Field | Type | Required | Rules |
|---|---|---|---|
| `schema_version` | integer (`1`) | **Required** | Must be the exact JSON integer `1` (`null`, `"1"`, `1.0`, or unknown numbers are rejected). **Whenever a JSON object has a top-level `schema_version` key, the parser never falls back to the Legacy parser.** |
| `generated_at` | string (RFC3339) | **Required** | Timestamp when snapshot generation **completed** (not collection start). Timezone offset or `Z` is required. |
| `collector` | object \| `null` | Optional | Diagnostic metadata (`name`, `version`, `host`, `interval_seconds > 0`). Not used for gate verdicts. |
| `pools` | object (`map<string, PoolEntry>`) | **Required** | Keys are arbitrary non-empty pool names matching `fleet.yaml` `pools:` keys (no leading/trailing whitespace). Empty `{}` is structurally valid (requested pools evaluate as `pool_not_found`). |

### `pools.<name>` entry fields

| Field | Type | Required | Rules |
|---|---|---|---|
| `status` | `"ok"` \| `"error"` | Optional (default `"ok"`) | `null` or any other value is a schema violation. |
| `error` | string \| `null` | Optional | Short sanitized failure code from the known diagnostic allowlist (`probe_timeout`, `probe_auth_expired`, `probe_parse_failed`, `probe_failed`, `probe_rate_limited`, `probe_network_error`, `probe_http_error`, `probe_command_failed`, `probe_missing_pool`, `probe_invalid_output`, `probe_invalid_timestamp`, `collector_error`, `sample_probe_error`). **Must never contain raw CLI output, upstream response bodies, or credentials.** Receivers only pass through known diagnostic codes verbatim and replace any other non-empty value (including single-line credentials, arbitrary strings, or multiline text) with `unsanitized_error_redacted` while preserving `collector_error`. |
| `measured_at` | string (RFC3339) \| `null` | **Required key** | Timestamp when this pool was actually probed (preferably stamped from the collector host's single UTC clock on probe completion). Must be non-null RFC3339 when `status: "ok"`. When `status: "error"`, retain the last successful `measured_at` (`null` only on initial failure with no prior observation). Never bump a previous `measured_at` on re-copy or retry failure. |
| `weekly` | object \| `null` | **Required key** | Must be a JSON object when `status: "ok"`. May retain the prior object or be `null` on initial failure when `status: "error"`. |
| `weekly.remaining_percent` | integer (`0..100`) | **Required** (when `weekly != null`) | Strict JSON integer `0..100`. Omission, `null`, floats (`12.5`, `1.0`), strings, or out-of-range values are file-wide schema violations (`snapshot_error`). |
| `weekly.reset_at` | string (RFC3339) \| `null` | Optional | Weekly reset timestamp. Empty string `""` is invalid; use `null` or omit when unknown. |
| `weekly.reset_at_approx` | boolean | Optional (default `false`) | `true` marks an estimated reset timestamp (treated as unknown for candidate ordering). |
| `short` | object \| `null` | Optional | Canonical missing form for producers is `null` or omitted key. Any type other than object or `null` is a schema violation. |
| `short.applicable` | boolean | Optional (default `true`) | Must be boolean. When `false`, combining it with `remaining_percent`, `reset_at`, `reset_at_approx`, or `window` (even with `null` values) is a file-wide schema violation (`snapshot_error`). Non-null `weekly_ratio_percent` / `weekly_ratio_source` are dropped with a warning instead. Cross-checked against `fleet.yaml` `pools.<name>.short_window`. |
| `short.remaining_percent` | integer (`0..100`) \| `null` / omitted | Normalized on receive | When present and non-null, must be a strict JSON integer `0..100` (out-of-range or wrong type is a file-wide schema violation). When `short` is an object with `applicable != false` and `remaining_percent` is omitted or `null`, the receiver normalizes it to missing (`short_window_missing` for that pool only, not a file-wide error). |
| `short.reset_at` | string (RFC3339) \| `null` | Optional | Short window reset timestamp. Empty string `""` is invalid. |
| `short.reset_at_approx` | boolean | Optional (default `false`) | `true` marks an estimated reset timestamp. |
| `short.window` | string | Optional (default `"5h"`) | Non-empty label (e.g. `"5h"`, `"1h"`, `"24h"`). |
| `short.weekly_ratio_percent` | number \| `null` | Optional | Full short-window allowance as a percentage of the weekly allowance. Accepts decimals in `(0, 100]`. Omitted or `null` means no ratio. Any other value is dropped together with its source (warning `short_weekly_ratio_ignored`). |
| `short.weekly_ratio_source` | string \| `null` | Optional | Source identifier matching `^[a-z0-9_-]{1,32}$`, for example `measured` (estimated from samples) or `initial` (the estimator's starting value). Omitted or `null` with a valid ratio is reported by `/meta` as `snapshot`. A source without a ratio is dropped with a warning. A non-null invalid source drops both the source and the ratio, with a warning. |

The dashboard reads the ratio from the usage snapshot, falling back to the optional
`pools.<name>.short_weekly_ratio_percent` in `fleet.yaml` (also in `(0, 100]`).
`/meta` reports the source as `config` when using a configured ratio. A ratio
supplied by a Schema v1 snapshot takes precedence, together with its source.
Both fields are display metadata and are excluded from quota decisions.

To enable ratio connectors before measured ratios are available, merge these
values into the matching existing entries in `fleet.yaml`. Use the names of
your configured pools and omit the ratio for pools without a short window,
such as Muse.

```yaml
pools:
  claude:
    short_weekly_ratio_percent: 10.0
  codex:
    short_weekly_ratio_percent: 16.0
  agy-gemini:
    short_weekly_ratio_percent: 15.0
  agy-3p:
    short_weekly_ratio_percent: 15.0
```

These are the estimator's initial values recorded in the
[Issue #100 field check](https://github.com/ypsilonmeister/quota-fleet/issues/100#issuecomment-7399998492).

### Strict decoding and fault isolation

- **Duplicate keys are rejected in Schema v1**: JSON objects at any nesting level (including `pools`) with duplicate keys fail decoding with `duplicate_key` (file-wide `snapshot_error`).
- **No implicit `0` on omission**: Missing or `null` numeric fields never coerce to `0`.
- **Ratio metadata is isolated per pool**: a bad `short.weekly_ratio_percent` / `weekly_ratio_source` value, or either one on an `applicable: false` window, is discarded for that pool only. `usage validate` reports `short_weekly_ratio_ignored` (pool and field names, never the values) as a warning: normal and `--check-deploy` modes stay `exit 0`, `degraded` and pool health are unchanged, and deployment proceeds. For an applicable window `/meta` then falls back to the `fleet.yaml` ratio (source `config`), or shows none; an inapplicable window shows none. JSON syntax errors and duplicate keys, including duplicate ratio keys, still reject the file.
- **Blast radius**:
  - Syntax errors, duplicate keys, invalid `schema_version`, expected format mismatch, schema violations, and `generated_at > now + 5m` affect the **entire file** (`snapshot_error`, holding all measured pools in `v1 enforce`).
  - Schema-valid per-pool probe failures (`status: "error"`) and normalized missing short windows (`short: null`, omitted, `short: {}`, `short: {"remaining_percent": null}`) are **localized to that pool** and do not block healthy sibling pools or atomic deployment.

## 3. Missing short window & `fleet.yaml` authority

1. **Producer rule**: A collector may output `short.remaining_percent: 100` **only** when upstream returned an explicit valid numeric observation of `0` utilization / `100` remaining. Missing objects, missing keys, explicit `null`, or non-numeric upstream data must be emitted as `short: null` (or omit `short`).
2. **Authority in `fleet.yaml`**: Each pool in `fleet.yaml` supports `short_window: true | false` (default `true`). A snapshot cannot disable short-window enforcement on its own:

| `fleet.yaml` `short_window` | Normalized `short` | Result |
|---|---|---|
| `true` (default) | `remaining_percent` in `1..100` | Short window OK |
| `true` (default) | `remaining_percent == 0` | Exhausted (`blocked_by: 5h` or `short.window`), unless the window has [expired](#expired-windows-reset_at-in-the-past) |
| `true` (default) | Missing (`null` / omitted / `{}` / `remaining_percent: null`) | If `weekly == 0`: **`exhausted` (`weekly`)** (CLI info only, `exit 0`). If `weekly > 0`: **`unknown` (`short_window_missing`)** (`v1 enforce` holds; `usage validate` normal `exit 2`). |
| `true` (default) | `{"applicable": false}` | Config mismatch: **`unknown` (`short_window_mismatch`)** (`v1 enforce` holds; `usage validate --config` `exit 1`). |
| `false` | `{"applicable": false}` or missing | Short check exempted (judged by `weekly` only). |
| `false` | `remaining_percent` in `0..100` | Short check exempted (`usage validate --config` emits advisory warning, `exit 0`). |

In this table `weekly == 0` means a weekly `0%` whose window has not expired. An expired weekly `0%` is treated like `weekly > 0`.

### Expired windows (`reset_at` in the past)

A quota window may not roll over until it is next used (for example, Claude's 5-hour window). Until then the usage source keeps returning the old window: `0%` remaining with a `reset_at` that has already passed. The quota has in fact recovered, and holding on that value would also hold the very job that would start the new window.

**A reset time in the past clears exhaustion for a window with an observed `0%`.**

- A window is expired when its `reset_at` is **earlier than the evaluation time** (`reset_at < now`). The comparison uses the evaluator's clock (`--now` for `gate check` and `usage validate`), not `measured_at`. A `reset_at` equal to `now` is not expired.
- It applies to the weekly and the short window **independently**: a pool with an expired weekly `0%` and a running short `0%` is still `exhausted` by the short window.
- It applies to both `usage_format: legacy` and `v1`, and identically to registration, held-job release, the Selector, `GET /meta` `pool_summaries`, and the health shown by `usage validate` and `gate check`.
- `reset_at_approx` does not change the rule.
- Only an observed `0%` expires. A negative remaining value (Schema v1 rejects it; the Legacy parser passes it through) stays exhausted whatever its `reset_at`.
- A missing short value is not covered by an expired weekly window. A pool with an expired weekly `0%` and no short value is `unknown` / `short_window_missing` and is held in `enforce` in both formats (`v1` with `short_window: false` judges the weekly window only, so it is `healthy`; `legacy` does not read `short_window`). In `legacy`, a missing short value with weekly quota above `0%` remains `short_window_null` and is not held.
- Values are not rewritten: `/meta`, summaries, and CLI output still report the measured `remaining_percent` and `reset_at`, so a pool can show `0%` and `healthy` together.
- It does **not** relax fail-closed handling. A missing (`null` / omitted; in Legacy also empty) or zero-time `reset_at` leaves a `0%` window exhausted; an unparseable `reset_at` is still a parse error (`snapshot_error`); a missing remaining value stays missing; and stale, collector-error, and timestamp checks are unchanged.

## 4. Timestamps, tolerances, and priority

- **`pools.<name>.measured_at`**: source of truth for per-pool freshness.
- **`generated_at`**: source of truth for snapshot liveness and generation ordering.
- **OS `mtime`**: diagnostic hint only; never used for gate freshness or root-cause attribution.

| Check | Tolerance | Behavior on violation |
|---|---|---|
| `generated_at` future skew | `<= now + 5m` | File-wide `snapshot_error` (`timestamp_future`). `usage validate` (normal & `--check-deploy`) exits `1`. |
| `measured_at` future skew | `<= now + 5m` | Localized to pool in Gate (`timestamp_future`, rank 4a). `usage validate` (normal & `--check-deploy`) exits `1`. |
| `measured_at` vs `generated_at` | `<= generated_at + 60s` | Localized to pool in Gate (`timestamp_inconsistent`, rank 4b). `usage validate` (normal & `--check-deploy`) exits `1`. |

### Single-pool evaluation priority (Schema v1, ranks 1–11)

1. **Rank 1 — File read/parse/format/`generated_at > now + 5m`**: `unknown` / `snapshot_error` (file-wide)
2. **Rank 2 — Snapshot stale (`now - generated_at > stale_after`)**: `unknown` / `stale` (`snapshot_stale`, file-wide)
3. **Rank 3 — Pool missing (`pool_not_found`) / deleted in held release (`pool_not_configured`)**: `unknown`
4. **Rank 4 — Per-pool timestamp anomaly (localized in Gate)**: **4a `timestamp_future`** takes precedence over **4b `timestamp_inconsistent`**
5. **Rank 5 — Per-pool probe error (`status == "error"`)**: `unknown` / `collector_error`
6. **Rank 6 — Per-pool stale (`now - measured_at > stale_after`)**: `unknown` / `stale` (`pool_stale`)
7. **Rank 7 — Short-window config mismatch**: `unknown` / `short_window_mismatch`
8. **Rank 8 — Weekly exhausted (`weekly.remaining_percent == 0`, window not expired)**: `exhausted` (`weekly`, or `weekly,<short.window>` when the short window is also exhausted and not expired)
9. **Rank 9 — Short window missing (weekly not exhausted and `short_window: true`)**: `unknown` / `short_window_missing`
10. **Rank 10 — Short window exhausted (`short.remaining_percent == 0`, window not expired)**: `exhausted` (`<short.window>`)
11. **Rank 11 — Healthy**: `healthy`

> **Gate primary reason vs CLI full scan**: Gate evaluation uses ranks 1–11 (with 4a > 4b) for each pool's primary reason and picks the lowest-ranked unknown across candidates (ties broken by candidate declaration order). `quota-fleet usage validate` always performs a **full scan** across file-level and all per-pool checks (never short-circuiting after `snapshot_stale`) and aggregates the exit code by severity (`exit 1` > `exit 2` > `exit 0`).

### Weekly reset ordering (Schema v1)

Among healthy measured candidates:
1. Candidates with a valid measured future reset (`reset_at != null && reset_at > now && !reset_at_approx`) always precede candidates whose reset is missing, in the past/present (`<= now`), or approximate (`reset_at_approx: true`).
2. Valid measured future resets are ordered earliest first.
3. Ties preserve candidate declaration order (`primary`, then `alt_pools`).

## 5. `quota.usage_format`, Gate order, and Legacy compatibility

Configure `quota.usage_format: legacy | v1` in `fleet.yaml` (default: `"legacy"`). There is no `auto` mode.

- **`usage_format: legacy` (default)**: Preserves all existing runtime behavior (empty `usage_file` allowed on startup with warning, legacy `resetBefore`, legacy hold rules, `json.Unmarshal` legacy parsing when `schema_version` key is absent) while rejecting any JSON with a `schema_version` key (no fallback) and logging `legacy_compat_diff` diagnostics.
- **`usage_format: v1`**:
  - `config.Validate()` fails fast if `gate_mode` is `dry-run` or `enforce`, at least one measured pool exists, and `usage_file` is empty.
  - Registration follows strict 6-step evaluation order:
    - **Step 0**: No candidates → skip Gate (pass, log unmapped warning).
    - **Step 1**: Verify **all** candidates exist in `fleet.yaml` `pools:` **before** bypass or snapshot load. If any candidate is undefined: `enforce` immediately rejects (`HTTP 400 Bad Request` / Chain Driver `admission_rejected`), `dry-run` passes and records `unknown` / `pool_not_configured`.
    - **Step 2**: Apply the [unmeasured bypass rules](#unmeasured-pools-in-registration-and-release) before loading the usage file.
    - **Step 3**: Load snapshot and evaluate all candidates (ranks 1–11).
    - **Step 4**: Healthy measured candidate exists → select best by v1 weekly reset order.
    - **Step 5**: Apply the [unmeasured alternative rules](#unmeasured-pools-in-registration-and-release).
    - **Step 6**: Hold (fail-closed) in `enforce` / record in `dry-run` with rank-prioritized primary reason.
  - **Held jobs after config changes (periodic & manual release unified)**: Stored `(held.Pool, held.AltPools)` are preserved and evaluated against current `fleet.yaml` attributes. Empty candidates or all-deleted candidates cannot be released (`no_candidate_pools` / `pool_not_configured`). If stored primary `held.Pool` is changed to `unmeasured: true`, bypass release to `held.Pool` is permitted even if some `alt_pools` were removed (with a warning). On partial deletion of measured candidates, remaining healthy measured candidates can still release (with a warning), while deleted candidates stay `unknown` (`pool_not_configured`) and prevent unmeasured-alt detour.

### Unmeasured pools in registration and release

An available unmeasured pool is configured with `unmeasured: true` and has no active cooldown.

| Candidates | Legacy | Schema v1 |
| --- | --- | --- |
| Available unmeasured primary | Bypass measurement and select the primary. | Bypass measurement and select the primary after the applicable pool configuration checks. |
| No primary and all alternatives are configured as unmeasured | Select the first available alternative. | Select the first available alternative. |
| Available unmeasured alternative alongside measured candidates | Prefer a healthy measured candidate, then fall back to the unmeasured alternative. Stale measurements and snapshot read errors still allow this fallback. | Prefer a healthy measured candidate. An unmeasured alternative is eligible when the measured candidates are exhausted or cooling down and no candidate is `unknown`. Stale measurements and snapshot read errors can leave measured candidates `unknown`. |

| Snapshot reads | Legacy | Schema v1 |
| --- | --- | --- |
| Registration Gate evaluation | Skips the read for an available unmeasured primary or when all candidates are configured as unmeasured. | Uses the same skip rules after checking candidate configuration. |
| Periodic release | Loads the snapshot once per sweep with held jobs, including for an unmeasured primary. This preserves the audit measurement time when available and logs a warning when release bypasses a snapshot error. | Skips the per-job read for a configured unmeasured primary, an empty primary with only configured unmeasured alternatives, no candidates, or all candidates removed from config. |
| Manual release | Skips the read for a configured unmeasured primary. | Uses the same per-job skip rules as periodic v1 release. |

With cooldown enabled for an unmeasured primary, a configured measured alternative can require a read during release. A periodic sweep can also read the snapshot for cooldown maintenance before evaluating individual jobs.

## 6. CLI verification & side-by-side comparison

### `quota-fleet usage validate`

```bash
quota-fleet usage validate \
  [--file path/to/usage.json] \
  [--config fleet.yaml] \
  [--format legacy|v1] \
  [--stale-after 45m] \
  [--ignore-stale] \
  [--check-deploy] \
  [--reject-older-than path/to/existing.json] \
  [--now RFC3339] \
  [--json]
```

- **Normal diagnostic mode**:
  - `exit 0`: No hard errors and no operational degradations (an unexpired weekly `0%` with missing short is informational only).
  - `exit 1`: Hard error (read error, invalid JSON, duplicate key, `format_mismatch`, schema violation, `generated_at > now + 5m`, any pool `measured_at > now + 5m` or `> generated_at + 60s`, `--config` missing measured pool or `short_window_mismatch`, `--reject-older-than` `older_generation` or `generation_conflict`). Always takes precedence over `exit 2`.
  - `exit 2`: Schema-valid operational degradation (`snapshot_stale`, `pool_stale`, `collector_error`, `short_window_missing` when `weekly > 0` or the weekly `0%` has expired). `--ignore-stale` excludes only `snapshot_stale` and `pool_stale` from triggering `exit 2`.
- **Deployment gate mode (`--check-deploy`)**:
  - `exit 0`: Deployable (zero hard errors). Schema-valid partial failures (`status: "error"`, missing short, stale) are allowed through with warnings (`degraded: true`) so healthy sibling pool updates are not blocked.
  - `exit 1`: Deployment rejected (any hard error, including `--reject-older-than` violations).
- **`--reject-older-than <existing>`**:
  - Compares `new.generated_at` vs `existing.generated_at` (UTC instants) when `<existing>` is a valid Schema v1 file with `existing.generated_at <= now + 5m`:
    - `new < existing` → `exit 1` (`older_generation`).
    - `new == existing` with identical SHA-256 → `exit 0` (`same_generation_identical`, no-op).
    - `new == existing` with different SHA-256 → `exit 1` (`generation_conflict`).
    - If `<existing>` is absent, corrupt, Legacy, or has a future-skewed `generated_at > now + 5m`, the comparison is skipped (with a warning for future clock skew so clock-recovery snapshots can replace it). Normal stale or per-pool errors on `<existing>` do **not** disable generation protection.

### `quota-fleet gate check` (side-by-side comparison & replay)

```bash
# Compare a shadow v1 snapshot against a past decision timestamp while serve runs on legacy:
quota-fleet gate check \
  --config fleet.yaml \
  --usage-file /var/lib/quota-fleet/usage-v1-shadow.json \
  --format v1 \
  --pool claude \
  --alt-pools codex,agy-argon \
  --now 2026-11-26T20:35:00Z

# Reproduce an empty-primary request with unmeasured alt only:
quota-fleet gate check --config fleet.yaml --usage-file usage-v1.json --format v1 --alt-pools agy-argon
```

- Format precedence: `--format` > `--config` `quota.usage_format` > `"legacy"`.
- Exits `1` whenever snapshot reading/parsing fails or `generated_at > now + 5m` (`snapshot_error`), even in `--json` mode.

## 7. Atomic deployment recipe & tuning `stale_after`

### Exclusive-lock atomic deployment (receiving host)

Never write directly to the destination file or use a fixed temp name. Use a unique temp file in the destination directory, an exclusive `flock`, `usage validate --check-deploy --reject-older-than`, SHA-256 no-op suppression, and `mv -f` (`rename(2)`). See [`examples/usage-generator/atomic_deploy.sh`](../examples/usage-generator/atomic_deploy.sh):

```bash
DEST="/var/lib/quota-fleet/usage-v1.json"
DEST_DIR="$(dirname "$DEST")"
LOCK="${DEST_DIR}/.usage-v1.json.lock"
TMP="$(mktemp "${DEST_DIR}/.usage-v1.json.XXXXXX")"
trap 'rm -f "$TMP"' EXIT

cat > "$TMP"
chmod 0644 "$TMP"

exec 9>"$LOCK"
flock -x 9
if [ -d "$DEST" ]; then
  echo "destination is a directory: $DEST" >&2
  exit 1
fi
quota-fleet usage validate --file "$TMP" --format v1 --check-deploy --reject-older-than "$DEST"

if [ -f "$DEST" ] && cmp -s "$TMP" "$DEST"; then
  exit 0
fi
mv -fT "$TMP" "$DEST"
trap - EXIT
```

### Tuning `stale_after` and migrating from Legacy to v1

1. **Measure end-to-end freshness** over 24–48 hours (48+ cycles) using a shadow v1 feed on the real sync path (or collector completion logs joined by SHA-256). Count only first arrivals where content SHA-256 changes and `generated_at` advances; verify NTP offset on both hosts and discard negative-latency intervals.
2. **Set `quota.stale_after`** to at least `max(T_arrive[i+1] - T_oldest_measured[i]) + 2 * clock_uncertainty + safety_margin` (e.g., 5–10m).
3. **Cut over cleanly**: keep the Legacy feed running in parallel for rollback, update all three settings together (`quota.usage_file`, `quota.usage_format: "v1"`, `quota.gate_mode: "enforce"`), run `quota-fleet config check` and `quota-fleet usage validate --config fleet.yaml` (both `exit 0`), and restart `quota-fleet serve`.
4. **Rollback**: revert all three settings (`usage_file`, `usage_format: "legacy"`, and `gate_mode`) together and restart `quota-fleet serve`.

## 8. Moving the sample collector to Schema v1

This runbook is for a deployment that runs [`examples/usage-collector/`](../examples/usage-collector/README.md) (or a collector derived from it) in Legacy mode and supplies ratios through `fleet.yaml`.

### 8.1 Run both feeds

1. Add the [`v1` block](../examples/usage-collector/README.md#schema-v1-output) to the collector config, with its own output file and destination. Keep `output` and `publish` as they are: Legacy files, gists and widgets continue to be fed. One probe run per cycle produces both formats.
2. Deliver v1 to a **new** file through [`atomic_deploy.sh`](../examples/usage-generator/atomic_deploy.sh) on the receiving host. Never point either feed at the other format's file.
3. Connect the estimator to `v1.ratio`. Before relying on it, confirm on the operating host: the estimator's output file, the condition under which it reports `measured`, its update interval and the matching `max_age_seconds`, the unit name of the sync timer, and file permissions. If the estimator does not write the ratio file format, add an adapter that writes value, source and update time atomically. The source is decided by the estimator, never inferred from the value.
4. Confirm that `main_prefix` / `alt_prefix` of the panel service really are the buckets behind `agy-gemini` / `agy-3p`.

### 8.2 Compare gate verdicts

Collect for 24–48 hours **and** at least 48 new arrivals (see §7); extend if short. For each cycle, evaluate the files of that same cycle with the same config, time, candidate order and cooldown state, once per format:

```bash
quota-fleet gate check --config "$CFG" --usage-file "$FILE" --format "$FORMAT" \
  --pool "$POOL" --alt-pools "$ALTS" --now "$AT" --json
```

Omit `--pool` for requests with an empty primary.

- Compare pass / hold / reject and the selected pool at registration. For periodic and manual release, prepare the same held job and state in an isolated environment and compare whether it is released and to which pool. Record differing reasons too.
- `legacy_compat_diff` evaluates Legacy data under v1 rules without the config pool checks, so use it only as a supporting diagnostic.
- Also replay every candidate combination in use against: upstream failure, missing data, stale data, reset ordering, unmeasured detour, cooldown, and unconfigured candidates. The formats differ by design for some of these (a missing short window passes in Legacy and is held by v1; stale measurements still allow the unmeasured fallback in Legacy; selection order differs).
- Record the number of comparisons, arrivals per cycle, gaps and differences.

**Switch only with zero verdict or selection differences and no required case left uncompared.** On any difference, stop, fix the mapping, observation quality or config, and measure again. If the difference comes from the format rules themselves, stay on Legacy until it is decided in an issue.

### 8.3 Cut over

1. Record whether the ratio sync timer is running and enabled (`systemctl [--user] is-active <ratio-config-sync timer>` and `is-enabled`). Then pause it so it cannot rewrite the config or restart `serve` during the change (`systemctl [--user] stop <ratio-config-sync timer>`), and let a running sync finish.
2. Back up the current `fleet.yaml`. Keep the Legacy feed running.
3. Confirm the v1 file is arriving and fresh, and choose a `quota.stale_after` checked in 8.2 (§7).
4. Change `quota.usage_file` and `quota.usage_format: v1` together. Keep the current production `quota.gate_mode` (an `enforce` deployment stays `enforce`).
5. Require `exit 0` from both `quota-fleet config check` and `quota-fleet usage validate --config fleet.yaml`, then restart `serve`.
6. After the restart and again after the next delivery, check ratio values and sources in `GET /meta` `pool_summaries`, gate verdicts and held releases, file freshness, and logs.

### 8.4 Roll back

These steps apply both before and after 8.5, including after a failed cutover.

1. Restore the saved `usage_file`, `usage_format`, `gate_mode` and any changed freshness setting **together**. If any ratio values were removed from `fleet.yaml` (8.5), restore the saved values too.
2. Check that the Legacy file is fresh, run `quota-fleet config check`, and restart `serve`.
3. Return the ratio sync timer to the state recorded in 8.3 step 1: `systemctl [--user] enable` or `disable` to match its enablement, then `start` or `stop` to match whether it was running. Without this the estimator's values stop reaching `fleet.yaml`.
4. Check Legacy delivery, the gate, `/meta` and the timer state again.

Do not overwrite one format's file with the other.

### 8.5 Retire the ratio bridge

Only after v1 has run stably and ratios with their sources have arrived for several cycles:

1. `systemctl [--user] disable --now <ratio-config-sync timer>` and confirm no sync run is still active.
2. Remove every `pools.<name>.short_weekly_ratio_percent` from `fleet.yaml` (keep a copy for rollback).
3. Run `quota-fleet config check`, then restart `serve`.
4. Note the start time of `serve`, and confirm that later ratio updates appear in `/meta` from the snapshot alone, without a restart.

A pool whose ratio is omitted, or whose short window is `null` in a cycle, then shows no ratio. Keep the Legacy delivery for as long as the rollback period and external subscribers need it.


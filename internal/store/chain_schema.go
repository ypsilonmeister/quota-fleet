package store

import (
	"context"
	"database/sql"
	"fmt"
)

// Chain run persistence (docs/22, Issue #26).
//
// Every state change of a run happens inside one BEGIN IMMEDIATE transaction that also
// writes the step history, the job or hold of a new step and the notification row of a
// stop. Writers are serialized (F17), so a check followed by an insert inside the
// transaction cannot be interleaved with another writer.

const chainStepsDDL = `CREATE TABLE IF NOT EXISTS chain_steps (
    run_id TEXT NOT NULL REFERENCES chain_runs(id),
    seq INTEGER NOT NULL,
    step TEXT NOT NULL CHECK(step IN ('design','design_review','design_fix','implement','review','fix','publish','resolve')),
    round INTEGER NOT NULL,
    request_id TEXT NOT NULL UNIQUE,
    job_id INTEGER NULL REFERENCES jobs(id),
    held_id TEXT NULL REFERENCES held_jobs(id),
    verdict_nonce TEXT NOT NULL DEFAULT '',
    decided_from_seq INTEGER NULL,
    decided_branch TEXT NOT NULL DEFAULT '',
    created_at TEXT NOT NULL,
    kind TEXT NOT NULL DEFAULT 'job' CHECK(kind IN ('job','gh_pr_ready')),
    PRIMARY KEY (run_id, seq)
);`

const chainSchemaSQL = `
CREATE TABLE IF NOT EXISTS chain_runs (
    id TEXT PRIMARY KEY,
    request_id TEXT NOT NULL UNIQUE,
    owner TEXT NOT NULL,
    title TEXT NOT NULL,
    scope TEXT NOT NULL DEFAULT '',
    definition_json TEXT NOT NULL,
    definition_hash TEXT NOT NULL,
    definition_version INTEGER NOT NULL,
    status TEXT NOT NULL CHECK(status IN ('running','completed','stopped','cancelled')),
    current_seq INTEGER NOT NULL,
    revision INTEGER NOT NULL,
    round INTEGER NOT NULL,
    max_rounds INTEGER NOT NULL,
    max_steps INTEGER NOT NULL,
    stop_reason TEXT NOT NULL DEFAULT '',
    stop_detail TEXT NOT NULL DEFAULT '',
    next_check_at TEXT NULL,
    check_failures INTEGER NOT NULL DEFAULT 0,
    created_at TEXT NOT NULL,
    updated_at TEXT NOT NULL
);

CREATE INDEX IF NOT EXISTS idx_chain_runs_status_created ON chain_runs(status, created_at, id);

` + chainStepsDDL + `

CREATE TABLE IF NOT EXISTS chain_artifacts (
    job_id INTEGER PRIMARY KEY REFERENCES jobs(id),
    run_id TEXT NOT NULL,
    seq INTEGER NOT NULL,
    status TEXT NOT NULL CHECK(status IN ('captured','missing','invalid','unavailable')),
    verdict TEXT NOT NULL DEFAULT '',
    reviewed_commit TEXT NOT NULL DEFAULT '',
    raw_sha256 TEXT NOT NULL DEFAULT '',
    reason TEXT NOT NULL DEFAULT '',
    captured_at TEXT NOT NULL
);

CREATE TABLE IF NOT EXISTS chain_approvals (
    run_id TEXT NOT NULL REFERENCES chain_runs(id),
    seq INTEGER NOT NULL,
    gate TEXT NOT NULL CHECK(gate IN ('design_approval','publish_approval')),
    state TEXT NOT NULL CHECK(state IN ('pending','approved','rejected','cancelled')),
    verdict_hash TEXT NOT NULL,
    reviewed_commit TEXT NOT NULL DEFAULT '',
    comment TEXT NOT NULL DEFAULT '',
    decided_by TEXT NOT NULL DEFAULT '',
    requested_at TEXT NOT NULL,
    decided_at TEXT NULL,
    PRIMARY KEY (run_id, seq)
);

CREATE TABLE IF NOT EXISTS chain_notifications (
    run_id TEXT NOT NULL,
    revision INTEGER NOT NULL,
    kind TEXT NOT NULL CHECK(kind IN ('chain_stopped','chain_stalled','chain_completed','chain_publish_cancel_outcome','chain_cancelled','chain_approval_requested')),
    payload_json TEXT NOT NULL,
    attempts INTEGER NOT NULL DEFAULT 0,
    last_error TEXT NOT NULL DEFAULT '',
    next_attempt_at TEXT NULL,
    sent_at TEXT NULL,
    created_at TEXT NOT NULL,
    PRIMARY KEY (run_id, revision, kind)
);

CREATE INDEX IF NOT EXISTS idx_chain_notifications_pending
    ON chain_notifications(sent_at, next_attempt_at)
    WHERE sent_at IS NULL;
`

// MetaKeyChainDriverLastSweep is the meta key the Chain Driver writes after every sweep.
const MetaKeyChainDriverLastSweep = "chain_driver_last_sweep_at"

// ensureChainColumns adds the chain columns to jobs, creates the chain tables and checks
// that no request_id outside a chain run uses the reserved prefix (docs/22 §4.2).
func ensureChainColumns(ctx context.Context, db *sql.DB) error {
	if err := ensureJobsColumn(ctx, db, "chain_run_id", `ALTER TABLE jobs ADD COLUMN chain_run_id TEXT NULL`); err != nil {
		return err
	}
	if err := ensureJobsColumn(ctx, db, "chain_seq", `ALTER TABLE jobs ADD COLUMN chain_seq INTEGER NULL`); err != nil {
		return err
	}
	if _, err := db.ExecContext(ctx, chainSchemaSQL); err != nil {
		return err
	}
	if err := migrateChainPublish(ctx, db); err != nil {
		return err
	}
	if err := migrateChainDesignSteps(ctx, db); err != nil {
		return err
	}
	if err := migrateChainResume(ctx, db); err != nil {
		return err
	}
	if err := migrateChainFixNoChange(ctx, db); err != nil {
		return err
	}
	if err := ensureTableColumn(ctx, db, "chain_runs", "selection_json", `ALTER TABLE chain_runs ADD COLUMN selection_json TEXT NOT NULL DEFAULT ''`); err != nil {
		return err
	}
	if err := migrateSecretScan(ctx, db); err != nil {
		return err
	}
	if err := migrateChainConvergence(ctx, db); err != nil {
		return err
	}
	if err := migrateIntegration(ctx, db); err != nil {
		return err
	}
	if _, err := db.ExecContext(ctx, `CREATE INDEX IF NOT EXISTS idx_jobs_chain_run ON jobs(chain_run_id, chain_seq)`); err != nil {
		return err
	}
	var n int
	if err := db.QueryRowContext(ctx,
		`SELECT COUNT(*) FROM jobs WHERE substr(request_id, 1, 6) = 'chain:' AND chain_run_id IS NULL`).Scan(&n); err != nil {
		return err
	}
	if n > 0 {
		return fmt.Errorf("%d existing jobs use the reserved request_id prefix %q; rename them before upgrading (docs/22 §4.2)", n, ReservedRequestIDPrefix)
	}
	// Last, so that no table rebuild above drops them.
	if _, err := db.ExecContext(ctx, chainApprovalTriggers); err != nil {
		return fmt.Errorf("create chain approval triggers: %w", err)
	}
	return nil
}

// ensureHeldChainPrefixFree is the held_jobs half of the prefix check; it runs after the
// held_jobs columns exist.
func ensureHeldChainPrefixFree(ctx context.Context, db *sql.DB) error {
	var n int
	if err := db.QueryRowContext(ctx,
		`SELECT COUNT(*) FROM held_jobs WHERE substr(request_id, 1, 6) = 'chain:' AND chain_run_id IS NULL`).Scan(&n); err != nil {
		return err
	}
	if n > 0 {
		return fmt.Errorf("%d existing held jobs use the reserved request_id prefix %q; rename them before upgrading (docs/22 §4.2)", n, ReservedRequestIDPrefix)
	}
	_, err := db.ExecContext(ctx, `CREATE INDEX IF NOT EXISTS idx_held_jobs_chain_run ON held_jobs(chain_run_id, status)`)
	return err
}

func init() {
	registerInspectColumns("chain_runs", map[string]string{
		"default": "id definition_hash definition_version status current_seq revision round max_rounds max_steps stop_reason " +
			"created_at updated_at next_check_at check_failures",
		"prompt": "request_id title scope",
		"notes":  "stop_detail",
		"parsed": "definition_json",
		"never":  "owner selection_json",
	})
	registerInspectColumns("chain_steps", map[string]string{
		"default": "run_id seq step round job_id held_id decided_from_seq decided_branch created_at kind",
		"match":   "verdict_nonce",
		"never":   "request_id",
	})
	registerInspectColumns("chain_artifacts", map[string]string{
		"default":    "job_id run_id seq status verdict reviewed_commit raw_sha256 captured_at",
		"evaluation": "reason",
	})
	registerInspectColumns("chain_approvals", map[string]string{
		"default": "run_id seq gate state verdict_hash reviewed_commit requested_at decided_at",
		"notes":   "comment",
		"never":   "decided_by",
	})
	registerInspectColumns("chain_notifications", map[string]string{
		"default": "run_id revision kind attempts next_attempt_at sent_at created_at",
		"notes":   "last_error",
		"never":   "payload_json",
	})
	registerInspectColumns("jobs", map[string]string{
		"default": "chain_run_id chain_seq",
	})
	registerInspectColumns("held_jobs", map[string]string{
		"default": "chain_run_id chain_seq",
	})
}

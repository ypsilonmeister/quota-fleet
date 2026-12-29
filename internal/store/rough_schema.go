package store

import (
	"context"
	"database/sql"
	"fmt"
)

const roughSchemaSQL = `
CREATE TABLE IF NOT EXISTS rough_tasks (
    id TEXT PRIMARY KEY,
    title TEXT NOT NULL CHECK(length(trim(title)) > 0),
    host TEXT NOT NULL,
    workdir TEXT NOT NULL,
    workdir_key TEXT NOT NULL,
    agent TEXT NOT NULL DEFAULT '',
    model TEXT NOT NULL DEFAULT '',
    pool TEXT NOT NULL DEFAULT '',
    effort TEXT NOT NULL DEFAULT '',
    weight TEXT NOT NULL DEFAULT '',
    provider_locked INTEGER NOT NULL DEFAULT 0,
    selection_mode TEXT NOT NULL DEFAULT '',
    selection_reason TEXT NOT NULL DEFAULT '',
    session_id TEXT NOT NULL DEFAULT '',
    session_source TEXT NOT NULL DEFAULT '',
    session_endpoint TEXT NOT NULL DEFAULT '',
    session_account TEXT NOT NULL DEFAULT '',
    session_epoch INTEGER NOT NULL DEFAULT 1,
    pending_handoff_note TEXT NOT NULL DEFAULT '',
    status TEXT NOT NULL CHECK(status IN ('idle','running','quota_waiting','paused','stopped')),
    run_mode TEXT NOT NULL DEFAULT 'all' CHECK(run_mode IN ('all','prompts_only')),
    current_run_seq INTEGER NOT NULL DEFAULT 0,
    revision INTEGER NOT NULL DEFAULT 1,
    last_error TEXT NOT NULL DEFAULT '',
    created_by TEXT NOT NULL DEFAULT '',
    created_at TEXT NOT NULL,
    updated_at TEXT NOT NULL,
    UNIQUE(host, workdir_key)
);
CREATE INDEX IF NOT EXISTS idx_rough_tasks_status_updated ON rough_tasks(status, updated_at, id);

CREATE TABLE IF NOT EXISTS rough_task_items (
    id TEXT PRIMARY KEY,
    rough_task_id TEXT NOT NULL REFERENCES rough_tasks(id) ON DELETE CASCADE,
    position INTEGER NOT NULL,
    kind TEXT NOT NULL CHECK(kind IN ('todo','prompt')),
    title TEXT NOT NULL CHECK(length(trim(title)) > 0),
    body TEXT NOT NULL DEFAULT '',
    status TEXT NOT NULL CHECK(status IN ('pending','running','done','failed','cancelled')),
    completion_source TEXT NOT NULL DEFAULT '',
    completion_note TEXT NOT NULL DEFAULT '',
    completed_at TEXT NULL,
    created_at TEXT NOT NULL,
    updated_at TEXT NOT NULL
);
CREATE INDEX IF NOT EXISTS idx_rough_task_items_order ON rough_task_items(rough_task_id, kind, status, position, id);

CREATE TABLE IF NOT EXISTS rough_task_runs (
    id TEXT PRIMARY KEY,
    rough_task_id TEXT NOT NULL REFERENCES rough_tasks(id) ON DELETE CASCADE,
    seq INTEGER NOT NULL,
    item_id TEXT NOT NULL REFERENCES rough_task_items(id) ON DELETE CASCADE,
    job_id INTEGER NULL REFERENCES jobs(id),
    held_id TEXT NULL REFERENCES held_jobs(id),
    kind TEXT NOT NULL CHECK(kind IN ('todo','prompt')),
    prompt_text TEXT NOT NULL,
    agent TEXT NOT NULL DEFAULT '',
    model TEXT NOT NULL DEFAULT '',
    pool TEXT NOT NULL DEFAULT '',
    effort TEXT NOT NULL DEFAULT '',
    session_id TEXT NOT NULL DEFAULT '',
    session_epoch INTEGER NOT NULL DEFAULT 1,
    status TEXT NOT NULL CHECK(status IN ('queued','quota_waiting','running','done','failed','cancelled')),
    exit_code INTEGER NULL,
    self_report_status TEXT NOT NULL DEFAULT '',
    self_report_summary TEXT NOT NULL DEFAULT '',
    is_git INTEGER NOT NULL DEFAULT 0,
    git_base_head TEXT NOT NULL DEFAULT '',
    git_post_head TEXT NOT NULL DEFAULT '',
    git_pre_tree TEXT NOT NULL DEFAULT '',
    git_post_tree TEXT NOT NULL DEFAULT '',
    git_commits_json TEXT NOT NULL DEFAULT '[]',
    diff_stat TEXT NOT NULL DEFAULT '',
    diff_mode TEXT NOT NULL DEFAULT '',
    changed_file_count INTEGER NOT NULL DEFAULT 0,
    output_bytes INTEGER NOT NULL DEFAULT 0,
    output_truncated INTEGER NOT NULL DEFAULT 0,
    diff_bytes INTEGER NOT NULL DEFAULT 0,
    diff_truncated INTEGER NOT NULL DEFAULT 0,
    manifest_truncated INTEGER NOT NULL DEFAULT 0,
    baseline_captured INTEGER NOT NULL DEFAULT 0,
    capture_error TEXT NOT NULL DEFAULT '',
    artifacts_rel_dir TEXT NOT NULL DEFAULT '',
    rate_limit_retries INTEGER NOT NULL DEFAULT 0,
    retry_after TEXT NULL,
    wait_reason TEXT NOT NULL DEFAULT '',
    last_error TEXT NOT NULL DEFAULT '',
    started_at TEXT NULL,
    completed_at TEXT NULL,
    created_at TEXT NOT NULL,
    updated_at TEXT NOT NULL,
    UNIQUE(rough_task_id, seq)
);
CREATE INDEX IF NOT EXISTS idx_rough_task_runs_job_id ON rough_task_runs(job_id) WHERE job_id IS NOT NULL;
CREATE INDEX IF NOT EXISTS idx_rough_task_runs_held_id ON rough_task_runs(held_id) WHERE held_id IS NOT NULL;

CREATE TABLE IF NOT EXISTS rough_task_run_files (
    run_id TEXT NOT NULL REFERENCES rough_task_runs(id) ON DELETE CASCADE,
    path TEXT NOT NULL,
    change_type TEXT NOT NULL CHECK(change_type IN ('added','modified','deleted','renamed')),
    size_bytes INTEGER NOT NULL DEFAULT 0,
    old_size_bytes INTEGER NOT NULL DEFAULT 0,
    sha256 TEXT NOT NULL DEFAULT '',
    is_binary INTEGER NOT NULL DEFAULT 0,
    truncated INTEGER NOT NULL DEFAULT 0,
    content_stored INTEGER NOT NULL DEFAULT 0,
    stored_bytes INTEGER NOT NULL DEFAULT 0,
    blob_name TEXT NOT NULL DEFAULT '',
    additions INTEGER NOT NULL DEFAULT 0,
    deletions INTEGER NOT NULL DEFAULT 0,
    PRIMARY KEY (run_id, path)
);
`

func ensureRoughSchema(ctx context.Context, db *sql.DB) error {
	if err := ensureJobsColumn(ctx, db, "rough_task_id", `ALTER TABLE jobs ADD COLUMN rough_task_id TEXT NULL`); err != nil {
		return err
	}
	if err := ensureJobsColumn(ctx, db, "rough_run_seq", `ALTER TABLE jobs ADD COLUMN rough_run_seq INTEGER NULL`); err != nil {
		return err
	}
	if err := ensureTableColumn(ctx, db, "held_jobs", "rough_task_id", `ALTER TABLE held_jobs ADD COLUMN rough_task_id TEXT NULL`); err != nil {
		return err
	}
	if err := ensureTableColumn(ctx, db, "held_jobs", "rough_run_seq", `ALTER TABLE held_jobs ADD COLUMN rough_run_seq INTEGER NULL`); err != nil {
		return err
	}
	if _, err := db.ExecContext(ctx, roughSchemaSQL); err != nil {
		return err
	}
	if _, err := db.ExecContext(ctx, `CREATE INDEX IF NOT EXISTS idx_jobs_rough_task ON jobs(rough_task_id, rough_run_seq)`); err != nil {
		return err
	}
	if _, err := db.ExecContext(ctx, `CREATE INDEX IF NOT EXISTS idx_held_jobs_rough_task ON held_jobs(rough_task_id, status)`); err != nil {
		return err
	}
	var n int
	if err := db.QueryRowContext(ctx,
		`SELECT COUNT(*) FROM jobs WHERE substr(request_id, 1, 6) = 'rough:' AND rough_task_id IS NULL`).Scan(&n); err != nil {
		return err
	}
	if n > 0 {
		return fmt.Errorf("%d existing jobs use the reserved request_id prefix %q", n, RoughRequestIDPrefix)
	}
	if err := db.QueryRowContext(ctx,
		`SELECT COUNT(*) FROM held_jobs WHERE substr(request_id, 1, 6) = 'rough:' AND rough_task_id IS NULL`).Scan(&n); err != nil {
		return err
	}
	if n > 0 {
		return fmt.Errorf("%d existing held jobs use the reserved request_id prefix %q", n, RoughRequestIDPrefix)
	}
	return nil
}

func init() {
	registerInspectColumns("jobs", map[string]string{
		"default": "rough_task_id rough_run_seq",
	})
	registerInspectColumns("held_jobs", map[string]string{
		"default": "rough_task_id rough_run_seq",
	})
	registerInspectColumns("rough_tasks", map[string]string{
		"never": "id title host workdir workdir_key agent model pool effort weight provider_locked selection_mode selection_reason " +
			"session_id session_source session_endpoint session_account session_epoch pending_handoff_note status run_mode " +
			"current_run_seq revision last_error created_by created_at updated_at",
	})
	registerInspectColumns("rough_task_items", map[string]string{
		"never": "id rough_task_id position kind title body status completion_source completion_note completed_at created_at updated_at",
	})
	registerInspectColumns("rough_task_runs", map[string]string{
		"never": "id rough_task_id seq item_id job_id held_id kind prompt_text agent model pool effort session_id session_epoch " +
			"status exit_code self_report_status self_report_summary is_git git_base_head git_post_head git_pre_tree git_post_tree " +
			"git_commits_json diff_stat diff_mode changed_file_count output_bytes output_truncated diff_bytes diff_truncated " +
			"manifest_truncated baseline_captured capture_error artifacts_rel_dir rate_limit_retries retry_after wait_reason " +
			"last_error started_at completed_at created_at updated_at",
	})
	registerInspectColumns("rough_task_run_files", map[string]string{
		"never": "run_id path change_type size_bytes old_size_bytes sha256 is_binary truncated content_stored stored_bytes blob_name additions deletions",
	})
}

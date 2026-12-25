package store

import (
	"cmp"
	"context"
	"database/sql"
	"errors"
	"fmt"
	"slices"
	"strings"

	"github.com/ypsilonmeister/quota-fleet/internal/sqlitero"
)

// Read-only access for `quota-fleet inspect` (docs/28, Issue #123). It never creates a
// Store: Open migrates the database.

// InspectColumns classifies every column of the schema for the inspection bundle, and is
// the only place that does. A column in "never" or a table not listed is not selected.
// A test fails when the schema has a column that is not classified here.
//
// Classes: default (output, masked), prompt / evaluation / notes (output only with that
// --include), parsed (a JSON document from which only listed fields are copied), match
// (read only to mask text, never output), never.
var InspectColumns = map[string]map[string]string{
	"jobs": columnClasses(map[string]string{
		"default": "id status agent host parent_id attempts claimed_at completed_at delivered_at created_at updated_at " +
			"model launched_model pool alt_pools selected_agent selected_model selected_pool selection_reason selection_mode " +
			"effort session_source session_fallback rate_limit_retries retry_after on_rate_limit chain_run_id chain_seq project priority " +
			"worktree_allocation_id",
		"prompt":     "request_id title target_ref instructions acceptance_criteria",
		"evaluation": "result_text last_error",
		"parsed":     "usage_start usage_end",
		"match":      "claimed_by session_id workdir worktree_spec session_account session_endpoint",
		"never":      "created_by project admission_request",
	}),
	"held_jobs": columnClasses(map[string]string{
		"default": "id status pool alt_pools released_job_id released_pool released_at cancelled_at created_at updated_at " +
			"error_count version chain_run_id chain_seq worktree_allocation_id",
		"prompt": "request_id",
		"notes":  "reason last_error cancel_reason",
		"parsed": "payload_json snapshot_summary",
	}),
	"schedule_decisions": columnClasses(map[string]string{
		"default": "id decided_at kind job_id project priority effective_priority waited_ms project_used project_limit " +
			"fifo_job_id limit_job_id shadow_job_id strict_job_id pool held_id fifo_held_id shadow_held_id strict_held_id " +
			"limits_mode priority_mode",
		"never": "traces_json",
	}),
	"gate_decisions": columnClasses(map[string]string{
		"default": "id job_id held_id held mode requested_pool alt_pools decision blocked_by selected_pool bypassed measured_at decided_at",
		"notes":   "reason",
	}),
	"job_agent_changes": columnClasses(map[string]string{
		"default": "id created_at target_type held_id job_id chain_run_id chain_seq from_agent from_model from_pool " +
			"from_alt_pools from_effort to_agent to_model to_pool to_alt_pools to_effort",
		"notes": "reason",
		"never": "actor request_id",
	}),
	"launch_attempts": columnClasses(map[string]string{
		"default": "job_id nonce created_at planned_mode planned_model pinned fallback_model fallback_pinned session_policy " +
			"capture_method fenced observed_mode rejected_log outcome",
		"notes": "revoke_error",
		"match": "resume_session_id session_id endpoint_fp account_fp expected_account binding_json attempt_dir capture_target",
	}),
	"host_gate_attempts": columnClasses(map[string]string{
		"default": "job_id phase tracked unknown",
		"match":   "token",
		"never":   "reconciled_epoch",
	}),
	"host_gate_preparations": columnClasses(map[string]string{"default": "job_id failures repair retry_at reason"}),
	"signal_outbox": columnClasses(map[string]string{
		"default": "id job_id src event created_at dispatched_at",
		"never":   "event_id env hop",
	}),
	"pool_cooldowns": columnClasses(map[string]string{
		"default": "pool active_until triggered_at consecutive_hits last_job_id last_agent cleared_at updated_at",
		"notes":   "last_pattern cleared_reason",
	}),
	"usage_snapshot_history": columnClasses(map[string]string{"never": "id first_seen_at last_seen_at poll_seconds " +
		"format status error_code content_hash snapshot_json"}),
	"cooldown_events": columnClasses(map[string]string{"never": "id pool event at active_until triggered_at " +
		"consecutive_hits job_id reason_code"}),
	"decision_log":     columnClasses(map[string]string{"default": "id created_at job_id review_job_id verdict score model"}),
	"job_state_checks": columnClasses(map[string]string{"default": "job_id", "parsed": "checks_json", "never": "registrant"}),
	"state_check_runs": columnClasses(map[string]string{
		"default": "job_id generation attempts next_attempt_at passed",
		"match":   "claim_token lease_owner",
		"never":   "prepared_json target_json lease_until",
	}),
	"state_check_evidence": columnClasses(map[string]string{"default": "job_id generation attempt", "parsed": "evidence_json"}),
	"chain_runs": columnClasses(map[string]string{
		"default": "id definition_hash definition_version status current_seq revision round max_rounds max_steps stop_reason " +
			"created_at updated_at next_check_at check_failures resumed_from_run_id resumed_from_seq worktree_allocation_id " +
			"integration_entry_id",
		"prompt": "request_id title scope",
		"notes":  "stop_detail",
		"parsed": "definition_json",
		"match":  "workspace_key state_target_key",
		"never":  "owner publish_repo_id resume_request_hash selection_json",
	}),
	// Declared paths and repository names are not collected.
	"chain_predicted_paths": columnClasses(map[string]string{"never": "run_id seq source status reason paths_json captured_at"}),
	"chain_overlaps":        columnClasses(map[string]string{"never": "id repo_id subject_a subject_b path detected_at cleared_at"}),
	"integration_entries": columnClasses(map[string]string{
		"default": "id pr origin_run_id last_publish_run_id last_publish_seq position state reason draft_seen fleet_draft " +
			"auto_attempts head_sha base_sha mergeable conflict_reads revision checked_at next_check_at failures",
		"never": "repo_id repo worktree_allocation_id protected last_error",
	}),
	"integration_publishes": columnClasses(map[string]string{"default": "run_id seq entry_id outcome consumed_at"}),
	"integration_attempts": columnClasses(map[string]string{
		"default": "entry_id attempt head_sha base_sha phase reason run_id created_at intent_at finished_at",
		"never":   "pr_node",
	}),
	"chain_steps": columnClasses(map[string]string{
		"default": "run_id seq step round job_id held_id decided_from_seq decided_branch created_at kind",
		"match":   "verdict_nonce",
		"never":   "request_id",
	}),
	"chain_artifacts": columnClasses(map[string]string{
		"default":    "job_id run_id seq status verdict reviewed_commit raw_sha256 captured_at repo pr finding_ids_json",
		"evaluation": "reason",
		"parsed":     "unresolved_findings_json",
	}),
	// finding_ids_json holds validated IDs only (r<round>-<number>).
	"chain_fix_trees": columnClasses(map[string]string{
		"default": "run_id seq job_id state result kind generation confirm_sha confirmed head_sha tree_sha ref_sha " +
			"pr_head_sha matched_run_id matched_seq matched_commit done_seen_at attempts next_attempt_at finalized_at",
		"notes": "detail",
	}),
	// The evidence quotes review findings.
	"chain_convergence_checks": columnClasses(map[string]string{
		"default":    "run_id seq rule mode result action observed threshold created_at",
		"evaluation": "evidence_json",
	}),
	"chain_publish": columnClasses(map[string]string{
		"default": "run_id seq repo pr review_seq verdict_hash expected_sha state started_at deadline finished_at " +
			"observed_sha observed_draft reason require_body_head",
		"notes": "detail observed_body_head",
		"never": "repo_id pr_node attempt_id",
	}),
	"chain_publish_targets": columnClasses(map[string]string{
		"default": "run_id seq job_id status pr raw_sha256 inherited_from_run_id inherited_from_seq verified_at verified_head_sha",
	}),
	"chain_state_targets": columnClasses(map[string]string{"default": "run_id seq job_id pr head_sha raw_sha256"}),
	"chain_state_heads":   columnClasses(map[string]string{"default": "run_id seq job_id source head_sha raw_sha256 recorded_at"}),
	"chain_fix_heads": columnClasses(map[string]string{
		"default": "run_id seq job_id state source result compared_commit head_sha ref_sha pr_head_sha done_seen_at " +
			"attempts next_attempt_at last_observed_sha finalized_at",
		"notes": "detail",
	}),
	"chain_report_digests": columnClasses(map[string]string{"default": "job_id name sha256 size fix_outcome"}),
	"chain_resume_provenance": columnClasses(map[string]string{
		"default": "run_id source_run_id source_stopped_seq source_stopped_step source_stop_reason checkpoint_seq " +
			"checkpoint_step checkpoint_job_id entry_step entry_reason verified_head_sha verified_repo verified_pr " +
			"verified_at prior_review_job_id",
		"notes":  "operator_reason",
		"parsed": "reused_artifacts_json",
	}),
	"chain_decision_resolutions": columnClasses(map[string]string{
		"default": "stopped_run_id resolved_by_run_id checkpoint_run_id recorded_at",
	}),
	"chain_approvals": columnClasses(map[string]string{
		"default": "run_id seq gate state verdict_hash reviewed_commit requested_at decided_at",
		"notes":   "comment",
		"never":   "decided_by",
	}),
	"chain_notifications": columnClasses(map[string]string{
		"default": "run_id revision kind attempts next_attempt_at sent_at created_at",
		"notes":   "last_error",
		"never":   "payload_json",
	}),
	"workspace_holds": columnClasses(map[string]string{
		"default": "job_id acquired_at",
		"match":   "claim_token workdir branch hold_id",
		"never":   "host",
	}),
	"leases": columnClasses(map[string]string{
		"default": "job_id expires_at created_at updated_at",
		"match":   "claim_token holder",
	}),
	"usage_intervals": columnClasses(map[string]string{"never": "job_id claim_nonce pool started_at ended_at project start_json end_json"}),
	"meta":            columnClasses(map[string]string{"match": "key value", "never": "updated_at"}),

	// Paths, the repository and the endpoint of managed worktrees are not collected.
	"worktree_allocations": columnClasses(map[string]string{"never": "id host endpoint_json root path repo_path branch " +
		"base_ref base_sha state removing_from prepare_started_at generation attention last_check archive_path " +
		"created_at updated_at removed_at"}),
	"host_gate": columnClasses(map[string]string{"never": "host connection generation paused_at observed_at responded " +
		"diagnostic successes failures incident_at unknown isolated isolation_epoch backoff_at backoff_until"}),
	"agent_models":           columnClasses(map[string]string{"never": "host agent models_json source status error_detail checked_at updated_at"}),
	"agent_versions":         columnClasses(map[string]string{"never": "host agent version_raw version status error_detail checked_at"}),
	"agent_version_events":   columnClasses(map[string]string{"never": "id event_type agent host old_version new_version detail manual_update created_at"}),
	"burndown_history":       columnClasses(map[string]string{"never": "id pool window_key fired_at job_id note"}),
	"reconciler_dedup":       columnClasses(map[string]string{"never": "dedup_key first_seen_at last_reported_at count"}),
	"push_subscriptions":     columnClasses(map[string]string{"never": "endpoint p256dh auth created_at user_agent token_id"}),
	"push_deleted_endpoints": columnClasses(map[string]string{"never": "endpoint_hash deleted_at"}),
	"secret_allowances":      columnClasses(map[string]string{"never": "fingerprint rule reason created_by created_at revoked_at"}),
	"chain_secret_scans": columnClasses(map[string]string{"never": "run_id seq mode result incomplete_json base_sha " +
		"head_sha blocked_total allowed_total scanned_at"}),
	"chain_secret_findings": columnClasses(map[string]string{"never": "run_id seq ordinal rule source name commit_sha line col fingerprint"}),
	"job_preconditions": columnClasses(map[string]string{"never": "job_id checks_json registrant uses_github state " +
		"claim_token code reason generation failures observed_at next_attempt_at waiting_since waiting_generation " +
		"checking_since reported_key"}),
	"job_precondition_evidence": columnClasses(map[string]string{"never": "job_id generation evidence_json"}),
	"usage_stats": columnClasses(map[string]string{"never": "pool agent model effort step_kind solo_weekly_n solo_weekly_median " +
		"solo_weekly_max solo_short_n solo_short_median solo_short_max all_weekly_n all_weekly_median all_weekly_max " +
		"all_short_n all_short_median all_short_max granularity computed_at"}),
	"job_change_guards": columnClasses(map[string]string{"never": "job_id guard_json base_sha repo_root recorded_at"}),
	"chain_change_bases": columnClasses(map[string]string{"never": "run_id base_sha repo_root source_job_id " +
		"inherited_from_run_id recorded_at"}),
	"pr_outcomes": columnClasses(map[string]string{
		"default": "pr repo state head_sha decided_at observed_at next_check_at failures last_error",
		"never":   "repo_id",
	}),
	"review_outcome_changes": columnClasses(map[string]string{"default": "job_id change_after"}),
	"change_guard_results":   columnClasses(map[string]string{"never": "job_id claim_token passed evidence_json checked_at"}),
	"supersede_registrations": columnClasses(map[string]string{"never": "seq request_id supersede_key owner own_only " +
		"job_id held_id superseded_by_seq created_at"}),
	"supersede_events": columnClasses(map[string]string{"never": "newer_seq older_seq job_id held_id created_at"}),
}

func columnClasses(groups map[string]string) map[string]string {
	out := map[string]string{}
	for class, names := range groups {
		for _, name := range strings.Fields(names) {
			out[name] = class
		}
	}
	return out
}

// InspectRow is one row by column name; a NULL column is absent.
type InspectRow map[string]any

// Text returns the column as a string, "" when absent.
func (r InspectRow) Text(column string) string {
	switch v := r[column].(type) {
	case nil:
		return ""
	case string:
		return v
	case []byte:
		return string(v)
	default:
		return fmt.Sprint(v)
	}
}

// Int returns an integer column, 0 when absent.
func (r InspectRow) Int(column string) int64 {
	v, _ := r[column].(int64)
	return v
}

// ErrInspectTargetNotFound means no row has the requested ID.
var ErrInspectTargetNotFound = errors.New("inspect: target not found")

// ErrInstanceMismatch means the database belongs to another installation.
var ErrInstanceMismatch = errors.New("inspect: database instance_id does not match the configuration")

// InspectLimitRows bounds the history rows of one job and table.
const InspectLimitRows = 1000

// InspectData is what one read transaction saw.
type InspectData struct {
	Tables map[string][]InspectRow
	// Related are the parent and child jobs outside the target: only id and status.
	Related []InspectRow
	// Unsupported lists tables and table.column names the database does not have.
	Unsupported []string
	// Omitted counts history rows beyond InspectLimitRows, by table.
	Omitted map[string]int
}

// InspectReader reads a database without any means to write it.
type InspectReader struct{ db *sql.DB }

// NewInspectReader opens path read-only. The caller checks the file itself.
func NewInspectReader(path string) (*InspectReader, error) {
	db, err := sqlitero.Open(path, true)
	if err != nil {
		return nil, err
	}
	return &InspectReader{db: db}, nil
}

// Close closes the database.
func (r *InspectReader) Close() error { return r.db.Close() }

type inspectTx struct {
	ctx     context.Context
	tx      *sql.Tx
	columns map[string]map[string]bool
	out     *InspectData
}

// Read collects the rows of one target in a single read transaction. kind is "job",
// "chain" or "held".
func (r *InspectReader) Read(ctx context.Context, instanceID, kind, id string) (*InspectData, error) {
	tx, err := r.db.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return nil, err
	}
	defer func() { _ = tx.Rollback() }()
	var recorded string
	if err := tx.QueryRowContext(ctx, `SELECT value FROM meta WHERE key = ?`, metaKeyInstanceID).Scan(&recorded); err != nil {
		return nil, fmt.Errorf("inspect: read instance_id: %w", err)
	}
	if recorded == "" || recorded != instanceID {
		return nil, ErrInstanceMismatch
	}
	q := &inspectTx{ctx: ctx, tx: tx, columns: map[string]map[string]bool{},
		out: &InspectData{Tables: map[string][]InspectRow{}, Omitted: map[string]int{}}}
	switch kind {
	case "job":
		err = q.job(id)
	case "chain":
		err = q.chain(id)
	case "held":
		err = q.held(id)
	default:
		err = fmt.Errorf("inspect: unknown target kind %q", kind)
	}
	if err != nil {
		return nil, err
	}
	for _, rows := range q.out.Tables {
		sortInspectRows(rows)
	}
	return q.out, nil
}

// sortInspectRows gives the rows an order that does not depend on how they were collected,
// so that two reads of the same data produce the same bundle.
func sortInspectRows(rows []InspectRow) {
	slices.SortStableFunc(rows, func(a, b InspectRow) int {
		for _, col := range []string{"run_id", "job_id", "seq", "generation", "attempt", "revision", "id", "created_at", "nonce", "pool", "name", "kind"} {
			x, y := a[col], b[col]
			xi, xok := x.(int64)
			yi, yok := y.(int64)
			var c int
			if xok && yok {
				c = cmp.Compare(xi, yi)
			} else {
				c = strings.Compare(a.Text(col), b.Text(col))
			}
			if c != 0 {
				return c
			}
		}
		return strings.Compare(fmt.Sprint(a), fmt.Sprint(b))
	})
}

func (q *inspectTx) has(table string) (map[string]bool, error) {
	if c, ok := q.columns[table]; ok {
		return c, nil
	}
	rows, err := q.tx.QueryContext(q.ctx, `SELECT name FROM pragma_table_info(?)`, table)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	found := map[string]bool{}
	for rows.Next() {
		var name string
		if err := rows.Scan(&name); err != nil {
			return nil, err
		}
		found[name] = true
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	if len(found) == 0 {
		q.out.Unsupported = append(q.out.Unsupported, table)
	} else {
		for name, class := range InspectColumns[table] {
			if class != "never" && !found[name] {
				q.out.Unsupported = append(q.out.Unsupported, table+"."+name)
			}
		}
	}
	q.columns[table] = found
	return found, nil
}

// query selects the classified columns of table and appends the rows not seen yet. A
// filter column the database lacks selects nothing.
func (q *inspectTx) query(table string, keys []string, value any) ([]InspectRow, error) {
	found, err := q.has(table)
	if err != nil || len(found) == 0 {
		return nil, err
	}
	var cols, where []string
	for name, class := range InspectColumns[table] {
		if class != "never" && found[name] {
			cols = append(cols, `"`+name+`"`)
		}
	}
	var args []any
	for _, key := range keys {
		if found[key] {
			where = append(where, `"`+key+`" = ?`)
			args = append(args, value)
		}
	}
	if len(where) == 0 || len(cols) == 0 {
		return nil, nil
	}
	cond := strings.Join(where, " OR ")
	var total int
	if err := q.tx.QueryRowContext(q.ctx, "SELECT count(*) FROM "+table+" WHERE "+cond, args...).Scan(&total); err != nil {
		return nil, err
	}
	if total > InspectLimitRows {
		q.out.Omitted[table] += total - InspectLimitRows
	}
	// Newest first for the limit; the rows are returned oldest first.
	rows, err := q.tx.QueryContext(q.ctx, fmt.Sprintf("SELECT %s FROM %s WHERE %s ORDER BY rowid DESC LIMIT %d",
		strings.Join(cols, ", "), table, cond, InspectLimitRows), args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	names, err := rows.Columns()
	if err != nil {
		return nil, err
	}
	var out []InspectRow
	for rows.Next() {
		values := make([]any, len(names))
		ptrs := make([]any, len(names))
		for i := range values {
			ptrs[i] = &values[i]
		}
		if err := rows.Scan(ptrs...); err != nil {
			return nil, err
		}
		row := InspectRow{}
		for i, name := range names {
			if values[i] != nil {
				row[name] = values[i]
			}
		}
		out = append([]InspectRow{row}, out...)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	seen := map[string]bool{}
	for _, row := range q.out.Tables[table] {
		seen[fmt.Sprint(row)] = true
	}
	for _, row := range out {
		if !seen[fmt.Sprint(row)] {
			q.out.Tables[table] = append(q.out.Tables[table], row)
		}
	}
	return out, nil
}

var inspectJobTables = []string{"launch_attempts", "host_gate_attempts", "host_gate_preparations", "signal_outbox",
	"workspace_holds", "leases", "job_state_checks", "state_check_runs", "state_check_evidence",
	"chain_artifacts", "chain_report_digests"}

func (q *inspectTx) jobRows(id int64) error {
	rows, err := q.query("jobs", []string{"id"}, id)
	if err != nil || len(rows) == 0 {
		return err
	}
	for _, table := range inspectJobTables {
		if _, err := q.query(table, []string{"job_id"}, id); err != nil {
			return err
		}
	}
	for table, keys := range map[string][]string{
		"gate_decisions": {"job_id"}, "job_agent_changes": {"job_id"},
		"schedule_decisions": {"job_id", "fifo_job_id", "limit_job_id", "shadow_job_id", "strict_job_id"},
		"decision_log":       {"job_id", "review_job_id"},
	} {
		if _, err := q.query(table, keys, id); err != nil {
			return err
		}
	}
	held, err := q.query("held_jobs", []string{"released_job_id"}, id)
	if err != nil {
		return err
	}
	if request := rows[0].Text("request_id"); request != "" {
		more, err := q.query("held_jobs", []string{"request_id"}, request)
		if err != nil {
			return err
		}
		held = append(held, more...)
	}
	return q.heldHistory(held)
}

func (q *inspectTx) heldHistory(held []InspectRow) error {
	for _, h := range held {
		for _, table := range []string{"gate_decisions", "job_agent_changes", "schedule_decisions"} {
			if _, err := q.query(table, []string{"held_id"}, h.Text("id")); err != nil {
				return err
			}
		}
	}
	return nil
}

func (q *inspectTx) cooldowns() error {
	pools := map[string]bool{}
	for _, table := range []string{"jobs", "held_jobs", "gate_decisions"} {
		for _, row := range q.out.Tables[table] {
			for _, col := range []string{"pool", "selected_pool", "requested_pool", "released_pool"} {
				if p := row.Text(col); p != "" {
					pools[p] = true
				}
			}
		}
	}
	for pool := range pools {
		if _, err := q.query("pool_cooldowns", []string{"pool"}, pool); err != nil {
			return err
		}
	}
	return nil
}

func (q *inspectTx) job(id string) error {
	var jobID int64
	if _, err := fmt.Sscan(id, &jobID); err != nil {
		return ErrInspectTargetNotFound
	}
	if err := q.jobRows(jobID); err != nil {
		return err
	}
	if len(q.out.Tables["jobs"]) == 0 {
		return ErrInspectTargetNotFound
	}
	found, err := q.has("jobs")
	if err != nil {
		return err
	}
	if found["parent_id"] {
		rows, err := q.tx.QueryContext(q.ctx, `SELECT id, status FROM jobs
			WHERE id = (SELECT parent_id FROM jobs WHERE id = ?) OR parent_id = ? ORDER BY id LIMIT ?`,
			jobID, jobID, InspectLimitRows)
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			var rid int64
			var status string
			if err := rows.Scan(&rid, &status); err != nil {
				return err
			}
			q.out.Related = append(q.out.Related, InspectRow{"id": rid, "status": status})
		}
		if err := rows.Err(); err != nil {
			return err
		}
	}
	return q.cooldowns()
}

func (q *inspectTx) held(id string) error {
	held, err := q.query("held_jobs", []string{"id"}, id)
	if err != nil {
		return err
	}
	if len(held) == 0 {
		return ErrInspectTargetNotFound
	}
	if err := q.heldHistory(held); err != nil {
		return err
	}
	if job := held[0].Int("released_job_id"); job > 0 {
		if err := q.jobRows(job); err != nil {
			return err
		}
	}
	return q.cooldowns()
}

func (q *inspectTx) chain(id string) error {
	runs, err := q.query("chain_runs", []string{"id"}, id)
	if err != nil {
		return err
	}
	if len(runs) == 0 {
		return ErrInspectTargetNotFound
	}
	for _, table := range []string{"chain_steps", "chain_artifacts", "chain_publish", "chain_publish_targets",
		"chain_state_targets", "chain_state_heads", "chain_fix_heads", "chain_fix_trees", "chain_convergence_checks",
		"chain_notifications", "chain_approvals"} {
		if _, err := q.query(table, []string{"run_id"}, id); err != nil {
			return err
		}
	}
	if _, err := q.query("chain_resume_provenance", []string{"run_id", "source_run_id"}, id); err != nil {
		return err
	}
	if _, err := q.query("chain_decision_resolutions",
		[]string{"stopped_run_id", "resolved_by_run_id", "checkpoint_run_id"}, id); err != nil {
		return err
	}
	jobs, err := q.query("jobs", []string{"chain_run_id"}, id)
	if err != nil {
		return err
	}
	held, err := q.query("held_jobs", []string{"chain_run_id"}, id)
	if err != nil {
		return err
	}
	ids := map[int64]bool{}
	for _, j := range jobs {
		ids[j.Int("id")] = true
	}
	for _, s := range q.out.Tables["chain_steps"] {
		ids[s.Int("job_id")] = true
		if h := s.Text("held_id"); h != "" {
			more, err := q.query("held_jobs", []string{"id"}, h)
			if err != nil {
				return err
			}
			held = append(held, more...)
		}
	}
	for _, h := range held {
		ids[h.Int("released_job_id")] = true
	}
	delete(ids, 0)
	for jobID := range ids {
		if err := q.jobRows(jobID); err != nil {
			return err
		}
	}
	if err := q.heldHistory(held); err != nil {
		return err
	}
	if _, err := q.query("job_agent_changes", []string{"chain_run_id"}, id); err != nil {
		return err
	}
	return q.cooldowns()
}

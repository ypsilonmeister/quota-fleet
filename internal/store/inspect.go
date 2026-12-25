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
// Store: Open migrates the database. Column classifications live in inspect_registry.go
// and the files that own each table or migration.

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

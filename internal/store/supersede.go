package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strings"
	"time"
	"unicode"
)

// Superseding of unstarted registrations (docs/20-held-supersede.md, Issue #23).
//
// A registration with a supersede_key cancels the older held, queued and waiting
// registrations of the same key. Their order is the registration sequence (seq), not the
// time or the job ID.

const supersedeSchemaSQL = `
CREATE TABLE IF NOT EXISTS supersede_registrations (
    seq INTEGER PRIMARY KEY AUTOINCREMENT,
    request_id TEXT NOT NULL UNIQUE,
    supersede_key TEXT NOT NULL,
    owner TEXT NOT NULL DEFAULT '',
    own_only INTEGER NOT NULL DEFAULT 0,
    job_id INTEGER NULL REFERENCES jobs(id),
    held_id TEXT NULL REFERENCES held_jobs(id),
    superseded_by_seq INTEGER NULL REFERENCES supersede_registrations(seq),
    created_at TEXT NOT NULL
);
CREATE INDEX IF NOT EXISTS idx_supersede_key ON supersede_registrations(supersede_key, seq);
CREATE INDEX IF NOT EXISTS idx_supersede_job ON supersede_registrations(job_id);
CREATE INDEX IF NOT EXISTS idx_supersede_held ON supersede_registrations(held_id);

CREATE TABLE IF NOT EXISTS supersede_events (
    newer_seq INTEGER NOT NULL REFERENCES supersede_registrations(seq),
    older_seq INTEGER NOT NULL REFERENCES supersede_registrations(seq),
    job_id INTEGER NULL REFERENCES jobs(id),
    held_id TEXT NULL REFERENCES held_jobs(id),
    created_at TEXT NOT NULL,
    PRIMARY KEY (newer_seq, older_seq),
    CHECK ((job_id IS NULL) <> (held_id IS NULL))
);
`

const maxSupersedeKeyBytes = 256

// NormalizeSupersedeKey trims key; empty means unspecified. Keys are case sensitive.
func NormalizeSupersedeKey(key string) (string, error) {
	key = strings.TrimSpace(key)
	if len(key) > maxSupersedeKeyBytes {
		return "", fmt.Errorf("%w: supersede_key exceeds %d bytes", ErrInvalidInput, maxSupersedeKeyBytes)
	}
	if strings.IndexFunc(key, unicode.IsControl) >= 0 {
		return "", fmt.Errorf("%w: supersede_key must not contain control characters", ErrInvalidInput)
	}
	return key, nil
}

// ValidateSupersede checks the rules of a keyed registration that need no database: a job
// that can never run must not cancel one that can.
func ValidateSupersede(p CreateJobParams) error {
	key, err := NormalizeSupersedeKey(p.SupersedeKey)
	if err != nil || key == "" {
		return err
	}
	if p.ParentID == nil && p.Draft {
		return fmt.Errorf("%w: supersede_key cannot be used with a draft job", ErrInvalidInput)
	}
	if p.RequestID != strings.TrimSpace(p.RequestID) {
		return fmt.Errorf("%w: request_id must not have surrounding whitespace with supersede_key", ErrInvalidInput)
	}
	return nil
}

// MatchSupersedeKey is the idempotency rule for a resend: the key, including its absence,
// must be the registered one.
func MatchSupersedeKey(existing string, p CreateJobParams) error {
	if existing != strings.TrimSpace(p.SupersedeKey) {
		return fmt.Errorf("%w: this request_id is registered with a different supersede_key", ErrConflict)
	}
	return nil
}

type supersedeRegistration struct {
	seq       int64
	requestID string
	key       string
	owner     string
	ownOnly   bool
	jobID     sql.NullInt64
	heldID    sql.NullString
}

const supersedeColumns = `seq, request_id, supersede_key, owner, own_only, job_id, held_id`

func scanSupersede(s rowScanner) (*supersedeRegistration, error) {
	var r supersedeRegistration
	err := s.Scan(&r.seq, &r.requestID, &r.key, &r.owner, &r.ownOnly, &r.jobID, &r.heldID)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return &r, nil
}

func registeredSupersedeKey(ctx context.Context, q queryRower, requestID string) (string, error) {
	var key string
	err := q.QueryRowContext(ctx, `SELECT supersede_key FROM supersede_registrations WHERE request_id = ?`, requestID).Scan(&key)
	if errors.Is(err, sql.ErrNoRows) {
		return "", nil
	}
	return key, err
}

func matchRegisteredSupersedeKey(ctx context.Context, q queryRower, requestID string, p CreateJobParams) error {
	key, err := registeredSupersedeKey(ctx, q, requestID)
	if err != nil {
		return err
	}
	return MatchSupersedeKey(key, p)
}

// MatchJobSupersedeKey applies the resend rule to an existing job.
func (s *Store) MatchJobSupersedeKey(ctx context.Context, job *Job, p CreateJobParams) error {
	return matchRegisteredSupersedeKey(ctx, s.readDB, job.RequestID, p)
}

// checkHeldBeforeCreate rejects a direct creation over a hold of the same request_id whose
// key differs, or whose keyed work is still held or was cancelled: creating the job would
// revive it (docs/20).
func checkHeldBeforeCreate(ctx context.Context, conn *sql.Conn, p CreateJobParams) error {
	held, err := queryHeldJobByRequestID(ctx, conn, strings.TrimSpace(p.RequestID))
	if errors.Is(err, ErrNotFound) {
		return nil
	}
	if err != nil {
		return err
	}
	if err := MatchSupersedeKey(held.Payload.SupersedeKey, p); err != nil {
		return err
	}
	if held.Payload.SupersedeKey != "" && held.Status != HeldStatusReleased {
		return fmt.Errorf("%w: held job %s for this request_id is %s; release or cancel the hold",
			ErrConflict, held.ID, held.Status)
	}
	return nil
}

// registerSupersedeTx records a keyed registration, right after its job or hold was
// inserted, cancels the older ones and then checks the parent: a parent cancelled by this
// very registration rolls everything back.
func registerSupersedeTx(ctx context.Context, conn *sql.Conn, changes *[]statusChange,
	p CreateJobParams, jobID *int64, heldID string,
) error {
	if p.SupersedeKey == "" {
		return nil
	}
	var jobArg, heldArg any
	if jobID != nil {
		jobArg = *jobID
	}
	if heldID != "" {
		heldArg = heldID
	}
	owner := strings.TrimSpace(p.CreatedBy)
	res, err := conn.ExecContext(ctx, `
		INSERT INTO supersede_registrations (request_id, supersede_key, owner, own_only, job_id, held_id, created_at)
		VALUES (?, ?, ?, ?, ?, ?, ?)
	`, p.RequestID, p.SupersedeKey, owner, p.SupersedeOwnOnly, jobArg, heldArg, formatTime(time.Now().UTC()))
	if err != nil {
		return err
	}
	seq, err := res.LastInsertId()
	if err != nil {
		return err
	}
	newer := &supersedeRegistration{seq: seq, requestID: p.RequestID, key: p.SupersedeKey, owner: owner, ownOnly: p.SupersedeOwnOnly}

	// Read all rows before writing: the transaction runs on one connection.
	rows, err := conn.QueryContext(ctx, `SELECT `+supersedeColumns+` FROM supersede_registrations
		WHERE supersede_key = ? AND seq < ? AND (? = 0 OR owner = ?) ORDER BY seq`,
		newer.key, newer.seq, newer.ownOnly, newer.owner)
	if err != nil {
		return err
	}
	defer rows.Close()
	var older []*supersedeRegistration
	for rows.Next() {
		r, err := scanSupersede(rows)
		if err != nil {
			return err
		}
		older = append(older, r)
	}
	if err := rows.Err(); err != nil {
		return err
	}
	if err := rows.Close(); err != nil {
		return err
	}
	for _, old := range older {
		if err := supersedeTx(ctx, conn, changes, newer, old); err != nil {
			return err
		}
	}
	if p.ParentID != nil {
		return checkSupersedeParentTx(ctx, conn, *p.ParentID)
	}
	return nil
}

// checkSupersedeParentTx rejects a parent that does not exist, or a parent or an ancestor
// it waits for that is failed or cancelled. Superseding does not cascade, so a waiting job
// can have a cancelled parent.
func checkSupersedeParentTx(ctx context.Context, conn *sql.Conn, parentID int64) error {
	seen := map[int64]bool{}
	for id, direct := parentID, true; !seen[id]; direct = false {
		seen[id] = true
		var status string
		var next sql.NullInt64
		err := conn.QueryRowContext(ctx, `SELECT status, parent_id FROM jobs WHERE id = ?`, id).Scan(&status, &next)
		if errors.Is(err, sql.ErrNoRows) {
			if direct {
				return fmt.Errorf("%w: parent_id=%d", ErrParentNotFound, id)
			}
			return nil
		}
		if err != nil {
			return err
		}
		switch Status(status) {
		case StatusFailed, StatusCancelled:
			return fmt.Errorf("%w: parent_id=%d depends on job %d with status %s", ErrParentTerminal, parentID, id, status)
		case StatusWaiting:
		default:
			return nil
		}
		if !next.Valid {
			return nil
		}
		id = next.Int64
	}
	return nil
}

func supersededReason(newer *supersedeRegistration) string {
	return fmt.Sprintf("superseded: newer registration request_id=%s supersede_key=%s", newer.requestID, newer.key)
}

// supersedeTx cancels old if it has not started: a queued or waiting job, or a hold that
// is still held. Anything else is left alone.
func supersedeTx(ctx context.Context, conn *sql.Conn, changes *[]statusChange, newer, old *supersedeRegistration) error {
	nowStr := formatTime(time.Now().UTC())
	reason := supersededReason(newer)
	var jobArg, heldArg any
	switch {
	case old.jobID.Valid:
		prev, err := queryJobStatus(ctx, conn, old.jobID.Int64)
		if errors.Is(err, ErrNotFound) {
			return nil
		}
		if err != nil {
			return err
		}
		res, err := conn.ExecContext(ctx, `
			UPDATE jobs SET status = 'cancelled', last_error = ?, updated_at = ?
			WHERE id = ? AND status IN ('queued', 'waiting') AND coalesce(chain_run_id, '') = ''
		`, reason, nowStr, old.jobID.Int64)
		if err != nil {
			return err
		}
		if n, err := res.RowsAffected(); err != nil || n != 1 {
			return err
		}
		*changes = append(*changes, statusChange{jobID: old.jobID.Int64, prev: prev, next: StatusCancelled})
		jobArg = old.jobID.Int64
	case old.heldID.Valid:
		res, err := conn.ExecContext(ctx, `
			UPDATE held_jobs SET status = 'cancelled', cancel_reason = ?, cancelled_at = ?, updated_at = ?
			WHERE id = ? AND status = 'held' AND coalesce(chain_run_id, '') = ''
		`, reason, nowStr, nowStr, old.heldID.String)
		if err != nil {
			return err
		}
		if n, err := res.RowsAffected(); err != nil || n != 1 {
			return err
		}
		heldArg = old.heldID.String
	default:
		return nil
	}
	if _, err := conn.ExecContext(ctx, `UPDATE supersede_registrations SET superseded_by_seq = ? WHERE seq = ?`,
		newer.seq, old.seq); err != nil {
		return err
	}
	// A repaired database may cancel the same pair twice; the history keeps one row.
	_, err := conn.ExecContext(ctx, `
		INSERT INTO supersede_events (newer_seq, older_seq, job_id, held_id, created_at) VALUES (?, ?, ?, ?, ?)
		ON CONFLICT(newer_seq, older_seq) DO NOTHING
	`, newer.seq, old.seq, jobArg, heldArg, nowStr)
	return err
}

// heldSupersederTx returns the hold's registration and the newest later registration that
// may supersede it, whatever its current state. newer is nil when there is none. Release
// and reassignment both use it (docs/20).
func heldSupersederTx(ctx context.Context, conn *sql.Conn, heldID string) (old, newer *supersedeRegistration, err error) {
	old, err = scanSupersede(conn.QueryRowContext(ctx,
		`SELECT `+supersedeColumns+` FROM supersede_registrations WHERE held_id = ?`, heldID))
	if err != nil || old == nil {
		return nil, nil, err
	}
	newer, err = scanSupersede(conn.QueryRowContext(ctx, `SELECT `+supersedeColumns+` FROM supersede_registrations
		WHERE supersede_key = ? AND seq > ? AND (own_only = 0 OR owner = ?) ORDER BY seq DESC LIMIT 1`,
		old.key, old.seq, old.owner))
	return old, newer, err
}

// SupersededByRef names the registration that cancelled another one.
type SupersededByRef struct {
	JobID  *int64 `json:"job_id,omitempty"`
	HeldID string `json:"held_id,omitempty"`
}

// SupersedeInfo is the supersede view of one registration. The Superseded IDs are history;
// SupersededBy is the current state.
type SupersedeInfo struct {
	Key               string           `json:"supersede_key,omitempty"`
	SupersededJobIDs  []int64          `json:"superseded_job_ids,omitempty"`
	SupersededHeldIDs []string         `json:"superseded_held_ids,omitempty"`
	SupersededBy      *SupersededByRef `json:"superseded_by,omitempty"`
}

// JobSupersedeInfo returns the info of a job, or the zero value when it has no key.
func (s *Store) JobSupersedeInfo(ctx context.Context, jobID int64) (SupersedeInfo, error) {
	m, err := querySupersedeInfo(ctx, s.readDB, "job_id", []any{jobID})
	return m[fmt.Sprint(jobID)], err
}

// HeldSupersedeInfo returns the info of the keyed holds among heldIDs.
func (s *Store) HeldSupersedeInfo(ctx context.Context, heldIDs []string) (map[string]SupersedeInfo, error) {
	args := make([]any, len(heldIDs))
	for i, id := range heldIDs {
		args[i] = id
	}
	return querySupersedeInfo(ctx, s.readDB, "held_id", args)
}

// querySupersedeInfo reads a page of registrations at once, keyed by the column's value.
func querySupersedeInfo(ctx context.Context, db *sql.DB, column string, ids []any) (map[string]SupersedeInfo, error) {
	out := map[string]SupersedeInfo{}
	if len(ids) == 0 {
		return out, nil
	}
	where := `r.` + column + ` IN (?` + strings.Repeat(",?", len(ids)-1) + `)`

	// One statement, so that history and current state come from the same snapshot.
	rows, err := db.QueryContext(ctx, `
		SELECT r.`+column+`, r.supersede_key, b.job_id, b.held_id, e.job_id, e.held_id
		FROM supersede_registrations r
		LEFT JOIN supersede_registrations b ON b.seq = r.superseded_by_seq
		LEFT JOIN supersede_events e ON e.newer_seq = r.seq
		WHERE `+where+`
		ORDER BY r.seq, e.older_seq`, ids...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	for rows.Next() {
		var (
			id, key             string
			byJob, eventJob     sql.NullInt64
			byHeld, eventHeldID sql.NullString
		)
		if err := rows.Scan(&id, &key, &byJob, &byHeld, &eventJob, &eventHeldID); err != nil {
			return nil, err
		}
		info := out[id]
		info.Key = key
		switch {
		case byJob.Valid:
			v := byJob.Int64
			info.SupersededBy = &SupersededByRef{JobID: &v}
		case byHeld.Valid:
			info.SupersededBy = &SupersededByRef{HeldID: byHeld.String}
		}
		if eventJob.Valid {
			info.SupersededJobIDs = append(info.SupersededJobIDs, eventJob.Int64)
		}
		if eventHeldID.Valid {
			info.SupersededHeldIDs = append(info.SupersededHeldIDs, eventHeldID.String)
		}
		out[id] = info
	}
	return out, rows.Err()
}

func init() {
	registerInspectColumns("supersede_registrations", map[string]string{
		"never": "seq request_id supersede_key owner own_only job_id held_id superseded_by_seq created_at",
	})
	registerInspectColumns("supersede_events", map[string]string{
		"never": "newer_seq older_seq job_id held_id created_at",
	})
}

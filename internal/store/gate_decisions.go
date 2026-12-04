package store

import (
	"context"
	"database/sql"
	"fmt"
	"strings"
	"time"
)

// RecordGateDecision inserts a Quota Gate evaluation record into gate_decisions.
// Either JobID > 0 or HeldID != "" must be provided.
func (s *Store) RecordGateDecision(ctx context.Context, d GateDecision) (*GateDecision, error) {
	heldID := strings.TrimSpace(d.HeldID)
	if d.JobID < 0 || (d.JobID == 0 && heldID == "") {
		return nil, fmt.Errorf("%w: job_id must be > 0 or held_id must be set", ErrInvalidInput)
	}
	switch d.Decision {
	case "would_pass", "would_hold", "unknown":
	default:
		return nil, fmt.Errorf("%w: invalid gate decision %q", ErrInvalidInput, d.Decision)
	}

	mode := strings.TrimSpace(d.Mode)
	if mode == "" {
		mode = "dry-run"
	}
	decidedAt := d.DecidedAt.UTC()
	if decidedAt.IsZero() {
		decidedAt = time.Now().UTC()
	}
	altPoolsJSON, err := encodeAltPools(d.AltPools)
	if err != nil {
		return nil, fmt.Errorf("%w: encode alt_pools: %v", ErrInvalidInput, err)
	}

	var measuredArg any
	var measuredCopy *time.Time
	if d.MeasuredAt != nil && !d.MeasuredAt.IsZero() {
		t := d.MeasuredAt.UTC()
		measuredCopy = &t
		measuredArg = formatTime(t)
	}

	var jobIDArg any
	if d.JobID > 0 {
		jobIDArg = d.JobID
	}

	bypassedInt := 0
	if d.Bypassed {
		bypassedInt = 1
	}
	heldInt := 0
	if d.Held {
		heldInt = 1
	}

	var insertedID int64
	err = s.withImmediateTx(ctx, func(conn *sql.Conn) error {
		res, err := conn.ExecContext(ctx, `
			INSERT INTO gate_decisions (
				job_id, held_id, held, mode, requested_pool, alt_pools, decision,
				blocked_by, selected_pool, bypassed, reason, measured_at, decided_at
			) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
		`,
			jobIDArg, heldID, heldInt, mode, strings.TrimSpace(d.RequestedPool), altPoolsJSON, d.Decision,
			strings.TrimSpace(d.BlockedBy), strings.TrimSpace(d.SelectedPool), bypassedInt,
			strings.TrimSpace(d.Reason), measuredArg, formatTime(decidedAt),
		)
		if err != nil {
			return err
		}
		id, err := res.LastInsertId()
		if err != nil {
			return err
		}
		insertedID = id
		return nil
	})
	if err != nil {
		return nil, err
	}

	out := d
	out.ID = insertedID
	out.HeldID = heldID
	out.Mode = mode
	out.RequestedPool = strings.TrimSpace(d.RequestedPool)
	out.BlockedBy = strings.TrimSpace(d.BlockedBy)
	out.SelectedPool = strings.TrimSpace(d.SelectedPool)
	out.Reason = strings.TrimSpace(d.Reason)
	out.MeasuredAt = measuredCopy
	out.DecidedAt = decidedAt
	if len(d.AltPools) > 0 {
		out.AltPools = append([]string(nil), d.AltPools...)
	}
	return &out, nil
}

// ListGateDecisions returns recorded gate decisions ordered newest-first (id DESC).
func (s *Store) ListGateDecisions(ctx context.Context, limit int) ([]*GateDecision, error) {
	return s.ListGateDecisionsFiltered(ctx, GateDecisionsFilter{Limit: limit})
}

// ListGateDecisionsFiltered returns recorded gate decisions matching optional job_id/held_id filters,
// ordered newest-first (id DESC).
func (s *Store) ListGateDecisionsFiltered(ctx context.Context, filter GateDecisionsFilter) ([]*GateDecision, error) {
	page, err := s.ListGateDecisionsPage(ctx, filter)
	if err != nil {
		return nil, err
	}
	return page.Decisions, nil
}

// ListGateDecisionsPage returns a cursor-paginated page of gate decisions matching optional
// job_id/held_id filters, ordered newest-first (id DESC). When filter.Cursor > 0, returns rows with id < cursor.
func (s *Store) ListGateDecisionsPage(ctx context.Context, filter GateDecisionsFilter) (*ListGateDecisionsPage, error) {
	limit := filter.Limit
	if limit <= 0 {
		limit = DefaultListLimit
	}
	if limit > MaxListLimit {
		limit = MaxListLimit
	}
	if filter.Cursor < 0 {
		return nil, fmt.Errorf("%w: invalid cursor %d", ErrInvalidInput, filter.Cursor)
	}

	var (
		conditions []string
		args       []any
	)
	if filter.JobID != nil {
		conditions = append(conditions, "job_id = ?")
		args = append(args, *filter.JobID)
	}
	if heldID := strings.TrimSpace(filter.HeldID); heldID != "" {
		conditions = append(conditions, "held_id = ?")
		args = append(args, heldID)
	}
	if filter.Cursor > 0 {
		conditions = append(conditions, "id < ?")
		args = append(args, filter.Cursor)
	}

	query := `
		SELECT
			id, job_id, held_id, held, mode, requested_pool, alt_pools, decision,
			blocked_by, selected_pool, bypassed, reason, measured_at, decided_at
		FROM gate_decisions
	`
	if len(conditions) > 0 {
		query += ` WHERE ` + strings.Join(conditions, " AND ")
	}
	query += ` ORDER BY id DESC LIMIT ?`
	args = append(args, limit+1)

	rows, err := s.readDB.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var decisions []*GateDecision
	for rows.Next() {
		var (
			d           GateDecision
			jobIDNI     sql.NullInt64
			heldInt     int
			altPoolsStr string
			bypassedInt int
			measuredNS  sql.NullString
			decidedStr  string
		)
		if err := rows.Scan(
			&d.ID, &jobIDNI, &d.HeldID, &heldInt, &d.Mode, &d.RequestedPool, &altPoolsStr, &d.Decision,
			&d.BlockedBy, &d.SelectedPool, &bypassedInt, &d.Reason, &measuredNS, &decidedStr,
		); err != nil {
			return nil, err
		}
		if jobIDNI.Valid {
			d.JobID = jobIDNI.Int64
		}
		d.Held = heldInt != 0
		d.Bypassed = bypassedInt != 0
		altPools, err := decodeAltPools(altPoolsStr)
		if err != nil {
			return nil, fmt.Errorf("decode gate decision alt_pools: %w", err)
		}
		d.AltPools = altPools
		if measuredNS.Valid {
			mt, err := parseTime(measuredNS.String)
			if err != nil {
				return nil, fmt.Errorf("parse gate decision measured_at: %w", err)
			}
			d.MeasuredAt = &mt
		}
		dt, err := parseTime(decidedStr)
		if err != nil {
			return nil, fmt.Errorf("parse gate decision decided_at: %w", err)
		}
		d.DecidedAt = dt
		decisions = append(decisions, &d)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}

	page := &ListGateDecisionsPage{}
	if len(decisions) > limit {
		page.HasMore = true
		decisions = decisions[:limit]
	}
	page.Decisions = decisions
	if page.HasMore && len(decisions) > 0 {
		page.NextCursor = decisions[len(decisions)-1].ID
	}
	return page, nil
}

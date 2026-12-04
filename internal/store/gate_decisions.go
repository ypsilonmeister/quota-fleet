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
	altJSON, err := prepareGateDecision(&d)
	if err != nil {
		return nil, err
	}
	if d.MeasuredAt == nil || d.MeasuredAt.IsZero() {
		d.MeasuredAt = nil
	} else {
		measuredAt := d.MeasuredAt.UTC()
		d.MeasuredAt = &measuredAt
	}

	err = s.withImmediateTx(ctx, func(conn *sql.Conn) error {
		var err error
		d.ID, err = insertPreparedGateDecision(ctx, conn, d, altJSON)
		return err
	})
	if err != nil {
		return nil, err
	}
	if len(d.AltPools) > 0 {
		d.AltPools = append([]string(nil), d.AltPools...)
	}
	return &d, nil
}

// insertGateDecisionTx inserts a gate_decisions row inside an open transaction.
func insertGateDecisionTx(ctx context.Context, conn *sql.Conn, d GateDecision) error {
	_, err := insertGateDecisionRow(ctx, conn, d)
	return err
}

func insertGateDecisionRow(ctx context.Context, conn *sql.Conn, d GateDecision) (int64, error) {
	altJSON, err := prepareGateDecision(&d)
	if err != nil {
		return 0, err
	}
	return insertPreparedGateDecision(ctx, conn, d, altJSON)
}

func prepareGateDecision(d *GateDecision) (string, error) {
	switch d.Decision {
	case "would_pass", "would_hold", "unknown":
	default:
		return "", fmt.Errorf("%w: invalid gate decision %q", ErrInvalidInput, d.Decision)
	}
	d.Mode = strings.TrimSpace(d.Mode)
	if d.Mode == "" {
		d.Mode = "dry-run"
	}
	d.DecidedAt = d.DecidedAt.UTC()
	if d.DecidedAt.IsZero() {
		d.DecidedAt = time.Now().UTC()
	}
	altJSON, err := encodeAltPools(d.AltPools)
	if err != nil {
		return "", fmt.Errorf("%w: encode alt_pools: %v", ErrInvalidInput, err)
	}
	d.HeldID = strings.TrimSpace(d.HeldID)
	d.RequestedPool = strings.TrimSpace(d.RequestedPool)
	d.BlockedBy = strings.TrimSpace(d.BlockedBy)
	d.SelectedPool = strings.TrimSpace(d.SelectedPool)
	d.Reason = strings.TrimSpace(d.Reason)
	return altJSON, nil
}

func insertPreparedGateDecision(ctx context.Context, conn *sql.Conn, d GateDecision, altJSON string) (int64, error) {
	var measured any
	if d.MeasuredAt != nil && !d.MeasuredAt.IsZero() {
		measured = formatTime(*d.MeasuredAt)
	}
	var jobArg any
	if d.JobID > 0 {
		jobArg = d.JobID
	}
	res, err := conn.ExecContext(ctx, `
		INSERT INTO gate_decisions (
			job_id, held_id, held, mode, requested_pool, alt_pools, decision,
			blocked_by, selected_pool, bypassed, reason, measured_at, decided_at
		) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
	`, jobArg, d.HeldID, boolInt(d.Held), d.Mode, d.RequestedPool, altJSON, d.Decision,
		d.BlockedBy, d.SelectedPool, boolInt(d.Bypassed),
		d.Reason, measured, formatTime(d.DecidedAt))
	if err != nil {
		return 0, err
	}
	return res.LastInsertId()
}

func boolInt(b bool) int {
	if b {
		return 1
	}
	return 0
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

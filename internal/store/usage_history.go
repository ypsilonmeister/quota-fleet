package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"time"
)

// Input history for replaying admission decisions (docs/29, Issue #112).
//
// RFC3339Nano text drops trailing zeros, so it does not sort within one second. SQL only
// prefilters on substr(column, 1, 19); the exact range and order are decided on time.Time.

const historySecond = "2006-01-02T15:04:05"

const (
	UsageHistoryOK    = "ok"
	UsageHistoryError = "error"
)

// UsageObservation is one reading of the usage file.
type UsageObservation struct {
	At           time.Time
	PollSeconds  int
	Format       string
	Status       string // UsageHistoryOK | UsageHistoryError
	ErrorCode    string // quota.ParseErrorCode; never the raw error text
	ContentHash  string // empty on error rows
	SnapshotJSON string // quota.EncodeHistorySnapshot; empty on error rows
}

// InsertUsageObservation starts a new history row and returns its ID.
func (s *Store) InsertUsageObservation(ctx context.Context, o UsageObservation) (int64, error) {
	var id int64
	err := s.withImmediateTx(ctx, func(conn *sql.Conn) error {
		at := formatTime(o.At)
		res, err := conn.ExecContext(ctx, `INSERT INTO usage_snapshot_history
			(first_seen_at, last_seen_at, poll_seconds, format, status, error_code, content_hash, snapshot_json)
			VALUES (?,?,?,?,?,?,?,?)`,
			at, at, o.PollSeconds, o.Format, o.Status, o.ErrorCode, o.ContentHash, o.SnapshotJSON)
		if err != nil {
			return err
		}
		id, err = res.LastInsertId()
		return err
	})
	return id, err
}

// ExtendUsageObservation moves last_seen_at of row id. It reports false when the row no
// longer exists.
func (s *Store) ExtendUsageObservation(ctx context.Context, id int64, at time.Time) (bool, error) {
	var found bool
	err := s.withImmediateTx(ctx, func(conn *sql.Conn) error {
		res, err := conn.ExecContext(ctx, `UPDATE usage_snapshot_history SET last_seen_at=? WHERE id=?`, formatTime(at), id)
		if err != nil {
			return err
		}
		n, err := res.RowsAffected()
		found = n != 0
		return err
	})
	return found, err
}

const insertCooldownEventFromRow = `INSERT INTO cooldown_events
	(pool, event, at, active_until, triggered_at, consecutive_hits, job_id, reason_code)
	SELECT pool, ?, ?, active_until, triggered_at, consecutive_hits, ?, ? FROM pool_cooldowns WHERE pool=?`

// recordCooldownEvent copies the pool's current cooldown row into the history. It runs in
// the transaction that changed the row.
func (s *Store) recordCooldownEvent(ctx context.Context, conn *sql.Conn, pool, event string, at time.Time, jobID any, reason string) error {
	if s.config != nil && !s.config.Quota.History.IsEnabled() {
		return nil
	}
	if _, err := conn.ExecContext(ctx, insertCooldownEventFromRow, event, formatTime(at), jobID, reason, pool); err != nil {
		return fmt.Errorf("record cooldown event: %w", err)
	}
	return nil
}

// ReconcileCooldownEvents writes an "observed" event for each pool whose current cooldown
// row differs from its latest event: when recording starts, or after it was disabled.
func (s *Store) ReconcileCooldownEvents(ctx context.Context, now time.Time) error {
	if s.config != nil && !s.config.Quota.History.IsEnabled() {
		return nil
	}
	return s.withImmediateTx(ctx, func(conn *sql.Conn) error {
		rows, err := listCooldowns(ctx, conn)
		if err != nil {
			return err
		}
		for _, c := range rows {
			latest, err := latestCooldownEvent(ctx, conn, c.Pool)
			if err != nil {
				return err
			}
			// Cleared state is consecutive_hits=0; clearCooldown is the only writer of it.
			if latest != nil && latest.hits == c.ConsecutiveHits &&
				latest.activeUntil.Equal(c.ActiveUntil) && latest.triggeredAt.Equal(c.TriggeredAt) {
				continue
			}
			if err := s.recordCooldownEvent(ctx, conn, c.Pool, "observed", now, nil, c.ClearedReason); err != nil {
				return err
			}
		}
		return nil
	})
}

type cooldownEventState struct {
	id                           int64
	at, activeUntil, triggeredAt time.Time
	hits                         int
}

func latestCooldownEvent(ctx context.Context, conn *sql.Conn, pool string) (*cooldownEventState, error) {
	// Only the rows of the newest second can be the latest one.
	rows, err := conn.QueryContext(ctx, `SELECT id, at, active_until, triggered_at, consecutive_hits
		FROM cooldown_events WHERE pool=? AND substr(at,1,19) =
		(SELECT max(substr(at,1,19)) FROM cooldown_events WHERE pool=?)`, pool, pool)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var latest *cooldownEventState
	for rows.Next() {
		var e cooldownEventState
		var at, until, triggered string
		if err := rows.Scan(&e.id, &at, &until, &triggered, &e.hits); err != nil {
			return nil, err
		}
		for _, v := range []struct {
			raw string
			dst *time.Time
		}{{at, &e.at}, {until, &e.activeUntil}, {triggered, &e.triggeredAt}} {
			if *v.dst, err = parseTime(v.raw); err != nil {
				return nil, err
			}
		}
		if latest == nil || e.at.After(latest.at) || (e.at.Equal(latest.at) && e.id > latest.id) {
			latest = &e
		}
	}
	return latest, rows.Err()
}

// PruneHistory removes history older than cutoff. A snapshot row that spans the cutoff
// stays. For each pool the latest cooldown event before the cutoff stays unless it is a
// cleared state, because an uncleared cooldown still affects the streak and the probe.
func (s *Store) PruneHistory(ctx context.Context, cutoff time.Time) error {
	bound := cutoff.UTC().Format(historySecond)
	return s.withImmediateTx(ctx, func(conn *sql.Conn) error {
		// first_seen_at <= last_seen_at, so the indexed column narrows the scan.
		rows, err := conn.QueryContext(ctx, `SELECT id, last_seen_at FROM usage_snapshot_history
			WHERE substr(first_seen_at,1,19) <= ?`, bound)
		if err != nil {
			return err
		}
		var snapshots []int64
		for rows.Next() {
			var id int64
			var raw string
			if err := rows.Scan(&id, &raw); err != nil {
				return errors.Join(err, rows.Close())
			}
			at, err := parseTime(raw)
			if err != nil {
				return errors.Join(err, rows.Close())
			}
			if at.Before(cutoff) {
				snapshots = append(snapshots, id)
			}
		}
		if err := errors.Join(rows.Err(), rows.Close()); err != nil {
			return err
		}
		for _, id := range snapshots {
			if _, err := conn.ExecContext(ctx, `DELETE FROM usage_snapshot_history WHERE id=?`, id); err != nil {
				return err
			}
		}

		rows, err = conn.QueryContext(ctx, `SELECT id, pool, event, at, consecutive_hits FROM cooldown_events
			WHERE substr(at,1,19) <= ?`, bound)
		if err != nil {
			return err
		}
		type event struct {
			id      int64
			at      time.Time
			cleared bool
		}
		var events []int64
		latest := map[string]event{}
		for rows.Next() {
			var e event
			var pool, kind, raw string
			var hits int
			if err := rows.Scan(&e.id, &pool, &kind, &raw, &hits); err != nil {
				return errors.Join(err, rows.Close())
			}
			if e.at, err = parseTime(raw); err != nil {
				return errors.Join(err, rows.Close())
			}
			if !e.at.Before(cutoff) {
				continue
			}
			e.cleared = kind == "cleared" || hits == 0
			events = append(events, e.id)
			if l, ok := latest[pool]; !ok || e.at.After(l.at) || (e.at.Equal(l.at) && e.id > l.id) {
				latest[pool] = e
			}
		}
		if err := errors.Join(rows.Err(), rows.Close()); err != nil {
			return err
		}
		keep := map[int64]bool{}
		for _, e := range latest {
			if !e.cleared {
				keep[e.id] = true
			}
		}
		for _, id := range events {
			if keep[id] {
				continue
			}
			if _, err := conn.ExecContext(ctx, `DELETE FROM cooldown_events WHERE id=?`, id); err != nil {
				return err
			}
		}
		return nil
	})
}

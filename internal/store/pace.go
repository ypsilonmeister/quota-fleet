package store

import (
	"context"
	"database/sql"
	"time"
)

// ActivePoolLoads counts assigned jobs that are waiting, queued, or claimed (including running).
func (s *Store) ActivePoolLoads(ctx context.Context) (map[string]int, error) {
	return s.ActivePoolLoadsExcluding(ctx, 0)
}

// ActivePoolLoadsExcluding omits the given job ID. A zero ID counts all jobs.
func (s *Store) ActivePoolLoadsExcluding(ctx context.Context, jobID int64) (map[string]int, error) {
	tx, err := s.readDB.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()
	return s.activePoolLoadsTx(ctx, tx, time.Now().UTC(), s.HostGateMode(), s.PrepareRetryEnabled(), jobID)
}

// activePoolLoadsTx computes active pool loads strictly from tx using the caller-provided
// timestamp and fixed host-gate mode flags, so both host-gate enabled and disabled branches
// stay within a single read-only snapshot.
func (s *Store) activePoolLoadsTx(ctx context.Context, tx *sql.Tx, now time.Time, hostGateMode string, prepareRetry bool, excludeJobID int64) (map[string]int, error) {
	var managed bool
	if err := tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM host_gate_preparations p JOIN jobs j ON j.id=p.job_id
		WHERE j.worktree_allocation_id <> '')`).Scan(&managed); err != nil {
		return nil, err
	}
	if hostGateMode == "enforce" || prepareRetry || managed {
		hosts, err := s.hostGateStates(ctx, tx)
		if err != nil {
			return nil, err
		}
		rows, err := tx.QueryContext(ctx, `
			SELECT j.pool, j.status, j.host, coalesce(p.failures,0), coalesce(p.repair,0), coalesce(p.retry_at,0),
				j.worktree_allocation_id <> ''
			FROM jobs j LEFT JOIN host_gate_preparations p ON p.job_id=j.id
			WHERE j.pool<>'' AND j.status IN ('waiting','queued','claimed') AND j.id<>?`, excludeJobID)
		if err != nil {
			return nil, err
		}
		defer rows.Close()
		load := make(map[string]int)
		for rows.Next() {
			var pool, host string
			var status Status
			var prep prepState
			if err := rows.Scan(&pool, &status, &host, &prep.failures, &prep.repair, &prep.retryAt, &prep.managed); err != nil {
				return nil, err
			}
			if status == StatusQueued {
				if reason, _ := hostGateReasonWith(hosts[host], prep, now, false, hostGateMode, prepareRetry); reason != "" {
					continue
				}
			}
			load[pool]++
		}
		return load, rows.Err()
	}

	rows, err := tx.QueryContext(ctx, `
		SELECT pool, COUNT(*) FROM jobs
		WHERE pool <> '' AND status IN ('waiting', 'queued', 'claimed') AND id <> ?
		GROUP BY pool`, excludeJobID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	load := make(map[string]int)
	for rows.Next() {
		var pool string
		var count int
		if err := rows.Scan(&pool, &count); err != nil {
			return nil, err
		}
		load[pool] = count
	}
	return load, rows.Err()
}

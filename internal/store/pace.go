package store

import (
	"context"
	"time"
)

// ActivePoolLoads counts assigned jobs that are waiting, queued, or claimed (including running).
func (s *Store) ActivePoolLoads(ctx context.Context) (map[string]int, error) {
	return s.ActivePoolLoadsExcluding(ctx, 0)
}

// ActivePoolLoadsExcluding omits the given job ID. A zero ID counts all jobs.
func (s *Store) ActivePoolLoadsExcluding(ctx context.Context, jobID int64) (map[string]int, error) {
	if s.HostGateMode() == "enforce" || s.PrepareRetryEnabled() {
		return s.hostGatePoolLoads(ctx, jobID)
	}
	rows, err := s.readDB.QueryContext(ctx, `
		SELECT pool, COUNT(*) FROM jobs
		WHERE pool <> '' AND status IN ('waiting', 'queued', 'claimed') AND id <> ?
		GROUP BY pool`, jobID)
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

func (s *Store) hostGatePoolLoads(ctx context.Context, jobID int64) (map[string]int, error) {
	tx, err := s.readDB.BeginTx(ctx, nil)
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()
	hosts, err := s.hostGateStates(ctx, tx)
	if err != nil {
		return nil, err
	}
	rows, err := tx.QueryContext(ctx, `
		SELECT j.pool, j.status, j.host, coalesce(p.failures,0), coalesce(p.repair,0)
		FROM jobs j LEFT JOIN host_gate_preparations p ON p.job_id=j.id
		WHERE j.pool<>'' AND j.status IN ('waiting','queued','claimed') AND j.id<>?`, jobID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	now := time.Now()
	load := make(map[string]int)
	for rows.Next() {
		var pool, host string
		var status Status
		var failures int
		var repair bool
		if err := rows.Scan(&pool, &status, &host, &failures, &repair); err != nil {
			return nil, err
		}
		if status == StatusQueued {
			if reason, _ := s.hostGateReason(hosts[host], failures, repair, now, false); reason != "" {
				continue
			}
		}
		load[pool]++
	}
	return load, rows.Err()
}

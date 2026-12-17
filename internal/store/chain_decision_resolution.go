package store

import (
	"context"
	"database/sql"
)

// A run that stopped with fix_no_change at its first step cannot be resumed itself; its
// resume command names the run that holds the review. Resuming that run answers the
// decision of the stopped one (Issue #172).

// resolveChainDecisionsTx records, in the transaction that creates runID from sourceID,
// every stopped run whose resume command pointed at sourceID.
func resolveChainDecisionsTx(ctx context.Context, conn *sql.Conn, sourceID, runID, nowStr string) error {
	_, err := conn.ExecContext(ctx, `
		INSERT INTO chain_decision_resolutions (stopped_run_id, resolved_by_run_id, checkpoint_run_id, recorded_at)
		SELECT b.id, ?, ?, ? FROM chain_runs b
		JOIN chain_resume_provenance p ON p.run_id = b.id
		JOIN jobs j ON j.id = p.prior_review_job_id
		WHERE b.status = 'stopped' AND b.stop_reason = ? AND b.current_seq = 1 AND b.resumed_from_run_id != ''
			AND j.chain_run_id = ? AND b.id != ?
		ON CONFLICT(stopped_run_id) DO NOTHING`,
		runID, sourceID, nowStr, ChainStopFixNoChange, sourceID, runID)
	return err
}

// applyChainResolutions marks the runs among ids that a resolution row answered. A direct
// successor stays the reported one.
func applyChainResolutions(ctx context.Context, db hostGateReader, ids []any, decisions map[string]ChainDecisionStatus) error {
	rows, err := db.QueryContext(ctx, `SELECT stopped_run_id, resolved_by_run_id FROM chain_decision_resolutions
		WHERE stopped_run_id IN `+batchPlaceholders(len(ids)), ids...)
	if err != nil {
		return err
	}
	defer rows.Close()
	for rows.Next() {
		var stopped, by string
		if err := rows.Scan(&stopped, &by); err != nil {
			return err
		}
		d := decisions[stopped]
		if d.Decision == "pending" {
			d.Decision, d.ResumedRunID = "resumed", by
		}
		d.ResolvedByRunID = by
		decisions[stopped] = d
	}
	return rows.Err()
}

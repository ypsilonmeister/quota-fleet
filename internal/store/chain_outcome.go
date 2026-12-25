package store

import (
	"context"
	"database/sql"
)

// ChainOutcome describes the run's result independently of whether it was resumed.
func ChainOutcome(status ChainRunStatus, reason string) string {
	if status == ChainRunStopped {
		if reason == ChainStopMaxRoundsExceeded || reason == ChainStopFixNoChange || reason == ChainStopNonConvergence || SecretStopReason(reason) {
			return "decision_required"
		}
		// A stale target is a cancellation, not a failure of the work (docs/28).
		if reason == ChainStopStaleTarget || reason == ChainStopWorkdirRepoMismatch {
			return string(ChainRunCancelled)
		}
		return "failed"
	}
	return string(status)
}

type ChainDecisionStatus struct {
	Decision     string `json:"decision,omitempty"`
	ResumedRunID string `json:"decision_resumed_run_id,omitempty"`
	// ResolvedByRunID is set when a resume of the checkpoint run answered this decision.
	ResolvedByRunID string `json:"decision_resolved_by_run_id,omitempty"`
}

func loadChainDecisions(ctx context.Context, db hostGateReader, runs []*ChainRun) (map[string]ChainDecisionStatus, error) {
	decisions := make(map[string]ChainDecisionStatus)
	var ids []any
	for _, r := range runs {
		if ChainOutcome(r.Status, r.StopReason) == "decision_required" {
			ids = append(ids, r.ID)
			decisions[r.ID] = ChainDecisionStatus{Decision: "pending"}
		}
	}
	if len(ids) == 0 {
		return decisions, nil
	}
	rows, err := db.QueryContext(ctx, `
		SELECT p.source_run_id, r.id FROM chain_resume_provenance p JOIN chain_runs r ON r.id = p.run_id
		WHERE p.source_run_id IN `+batchPlaceholders(len(ids))+`
		ORDER BY p.source_run_id, r.created_at DESC, r.id DESC`, ids...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	for rows.Next() {
		var source, successor string
		if err := rows.Scan(&source, &successor); err != nil {
			return nil, err
		}
		if decisions[source].Decision == "pending" {
			decisions[source] = ChainDecisionStatus{Decision: "resumed", ResumedRunID: successor}
		}
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	rows.Close()
	return decisions, applyChainResolutions(ctx, db, ids, decisions)
}

type ChainOutcomeDetail struct {
	Run *ChainRun
	ChainDecisionStatus
	RoundLimit      *ChainRoundLimit
	ResumedByRunIDs []string
	// SecretScan is the latest scan before publish of the run, if any (docs/28).
	SecretScan *ChainSecretScan
}

// GetChainOutcome reads the run and its direct successors from one snapshot.
func (s *Store) GetChainOutcome(ctx context.Context, runID string) (*ChainOutcomeDetail, error) {
	tx, err := s.readDB.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()
	run, err := queryChainRun(ctx, tx, runID)
	if err != nil {
		return nil, err
	}
	ids, err := listResumedByRunIDs(ctx, tx, run.ID)
	if err != nil {
		return nil, err
	}
	out := &ChainOutcomeDetail{Run: run, ResumedByRunIDs: ids}
	if SecretStopReason(run.StopReason) && run.Status == ChainRunStopped {
		out.SecretScan, err = chainSecretStop(ctx, tx, run)
	} else {
		out.SecretScan, err = latestChainSecretScan(ctx, tx, run.ID)
	}
	if err != nil {
		return nil, err
	}
	if ChainOutcome(run.Status, run.StopReason) == "decision_required" {
		decisions, err := loadChainDecisions(ctx, tx, []*ChainRun{run})
		if err != nil {
			return nil, err
		}
		out.ChainDecisionStatus = decisions[run.ID]
		if !SecretStopReason(run.StopReason) {
			snap, err := loadChainSnapshot(ctx, tx, run.ID)
			if err != nil {
				return nil, err
			}
			out.RoundLimit, err = chainRoundLimit(ctx, tx, snap, run.StopReason)
			if err != nil {
				return nil, err
			}
		}
	}
	return out, tx.Commit()
}

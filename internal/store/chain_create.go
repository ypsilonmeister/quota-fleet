package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"
)

// ErrChainManaged is returned for generic operations a chain-managed job does not allow
// (POST /jobs/{id}/requeue, docs/22 §5.3).
var ErrChainManaged = errors.New("chain-managed job; register a new chain run")

// insertChainStepTx writes the jobs or held_jobs row of a new step plus its chain_steps
// row and gate decision. The request_id chain:<run>:<seq> is checked against both tables
// first (F12): the two UNIQUE constraints are separate, so a single INSERT would not see
// a row in the other table.
func (s *Store) insertChainStepTx(
	ctx context.Context,
	conn *sql.Conn,
	changes *[]statusChange,
	run *ChainRun,
	seq int,
	stepName string,
	round int,
	parentJobID *int64,
	fromSeq *int,
	branch string,
	w ChainStepWrite,
	nowStr string,
) (jobID int64, heldID string, err error) {
	reqID := ChainStepRequestID(run.ID, seq)
	if _, err := queryJobByRequestID(ctx, conn, reqID); err == nil {
		return 0, "", fmt.Errorf("%w: a job already uses this request_id", ErrConflict)
	} else if !errors.Is(err, ErrNotFound) {
		return 0, "", err
	}
	if _, err := queryHeldJobByRequestID(ctx, conn, reqID); err == nil {
		return 0, "", fmt.Errorf("%w: a held job already uses this request_id", ErrConflict)
	} else if !errors.Is(err, ErrNotFound) {
		return 0, "", err
	}

	if w.Publish != nil {
		if run.DefinitionVersion != 2 || stepName != ChainStepPublish || fromSeq == nil {
			return 0, "", ErrInvalidInput
		}
		return 0, "", insertChainPublishTx(ctx, conn, run, seq, round, *fromSeq, w.Publish, nowStr)
	}
	p := w.Params
	p.RequestID = reqID
	p.ParentID = parentJobID
	p.Draft = false
	if strings.TrimSpace(p.Title) == "" {
		return 0, "", fmt.Errorf("%w: step title must not be empty", ErrInvalidInput)
	}
	effort := strings.TrimSpace(p.Effort)
	if err := ValidateEffort(p.Agent, effort); err != nil {
		return 0, "", err
	}
	p.Effort = effort

	var (
		jobArg  any
		heldArg any
	)
	if w.Hold {
		if err := conn.QueryRowContext(ctx, `SELECT worktree_allocation_id FROM chain_runs WHERE id = ?`, run.ID).Scan(&p.WorktreeAllocationID); err != nil {
			return 0, "", err
		}
		altJSON, err := encodeAltPools(w.HoldAltPools)
		if err != nil {
			return 0, "", fmt.Errorf("%w: encode alt_pools: %v", ErrInvalidInput, err)
		}
		payloadBytes, err := json.Marshal(p)
		if err != nil {
			return 0, "", fmt.Errorf("%w: encode payload: %v", ErrInvalidInput, err)
		}
		heldID, err = insertHeldTx(ctx, conn, reqID, HoldJobParams{
			Pool:            w.HoldPool,
			Reason:          w.HoldReason,
			SnapshotSummary: w.HoldSnapshotSummary,
		}, altJSON, string(payloadBytes), run.ID, seq)
		if err != nil {
			return 0, "", err
		}
		if p.WorktreeAllocationID != "" {
			if _, err := conn.ExecContext(ctx, `UPDATE held_jobs SET worktree_allocation_id = ? WHERE id = ?`, p.WorktreeAllocationID, heldID); err != nil {
				return 0, "", err
			}
		}
		heldArg = heldID
	} else {
		altJSON, err := encodeAltPools(p.AltPools)
		if err != nil {
			return 0, "", fmt.Errorf("%w: encode alt_pools: %v", ErrInvalidInput, err)
		}
		wtJSON, err := encodeWorktreeSpec(p.WorktreeSpec)
		if err != nil {
			return 0, "", fmt.Errorf("%w: encode worktree_spec: %v", ErrInvalidInput, err)
		}
		job, err := s.insertJobTx(ctx, conn, changes, p, altJSON, wtJSON, effort, run.ID, seq)
		if err != nil {
			return 0, "", err
		}
		jobID = job.ID
		jobArg = jobID
	}

	var fromArg any
	if fromSeq != nil {
		fromArg = *fromSeq
	}
	if _, err := conn.ExecContext(ctx, `
		INSERT INTO chain_steps (run_id, seq, step, round, request_id, job_id, held_id, verdict_nonce,
			decided_from_seq, decided_branch, created_at)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
	`, run.ID, seq, stepName, round, reqID, jobArg, heldArg, w.VerdictNonce, fromArg, branch, nowStr); err != nil {
		return 0, "", err
	}

	if w.Gate != nil {
		d := *w.Gate
		d.JobID = jobID
		d.HeldID = heldID
		d.Held = w.Hold
		if err := insertGateDecisionTx(ctx, conn, d); err != nil {
			return 0, "", err
		}
	}
	return jobID, heldID, nil
}

// CreateChainRun registers a run and its first step (seq 1) in one transaction
// (docs/22 §4.3, last row of the counterexample table). When request_id already exists
// with the same definition_hash and owner, the existing run is returned with
// created=false; otherwise ErrConflict.
func (s *Store) CreateChainRun(ctx context.Context, p CreateChainRunParams) (*ChainRun, bool, error) {
	reqID := strings.TrimSpace(p.RequestID)
	if reqID == "" {
		return nil, false, fmt.Errorf("%w: request_id must not be empty", ErrInvalidInput)
	}
	if strings.TrimSpace(p.Title) == "" {
		return nil, false, fmt.Errorf("%w: title must not be empty", ErrInvalidInput)
	}
	if p.MaxRounds <= 0 || p.MaxSteps <= 0 {
		return nil, false, fmt.Errorf("%w: max_rounds and max_steps must be positive", ErrInvalidInput)
	}
	runID := strings.TrimSpace(p.RunID)
	if runID == "" {
		id, err := newUUIDv4()
		if err != nil {
			return nil, false, err
		}
		runID = id
	}

	var (
		out     *ChainRun
		created bool
	)
	err := s.withJobTx(ctx, func(conn *sql.Conn, changes *[]statusChange) error {
		existing, err := queryChainRunByRequestID(ctx, conn, reqID)
		if err == nil {
			// A resumed run shares the request_id namespace but is never a resend of POST /chains.
			if existing.ResumedFromRunID != "" || existing.DefinitionHash != p.DefinitionHash || existing.Owner != p.Owner || existing.DefinitionVersion != p.DefinitionVersion {
				out = existing
				return fmt.Errorf("%w: this request_id is already registered with a different definition or owner (run %s)", ErrConflict, existing.ID)
			}
			out = existing
			created = false
			return nil
		}
		if !errors.Is(err, ErrNotFound) {
			return err
		}
		if IsIntegrationRequestID(reqID) {
			return fmt.Errorf("%w: request_id must not use the reserved %q prefix", ErrInvalidInput, IntegrationRequestIDPrefix)
		}
		if IsRoughRequestID(reqID) {
			return fmt.Errorf("%w: request_id must not use the reserved %q prefix", ErrInvalidInput, RoughRequestIDPrefix)
		}
		// The other half of CreateResumedChainRun's workspace check: a resumed run verified
		// its checkout, so nothing else may start in it while it runs (docs/22 §15).
		if p.WorkspaceKey != "" {
			var active string
			err := conn.QueryRowContext(ctx, `SELECT id FROM chain_runs WHERE workspace_key = ? AND status = 'running' AND (resumed_from_run_id != '' OR integration_entry_id != 0) LIMIT 1`, p.WorkspaceKey).Scan(&active)
			if err == nil {
				return fmt.Errorf("%w: workspace_in_use: resumed or integration chain run %s is running in this workspace", ErrConflict, active)
			}
			if !errors.Is(err, sql.ErrNoRows) {
				return err
			}
		}

		key, err := chainStateTargetKey(p.DefinitionVersion, p.DefinitionJSON)
		if err != nil {
			return err
		}
		nowStr := formatTime(time.Now().UTC())
		// The allocation row, the run and its first step commit together (docs/28).
		first := p.First
		allocID := ""
		if p.Worktree != nil {
			alloc := *p.Worktree
			if err := s.insertAllocationTx(ctx, conn, &alloc); err != nil {
				return err
			}
			allocID = alloc.ID
		} else {
			bound := first.Params
			bound.WorktreeAllocationID = ""
			if err := s.bindExplicitWorkdirTx(ctx, conn, &bound); err != nil {
				return err
			}
			allocID = bound.WorktreeAllocationID
		}
		first.Params.WorktreeAllocationID = allocID
		run := &ChainRun{ID: runID, Owner: p.Owner, DefinitionVersion: p.DefinitionVersion, DefinitionJSON: p.DefinitionJSON, StateTargetKey: key}
		if key != "" {
			if err := verifyStepStateChecks(&ChainSnapshot{Run: run}, p.FirstStep, first.Params); err != nil {
				return err
			}
		}
		if err := verifyStepPreconditions(&ChainSnapshot{Run: run}, p.FirstStep, p.First.Params); err != nil {
			return err
		}
		if _, err := conn.ExecContext(ctx, `
			INSERT INTO chain_runs (
				id, request_id, owner, title, scope, definition_json, definition_hash, definition_version,
				status, current_seq, revision, round, max_rounds, max_steps, stop_reason, stop_detail,
				next_check_at, check_failures, created_at, updated_at, publish_repo_id, workspace_key, state_target_key, selection_json
			) VALUES (?, ?, ?, ?, ?, ?, ?, ?, 'running', 1, 1, 0, ?, ?, '', '', NULL, 0, ?, ?, ?, ?, ?, ?)
		`, runID, reqID, p.Owner, strings.TrimSpace(p.Title), strings.TrimSpace(p.Scope), p.DefinitionJSON,
			p.DefinitionHash, p.DefinitionVersion, p.MaxRounds, p.MaxSteps, nowStr, nowStr, p.PublishRepoID, p.WorkspaceKey, key, p.SelectionJSON); err != nil {
			return classifyChainStateTargetConflict(err)
		}
		if allocID != "" {
			if _, err := conn.ExecContext(ctx, `UPDATE chain_runs SET worktree_allocation_id = ? WHERE id = ?`, allocID, runID); err != nil {
				return err
			}
		}
		if _, _, err := s.insertChainStepTx(ctx, conn, changes, run, 1, p.FirstStep, 0, nil, nil, ChainBranchStart, first, nowStr); err != nil {
			return err
		}
		if err := registerPredictedPathsTx(ctx, conn, runID, p.PublishRepoID, p.DefinitionJSON, nowStr); err != nil {
			return err
		}
		if err := s.fault(ChainFaultCreateAfterStep); err != nil {
			return err
		}
		r, err := queryChainRun(ctx, conn, runID)
		if err != nil {
			return err
		}
		out = r
		created = true
		return nil
	})
	if err != nil {
		if errors.Is(err, ErrConflict) && out != nil {
			return out, false, err
		}
		return nil, false, err
	}
	return out, created, nil
}

// CompleteWithArtifact is Complete plus the review verdict captured by Shepherd, written in
// the same transaction (docs/22 §7.1 step 4). artifact may be nil (non-review jobs).
func (s *Store) CompleteWithArtifact(ctx context.Context, jobID int64, claimToken, resultText string, artifact *ChainArtifact) (*CompleteResult, error) {
	return s.CompleteWithEvidence(ctx, jobID, claimToken, resultText, artifact, nil, nil)
}

func insertChainArtifactTx(ctx context.Context, conn *sql.Conn, jobID int64, artifact *ChainArtifact) error {
	capturedAt := artifact.CapturedAt
	if capturedAt.IsZero() {
		capturedAt = time.Now().UTC()
	}
	if artifact.PublishTarget {
		_, err := conn.ExecContext(ctx, `INSERT INTO chain_publish_targets (run_id,seq,job_id,status,pr,raw_sha256) VALUES (?,?,?,?,?,?)`,
			artifact.RunID, artifact.Seq, jobID, artifact.Status, artifact.PR, artifact.RawSHA256)
		return err
	}
	_, err := conn.ExecContext(ctx, `
		INSERT INTO chain_artifacts (job_id, run_id, seq, status, verdict, reviewed_commit, raw_sha256, reason, captured_at, repo, pr, unresolved_findings_json, finding_ids_json)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
	`, jobID, artifact.RunID, artifact.Seq, artifact.Status, artifact.Verdict, artifact.ReviewedCommit,
		artifact.RawSHA256, truncateBytes(artifact.Reason, maxHeldErrorBytes), formatTime(capturedAt), artifact.Repo, artifact.PR, sql.NullString{String: string(artifact.UnresolvedFindings), Valid: artifact.Status == ChainArtifactCaptured && len(artifact.UnresolvedFindings) > 0},
		sql.NullString{String: string(artifact.FindingIDs), Valid: artifact.Status == ChainArtifactCaptured && len(artifact.FindingIDs) > 0})
	return err
}

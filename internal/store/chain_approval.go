package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"
	"unicode/utf8"
)

// Human approval steps of a chain run (docs/29, Issue #115). A gate is declared in the
// definition but consumes no seq: its row belongs to the completed review step it judges.

const (
	ChainGateDesign  = "design_approval"
	ChainGatePublish = "publish_approval"

	ChainApprovalPending   = "pending"
	ChainApprovalApproved  = "approved"
	ChainApprovalRejected  = "rejected"
	ChainApprovalCancelled = "cancelled"

	ChainActionRequestApproval   ChainAction = "request_approval"
	ChainBranchApprovalRejected              = "approval_rejected"
	ChainNotifyApprovalRequested             = "chain_approval_requested"

	ChainDecisionApprove = "approve"
	ChainDecisionReject  = "reject"

	// MaxChainApprovalCommentBytes bounds an approval comment.
	MaxChainApprovalCommentBytes = 8 << 10
)

// ChainApproval is a row of chain_approvals.
type ChainApproval struct {
	RunID          string
	Seq            int
	Gate           string
	State          string
	VerdictHash    string
	ReviewedCommit string
	Comment        string
	DecidedBy      string
	RequestedAt    time.Time
	DecidedAt      *time.Time
	// Round is the round of the reviewed step.
	Round int
}

// ChainPendingApproval is an approval a running run waits for.
type ChainPendingApproval struct {
	ChainApproval
	Verdict string
	Repo    string
	PR      int
}

// ReworkAvailable reports whether a rejection still leaves a round for the fix.
func (a ChainApproval) ReworkAvailable(maxRounds int) bool {
	// Design rounds start at 0, code review rounds at 1.
	if a.Gate == ChainGateDesign {
		return a.Round+1 < maxRounds
	}
	return a.Round < maxRounds
}

// DeclaresApprovalGate reports whether a stored definition has the gate.
func DeclaresApprovalGate(definitionJSON, gate string) bool {
	var d struct {
		Steps map[string]json.RawMessage `json:"steps"`
	}
	if !strings.Contains(definitionJSON, gate) || json.Unmarshal([]byte(definitionJSON), &d) != nil {
		return false
	}
	_, ok := d.Steps[gate]
	return ok
}

// EffectiveVerdict is the verdict the run acts on: a human rejection overrides the saved
// review verdict with changes_needed. The stored verdict is never rewritten.
func (a *ChainArtifact) EffectiveVerdict() string {
	if a.ApprovalState == ChainApprovalRejected {
		return ChainBranchChangesNeeded
	}
	return a.Verdict
}

// Triggers that keep an older binary, which drops unknown definition keys, from bypassing
// an approval: it writes to the same database (docs/29 rollback).
const chainApprovalTriggers = `
CREATE TRIGGER IF NOT EXISTS trg_chain_approval_resume BEFORE INSERT ON chain_runs
WHEN NEW.resumed_from_run_id != ''
BEGIN
  SELECT RAISE(ABORT, 'chain approval steps were dropped from the resumed definition')
  FROM chain_runs s WHERE s.id = NEW.resumed_from_run_id AND (
    (json_extract(s.definition_json, '$.steps.publish_approval.action') IS NOT NULL
      AND json_extract(NEW.definition_json, '$.steps.publish_approval.action') IS NULL)
    OR (json_extract(s.definition_json, '$.steps.design_approval.action') IS NOT NULL
      AND json_extract(NEW.definition_json, '$.steps.design_approval.action') IS NULL));
END;
` + chainApprovalStepTrigger

const chainApprovalColumns = `run_id, seq, gate, state, verdict_hash, reviewed_commit, comment, decided_by, requested_at, decided_at,
	COALESCE((SELECT s.round FROM chain_steps s WHERE s.run_id = chain_approvals.run_id AND s.seq = chain_approvals.seq), 0)`

func scanChainApproval(row rowScanner) (*ChainApproval, error) {
	var (
		a         ChainApproval
		requested string
		decided   sql.NullString
	)
	if err := row.Scan(&a.RunID, &a.Seq, &a.Gate, &a.State, &a.VerdictHash, &a.ReviewedCommit, &a.Comment, &a.DecidedBy,
		&requested, &decided, &a.Round); err != nil {
		return nil, err
	}
	var err error
	if a.RequestedAt, err = parseTime(requested); err != nil {
		return nil, fmt.Errorf("parse requested_at: %w", err)
	}
	if decided.Valid {
		t, err := parseTime(decided.String)
		if err != nil {
			return nil, fmt.Errorf("parse decided_at: %w", err)
		}
		a.DecidedAt = &t
	}
	return &a, nil
}

// queryChainApproval returns nil when the step has no approval row.
func queryChainApproval(ctx context.Context, q queryRower, runID string, seq int) (*ChainApproval, error) {
	a, err := scanChainApproval(q.QueryRowContext(ctx,
		`SELECT `+chainApprovalColumns+` FROM chain_approvals WHERE run_id = ? AND seq = ?`, runID, seq))
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	return a, err
}

// ListChainApprovals returns every approval of a run in seq order.
func (s *Store) ListChainApprovals(ctx context.Context, runID string) ([]*ChainApproval, error) {
	return scanBatch(ctx, s.readDB, `SELECT `+chainApprovalColumns+` FROM chain_approvals WHERE run_id = ? ORDER BY seq`,
		[]any{runID}, scanChainApproval)
}

func loadPendingApprovals(ctx context.Context, db hostGateReader, runs []*ChainRun) (map[string]*ChainPendingApproval, error) {
	out := map[string]*ChainPendingApproval{}
	var ids []any
	for _, r := range runs {
		if r.Status == ChainRunRunning {
			ids = append(ids, r.ID)
		}
	}
	if len(ids) == 0 {
		return out, nil
	}
	rows, err := db.QueryContext(ctx, `
		SELECT p.run_id, p.seq, p.gate, p.state, p.verdict_hash, p.reviewed_commit, p.requested_at, s.round,
			COALESCE(a.verdict, ''), COALESCE(a.repo, ''), COALESCE(a.pr, 0)
		FROM chain_approvals p
		JOIN chain_steps s ON s.run_id = p.run_id AND s.seq = p.seq
		LEFT JOIN chain_artifacts a ON a.job_id = s.job_id
		WHERE p.state = 'pending' AND p.run_id IN `+batchPlaceholders(len(ids)), ids...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	for rows.Next() {
		var a ChainPendingApproval
		var requested string
		if err := rows.Scan(&a.RunID, &a.Seq, &a.Gate, &a.State, &a.VerdictHash, &a.ReviewedCommit, &requested, &a.Round,
			&a.Verdict, &a.Repo, &a.PR); err != nil {
			return nil, err
		}
		if a.RequestedAt, err = parseTime(requested); err != nil {
			return nil, err
		}
		out[a.RunID] = &a
	}
	return out, rows.Err()
}

// GetPendingChainApproval returns the approval a run waits for, or nil.
func (s *Store) GetPendingChainApproval(ctx context.Context, run *ChainRun) (*ChainPendingApproval, error) {
	m, err := loadPendingApprovals(ctx, s.readDB, []*ChainRun{run})
	if err != nil {
		return nil, err
	}
	return m[run.ID], nil
}

// ChainApprovalStats returns the number of pending approvals and the oldest request.
func (s *Store) ChainApprovalStats(ctx context.Context) (int64, *time.Time, error) {
	var n int64
	var oldest sql.NullString
	if err := s.readDB.QueryRowContext(ctx,
		`SELECT COUNT(*), MIN(requested_at) FROM chain_approvals WHERE state = 'pending'`).Scan(&n, &oldest); err != nil {
		return 0, nil, err
	}
	if !oldest.Valid {
		return n, nil, nil
	}
	t, err := parseTime(oldest.String)
	if err != nil {
		return 0, nil, err
	}
	return n, &t, nil
}

// ChainReworkComment returns the comment of the rejection of review step seq ("" when that
// review was not rejected).
func (s *Store) ChainReworkComment(ctx context.Context, runID string, seq int) (string, error) {
	a, err := queryChainApproval(ctx, s.readDB, runID, seq)
	if err != nil || a == nil || a.State != ChainApprovalRejected {
		return "", err
	}
	return a.Comment, nil
}

// ChainDesignReworkComment is ChainReworkComment for the review a design_fix step
// answered; in a resumed run that review belongs to the source run.
func (s *Store) ChainDesignReworkComment(ctx context.Context, fix *ChainStep) (string, error) {
	if fix.DecidedFromSeq != nil {
		return s.ChainReworkComment(ctx, fix.RunID, *fix.DecidedFromSeq)
	}
	pv, err := s.GetChainResumeProvenance(ctx, fix.RunID)
	if errors.Is(err, ErrNotFound) {
		return "", nil
	}
	if err != nil {
		return "", err
	}
	return s.ChainReworkComment(ctx, pv.SourceRunID, pv.CheckpointSeq)
}

// ChainApprovalError is a rejected approval decision with a stable code.
type ChainApprovalError struct{ Code, Message string }

func (e *ChainApprovalError) Error() string { return e.Code + ": " + e.Message }
func (e *ChainApprovalError) Unwrap() error { return ErrConflict }

// NormalizeApprovalComment trims and validates a decision comment.
func NormalizeApprovalComment(decision, comment string) (string, error) {
	if decision != ChainDecisionApprove && decision != ChainDecisionReject {
		return "", fmt.Errorf("%w: decision must be approve or reject", ErrInvalidInput)
	}
	if !utf8.ValidString(comment) || strings.ContainsRune(comment, 0) {
		return "", fmt.Errorf("%w: comment must be valid UTF-8 without NUL", ErrInvalidInput)
	}
	comment = strings.TrimSpace(comment)
	if len(comment) > MaxChainApprovalCommentBytes {
		return "", fmt.Errorf("%w: comment exceeds %d bytes", ErrInvalidInput, MaxChainApprovalCommentBytes)
	}
	if decision == ChainDecisionReject && comment == "" {
		return "", fmt.Errorf("%w: a rejection needs a comment", ErrInvalidInput)
	}
	return comment, nil
}

// DecideChainApproval records a human decision. It creates no step: the next driver sweep
// advances the run. actor is the authenticated token name and must differ from the owner.
func (s *Store) DecideChainApproval(ctx context.Context, runID string, seq int, decision, comment, actor string) (already bool, err error) {
	comment, err = NormalizeApprovalComment(decision, comment)
	if err != nil {
		return false, err
	}
	state := ChainApprovalApproved
	if decision == ChainDecisionReject {
		state = ChainApprovalRejected
	}
	err = s.withImmediateTx(ctx, func(c *sql.Conn) error {
		already = false
		run, err := queryChainRun(ctx, c, runID)
		if err != nil {
			return err
		}
		if actor == "" || actor == run.Owner {
			return fmt.Errorf("%w: the run owner cannot decide its own approval", ErrInvalidInput)
		}
		a, err := queryChainApproval(ctx, c, runID, seq)
		if err != nil {
			return err
		}
		if a != nil && (a.State == ChainApprovalApproved || a.State == ChainApprovalRejected) {
			if a.State == state && a.DecidedBy == actor && a.Comment == comment {
				already = true
				return nil
			}
			return &ChainApprovalError{"already_decided", "the approval was already decided differently"}
		}
		if run.Status != ChainRunRunning {
			return &ChainApprovalError{"run_not_running", "chain run is " + string(run.Status)}
		}
		if a != nil && run.CurrentSeq != seq {
			return &ChainApprovalError{"seq_mismatch", fmt.Sprintf("the run is at seq %d", run.CurrentSeq)}
		}
		if a == nil || a.State != ChainApprovalPending {
			return &ChainApprovalError{"not_awaiting_approval", fmt.Sprintf("seq %d is not waiting for approval", seq)}
		}
		now := formatTime(time.Now().UTC())
		if _, err := c.ExecContext(ctx, `UPDATE chain_approvals SET state = ?, comment = ?, decided_by = ?, decided_at = ?
			WHERE run_id = ? AND seq = ? AND state = 'pending'`, state, comment, actor, now, runID, seq); err != nil {
			return err
		}
		_, err = c.ExecContext(ctx, `UPDATE chain_runs SET revision = revision + 1, next_check_at = NULL, check_failures = 0, updated_at = ?
			WHERE id = ? AND status = 'running'`, now, runID)
		return err
	})
	return already, err
}

func cancelPendingApprovalTx(ctx context.Context, c *sql.Conn, runID, nowStr string) error {
	_, err := c.ExecContext(ctx, `UPDATE chain_approvals SET state = 'cancelled', decided_at = ? WHERE run_id = ? AND state = 'pending'`, nowStr, runID)
	return err
}

// chainApprovalPayload is the approval part of a chain_approval_requested notification.
type chainApprovalPayload struct {
	Gate           string `json:"gate"`
	Seq            int    `json:"seq"`
	Repo           string `json:"repo,omitempty"`
	PR             int    `json:"pr,omitempty"`
	ReviewedCommit string `json:"reviewed_commit,omitempty"`
	DesignPath     string `json:"design_path,omitempty"`
}

// requestChainApprovalTx inserts the pending row, bumps the revision and records the
// notification. It returns false when the run moved on.
func requestChainApprovalTx(ctx context.Context, c *sql.Conn, snap *ChainSnapshot, gate, nowStr string) (bool, error) {
	run, a := snap.Run, snap.Artifact
	if a == nil || (gate != ChainGateDesign && gate != ChainGatePublish) {
		return false, fmt.Errorf("%w: approval needs a captured verdict", ErrInvalidInput)
	}
	res, err := c.ExecContext(ctx, `UPDATE chain_runs SET revision = revision + 1, next_check_at = NULL, check_failures = 0, updated_at = ?
		WHERE id = ? AND status = 'running' AND revision = ?`, nowStr, run.ID, run.Revision)
	if err != nil {
		return false, err
	}
	if n, err := res.RowsAffected(); err != nil || n == 0 {
		return false, err
	}
	if _, err := c.ExecContext(ctx, `INSERT INTO chain_approvals (run_id, seq, gate, state, verdict_hash, reviewed_commit, requested_at)
		VALUES (?, ?, ?, 'pending', ?, ?, ?)`, run.ID, run.CurrentSeq, gate, a.RawSHA256, a.ReviewedCommit, nowStr); err != nil {
		return false, err
	}
	payload := newChainPayload(snap, ChainRunRunning, "", "")
	ap := &chainApprovalPayload{Gate: gate, Seq: run.CurrentSeq, Repo: a.Repo, PR: a.PR, ReviewedCommit: a.ReviewedCommit}
	if gate == ChainGateDesign {
		ap.DesignPath = ".qf-chain/" + run.ID + "/design.md"
	}
	payload.Approval = ap
	return true, insertChainNotificationTx(ctx, c, run.ID, run.Revision+1, ChainNotifyApprovalRequested, payload.json(), nowStr)
}

// chainApprovalStepTrigger is also recreated by the chain_steps rebuild.
const chainApprovalStepTrigger = `
CREATE TRIGGER IF NOT EXISTS trg_chain_approval_step BEFORE INSERT ON chain_steps
WHEN NEW.step = 'publish' OR (NEW.step = 'implement' AND NEW.decided_from_seq IS NOT NULL)
BEGIN
  SELECT RAISE(ABORT, 'chain approval is required')
  FROM chain_runs r WHERE r.id = NEW.run_id
    AND json_extract(r.definition_json, '$.steps.' ||
      CASE NEW.step WHEN 'publish' THEN 'publish_approval' ELSE 'design_approval' END || '.action') IS NOT NULL
    AND NOT EXISTS (SELECT 1 FROM chain_approvals a
      WHERE a.run_id = NEW.run_id AND a.seq = NEW.decided_from_seq AND a.state = 'approved'
        AND a.gate = CASE NEW.step WHEN 'publish' THEN 'publish_approval' ELSE 'design_approval' END);
END;
`

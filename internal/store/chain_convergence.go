package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"time"
)

// Non-convergence guard of chain runs (Issue #120, docs/22 §6).

const (
	ChainStopNonConvergence = "non_convergence"

	ChainRuleUnresolvedStreak = "unresolved_streak"
	ChainRuleTreeRepeat       = "tree_repeat"

	ChainCheckClear       = "clear"
	ChainCheckMatch       = "match"
	ChainCheckUnavailable = "unavailable"

	ChainActionNone       = "none"
	ChainActionRecorded   = "recorded"
	ChainActionStopped    = "stopped"
	ChainActionSuperseded = "superseded"

	ChainTreePending     = "pending"
	ChainTreeFinal       = "final"
	ChainTreeDistinct    = "distinct"
	ChainTreeRepeated    = "repeated"
	ChainTreeUnavailable = "unavailable"

	ChainTreeEmptyChange = "empty_change"
	ChainTreeStateRepeat = "state_repeat"
)

// ChainReviewRecord is one captured changes_needed review of a run.
type ChainReviewRecord struct {
	Seq           int
	Round         int
	JobID         int64
	Commit        string
	VerdictSHA256 string
	// FindingIDs is empty when the review's IDs are unknown.
	FindingIDs []string
	Findings   []string
	// ReportSHA256 is the digest of the review report at completion ("" = none).
	ReportSHA256 string
}

// ChainFixTree is a row of chain_fix_trees: the tree observation of one fix step.
type ChainFixTree struct {
	RunID  string
	Seq    int
	JobID  int64
	State  string
	Result string
	Kind   string
	// Generation is bumped when an observation is claimed and again when it is saved, so it
	// is odd while a claim is outstanding (or was lost).
	Generation    int
	ConfirmSHA    string
	Confirmed     bool
	HeadSHA       string
	TreeSHA       string
	RefSHA        string
	PRHeadSHA     string
	MatchedRunID  string
	MatchedSeq    int
	MatchedCommit string
	DoneSeenAt    time.Time
	Attempts      int
	NextAttemptAt *time.Time
	Detail        string
	FinalizedAt   *time.Time
}

type ChainConvergenceFinding struct {
	ID   string `json:"id"`
	Text string `json:"text"`
}

type ChainConvergenceReview struct {
	Seq    int    `json:"seq"`
	Round  int    `json:"round"`
	JobID  int64  `json:"job_id"`
	Commit string `json:"reviewed_commit"`
}

type ChainConvergenceMatch struct {
	RunID  string `json:"run_id"`
	Seq    int    `json:"seq"`
	Commit string `json:"commit"`
}

// ChainConvergenceEvidence is what a rule saw; the fields depend on the rule.
type ChainConvergenceEvidence struct {
	FindingIDs []string                  `json:"finding_ids,omitempty"`
	Findings   []ChainConvergenceFinding `json:"findings,omitempty"`
	Reviews    []ChainConvergenceReview  `json:"reviews,omitempty"`
	Reopened   []string                  `json:"reopened,omitempty"`
	Kind       string                    `json:"kind,omitempty"`
	HeadSHA    string                    `json:"head_sha,omitempty"`
	TreeSHA    string                    `json:"tree_sha,omitempty"`
	Match      *ChainConvergenceMatch    `json:"match,omitempty"`
	Confirmed  *bool                     `json:"confirmed,omitempty"`
	Detail     string                    `json:"detail,omitempty"`
}

// ChainConvergenceCheck is a row of chain_convergence_checks: one rule evaluation.
type ChainConvergenceCheck struct {
	Seq       int                      `json:"seq"`
	Rule      string                   `json:"rule"`
	Mode      string                   `json:"mode"`
	Result    string                   `json:"result"`
	Action    string                   `json:"action"`
	Observed  int                      `json:"observed"`
	Threshold int                      `json:"threshold"`
	Evidence  ChainConvergenceEvidence `json:"evidence"`
	CreatedAt time.Time                `json:"created_at"`
}

// ChainConvergenceLimit is the evidence of a non_convergence stop.
type ChainConvergenceLimit struct {
	Rule      string `json:"rule"`
	Observed  int    `json:"observed"`
	Threshold int    `json:"threshold"`
	ChainConvergenceEvidence
}

const chainConvergenceSchema = `
CREATE TABLE IF NOT EXISTS chain_fix_trees (
    run_id TEXT NOT NULL,
    seq INTEGER NOT NULL,
    job_id INTEGER NOT NULL,
    state TEXT NOT NULL CHECK(state IN ('pending','final')),
    result TEXT NOT NULL DEFAULT '' CHECK(result IN ('','distinct','repeated','unavailable')),
    kind TEXT NOT NULL DEFAULT '' CHECK(kind IN ('','empty_change','state_repeat')),
    generation INTEGER NOT NULL DEFAULT 0,
    confirm_sha TEXT NOT NULL DEFAULT '',
    confirmed INTEGER NOT NULL DEFAULT 0,
    head_sha TEXT NOT NULL DEFAULT '',
    tree_sha TEXT NOT NULL DEFAULT '',
    ref_sha TEXT NOT NULL DEFAULT '',
    pr_head_sha TEXT NOT NULL DEFAULT '',
    matched_run_id TEXT NOT NULL DEFAULT '',
    matched_seq INTEGER NOT NULL DEFAULT 0,
    matched_commit TEXT NOT NULL DEFAULT '',
    done_seen_at TEXT NOT NULL,
    attempts INTEGER NOT NULL DEFAULT 0,
    next_attempt_at TEXT NULL,
    detail TEXT NOT NULL DEFAULT '',
    finalized_at TEXT NULL,
    PRIMARY KEY (run_id, seq)
);
CREATE TABLE IF NOT EXISTS chain_convergence_checks (
    run_id TEXT NOT NULL,
    seq INTEGER NOT NULL,
    rule TEXT NOT NULL CHECK(rule IN ('unresolved_streak','tree_repeat')),
    mode TEXT NOT NULL CHECK(mode IN ('record','stop')),
    result TEXT NOT NULL CHECK(result IN ('clear','match','unavailable')),
    action TEXT NOT NULL CHECK(action IN ('none','recorded','stopped','superseded')),
    observed INTEGER NOT NULL,
    threshold INTEGER NOT NULL,
    evidence_json TEXT NOT NULL,
    created_at TEXT NOT NULL,
    PRIMARY KEY (run_id, seq, rule)
);`

func migrateChainConvergence(ctx context.Context, db *sql.DB) error {
	if _, err := db.ExecContext(ctx, chainConvergenceSchema); err != nil {
		return err
	}
	var n int
	if err := db.QueryRowContext(ctx, `SELECT count(*) FROM pragma_table_info('chain_artifacts') WHERE name='finding_ids_json'`).Scan(&n); err != nil {
		return err
	}
	if n > 0 {
		return nil
	}
	_, err := db.ExecContext(ctx, `ALTER TABLE chain_artifacts ADD COLUMN finding_ids_json TEXT NULL`)
	return err
}

// chainGuarded reports whether the stored definition has a convergence_guard.
func chainGuarded(run *ChainRun) bool {
	var def struct {
		Guard json.RawMessage `json:"convergence_guard"`
	}
	return run.DefinitionVersion == 2 && json.Unmarshal([]byte(run.DefinitionJSON), &def) == nil && len(def.Guard) > 0
}

// loadChainConvergence adds the review history and the settled tree observation.
func loadChainConvergence(ctx context.Context, q queryRower, snap *ChainSnapshot) error {
	run, step := snap.Run, snap.Step
	if !chainGuarded(run) {
		return nil
	}
	// One row per review step: queryRower cannot iterate, so walk the seqs in SQL.
	for seq := 0; ; {
		var (
			r             ChainReviewRecord
			ids, findings sql.NullString
		)
		err := q.QueryRowContext(ctx, `SELECT s.seq, s.round, s.job_id, a.reviewed_commit, a.raw_sha256,
				CASE a.verdict WHEN 'changes_needed' THEN a.finding_ids_json END,
				CASE a.verdict WHEN 'changes_needed' THEN a.unresolved_findings_json END,
				COALESCE((SELECT sha256 FROM chain_report_digests d WHERE d.job_id = s.job_id AND d.name = s.round || '-review.md'), '')
			FROM chain_steps s JOIN chain_artifacts a ON a.job_id = s.job_id AND a.run_id = s.run_id AND a.seq = s.seq
			WHERE s.run_id = ? AND s.step = 'review' AND s.seq > ? AND s.seq <= ?
				AND a.status = 'captured' AND (a.verdict = 'changes_needed' OR EXISTS (SELECT 1 FROM chain_approvals p
					WHERE p.run_id = s.run_id AND p.seq = s.seq AND p.state = 'rejected'))
			ORDER BY s.seq LIMIT 1`, run.ID, seq, step.Seq).
			Scan(&r.Seq, &r.Round, &r.JobID, &r.Commit, &r.VerdictSHA256, &ids, &findings, &r.ReportSHA256)
		if errors.Is(err, sql.ErrNoRows) {
			break
		}
		if err != nil {
			return err
		}
		if ids.Valid && json.Unmarshal([]byte(ids.String), &r.FindingIDs) != nil {
			r.FindingIDs = nil
		}
		if findings.Valid && json.Unmarshal([]byte(findings.String), &r.Findings) != nil {
			r.Findings = nil
		}
		snap.ReviewHistory = append(snap.ReviewHistory, r)
		seq = r.Seq
	}
	if step.Step != ChainStepFix || step.JobID == nil {
		return nil
	}
	t, err := queryChainFixTree(ctx, q, run.ID, step.Seq)
	switch {
	case errors.Is(err, ErrNotFound):
	case err != nil:
		return err
	case t.State == ChainTreeFinal && t.JobID == *step.JobID:
		snap.FixTree = t
	}
	return nil
}

func queryChainFixTree(ctx context.Context, q queryRower, runID string, seq int) (*ChainFixTree, error) {
	var (
		t               ChainFixTree
		doneSeen        string
		next, finalized sql.NullString
	)
	err := q.QueryRowContext(ctx, `SELECT run_id, seq, job_id, state, result, kind, generation, confirm_sha, confirmed,
		head_sha, tree_sha, ref_sha, pr_head_sha, matched_run_id, matched_seq, matched_commit, done_seen_at, attempts,
		next_attempt_at, detail, finalized_at FROM chain_fix_trees WHERE run_id = ? AND seq = ?`, runID, seq).
		Scan(&t.RunID, &t.Seq, &t.JobID, &t.State, &t.Result, &t.Kind, &t.Generation, &t.ConfirmSHA, &t.Confirmed,
			&t.HeadSHA, &t.TreeSHA, &t.RefSHA, &t.PRHeadSHA, &t.MatchedRunID, &t.MatchedSeq, &t.MatchedCommit, &doneSeen, &t.Attempts,
			&next, &t.Detail, &finalized)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ErrNotFound
	}
	if err != nil {
		return nil, err
	}
	if t.DoneSeenAt, err = parseTime(doneSeen); err != nil {
		return nil, err
	}
	for _, v := range []struct {
		raw sql.NullString
		dst **time.Time
	}{{next, &t.NextAttemptAt}, {finalized, &t.FinalizedAt}} {
		if v.raw.Valid {
			parsed, err := parseTime(v.raw.String)
			if err != nil {
				return nil, err
			}
			*v.dst = &parsed
		}
	}
	return &t, nil
}

// EnsureChainFixTree creates the pending row of a fix step, or returns the existing one.
func (s *Store) EnsureChainFixTree(ctx context.Context, runID string, seq int, jobID int64, doneSeen time.Time) (*ChainFixTree, error) {
	if _, err := s.writeDB.ExecContext(ctx, `INSERT INTO chain_fix_trees (run_id, seq, job_id, state, done_seen_at)
		VALUES (?, ?, ?, 'pending', ?) ON CONFLICT(run_id, seq) DO NOTHING`, runID, seq, jobID, formatTime(doneSeen)); err != nil {
		return nil, err
	}
	return s.GetChainFixTree(ctx, runID, seq)
}

// GetChainFixTree returns the row of a fix step, or ErrNotFound.
func (s *Store) GetChainFixTree(ctx context.Context, runID string, seq int) (*ChainFixTree, error) {
	return queryChainFixTree(ctx, s.readDB, runID, seq)
}

// ClaimChainFixTree takes the right to observe the row read as t, before any request is
// sent. It also clears the stored confirmation, so a lost observation between two matches
// never lets them count as consecutive. On success t holds the claimed generation.
func (s *Store) ClaimChainFixTree(ctx context.Context, t *ChainFixTree, next time.Time) (bool, error) {
	// An odd generation is an expired claim; skip to the following odd one.
	claimed := t.Generation + 1 + t.Generation%2
	res, err := s.writeDB.ExecContext(ctx, `UPDATE chain_fix_trees
		SET generation = ?, attempts = attempts + 1, next_attempt_at = ?, confirm_sha = ''
		WHERE run_id = ? AND seq = ? AND state = 'pending' AND generation = ?`,
		claimed, formatTime(next), t.RunID, t.Seq, t.Generation)
	if err != nil {
		return false, err
	}
	n, err := res.RowsAffected()
	if err != nil || n == 0 {
		return false, err
	}
	t.Generation, t.Attempts, t.NextAttemptAt, t.ConfirmSHA = claimed, t.Attempts+1, &next, ""
	return true, nil
}

// SaveChainFixTree writes an outcome if the row is still pending at t.Generation; t.State
// decides whether it stays pending. A stale writer changes nothing and gets false.
func (s *Store) SaveChainFixTree(ctx context.Context, t *ChainFixTree) (bool, error) {
	var next, finalized any
	if t.NextAttemptAt != nil {
		next = formatTime(*t.NextAttemptAt)
	}
	if t.FinalizedAt != nil {
		finalized = formatTime(*t.FinalizedAt)
	}
	saved := t.Generation + 2 - t.Generation%2 // the following even generation
	res, err := s.writeDB.ExecContext(ctx, `UPDATE chain_fix_trees SET state = ?, result = ?, kind = ?, generation = ?,
		confirm_sha = ?, confirmed = ?, head_sha = ?, tree_sha = ?, ref_sha = ?, pr_head_sha = ?, matched_run_id = ?,
		matched_seq = ?, matched_commit = ?, next_attempt_at = ?, detail = ?, finalized_at = ?
		WHERE run_id = ? AND seq = ? AND state = 'pending' AND generation = ?`,
		t.State, t.Result, t.Kind, saved, t.ConfirmSHA, t.Confirmed, t.HeadSHA, t.TreeSHA, t.RefSHA, t.PRHeadSHA,
		t.MatchedRunID, t.MatchedSeq, t.MatchedCommit, next, truncateBytes(t.Detail, 300), finalized, t.RunID, t.Seq, t.Generation)
	if err != nil {
		return false, err
	}
	n, err := res.RowsAffected()
	if err != nil || n == 0 {
		return false, err
	}
	t.Generation = saved
	return true, nil
}

// insertChainChecksTx records the rule evaluations of the transition being committed.
func insertChainChecksTx(ctx context.Context, conn *sql.Conn, runID string, seq int, decision ChainDecision, checks []ChainConvergenceCheck, nowStr string) error {
	for _, c := range checks {
		c.Action = ChainActionNone
		if c.Result == ChainCheckMatch {
			switch {
			case decision.Action == ChainActionStop && decision.StopReason == ChainStopNonConvergence:
				c.Action = ChainActionStopped
			case decision.Action == ChainActionStop:
				c.Action = ChainActionSuperseded
			default:
				c.Action = ChainActionRecorded
			}
		}
		evidence, err := json.Marshal(c.Evidence)
		if err != nil {
			return fmt.Errorf("encode convergence evidence: %w", err)
		}
		if _, err := conn.ExecContext(ctx, `INSERT INTO chain_convergence_checks
			(run_id, seq, rule, mode, result, action, observed, threshold, evidence_json, created_at)
			VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
			runID, seq, c.Rule, c.Mode, c.Result, c.Action, c.Observed, c.Threshold, string(evidence), nowStr); err != nil {
			return err
		}
	}
	return nil
}

// ListChainConvergenceChecks returns a run's rule evaluations in seq order.
func (s *Store) ListChainConvergenceChecks(ctx context.Context, runID string) ([]ChainConvergenceCheck, error) {
	rows, err := s.readDB.QueryContext(ctx, `SELECT seq, rule, mode, result, action, observed, threshold, evidence_json, created_at
		FROM chain_convergence_checks WHERE run_id = ? ORDER BY seq, rule`, runID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []ChainConvergenceCheck
	for rows.Next() {
		var (
			c                 ChainConvergenceCheck
			evidence, created string
		)
		if err := rows.Scan(&c.Seq, &c.Rule, &c.Mode, &c.Result, &c.Action, &c.Observed, &c.Threshold, &evidence, &created); err != nil {
			return nil, err
		}
		if err := json.Unmarshal([]byte(evidence), &c.Evidence); err != nil {
			return nil, fmt.Errorf("decode convergence evidence: %w", err)
		}
		if c.CreatedAt, err = parseTime(created); err != nil {
			return nil, err
		}
		out = append(out, c)
	}
	return out, rows.Err()
}

// chainNonConvergence is the round_limit of a non_convergence stop.
func chainNonConvergence(ctx context.Context, q queryRower, snap *ChainSnapshot) (*ChainRoundLimit, error) {
	r, step := snap.Run, snap.Step
	out := &ChainRoundLimit{
		RunID: r.ID, Cause: ChainStopNonConvergence, Seq: r.CurrentSeq, MaxRounds: r.MaxRounds,
		FinalVerdict: "unknown", FindingsStatus: "unknown", ShowCommand: "quota-fleet chain show " + r.ID,
		ResumeCommand: "quota-fleet chain resume " + r.ID + " --request-id <新しい一意キー>",
	}
	if step == nil {
		return out, nil
	}
	out.Step = step.Step
	if step.JobID != nil {
		out.JobID = *step.JobID
	}
	entry := ChainStepFix
	if step.Step == ChainStepFix {
		entry = ChainStepReview
	}
	out.ResumeGuidance = "方針を決め、必要なら人が修正を push してから resume してください。既定の開始工程は " + entry +
		" です。Issue の範囲を変える場合は新しい trial を登録します。打ち切る場合は追加操作は不要です（必要なら Draft PR を閉じます）。"

	var (
		c        ChainConvergenceLimit
		evidence string
	)
	err := q.QueryRowContext(ctx, `SELECT rule, observed, threshold, evidence_json FROM chain_convergence_checks
		WHERE run_id = ? AND seq = ? AND action = 'stopped'`, r.ID, r.CurrentSeq).Scan(&c.Rule, &c.Observed, &c.Threshold, &evidence)
	switch {
	case errors.Is(err, sql.ErrNoRows):
	case err != nil:
		return nil, err
	default:
		if err := json.Unmarshal([]byte(evidence), &c.ChainConvergenceEvidence); err != nil {
			return nil, fmt.Errorf("decode convergence evidence: %w", err)
		}
		out.Convergence = &c
	}

	if step.Step == ChainStepFix {
		out.FixRound = step.Round
		if t := snap.FixTree; t != nil {
			out.FixHeadSHA = t.HeadSHA
		}
		p := snap.PrevReview
		if p == nil {
			return out, nil
		}
		out.ReviewRunID, out.ReviewSeq, out.ReviewJobID = p.RunID, p.Seq, p.JobID
		if err := out.setReviewReport(ctx, q, r.ID, p); err != nil {
			return nil, err
		}
		if p.Status == ChainArtifactCaptured && p.RawSHA256 != "" && p.EffectiveVerdict() == ChainBranchChangesNeeded && matchesPublishTarget(snap, p) {
			out.setVerdict(p)
			if err := out.setRejection(ctx, q, p); err != nil {
				return nil, err
			}
		}
		return out, nil
	}
	out.RoundsCompleted = step.Round
	a := snap.Artifact
	if a == nil || a.Status != ChainArtifactCaptured || a.RunID != r.ID || a.Seq != step.Seq || a.JobID != out.JobID {
		return out, nil
	}
	if err := out.setReviewReport(ctx, q, r.ID, a); err != nil {
		return nil, err
	}
	if a.RawSHA256 != "" && a.EffectiveVerdict() == ChainBranchChangesNeeded && matchesPublishTarget(snap, a) {
		out.setVerdict(a)
	}
	return out, nil
}

func init() {
	// finding_ids_json holds validated IDs only (r<round>-<number>).
	registerInspectColumns("chain_artifacts", map[string]string{
		"default": "finding_ids_json",
	})
	registerInspectColumns("chain_fix_trees", map[string]string{
		"default": "run_id seq job_id state result kind generation confirm_sha confirmed head_sha tree_sha ref_sha " +
			"pr_head_sha matched_run_id matched_seq matched_commit done_seen_at attempts next_attempt_at finalized_at",
		"notes": "detail",
	})
	// The evidence quotes review findings.
	registerInspectColumns("chain_convergence_checks", map[string]string{
		"default":    "run_id seq rule mode result action observed threshold created_at",
		"evaluation": "evidence_json",
	})
}

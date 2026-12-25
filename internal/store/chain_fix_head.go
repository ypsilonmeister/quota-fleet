package store

import (
	"context"
	"database/sql"
	"errors"
	"time"
)

// Head of a chain fix step (Issue #172). The Driver observes it, settles it once in
// chain_fix_heads and the branch function reads only the settled row.

const (
	ChainFixOutcomeNoChange = "no_change"

	ChainFixHeadPending = "pending"
	ChainFixHeadFinal   = "final"

	ChainFixHeadStateHead   = "state_head"
	ChainFixHeadGitHub      = "github"
	ChainFixHeadUnavailable = "unavailable"

	ChainFixChanged   = "changed"
	ChainFixUnchanged = "unchanged"
)

// ChainFixHead is a row of chain_fix_heads.
type ChainFixHead struct {
	RunID  string
	Seq    int
	JobID  int64
	State  string
	Source string
	// Result is "changed" or "unchanged"; empty when the head was not observed.
	Result         string
	ComparedCommit string
	HeadSHA        string
	RefSHA         string
	PRHeadSHA      string
	// DoneSeenAt is when the Driver first saw the fix job done.
	DoneSeenAt      time.Time
	Attempts        int
	NextAttemptAt   *time.Time
	LastObservedSHA string
	Detail          string
	FinalizedAt     *time.Time
}

const chainFixNoChangeSchema = `
CREATE TABLE IF NOT EXISTS chain_fix_heads (
    run_id TEXT NOT NULL,
    seq INTEGER NOT NULL,
    job_id INTEGER NOT NULL,
    state TEXT NOT NULL CHECK(state IN ('pending','final')),
    source TEXT NOT NULL DEFAULT '',
    result TEXT NOT NULL DEFAULT '',
    compared_commit TEXT NOT NULL DEFAULT '',
    head_sha TEXT NOT NULL DEFAULT '',
    ref_sha TEXT NOT NULL DEFAULT '',
    pr_head_sha TEXT NOT NULL DEFAULT '',
    done_seen_at TEXT NOT NULL,
    attempts INTEGER NOT NULL DEFAULT 0,
    next_attempt_at TEXT NULL,
    last_observed_sha TEXT NOT NULL DEFAULT '',
    detail TEXT NOT NULL DEFAULT '',
    finalized_at TEXT NULL,
    PRIMARY KEY (run_id, seq)
);
CREATE TABLE IF NOT EXISTS chain_decision_resolutions (
    stopped_run_id TEXT PRIMARY KEY,
    resolved_by_run_id TEXT NOT NULL,
    checkpoint_run_id TEXT NOT NULL,
    recorded_at TEXT NOT NULL
);`

func migrateChainFixNoChange(ctx context.Context, db *sql.DB) error {
	if _, err := db.ExecContext(ctx, chainFixNoChangeSchema); err != nil {
		return err
	}
	var n int
	if err := db.QueryRowContext(ctx, `SELECT count(*) FROM pragma_table_info('chain_report_digests') WHERE name='fix_outcome'`).Scan(&n); err != nil {
		return err
	}
	if n > 0 {
		return nil
	}
	_, err := db.ExecContext(ctx, `ALTER TABLE chain_report_digests ADD COLUMN fix_outcome TEXT NOT NULL DEFAULT ''`)
	return err
}

func queryChainFixHead(ctx context.Context, q queryRower, runID string, seq int) (*ChainFixHead, error) {
	var (
		h               ChainFixHead
		doneSeen        string
		next, finalized sql.NullString
	)
	err := q.QueryRowContext(ctx, `SELECT run_id, seq, job_id, state, source, result, compared_commit, head_sha,
		ref_sha, pr_head_sha, done_seen_at, attempts, next_attempt_at, last_observed_sha, detail, finalized_at
		FROM chain_fix_heads WHERE run_id = ? AND seq = ?`, runID, seq).
		Scan(&h.RunID, &h.Seq, &h.JobID, &h.State, &h.Source, &h.Result, &h.ComparedCommit, &h.HeadSHA,
			&h.RefSHA, &h.PRHeadSHA, &doneSeen, &h.Attempts, &next, &h.LastObservedSHA, &h.Detail, &finalized)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ErrNotFound
	}
	if err != nil {
		return nil, err
	}
	if h.DoneSeenAt, err = parseTime(doneSeen); err != nil {
		return nil, err
	}
	for _, v := range []struct {
		raw sql.NullString
		dst **time.Time
	}{{next, &h.NextAttemptAt}, {finalized, &h.FinalizedAt}} {
		if v.raw.Valid {
			t, err := parseTime(v.raw.String)
			if err != nil {
				return nil, err
			}
			*v.dst = &t
		}
	}
	return &h, nil
}

// loadChainFixEvidence adds the settled head and the report's declaration of the current
// fix job to the snapshot.
func loadChainFixEvidence(ctx context.Context, q queryRower, snap *ChainSnapshot) error {
	step := snap.Step
	h, err := queryChainFixHead(ctx, q, step.RunID, step.Seq)
	switch {
	case errors.Is(err, ErrNotFound):
	case err != nil:
		return err
	case h.State == ChainFixHeadFinal && h.JobID == *step.JobID:
		snap.FixHead = h
	}
	err = q.QueryRowContext(ctx, `SELECT fix_outcome FROM chain_report_digests WHERE job_id = ? AND name = ? || '-fix.md'`,
		*step.JobID, step.Round).Scan(&snap.FixDeclared)
	if errors.Is(err, sql.ErrNoRows) {
		return nil
	}
	return err
}

// EnsureChainFixHead creates the pending row of a finished fix step, or returns the
// existing one unchanged.
func (s *Store) EnsureChainFixHead(ctx context.Context, runID string, seq int, jobID int64, compared string, now time.Time) (*ChainFixHead, error) {
	if _, err := s.writeDB.ExecContext(ctx, `INSERT INTO chain_fix_heads (run_id, seq, job_id, state, compared_commit, done_seen_at)
		VALUES (?, ?, ?, 'pending', ?, ?) ON CONFLICT(run_id, seq) DO NOTHING`,
		runID, seq, jobID, compared, formatTime(now)); err != nil {
		return nil, err
	}
	return s.GetChainFixHead(ctx, runID, seq)
}

// GetChainFixHead returns the row of a fix step, or ErrNotFound.
func (s *Store) GetChainFixHead(ctx context.Context, runID string, seq int) (*ChainFixHead, error) {
	return queryChainFixHead(ctx, s.readDB, runID, seq)
}

// SaveChainFixHead writes an observation of a pending row; h.State decides whether it
// stays pending. A final row never changes.
func (s *Store) SaveChainFixHead(ctx context.Context, h *ChainFixHead) error {
	var next, finalized any
	if h.NextAttemptAt != nil {
		next = formatTime(*h.NextAttemptAt)
	}
	if h.FinalizedAt != nil {
		finalized = formatTime(*h.FinalizedAt)
	}
	_, err := s.writeDB.ExecContext(ctx, `UPDATE chain_fix_heads SET state = ?, source = ?, result = ?, head_sha = ?,
		ref_sha = ?, pr_head_sha = ?, attempts = ?, next_attempt_at = ?, last_observed_sha = ?, detail = ?, finalized_at = ?
		WHERE run_id = ? AND seq = ? AND state = 'pending'`,
		h.State, h.Source, h.Result, h.HeadSHA, h.RefSHA, h.PRHeadSHA, h.Attempts, next, h.LastObservedSHA,
		truncateBytes(h.Detail, 300), finalized, h.RunID, h.Seq)
	return err
}

func init() {
	registerInspectColumns("chain_fix_heads", map[string]string{
		"default": "run_id seq job_id state source result compared_commit head_sha ref_sha pr_head_sha done_seen_at " +
			"attempts next_attempt_at last_observed_sha finalized_at",
		"notes": "detail",
	})
	registerInspectColumns("chain_decision_resolutions", map[string]string{
		"default": "stopped_run_id resolved_by_run_id checkpoint_run_id recorded_at",
	})
	registerInspectColumns("chain_report_digests", map[string]string{
		"default": "fix_outcome",
	})
}

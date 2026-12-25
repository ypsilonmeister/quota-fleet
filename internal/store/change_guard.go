package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"github.com/ypsilonmeister/quota-fleet/internal/changeguard"
)

// Persistence of the change guard (docs/28-change-guard.md, Issue #119).

const changeGuardSchemaSQL = `
CREATE TABLE IF NOT EXISTS job_change_guards (
    job_id INTEGER PRIMARY KEY REFERENCES jobs(id),
    guard_json TEXT NOT NULL,
    base_sha TEXT NOT NULL DEFAULT '',
    repo_root TEXT NOT NULL DEFAULT '',
    recorded_at TEXT NOT NULL DEFAULT ''
);
CREATE TABLE IF NOT EXISTS chain_change_bases (
    run_id TEXT PRIMARY KEY,
    base_sha TEXT NOT NULL,
    repo_root TEXT NOT NULL,
    source_job_id INTEGER NOT NULL DEFAULT 0,
    inherited_from_run_id TEXT NOT NULL DEFAULT '',
    recorded_at TEXT NOT NULL
);
CREATE TABLE IF NOT EXISTS change_guard_results (
    job_id INTEGER NOT NULL REFERENCES jobs(id),
    claim_token TEXT NOT NULL,
    passed INTEGER NOT NULL,
    evidence_json TEXT NOT NULL,
    checked_at TEXT NOT NULL,
    PRIMARY KEY (job_id, claim_token)
);
`

// ErrChangeGuardRequired rejects a completion without a pass of the current claim.
var ErrChangeGuardRequired = fmt.Errorf("%w: job has a change_guard without a pass of this claim", ErrConflict)

// ChangeBase is the commit and top directory the changes are compared from.
type ChangeBase struct {
	SHA  string `json:"base_sha"`
	Root string `json:"repo_root"`
}

// JobChangeGuard is the declaration of a job and, once fixed, its base: the job's own, or
// the run's for a chain job. Base is nil before the first launch.
type JobChangeGuard struct {
	Guard *changeguard.Guard
	Base  *ChangeBase
}

// ChangeGuardResult is one judgement, written together with the transition it decides.
type ChangeGuardResult struct {
	Passed   bool
	Evidence *changeguard.Evidence
}

// MatchChangeGuard is the idempotency rule for a resend.
func MatchChangeGuard(existing *changeguard.Guard, p CreateJobParams) error {
	if existing.Canonical() != p.ChangeGuard.Canonical() {
		return fmt.Errorf("%w: request_id %s is registered with a different change_guard", ErrConflict, p.RequestID)
	}
	return nil
}

func queryJobChangeGuard(ctx context.Context, q queryRower, jobID int64) (*JobChangeGuard, error) {
	var raw, sha, root, runID string
	err := q.QueryRowContext(ctx, `SELECT g.guard_json,
			coalesce(c.base_sha, g.base_sha), coalesce(c.repo_root, g.repo_root), coalesce(j.chain_run_id, '')
		FROM job_change_guards g JOIN jobs j ON j.id = g.job_id
		LEFT JOIN chain_change_bases c ON c.run_id = j.chain_run_id
		WHERE g.job_id = ?`, jobID).Scan(&raw, &sha, &root, &runID)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	guard, err := changeguard.Parse([]byte(raw))
	if err != nil {
		return nil, fmt.Errorf("stored change_guard of job %d: %w", jobID, err)
	}
	out := &JobChangeGuard{Guard: guard}
	if sha != "" {
		out.Base = &ChangeBase{SHA: sha, Root: root}
	}
	return out, nil
}

// GetJobChangeGuard returns the job's guard, or nil when it has none.
func (s *Store) GetJobChangeGuard(ctx context.Context, jobID int64) (*JobChangeGuard, error) {
	return queryJobChangeGuard(ctx, s.readDB, jobID)
}

func matchJobChangeGuard(ctx context.Context, q queryRower, jobID int64, p CreateJobParams) error {
	cur, err := queryJobChangeGuard(ctx, q, jobID)
	if err != nil {
		return err
	}
	if cur == nil {
		cur = &JobChangeGuard{}
	}
	return MatchChangeGuard(cur.Guard, p)
}

func insertJobChangeGuard(ctx context.Context, conn *sql.Conn, jobID int64, p CreateJobParams) error {
	if p.ChangeGuard == nil {
		return nil
	}
	// A programmatic caller is held to the rules of the API.
	raw := p.ChangeGuard.Canonical()
	if _, err := changeguard.Parse([]byte(raw)); err != nil {
		return fmt.Errorf("%w: %w", ErrInvalidInput, err)
	}
	_, err := conn.ExecContext(ctx, `INSERT INTO job_change_guards (job_id, guard_json) VALUES (?, ?)`, jobID, raw)
	return err
}

func requireOwnedClaim(ctx context.Context, conn *sql.Conn, jobID int64, claimToken string) error {
	var owned int
	if err := conn.QueryRowContext(ctx, `SELECT COUNT(*) FROM jobs WHERE id = ? AND status = 'claimed' AND claimed_by = ?`,
		jobID, claimToken).Scan(&owned); err != nil {
		return err
	}
	if owned == 0 {
		return classifyClaimedConflict(ctx, conn, jobID, claimToken)
	}
	return nil
}

// FixChangeBase saves the base of a claimed job's guard unless one is already saved, which
// is never overwritten.
func (s *Store) FixChangeBase(ctx context.Context, jobID int64, claimToken string, base ChangeBase) error {
	return s.withImmediateTx(ctx, func(conn *sql.Conn) error {
		if err := requireOwnedClaim(ctx, conn, jobID, claimToken); err != nil {
			return err
		}
		var runID string
		if err := conn.QueryRowContext(ctx, `SELECT coalesce(chain_run_id, '') FROM jobs WHERE id = ?`, jobID).Scan(&runID); err != nil {
			return err
		}
		now := formatTime(time.Now().UTC())
		if runID != "" {
			_, err := conn.ExecContext(ctx, `INSERT INTO chain_change_bases (run_id, base_sha, repo_root, source_job_id, recorded_at)
				VALUES (?, ?, ?, ?, ?) ON CONFLICT(run_id) DO NOTHING`, runID, base.SHA, base.Root, jobID, now)
			return err
		}
		_, err := conn.ExecContext(ctx, `UPDATE job_change_guards SET base_sha = ?, repo_root = ?, recorded_at = ?
			WHERE job_id = ? AND base_sha = ''`, base.SHA, base.Root, now, jobID)
		return err
	})
}

// GetChainChangeBase returns the base of a run, or nil.
func (s *Store) GetChainChangeBase(ctx context.Context, runID string) (*ChangeBase, error) {
	var b ChangeBase
	err := s.readDB.QueryRowContext(ctx, `SELECT base_sha, repo_root FROM chain_change_bases WHERE run_id = ?`, runID).Scan(&b.SHA, &b.Root)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return &b, nil
}

// inheritChangeBaseTx copies the base to a resumed run, so it is judged cumulatively.
func inheritChangeBaseTx(ctx context.Context, conn *sql.Conn, sourceRunID, runID, nowStr string) error {
	_, err := conn.ExecContext(ctx, `INSERT INTO chain_change_bases
			(run_id, base_sha, repo_root, source_job_id, inherited_from_run_id, recorded_at)
		SELECT ?, base_sha, repo_root, source_job_id, run_id, ? FROM chain_change_bases WHERE run_id = ?`,
		runID, nowStr, sourceRunID)
	return err
}

func upsertChangeGuardResultTx(ctx context.Context, conn *sql.Conn, jobID int64, claimToken string, r *ChangeGuardResult) error {
	if r == nil {
		return nil
	}
	if err := requireOwnedClaim(ctx, conn, jobID, claimToken); err != nil {
		return err
	}
	raw, err := json.Marshal(r.Evidence)
	if err != nil {
		return err
	}
	_, err = conn.ExecContext(ctx, `INSERT INTO change_guard_results (job_id, claim_token, passed, evidence_json, checked_at)
		VALUES (?, ?, ?, ?, ?)
		ON CONFLICT(job_id, claim_token) DO UPDATE SET passed = excluded.passed,
			evidence_json = excluded.evidence_json, checked_at = excluded.checked_at`,
		jobID, claimToken, r.Passed, string(raw), formatTime(time.Now().UTC()))
	return err
}

func requireChangeGuardPass(ctx context.Context, conn *sql.Conn, jobID int64, claimToken string) error {
	var missing bool
	err := conn.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM job_change_guards WHERE job_id = ?)
		AND NOT EXISTS(SELECT 1 FROM change_guard_results WHERE job_id = ? AND claim_token = ? AND passed = 1)`,
		jobID, jobID, claimToken).Scan(&missing)
	if err != nil {
		return err
	}
	if missing {
		return ErrChangeGuardRequired
	}
	return nil
}

// LatestChangeGuardResult returns the newest judgement of a job, or nil.
func (s *Store) LatestChangeGuardResult(ctx context.Context, jobID int64) (passed bool, evidence json.RawMessage, err error) {
	var raw string
	err = s.readDB.QueryRowContext(ctx, `SELECT passed, evidence_json FROM change_guard_results
		WHERE job_id = ? ORDER BY rowid DESC LIMIT 1`, jobID).Scan(&passed, &raw)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil, nil
	}
	if err != nil {
		return false, nil, err
	}
	return passed, json.RawMessage(raw), nil
}

// CompleteGuarded is CompleteWithEvidence with the pass written in the same transaction.
func (s *Store) CompleteGuarded(ctx context.Context, jobID int64, claimToken, resultText string, artifact *ChainArtifact,
	reports []ChainReportDigest, predicted *ChainPredictedPaths, guard *ChangeGuardResult) (*CompleteResult, error) {
	if guard == nil {
		return s.CompleteWithEvidence(ctx, jobID, claimToken, resultText, artifact, reports, predicted)
	}
	var out CompleteResult
	err := s.withJobTx(ctx, func(conn *sql.Conn, changes *[]statusChange) error {
		if err := upsertChangeGuardResultTx(ctx, conn, jobID, claimToken, guard); err != nil {
			return err
		}
		var extra func(*sql.Conn) error
		if artifact != nil || len(reports) > 0 || predicted != nil {
			extra = func(conn *sql.Conn) error { return insertEvidenceTx(ctx, conn, jobID, artifact, reports, predicted) }
		}
		return s.completeTx(ctx, conn, changes, jobID, claimToken, resultText, extra, &out)
	})
	if err != nil {
		return nil, err
	}
	return &out, nil
}

// FailChangeGuard records the failed judgement and fails the claim. It is never requeued
// as a rate limit.
func (s *Store) FailChangeGuard(ctx context.Context, jobID int64, claimToken, reason, resultText string,
	guard *ChangeGuardResult) (*FailResult, error) {
	var out *FailResult
	err := s.withJobTx(ctx, func(conn *sql.Conn, changes *[]statusChange) error {
		if err := upsertChangeGuardResultTx(ctx, conn, jobID, claimToken, guard); err != nil {
			return err
		}
		var err error
		out, err = s.failClaimedTx(ctx, conn, changes, jobID, claimToken, reason, resultText, "", time.Now().UTC(), nil)
		return err
	})
	if err != nil {
		return nil, err
	}
	return out, nil
}

func init() {
	registerInspectColumns("job_change_guards", map[string]string{
		"never": "job_id guard_json base_sha repo_root recorded_at",
	})
	registerInspectColumns("chain_change_bases", map[string]string{
		"never": "run_id base_sha repo_root source_job_id inherited_from_run_id recorded_at",
	})
	registerInspectColumns("change_guard_results", map[string]string{
		"never": "job_id claim_token passed evidence_json checked_at",
	})
}

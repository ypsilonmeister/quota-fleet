package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"slices"
	"time"

	"github.com/ypsilonmeister/quota-fleet/internal/reviewoutcome"
)

// Review outcomes (docs/29, Issue #111). Only observed facts are stored; the
// classification is computed when read.
const reviewOutcomeSchemaSQL = `
CREATE TABLE IF NOT EXISTS pr_outcomes (
    repo_id TEXT NOT NULL,
    pr INTEGER NOT NULL,
    repo TEXT NOT NULL,
    state TEXT NOT NULL DEFAULT 'unobserved'
      CHECK(state IN ('unobserved','open','merged','closed')),
    head_sha TEXT NOT NULL DEFAULT '',
    decided_at TEXT NULL,
    observed_at TEXT NULL,
    next_check_at TEXT NULL,
    failures INTEGER NOT NULL DEFAULT 0,
    last_error TEXT NOT NULL DEFAULT '',
    PRIMARY KEY (repo_id, pr)
);
CREATE TABLE IF NOT EXISTS review_outcome_changes (
    job_id INTEGER PRIMARY KEY REFERENCES jobs(id),
    change_after TEXT NOT NULL
      CHECK(change_after IN ('none','sync_only','changed','unknown'))
);`

// PROutcome is a row of pr_outcomes.
type PROutcome struct {
	RepoID      string
	PR          int
	Repo        string
	State       string
	HeadSHA     string
	DecidedAt   *time.Time
	ObservedAt  *time.Time
	NextCheckAt *time.Time
	Failures    int
	LastError   string
	// LastReviewAt is the newest review verdict on the pull request (ListDuePROutcomes).
	LastReviewAt time.Time
}

// reviewArtifactsFrom selects the captured review verdicts that name a pull request.
const reviewArtifactsFrom = `
	FROM chain_artifacts a
	JOIN chain_runs r ON r.id = a.run_id
	JOIN chain_steps s ON s.run_id = a.run_id AND s.seq = a.seq AND s.step = 'review'
	JOIN jobs j ON j.id = a.job_id`

const reviewArtifactsWhere = ` a.status = 'captured' AND a.repo <> '' AND a.pr > 0
	AND r.publish_repo_id <> '' AND a.verdict IN ('ok_to_merge','changes_needed')`

// SyncPROutcomeCandidates registers reviewed pull requests that are not tracked yet and
// schedules a finished closed one again when it got a newer verdict.
func (s *Store) SyncPROutcomeCandidates(ctx context.Context, now time.Time) error {
	return s.withImmediateTx(ctx, func(conn *sql.Conn) error {
		if _, err := conn.ExecContext(ctx, `
			INSERT OR IGNORE INTO pr_outcomes (repo_id, pr, repo, next_check_at)
			SELECT r.publish_repo_id, a.pr, a.repo, ?`+reviewArtifactsFrom+`
			WHERE`+reviewArtifactsWhere, formatTime(now)); err != nil {
			return fmt.Errorf("register pull requests: %w", err)
		}
		// Times are compared after parsing: RFC3339Nano strings do not sort by time.
		rows, err := conn.QueryContext(ctx, `
			SELECT o.repo_id, o.pr, o.observed_at, a.captured_at`+reviewArtifactsFrom+`
			JOIN pr_outcomes o ON o.repo_id = r.publish_repo_id AND o.pr = a.pr
			WHERE o.state = 'closed' AND o.next_check_at IS NULL AND`+reviewArtifactsWhere)
		if err != nil {
			return fmt.Errorf("list finished pull requests: %w", err)
		}
		type key struct {
			repoID string
			pr     int
		}
		again := map[key]bool{}
		for rows.Next() {
			var k key
			var observed sql.NullString
			var captured string
			if err := rows.Scan(&k.repoID, &k.pr, &observed, &captured); err != nil {
				rows.Close()
				return err
			}
			seenAt, err1 := parseTime(observed.String)
			capturedAt, err2 := parseTime(captured)
			if err1 == nil && err2 == nil && capturedAt.After(seenAt) {
				again[k] = true
			}
		}
		if err := errors.Join(rows.Err(), rows.Close()); err != nil {
			return err
		}
		for k := range again {
			if _, err := conn.ExecContext(ctx, `UPDATE pr_outcomes SET next_check_at = ? WHERE repo_id = ? AND pr = ?`,
				formatTime(now), k.repoID, k.pr); err != nil {
				return err
			}
		}
		return nil
	})
}

const prOutcomeColumns = `o.repo_id, o.pr, o.repo, o.state, o.head_sha, o.decided_at, o.observed_at, o.next_check_at, o.failures, o.last_error`

func scanPROutcome(row rowScanner) (*PROutcome, error) {
	var o PROutcome
	var decided, observed, next sql.NullString
	if err := row.Scan(&o.RepoID, &o.PR, &o.Repo, &o.State, &o.HeadSHA, &decided, &observed, &next, &o.Failures, &o.LastError); err != nil {
		return nil, err
	}
	for _, f := range []struct {
		in  sql.NullString
		out **time.Time
	}{{decided, &o.DecidedAt}, {observed, &o.ObservedAt}, {next, &o.NextCheckAt}} {
		if !f.in.Valid {
			continue
		}
		t, err := parseTime(f.in.String)
		if err != nil {
			return nil, fmt.Errorf("parse pull request outcome time: %w", err)
		}
		*f.out = &t
	}
	return &o, nil
}

// ListDuePROutcomes returns up to limit pull requests whose check is due, oldest first.
func (s *Store) ListDuePROutcomes(ctx context.Context, now time.Time, limit int) ([]*PROutcome, error) {
	rows, err := s.readDB.QueryContext(ctx, `SELECT `+prOutcomeColumns+` FROM pr_outcomes o WHERE o.next_check_at IS NOT NULL`)
	if err != nil {
		return nil, fmt.Errorf("list due pull requests: %w", err)
	}
	var due []*PROutcome
	for rows.Next() {
		o, err := scanPROutcome(rows)
		if err != nil {
			rows.Close()
			return nil, err
		}
		if !o.NextCheckAt.After(now) {
			due = append(due, o)
		}
	}
	if err := errors.Join(rows.Err(), rows.Close()); err != nil {
		return nil, fmt.Errorf("list due pull requests: %w", err)
	}
	slices.SortStableFunc(due, func(a, b *PROutcome) int { return a.NextCheckAt.Compare(*b.NextCheckAt) })
	due = due[:min(len(due), limit)]
	for _, o := range due {
		times, err := s.readDB.QueryContext(ctx, `SELECT a.captured_at`+reviewArtifactsFrom+`
			WHERE r.publish_repo_id = ? AND a.pr = ? AND`+reviewArtifactsWhere, o.RepoID, o.PR)
		if err != nil {
			return nil, fmt.Errorf("list review times: %w", err)
		}
		for times.Next() {
			var raw string
			if err := times.Scan(&raw); err != nil {
				times.Close()
				return nil, err
			}
			if t, err := parseTime(raw); err == nil && t.After(o.LastReviewAt) {
				o.LastReviewAt = t
			}
		}
		if err := errors.Join(times.Err(), times.Close()); err != nil {
			return nil, err
		}
	}
	return due, nil
}

func nullableTime(t *time.Time) any {
	if t == nil {
		return nil
	}
	return formatTime(*t)
}

// SavePRObservation writes a successful read of a pull request together with the
// change_after of every review verdict on it. merged is final and never overwritten.
func (s *Store) SavePRObservation(ctx context.Context, o PROutcome, changeAfter func(reviewedCommit string) string) error {
	return s.withImmediateTx(ctx, func(conn *sql.Conn) error {
		res, err := conn.ExecContext(ctx, `
			UPDATE pr_outcomes SET state = ?, head_sha = ?, decided_at = ?, observed_at = ?, next_check_at = ?,
				failures = 0, last_error = ''
			WHERE repo_id = ? AND pr = ? AND state <> 'merged'`,
			o.State, o.HeadSHA, nullableTime(o.DecidedAt), nullableTime(o.ObservedAt), nullableTime(o.NextCheckAt), o.RepoID, o.PR)
		if err != nil {
			return fmt.Errorf("save pull request outcome: %w", err)
		}
		if n, err := res.RowsAffected(); err != nil || n == 0 {
			return err
		}
		rows, err := conn.QueryContext(ctx, `SELECT a.job_id, a.reviewed_commit`+reviewArtifactsFrom+`
			WHERE r.publish_repo_id = ? AND a.pr = ? AND`+reviewArtifactsWhere, o.RepoID, o.PR)
		if err != nil {
			return fmt.Errorf("list reviews of pull request: %w", err)
		}
		reviewed := map[int64]string{}
		for rows.Next() {
			var id int64
			var commit string
			if err := rows.Scan(&id, &commit); err != nil {
				rows.Close()
				return err
			}
			reviewed[id] = commit
		}
		if err := errors.Join(rows.Err(), rows.Close()); err != nil {
			return err
		}
		for id, commit := range reviewed {
			if _, err := conn.ExecContext(ctx, `
				INSERT INTO review_outcome_changes (job_id, change_after) VALUES (?, ?)
				ON CONFLICT(job_id) DO UPDATE SET change_after = excluded.change_after`, id, changeAfter(commit)); err != nil {
				return fmt.Errorf("save change_after: %w", err)
			}
		}
		return nil
	})
}

// SavePRCheckFailure records a failed read. The observed state is kept.
func (s *Store) SavePRCheckFailure(ctx context.Context, repoID string, pr int, code string, next time.Time) error {
	return s.withImmediateTx(ctx, func(conn *sql.Conn) error {
		_, err := conn.ExecContext(ctx, `
			UPDATE pr_outcomes SET failures = failures + 1, last_error = ?, next_check_at = ?
			WHERE repo_id = ? AND pr = ? AND state <> 'merged'`, code, formatTime(next), repoID, pr)
		return err
	})
}

// GetChainPROutcome returns the tracked pull request of a run, or ErrNotFound.
func (s *Store) GetChainPROutcome(ctx context.Context, runID string) (*PROutcome, error) {
	o, err := scanPROutcome(s.readDB.QueryRowContext(ctx, `
		SELECT `+prOutcomeColumns+` FROM pr_outcomes o
		JOIN chain_runs r ON r.publish_repo_id = o.repo_id
		WHERE r.id = ? AND o.pr IN (
			SELECT pr FROM chain_artifacts WHERE run_id = ? AND pr > 0
			UNION SELECT pr FROM chain_publish_targets WHERE run_id = ? AND pr > 0)
		ORDER BY o.pr DESC LIMIT 1`, runID, runID, runID))
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ErrNotFound
	}
	return o, err
}

// ReviewOutcomeInputs reads the verdicts and Decision 1 records to aggregate, from one
// snapshot.
func (s *Store) ReviewOutcomeInputs(ctx context.Context) ([]reviewoutcome.Review, []reviewoutcome.Decision, error) {
	tx, err := s.readDB.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return nil, nil, err
	}
	defer tx.Rollback()

	rows, err := tx.QueryContext(ctx, `
		SELECT a.job_id, a.run_id, s.round, r.publish_repo_id, a.repo, a.pr, a.verdict, a.reviewed_commit,
			a.captured_at, j.agent, COALESCE(NULLIF(j.launched_model, ''), j.model),
			COALESCE(NULLIF(p.launched_model, ''), p.model, ''),
			COALESCE(o.state, 'unobserved'), COALESCE(o.head_sha, ''), o.decided_at,
			COALESCE(c.change_after, 'unknown'), COALESCE(o.failures, 0)`+reviewArtifactsFrom+`
		LEFT JOIN chain_steps ps ON ps.run_id = a.run_id AND ps.seq = a.seq - 1 AND ps.step IN ('implement','fix','resolve')
		LEFT JOIN jobs p ON p.id = ps.job_id
		LEFT JOIN pr_outcomes o ON o.repo_id = r.publish_repo_id AND o.pr = a.pr
		LEFT JOIN review_outcome_changes c ON c.job_id = a.job_id
		WHERE`+reviewArtifactsWhere)
	if err != nil {
		return nil, nil, fmt.Errorf("list review outcomes: %w", err)
	}
	defer rows.Close()
	var reviews []reviewoutcome.Review
	for rows.Next() {
		var r reviewoutcome.Review
		var captured string
		var decided sql.NullString
		if err := rows.Scan(&r.JobID, &r.RunID, &r.Round, &r.RepoID, &r.Repo, &r.PR, &r.Verdict, &r.ReviewedCommit,
			&captured, &r.Agent, &r.Model, &r.PrevModel, &r.State, &r.HeadSHA, &decided, &r.ChangeAfter, &r.Failures); err != nil {
			return nil, nil, fmt.Errorf("scan review outcome: %w", err)
		}
		if r.CapturedAt, err = parseTime(captured); err != nil {
			return nil, nil, fmt.Errorf("parse captured_at: %w", err)
		}
		if decided.Valid {
			t, err := parseTime(decided.String)
			if err != nil {
				return nil, nil, fmt.Errorf("parse decided_at: %w", err)
			}
			r.DecidedAt = &t
		}
		reviews = append(reviews, r)
	}
	if err := rows.Err(); err != nil {
		return nil, nil, fmt.Errorf("list review outcomes: %w", err)
	}

	drows, err := tx.QueryContext(ctx, `
		SELECT id, review_job_id, created_at, verdict, score, model FROM decision_log
		WHERE review_job_id IN (SELECT job_id FROM chain_artifacts WHERE repo <> '')`)
	if err != nil {
		return nil, nil, fmt.Errorf("list decisions: %w", err)
	}
	defer drows.Close()
	var decisions []reviewoutcome.Decision
	for drows.Next() {
		var d reviewoutcome.Decision
		var created string
		if err := drows.Scan(&d.ID, &d.ReviewJobID, &created, &d.Verdict, &d.Score, &d.Model); err != nil {
			return nil, nil, fmt.Errorf("scan decision: %w", err)
		}
		if d.CreatedAt, err = parseTime(created); err != nil {
			return nil, nil, fmt.Errorf("parse decision created_at: %w", err)
		}
		decisions = append(decisions, d)
	}
	if err := drows.Err(); err != nil {
		return nil, nil, fmt.Errorf("list decisions: %w", err)
	}
	return reviews, decisions, nil
}

func init() {
	registerInspectColumns("pr_outcomes", map[string]string{
		"default": "pr repo state head_sha decided_at observed_at next_check_at failures last_error",
		"never":   "repo_id",
	})
	registerInspectColumns("review_outcome_changes", map[string]string{
		"default": "job_id change_after",
	})
}

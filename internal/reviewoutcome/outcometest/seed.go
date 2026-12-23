// Package outcometest inserts review verdicts straight into a test database, without
// running a chain.
package outcometest

import (
	"database/sql"
	"fmt"
	"testing"
	"time"

	_ "modernc.org/sqlite"
)

// Review describes one captured review verdict and the step before it.
type Review struct {
	JobID          int64
	RunID          string
	Repo           string
	RepoID         string
	PR             int
	Verdict        string
	ReviewedCommit string
	CapturedAt     time.Time
	Agent          string
	Model          string
	// PrevModel, when set, adds an implement step (job JobID+1000000) before the review.
	PrevModel string
}

// DB opens the database of an already migrated store.
func DB(t testing.TB, path string) *sql.DB {
	t.Helper()
	db, err := sql.Open("sqlite", path+"?_pragma=busy_timeout(5000)")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	return db
}

// Exec runs one statement and fails the test on error.
func Exec(t testing.TB, db *sql.DB, query string, args ...any) {
	t.Helper()
	if _, err := db.Exec(query, args...); err != nil {
		t.Fatalf("%s: %v", query, err)
	}
}

func job(t testing.TB, db *sql.DB, id int64, agent, model string, at time.Time) {
	t.Helper()
	stamp := at.UTC().Format(time.RFC3339Nano)
	Exec(t, db, `INSERT INTO jobs (id, request_id, title, status, agent, model, created_at, updated_at)
		VALUES (?, ?, 'seed', 'done', ?, ?, ?, ?)`, id, fmt.Sprintf("seed-%d", id), agent, model, stamp, stamp)
}

// Seed inserts r, creating its run when needed. Each run holds one review.
func Seed(t testing.TB, db *sql.DB, r Review) {
	t.Helper()
	if r.RunID == "" {
		r.RunID = fmt.Sprintf("run-%d", r.JobID)
	}
	if r.Repo == "" {
		r.Repo, r.RepoID = "o/r", "R_1"
	}
	stamp := r.CapturedAt.UTC().Format(time.RFC3339Nano)
	Exec(t, db, `INSERT OR IGNORE INTO chain_runs (id, request_id, owner, title, definition_json, definition_hash,
		definition_version, status, current_seq, revision, round, max_rounds, max_steps, created_at, updated_at, publish_repo_id)
		VALUES (?, ?, 'o', 't', '{}', 'h', 2, 'completed', 2, 1, 1, 3, 9, ?, ?, ?)`, r.RunID, "req-"+r.RunID, stamp, stamp, r.RepoID)
	job(t, db, r.JobID, r.Agent, r.Model, r.CapturedAt)
	if r.PrevModel != "" {
		job(t, db, r.JobID+1000000, "claude", r.PrevModel, r.CapturedAt)
		Exec(t, db, `INSERT INTO chain_steps (run_id, seq, step, round, request_id, job_id, created_at)
			VALUES (?, 1, 'implement', 1, ?, ?, ?)`, r.RunID, r.RunID+"-1", r.JobID+1000000, stamp)
	}
	Exec(t, db, `INSERT INTO chain_steps (run_id, seq, step, round, request_id, job_id, created_at)
		VALUES (?, 2, 'review', 1, ?, ?, ?)`, r.RunID, r.RunID+"-2", r.JobID, stamp)
	Exec(t, db, `INSERT INTO chain_artifacts (job_id, run_id, seq, status, verdict, reviewed_commit, captured_at, repo, pr)
		VALUES (?, ?, 2, 'captured', ?, ?, ?, ?, ?)`, r.JobID, r.RunID, r.Verdict, r.ReviewedCommit, stamp, r.Repo, r.PR)
}

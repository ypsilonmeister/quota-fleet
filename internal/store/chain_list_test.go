package store

import (
	"context"
	"database/sql"
	"fmt"
	"path/filepath"
	"testing"

	"github.com/ypsilonmeister/quota-fleet/internal/config"
)

type observedChainListQueries struct {
	tx           *sql.Tx
	count        int
	beforeSecond func()
}

func (db *observedChainListQueries) QueryContext(ctx context.Context, query string, args ...any) (*sql.Rows, error) {
	db.count++
	if db.count == 2 && db.beforeSecond != nil {
		db.beforeSecond()
	}
	return db.tx.QueryContext(ctx, query, args...)
}

func TestChainCurrentStepsUseBoundedSnapshotQueries(t *testing.T) {
	ctx := context.Background()
	st, err := Open(ctx, filepath.Join(t.TempDir(), "fleet.db"), Options{
		Config: &config.Config{Hosts: map[string]config.HostConfig{"h": {}}},
	})
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	exec := func(query string, args ...any) {
		t.Helper()
		if _, err := st.writeDB.ExecContext(ctx, query, args...); err != nil {
			t.Fatal(err)
		}
	}
	const ts = "2026-12-04T09:00:00Z"
	for i := range MaxListLimit {
		id := fmt.Sprintf("run-%03d", i)
		exec(`INSERT INTO chain_runs
			(id, request_id, owner, title, definition_json, definition_hash, definition_version, status, current_seq,
			 revision, round, max_rounds, max_steps, created_at, updated_at)
			 VALUES (?, ?, 'owner', 'test', '{}', 'hash', 2, 'running', 1, 1, 0, 3, 7, ?, ?)`, id, id, ts, ts)
		exec(`INSERT INTO jobs (request_id, title, status, host, created_at, updated_at)
			VALUES (?, 'test', 'queued', 'h', ?, ?)`, id, ts, ts)
		exec(`INSERT INTO held_jobs (id, request_id, status, pool, payload_json, created_at, updated_at)
			VALUES (?, ?, 'released', 'p', '{}', ?, ?)`, id, id, ts, ts)
		exec(`INSERT INTO chain_steps (run_id, seq, step, round, request_id, job_id, held_id, created_at)
			VALUES (?, 1, 'review', 0, ?, (SELECT id FROM jobs WHERE request_id=?), ?, ?)`, id, id, id, id, ts)
		exec(`INSERT INTO chain_artifacts (job_id, run_id, seq, status, captured_at)
			SELECT id, ?, 1, 'captured', ? FROM jobs WHERE request_id=?`, id, ts, id)
	}

	read := func(limit int, beforeSecond func()) (*ListChainRunsPage, int) {
		t.Helper()
		tx, err := st.readDB.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
		if err != nil {
			t.Fatal(err)
		}
		defer tx.Rollback()
		db := &observedChainListQueries{tx: tx, beforeSecond: beforeSecond}
		page, err := st.listChainRunsWithCurrentSteps(ctx, db, ListChainRunsFilter{Limit: limit, IncludeCurrentStep: true})
		if err != nil {
			t.Fatal(err)
		}
		return page, db.count
	}
	one, singleQueries := read(1, nil)
	full, fullQueries := read(MaxListLimit, nil)
	if len(full.Runs) != MaxListLimit || fullQueries != singleQueries || fullQueries != 8 {
		t.Fatalf("page size %d, SELECTs for one %d, SELECTs for full page %d", len(full.Runs), singleQueries, fullQueries)
	}
	for _, run := range full.Runs {
		view := full.CurrentSteps[run.ID]
		if view == nil || view.Step.Seq != run.CurrentSeq || view.Step.JobID == nil || view.Step.HeldID == "" ||
			view.JobStatus != StatusQueued || view.HeldStatus != HeldStatusReleased || view.Artifact == nil || view.HostGate == nil {
			t.Fatalf("incomplete step for %s: %+v", run.ID, view)
		}
	}
	id := one.Runs[0].ID
	old, _ := read(1, func() {
		exec("UPDATE chain_runs SET current_seq=2 WHERE id=?", id)
		exec("UPDATE jobs SET status='done' WHERE request_id=?", id)
		exec(`INSERT INTO chain_steps (run_id, seq, step, round, request_id, created_at, kind)
			VALUES (?, 2, 'publish', 0, 'publish-step', ?, 'gh_pr_ready')`, id, ts)
		exec(`INSERT INTO chain_publish (run_id, seq, repo, repo_id, pr, review_seq, verdict_hash, expected_sha, state, observed_draft)
			VALUES (?, 2, 'owner/repo', 'repo-id', 1, 1, 'hash', 'sha', 'completed', 0)`, id)
	})
	if view := old.CurrentSteps[id]; old.Runs[0].CurrentSeq != 1 || view.Step.Seq != 1 || view.JobStatus != StatusQueued {
		t.Fatalf("old snapshot mixed with new state: %+v", view)
	}
	newPage, _ := read(1, nil)
	view := newPage.CurrentSteps[id]
	if newPage.Runs[0].CurrentSeq != 2 || view.Step.Seq != 2 || view.Publish == nil ||
		view.Publish.ObservedDraft == nil || *view.Publish.ObservedDraft {
		t.Fatalf("new snapshot missing publish state: %+v", view)
	}
}

package store

import (
	"context"
	"database/sql"
	"path/filepath"
	"strings"
	"testing"
)

func TestChainDesignMigrationKeepsPendingPublish(t *testing.T) {
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "fleet.db")
	db, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatal(err)
	}
	// Build the pre-design schema with a pending v2 publish referencing a step.
	legacyDDL := strings.Replace(chainStepsDDL, "'design','design_review',", "", 1)
	_, err = db.Exec("CREATE TABLE jobs(id INTEGER PRIMARY KEY); CREATE TABLE held_jobs(id TEXT PRIMARY KEY);" +
		strings.Replace(chainSchemaSQL, chainStepsDDL, legacyDDL, 1) + publishSchema + `
		INSERT INTO chain_runs(id, request_id, owner, title, definition_json, definition_hash, definition_version,
			status, current_seq, revision, round, max_rounds, max_steps, created_at, updated_at)
		VALUES ('r', 'request', 'owner', 'title', '{}', 'hash', 2, 'running', 3, 3, 1, 1, 3,
			'2026-12-01T00:00:00Z', '2026-12-01T00:00:00Z');
		INSERT INTO chain_steps(run_id, seq, step, kind, round, request_id, decided_from_seq, decided_branch, created_at)
		VALUES ('r', 3, 'publish', 'gh_pr_ready', 1, 'chain:r:3', 2, 'ok_to_merge', '2026-12-01T00:00:00Z');
		INSERT INTO chain_publish(run_id, seq, repo, repo_id, pr, review_seq, verdict_hash, expected_sha, state)
		VALUES ('r', 3, 'owner/repo', 'node', 17, 2, 'hash', 'sha', 'pending');
		PRAGMA foreign_keys = ON;`)
	defer db.Close()
	if err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 2; i++ {
		if err := migrateChainDesignSteps(ctx, db); err != nil {
			t.Fatal(err)
		}
	}
	step, err := queryChainStep(ctx, db, "r", 3)
	if err != nil || step.Kind != ChainKindPublish || step.DecidedBranch != ChainBranchOKToMerge {
		t.Fatalf("publish step lost during migration: %+v, %v", step, err)
	}
	publish, err := queryChainPublish(ctx, db, "r", 3)
	if err != nil || publish.State != "pending" || publish.PR != 17 {
		t.Fatalf("publish state lost during migration: %+v, %v", publish, err)
	}
	if _, err := db.Exec("DELETE FROM chain_steps WHERE run_id='r' AND seq=3"); err == nil {
		t.Fatal("migration did not preserve foreign key enforcement")
	}
	if _, err := db.Exec(`INSERT INTO chain_steps(run_id, seq, step, round, request_id, created_at)
		VALUES ('r', 1, 'design', 0, 'chain:r:1', '2026-12-01T00:00:00Z'),
		       ('r', 2, 'design_review', 0, 'chain:r:2', '2026-12-01T00:00:00Z')`); err != nil {
		t.Fatal(err)
	}
}

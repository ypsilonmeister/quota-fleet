package store

import (
	"context"
	"slices"
	"testing"
	"time"
)

func TestPendingIntegrationPublishesOrdersByTimeAndProtectsWorktrees(t *testing.T) {
	ctx := context.Background()
	st := openTestStore(t)
	exec := func(query string, args ...any) {
		t.Helper()
		if _, err := st.writeDB.ExecContext(ctx, query, args...); err != nil {
			t.Fatal(err)
		}
	}
	const ts = "2026-12-04T09:00:00Z"
	// As text, "09:00:00.5Z" sorts before "09:00:00Z".
	for id, at := range map[string]string{"later": "2026-12-04T09:00:00.5Z", "earlier": ts, "old": "2026-10-01T00:00:00Z"} {
		exec(`INSERT INTO chain_runs (id, request_id, owner, title, definition_json, definition_hash, definition_version, status,
			current_seq, revision, round, max_rounds, max_steps, created_at, updated_at)
			VALUES (?, ?, 'owner', 'test', '{}', 'hash', 2, 'completed', 1, 1, 0, 3, 7, ?, ?)`, id, id, ts, ts)
		exec(`INSERT INTO chain_steps (run_id, seq, step, round, request_id, created_at, kind)
			VALUES (?, 1, 'publish', 0, ?, ?, 'gh_pr_ready')`, id, id, ts)
		exec(`INSERT INTO chain_publish (run_id, seq, repo, repo_id, pr, review_seq, verdict_hash, expected_sha, state, finished_at)
			VALUES (?, 1, 'o/r', 'node', 1, 1, 'h', 'sha', 'completed', ?)`, id, at)
	}
	since := time.Date(2026, 11, 4, 0, 0, 0, 0, time.UTC)
	for range 2 {
		got, err := st.PendingIntegrationPublishes(ctx, []string{"o/r"}, since)
		if err != nil {
			t.Fatal(err)
		}
		var ids []string
		for _, p := range got {
			ids = append(ids, p.RunID)
		}
		if !slices.Equal(ids, []string{"earlier", "later"}) {
			t.Fatalf("publishes %v", ids)
		}
	}

	a := &WorktreeAllocation{ID: "alloc", Host: "h", Path: "/w"}
	referenced := func() bool {
		t.Helper()
		found, err := worktreeReferenced(ctx, st.readDB, a)
		if err != nil {
			t.Fatal(err)
		}
		return found
	}
	exec(`INSERT INTO integration_entries (repo_id, repo, pr, origin_run_id, last_publish_run_id, last_publish_seq,
		worktree_allocation_id, position, state) VALUES ('node', 'o/r', 1, 'earlier', 'earlier', 1, 'alloc', 1, 'parked')`)
	if !referenced() {
		t.Fatal("a parked entry must keep its worktree")
	}
	// A repository removed from the settings stops protecting.
	if err := st.SyncIntegrationRepos(ctx, nil); err != nil {
		t.Fatal(err)
	}
	if referenced() {
		t.Fatal("a disabled repository still protects")
	}
	if err := st.SyncIntegrationRepos(ctx, []string{"o/r"}); err != nil {
		t.Fatal(err)
	}
	if !referenced() {
		t.Fatal("enabling again must protect")
	}
	exec(`UPDATE integration_entries SET state='done'`)
	if referenced() {
		t.Fatal("a done entry still protects")
	}
}

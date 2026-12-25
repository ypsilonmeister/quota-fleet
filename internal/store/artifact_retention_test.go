package store

import (
	"context"
	"database/sql"
	"path/filepath"
	"slices"
	"testing"
	"time"
)

func insertRetentionJob(t *testing.T, st *Store, reqID, status string, updatedAt, completedAt string) int64 {
	t.Helper()
	var comp any
	if completedAt != "" {
		comp = completedAt
	}
	res, err := st.writeDB.ExecContext(context.Background(), `
		INSERT INTO jobs (request_id, title, status, agent, host, workdir, created_at, updated_at, completed_at)
		VALUES (?, ?, ?, 'claude', 'local', '/tmp/w', ?, ?, ?)`,
		reqID, "job "+reqID, status, updatedAt, updatedAt, comp,
	)
	if err != nil {
		t.Fatalf("insert job %s: %v", reqID, err)
	}
	id, err := res.LastInsertId()
	if err != nil {
		t.Fatalf("last insert id: %v", err)
	}
	return id
}

func TestArtifactRetentionProtectionConditions(t *testing.T) {
	st := openTestStore(t)
	ctx := context.Background()
	ts := time.Date(2026, 11, 1, 12, 0, 0, 0, time.UTC).Format(time.RFC3339)

	// Non-terminal statuses must all be protected.
	draftID := insertRetentionJob(t, st, "draft", "draft", ts, "")
	queuedID := insertRetentionJob(t, st, "queued", "queued", ts, "")
	waitingID := insertRetentionJob(t, st, "waiting", "waiting", ts, "")
	claimedID := insertRetentionJob(t, st, "claimed", "claimed", ts, "")

	// Eligible terminal jobs.
	doneID := insertRetentionJob(t, st, "done", "done", ts, ts)
	failedID := insertRetentionJob(t, st, "failed", "failed", ts, "")
	cancelledID := insertRetentionJob(t, st, "cancelled", "cancelled", ts, "")

	// Terminal job protected by lease.
	leasedID := insertRetentionJob(t, st, "leased", "done", ts, ts)
	if _, err := st.writeDB.ExecContext(ctx, `INSERT INTO leases (job_id, claim_token, expires_at, created_at, updated_at) VALUES (?, 't1', ?, ?, ?)`, leasedID, ts, ts, ts); err != nil {
		t.Fatal(err)
	}

	// Terminal job protected by workspace_holds.
	heldWSID := insertRetentionJob(t, st, "wshold", "done", ts, ts)
	if _, err := st.writeDB.ExecContext(ctx, `INSERT INTO workspace_holds (host, workdir, branch, job_id, claim_token, hold_id, acquired_at) VALUES ('local', '/tmp/w', 'main', ?, 't2', 'h1', ?)`, heldWSID, ts); err != nil {
		t.Fatal(err)
	}

	// Terminal job protected by host_gate_attempts.unknown != 0.
	hgID := insertRetentionJob(t, st, "hgunknown", "done", ts, ts)
	if _, err := st.writeDB.ExecContext(ctx, `INSERT INTO host_gate_attempts (job_id, token, phase, unknown) VALUES (?, 'tok', 'launching', 1)`, hgID); err != nil {
		t.Fatal(err)
	}

	// Terminal job protected by launch_attempts.revoke_error != ''.
	revErrID := insertRetentionJob(t, st, "reverr", "done", ts, ts)
	if _, err := st.writeDB.ExecContext(ctx, `INSERT INTO launch_attempts (job_id, nonce, created_at, planned_mode, revoke_error) VALUES (?, 'n1', ?, 'fresh', 'ssh down')`, revErrID, ts); err != nil {
		t.Fatal(err)
	}

	// Terminal job protected by worktree_allocations.state = 'removing'.
	wtID := insertRetentionJob(t, st, "wtrem", "done", ts, ts)
	if _, err := st.writeDB.ExecContext(ctx, `INSERT INTO worktree_allocations (id, host, endpoint_json, root, path, repo_path, branch, state, created_at, updated_at) VALUES ('alloc1', 'local', '{}', '/tmp', '/tmp/wt', '/tmp/repo', 'b1', 'removing', ?, ?)`, ts, ts); err != nil {
		t.Fatal(err)
	}
	if _, err := st.writeDB.ExecContext(ctx, `UPDATE jobs SET worktree_allocation_id = 'alloc1' WHERE id = ?`, wtID); err != nil {
		t.Fatal(err)
	}

	// Parent job protected by active child.
	parentID := insertRetentionJob(t, st, "parent", "done", ts, ts)
	childID := insertRetentionJob(t, st, "child", "queued", ts, "")
	if _, err := st.writeDB.ExecContext(ctx, `UPDATE jobs SET parent_id = ? WHERE id = ?`, parentID, childID); err != nil {
		t.Fatal(err)
	}

	// Multi-hop resume chain: A (completed) -> B (completed) -> C (running).
	// Job in A and checkpoint/prior_review jobs referenced by provenance must be protected.
	runA := "run-a"
	runB := "run-b"
	runC := "run-c"
	laterTS := time.Date(2026, 11, 20, 12, 0, 0, 0, time.UTC).Format(time.RFC3339)
	insertChain := func(id, status, resumedFrom, upd string) {
		if _, err := st.writeDB.ExecContext(ctx, `
			INSERT INTO chain_runs (id, request_id, owner, title, definition_json, definition_hash, definition_version, status, current_seq, revision, round, max_rounds, max_steps, resumed_from_run_id, created_at, updated_at)
			VALUES (?, ?, 'o', ?, '{}', 'h', 1, ?, 1, 1, 1, 3, 10, ?, ?, ?)`,
			id, "req-"+id, id, status, resumedFrom, ts, upd,
		); err != nil {
			t.Fatalf("insert chain %s: %v", id, err)
		}
	}
	insertChain(runA, "completed", "", ts)
	insertChain(runB, "completed", runA, ts)
	insertChain(runC, "running", runB, laterTS)

	jobA := insertRetentionJob(t, st, "job-a", "done", ts, ts)
	if _, err := st.writeDB.ExecContext(ctx, `UPDATE jobs SET chain_run_id = ? WHERE id = ?`, runA, jobA); err != nil {
		t.Fatal(err)
	}
	ckptID := insertRetentionJob(t, st, "ckpt", "done", ts, ts)
	priorRevID := insertRetentionJob(t, st, "priorrev", "done", ts, ts)
	if _, err := st.writeDB.ExecContext(ctx, `
		INSERT INTO chain_resume_provenance (run_id, source_run_id, source_stopped_seq, source_stopped_step, source_stop_reason, checkpoint_seq, checkpoint_step, checkpoint_job_id, entry_step, entry_reason, verified_at, prior_review_job_id)
		VALUES (?, ?, 1, 'review', 'stop', 1, 'implement', ?, 'review', 'resume', ?, ?)`,
		runB, runA, ckptID, ts, priorRevID,
	); err != nil {
		t.Fatal(err)
	}

	// Stopped chain marks its job as ChainFailed and advances ChainMaxUpdatedAt.
	stoppedRun := "run-stopped"
	insertChain(stoppedRun, "stopped", "", laterTS)
	stoppedJob := insertRetentionJob(t, st, "stopped-job", "done", ts, ts)
	if _, err := st.writeDB.ExecContext(ctx, `UPDATE jobs SET chain_run_id = ? WHERE id = ?`, stoppedRun, stoppedJob); err != nil {
		t.Fatal(err)
	}

	// Pending chain approval protects job.
	apprRun := "run-appr"
	insertChain(apprRun, "completed", "", ts)
	apprJob := insertRetentionJob(t, st, "appr-job", "done", ts, ts)
	if _, err := st.writeDB.ExecContext(ctx, `UPDATE jobs SET chain_run_id = ? WHERE id = ?`, apprRun, apprJob); err != nil {
		t.Fatal(err)
	}
	if _, err := st.writeDB.ExecContext(ctx, `INSERT INTO chain_approvals (run_id, seq, gate, state, verdict_hash, requested_at) VALUES (?, 1, 'publish_approval', 'pending', 'vh', ?)`, apprRun, ts); err != nil {
		t.Fatal(err)
	}

	// Held job on chain protects job.
	heldRun := "run-held"
	insertChain(heldRun, "completed", "", ts)
	heldChainJob := insertRetentionJob(t, st, "held-chain-job", "done", ts, ts)
	if _, err := st.writeDB.ExecContext(ctx, `UPDATE jobs SET chain_run_id = ? WHERE id = ?`, heldRun, heldChainJob); err != nil {
		t.Fatal(err)
	}
	if _, err := st.writeDB.ExecContext(ctx, `INSERT INTO held_jobs (id, request_id, payload_json, status, reason, pool, created_at, updated_at, chain_run_id) VALUES ('hj1', 'rhj1', '{}', 'held', 'quota', 'p', ?, ?, ?)`, ts, ts, heldRun); err != nil {
		t.Fatal(err)
	}

	// Integration entry & attempt protect job.
	intRun := "run-int"
	insertChain(intRun, "completed", "", ts)
	intJob := insertRetentionJob(t, st, "int-job", "done", ts, ts)
	if _, err := st.writeDB.ExecContext(ctx, `UPDATE jobs SET chain_run_id = ? WHERE id = ?`, intRun, intJob); err != nil {
		t.Fatal(err)
	}
	if _, err := st.writeDB.ExecContext(ctx, `INSERT INTO integration_entries (repo_id, repo, pr, origin_run_id, last_publish_run_id, last_publish_seq, position, state) VALUES ('r1', 'o/r', 1, ?, ?, 1, 1, 'waiting')`, intRun, intRun); err != nil {
		t.Fatal(err)
	}

	all, err := st.ListArtifactRetentionJobs(ctx)
	if err != nil {
		t.Fatalf("ListArtifactRetentionJobs: %v", err)
	}
	byID := make(map[int64]ArtifactRetentionJob, len(all))
	for _, j := range all {
		byID[j.ID] = j
	}

	mustProtected := []int64{draftID, queuedID, waitingID, claimedID, leasedID, heldWSID, hgID, revErrID, wtID, parentID, childID, jobA, ckptID, priorRevID, apprJob, heldChainJob, intJob}
	for _, id := range mustProtected {
		if !byID[id].Protected {
			t.Errorf("job %d expected Protected=true, got false (reasons=%v)", id, byID[id].ProtectionReasons)
		}
	}

	mustUnprotected := []int64{doneID, failedID, cancelledID, stoppedJob}
	for _, id := range mustUnprotected {
		if byID[id].Protected {
			t.Errorf("job %d expected Protected=false, got true (reasons=%v)", id, byID[id].ProtectionReasons)
		}
	}

	if !byID[stoppedJob].ChainFailed {
		t.Errorf("stoppedJob expected ChainFailed=true")
	}
	wantLater, _ := time.Parse(time.RFC3339, laterTS)
	if byID[stoppedJob].ChainMaxUpdatedAt == nil || !byID[stoppedJob].ChainMaxUpdatedAt.Equal(wantLater) {
		t.Errorf("stoppedJob ChainMaxUpdatedAt = %v, want %v", byID[stoppedJob].ChainMaxUpdatedAt, wantLater)
	}
	if !slices.Contains(byID[jobA].ProtectionReasons, "chain_running") {
		t.Errorf("jobA expected chain_running reason, got %v", byID[jobA].ProtectionReasons)
	}
}

func TestArtifactRetentionMissingTableFailClosed(t *testing.T) {
	dbPath := filepath.Join(t.TempDir(), "incomplete.db")
	db, err := sql.Open("sqlite", dbPath)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if _, err := db.Exec(`CREATE TABLE jobs (id INTEGER PRIMARY KEY)`); err != nil {
		t.Fatal(err)
	}
	if _, err := QueryArtifactRetentionJobs(context.Background(), db); err == nil {
		t.Fatal("expected fail-closed error on missing required tables")
	}
}

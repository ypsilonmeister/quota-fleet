package artifacts

import (
	"bytes"
	"compress/gzip"
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/ypsilonmeister/quota-fleet/internal/adapter"
	"github.com/ypsilonmeister/quota-fleet/internal/config"
	"github.com/ypsilonmeister/quota-fleet/internal/sqlitero"
	"github.com/ypsilonmeister/quota-fleet/internal/store"
)

func newTestFixture(t *testing.T) (dbPath, stateDir, root, wd string, cfg *config.Config, st *store.Store) {
	t.Helper()
	tmp := t.TempDir()
	stateDir = filepath.Join(tmp, "state")
	root = filepath.Join(tmp, "workdirs")
	wd = filepath.Join(root, "repo")
	dbPath = filepath.Join(stateDir, "fleet.db")
	if err := os.MkdirAll(stateDir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(wd, 0o755); err != nil {
		t.Fatal(err)
	}
	var err error
	st, err = store.Open(context.Background(), dbPath, store.Options{InstanceID: "test-fleet"})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })
	cfg = &config.Config{
		InstanceID: "test-fleet",
		StateDir:   stateDir,
		Hosts: map[string]config.HostConfig{
			"local": {Transport: "local", OS: "linux", WorkdirRoot: root},
		},
		Artifacts: config.ArtifactsConfig{
			Mode:          config.ArtifactModeEnforce,
			CompressAfter: "168h",
			KeepCompleted: "336h",
			KeepFailed:    "720h",
		},
	}
	return dbPath, stateDir, root, wd, cfg, st
}

func execSQL(t *testing.T, dbPath, query string, args ...any) int64 {
	t.Helper()
	db, err := sql.Open("sqlite", dbPath)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	res, err := db.Exec(query, args...)
	if err != nil {
		t.Fatalf("exec %s: %v", query, err)
	}
	id, _ := res.LastInsertId()
	return id
}

func insertJobSQL(t *testing.T, dbPath, reqID, status, host, workdir string, at time.Time) int64 {
	t.Helper()
	ts := at.UTC().Format(time.RFC3339)
	var comp any
	if status == "done" {
		comp = ts
	}
	return execSQL(t, dbPath, `
		INSERT INTO jobs (request_id, title, status, agent, host, workdir, created_at, updated_at, completed_at, result_text, usage_start, usage_end)
		VALUES (?, ?, ?, 'claude', ?, ?, ?, ?, ?, 'res', 'us', 'ue')`,
		reqID, "job "+reqID, status, host, workdir, ts, ts, comp,
	)
}

func writeFile(t *testing.T, p string, data []byte, modTime time.Time) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(p, data, 0o644); err != nil {
		t.Fatal(err)
	}
	if !modTime.IsZero() {
		if err := os.Chtimes(p, modTime, modTime); err != nil {
			t.Fatal(err)
		}
	}
}

func snapshotDB(t *testing.T, dbPath string) string {
	t.Helper()
	db, err := sqlitero.Open(dbPath, true)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	var b strings.Builder
	for _, tbl := range []string{"jobs", "chain_runs", "chain_steps", "chain_artifacts", "gate_decisions", "launch_attempts"} {
		rows, err := db.Query("SELECT * FROM " + tbl)
		if err != nil {
			t.Fatalf("snapshot %s: %v", tbl, err)
		}
		cols, _ := rows.Columns()
		vals := make([]any, len(cols))
		ptrs := make([]any, len(cols))
		for i := range vals {
			ptrs[i] = &vals[i]
		}
		fmt.Fprintf(&b, "[%s]\n", tbl)
		for rows.Next() {
			if err := rows.Scan(ptrs...); err != nil {
				rows.Close()
				t.Fatal(err)
			}
			fmt.Fprintf(&b, "%v\n", vals)
		}
		rows.Close()
	}
	return b.String()
}

func TestSweepCompressDeleteProtectionAndDBImmutability(t *testing.T) {
	dbPath, stateDir, _, wd, cfg, st := newTestFixture(t)
	now := time.Date(2026, 12, 25, 12, 0, 0, 0, time.UTC)

	recentAt := now.Add(-48 * time.Hour)
	compressAt := now.Add(-10 * 24 * time.Hour)
	deleteAt := now.Add(-20 * 24 * time.Hour)
	failedKeepAt := now.Add(-20 * 24 * time.Hour)
	failedDeleteAt := now.Add(-40 * 24 * time.Hour)

	recentID := insertJobSQL(t, dbPath, "recent", "done", "local", wd, recentAt)
	compID := insertJobSQL(t, dbPath, "comp", "done", "local", wd, compressAt)
	delID := insertJobSQL(t, dbPath, "del", "done", "local", wd, deleteAt)
	failKeepID := insertJobSQL(t, dbPath, "failkeep", "failed", "local", wd, failedKeepAt)
	failDelID := insertJobSQL(t, dbPath, "faildel", "failed", "local", wd, failedDeleteAt)
	claimedID := insertJobSQL(t, dbPath, "claimed", "claimed", "local", wd, deleteAt)
	unconfirmedID := insertJobSQL(t, dbPath, "unconfirmed", "done", "local", wd, deleteAt)
	orphanDir := filepath.Join(wd, ".fleet", "runs", "99999")

	// Source tree & .qf-chain must never be touched.
	srcFile := filepath.Join(wd, "main.go")
	writeFile(t, srcFile, []byte("package main\n"), compressAt)
	qfChainFile := filepath.Join(wd, ".qf-chain", "plan.md")
	writeFile(t, qfChainFile, []byte("# plan\n"), deleteAt)
	writeFile(t, filepath.Join(orphanDir, "agent.log"), []byte("orphan"), deleteAt)

	payload := bytes.Repeat([]byte("log line with repeated text\n"), 200)
	// Recent job: must stay untouched (bytes & mtime).
	recentLog := filepath.Join(wd, ".fleet", "runs", strconv.FormatInt(recentID, 10), "attempts", "n-rec", "agent.log")
	writeFile(t, recentLog, payload, recentAt)

	// Compress-due job: allowlist compressed, control files retained, mtime preserved.
	compAtt := filepath.Join(wd, ".fleet", "runs", strconv.FormatInt(compID, 10), "attempts", "n-comp")
	writeFile(t, filepath.Join(compAtt, "agent.log"), payload, compressAt)
	writeFile(t, filepath.Join(compAtt, "prompt.txt"), []byte("prompt text\n"), compressAt)
	writeFile(t, filepath.Join(compAtt, "agent.retry-1.log"), []byte("retry log\n"), compressAt)
	for _, keepName := range []string{"done", "agent.exit", "agent.session.cand", "run.sh"} {
		writeFile(t, filepath.Join(compAtt, keepName), []byte("keep"), compressAt)
	}
	if err := os.Symlink("revoked", filepath.Join(compAtt, "owner")); err != nil {
		t.Fatal(err)
	}

	// Delete-due done job.
	delDir := filepath.Join(wd, ".fleet", "runs", strconv.FormatInt(delID, 10))
	writeFile(t, filepath.Join(delDir, "attempts", "n-del", "agent.log"), payload, deleteAt)
	if err := os.Symlink("revoked", filepath.Join(delDir, "attempts", "n-del", "owner")); err != nil {
		t.Fatal(err)
	}

	// Failed job at 20d: compress only (keep_failed=30d).
	failKeepDir := filepath.Join(wd, ".fleet", "runs", strconv.FormatInt(failKeepID, 10))
	writeFile(t, filepath.Join(failKeepDir, "agent.log"), payload, failedKeepAt)

	// Failed job at 40d: deleted.
	failDelDir := filepath.Join(wd, ".fleet", "runs", strconv.FormatInt(failDelID, 10))
	writeFile(t, filepath.Join(failDelDir, "agent.log"), payload, failedDeleteAt)

	// Claimed job: never touched.
	claimedLog := filepath.Join(wd, ".fleet", "runs", strconv.FormatInt(claimedID, 10), "agent.log")
	writeFile(t, claimedLog, payload, deleteAt)

	// Unconfirmed owner->run without done/stopped/agent.exit: skipped.
	unconfAtt := filepath.Join(wd, ".fleet", "runs", strconv.FormatInt(unconfirmedID, 10), "attempts", "n-unc")
	writeFile(t, filepath.Join(unconfAtt, "agent.log"), payload, deleteAt)
	if err := os.Symlink("run", filepath.Join(unconfAtt, "owner")); err != nil {
		t.Fatal(err)
	}

	beforeSnap := snapshotDB(t, dbPath)

	rep, err := RunSweep(context.Background(), SweepOptions{
		Config:   cfg,
		Store:    st,
		StateDir: stateDir,
		Mode:     config.ArtifactModeEnforce,
		Now:      func() time.Time { return now },
	})
	if err != nil {
		t.Fatalf("RunSweep: %v", err)
	}
	if rep.Result.Errors != 0 {
		t.Fatalf("unexpected errors: %+v", rep)
	}

	// DB must be completely unchanged.
	afterSnap := snapshotDB(t, dbPath)
	if beforeSnap != afterSnap {
		t.Fatalf("DB changed during artifact sweep!\nbefore:\n%s\nafter:\n%s", beforeSnap, afterSnap)
	}

	// Recent job untouched.
	ri, err := os.Stat(recentLog)
	if err != nil {
		t.Fatalf("recent log missing: %v", err)
	}
	if !ri.ModTime().Equal(recentAt) {
		t.Fatalf("recent log mtime changed: got %v want %v", ri.ModTime(), recentAt)
	}

	// Compress-due job: .gz matches original, mtime preserved, control files retained.
	if _, err := os.Stat(filepath.Join(compAtt, "agent.log")); !os.IsNotExist(err) {
		t.Fatalf("agent.log should be removed after compression")
	}
	gzPath := filepath.Join(compAtt, "agent.log.gz")
	gzi, err := os.Stat(gzPath)
	if err != nil {
		t.Fatalf("agent.log.gz missing: %v", err)
	}
	if !gzi.ModTime().Equal(compressAt) {
		t.Fatalf("gz mtime = %v, want %v", gzi.ModTime(), compressAt)
	}
	gf, err := os.Open(gzPath)
	if err != nil {
		t.Fatal(err)
	}
	gr, err := gzip.NewReader(gf)
	if err != nil {
		t.Fatal(err)
	}
	gotBytes, _ := io.ReadAll(gr)
	gr.Close()
	gf.Close()
	if !bytes.Equal(gotBytes, payload) {
		t.Fatalf("decompressed content mismatch")
	}
	for _, name := range []string{"prompt.txt.gz", "agent.retry-1.log.gz", "done", "agent.exit", "agent.session.cand", "run.sh", "owner"} {
		if _, err := os.Lstat(filepath.Join(compAtt, name)); err != nil {
			t.Fatalf("expected %s to exist: %v", name, err)
		}
	}

	// Deleted jobs gone.
	if _, err := os.Stat(delDir); !os.IsNotExist(err) {
		t.Fatalf("delDir should be deleted")
	}
	if _, err := os.Stat(failDelDir); !os.IsNotExist(err) {
		t.Fatalf("failDelDir should be deleted")
	}
	// Failed job at 20d kept & compressed.
	if _, err := os.Stat(filepath.Join(failKeepDir, "agent.log.gz")); err != nil {
		t.Fatalf("failKeepDir agent.log.gz missing: %v", err)
	}
	// Claimed, unconfirmed, orphan, src, .qf-chain untouched.
	for _, p := range []string{claimedLog, filepath.Join(unconfAtt, "agent.log"), filepath.Join(orphanDir, "agent.log"), srcFile, qfChainFile} {
		if _, err := os.Stat(p); err != nil {
			t.Fatalf("protected path %s missing: %v", p, err)
		}
	}

	// Idempotency: second sweep must be a no-op with 0 errors.
	rep2, err := RunSweep(context.Background(), SweepOptions{
		Config:   cfg,
		Store:    st,
		StateDir: stateDir,
		Mode:     config.ArtifactModeEnforce,
		Now:      func() time.Time { return now },
	})
	if err != nil {
		t.Fatalf("second RunSweep: %v", err)
	}
	if rep2.Result.CompressedFiles != 0 || rep2.Result.DeletedJobs != 0 || rep2.Result.Errors != 0 {
		t.Fatalf("second sweep should be no-op: %+v", rep2.Result)
	}
}

func TestSweepOwnerAbsentAndCrashRecovery(t *testing.T) {
	dbPath, stateDir, _, wd, cfg, st := newTestFixture(t)
	now := time.Date(2026, 12, 25, 12, 0, 0, 0, time.UTC)
	old := now.Add(-10 * 24 * time.Hour)

	jobID := insertJobSQL(t, dbPath, "ownerless", "done", "local", wd, old)
	attDir := filepath.Join(wd, ".fleet", "runs", strconv.FormatInt(jobID, 10), "attempts", "n-none")
	writeFile(t, filepath.Join(attDir, "agent.log"), []byte("fresh content\n"), old)
	// Simulate crash leaving stale .gz alongside source file.
	writeFile(t, filepath.Join(attDir, "agent.log.gz"), []byte("partial"), old)

	// Dry-run must NOT create owner symlink or alter files.
	if _, err := RunSweep(context.Background(), SweepOptions{
		Config:   cfg,
		Store:    st,
		StateDir: stateDir,
		Mode:     config.ArtifactModeEnforce,
		DryRun:   true,
		Now:      func() time.Time { return now },
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Lstat(filepath.Join(attDir, "owner")); !os.IsNotExist(err) {
		t.Fatalf("dry-run must not create owner symlink")
	}

	// Enforce must atomically create owner->revoked and recover agent.log.gz from agent.log.
	if _, err := RunSweep(context.Background(), SweepOptions{
		Config:   cfg,
		Store:    st,
		StateDir: stateDir,
		Mode:     config.ArtifactModeEnforce,
		Now:      func() time.Time { return now },
	}); err != nil {
		t.Fatal(err)
	}
	target, err := os.Readlink(filepath.Join(attDir, "owner"))
	if err != nil || target != "revoked" {
		t.Fatalf("owner symlink = %q err=%v, want revoked", target, err)
	}
	if _, err := os.Stat(filepath.Join(attDir, "agent.log")); !os.IsNotExist(err) {
		t.Fatalf("source agent.log should be removed after crash recovery")
	}
	gf, err := os.Open(filepath.Join(attDir, "agent.log.gz"))
	if err != nil {
		t.Fatal(err)
	}
	defer gf.Close()
	gr, err := gzip.NewReader(gf)
	if err != nil {
		t.Fatalf("recovered gz invalid: %v", err)
	}
	defer gr.Close()
	got, _ := io.ReadAll(gr)
	if string(got) != "fresh content\n" {
		t.Fatalf("recovered gz content = %q", string(got))
	}
}

func TestSweepPIDStartTimeReuseAndProcFailure(t *testing.T) {
	dbPath, stateDir, _, wd, cfg, st := newTestFixture(t)
	now := time.Date(2026, 12, 25, 12, 0, 0, 0, time.UTC)
	old := now.Add(-20 * 24 * time.Hour)

	jobID := insertJobSQL(t, dbPath, "pidreuse", "done", "local", wd, old)
	runDir := filepath.Join(wd, ".fleet", "runs", strconv.FormatInt(jobID, 10))
	attDir := filepath.Join(runDir, "attempts", "n-pid")
	// Use our own PID with a bogus starttime (99999999999) to simulate PID reuse.
	writeFile(t, filepath.Join(attDir, "agent.pid"), []byte(fmt.Sprintf("%d 99999999999\n", os.Getpid())), old)
	writeFile(t, filepath.Join(attDir, "agent.log"), []byte("done"), old)
	if err := os.Symlink("revoked", filepath.Join(attDir, "owner")); err != nil {
		t.Fatal(err)
	}

	// Simulate unreadable /proc: must fail closed with process_check_failed.
	origProc := procAvailableFn
	procAvailableFn = func() error { return fmt.Errorf("proc denied") }
	rep, err := RunSweep(context.Background(), SweepOptions{
		Config:   cfg,
		Store:    st,
		StateDir: stateDir,
		Mode:     config.ArtifactModeEnforce,
		Now:      func() time.Time { return now },
	})
	procAvailableFn = origProc
	if err != nil {
		t.Fatal(err)
	}
	if rep.Result.SkippedJobs != 1 || rep.Jobs[0].Reason != "process_check_failed" {
		t.Fatalf("expected process_check_failed skip, got %+v", rep.Jobs)
	}

	// With readable /proc and mismatched starttime, job must be deleted (PID reused).
	rep2, err := RunSweep(context.Background(), SweepOptions{
		Config:   cfg,
		Store:    st,
		StateDir: stateDir,
		Mode:     config.ArtifactModeEnforce,
		Now:      func() time.Time { return now },
	})
	if err != nil {
		t.Fatal(err)
	}
	if rep2.Result.DeletedJobs != 1 {
		t.Fatalf("expected deleted_jobs=1 on mismatched starttime, got %+v", rep2)
	}
}

func TestSweepWorktreeLockBusy(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	lockDir := filepath.Join(home, ".cache", "quota-fleet")
	if err := os.MkdirAll(lockDir, 0o700); err != nil {
		t.Fatal(err)
	}
	lf, err := os.OpenFile(filepath.Join(lockDir, "worktree-prepare.lock"), os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		t.Fatal(err)
	}
	defer lf.Close()
	if err := syscall.Flock(int(lf.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
		t.Fatal(err)
	}
	defer syscall.Flock(int(lf.Fd()), syscall.LOCK_UN)

	dbPath, stateDir, root, _, cfg, st := newTestFixture(t)
	now := time.Date(2026, 12, 25, 12, 0, 0, 0, time.UTC)
	old := now.Add(-20 * 24 * time.Hour)
	wtDir := filepath.Join(root, config.ManagedArchiveDir, "alloc-1")
	jobID := insertJobSQL(t, dbPath, "wtbusy", "done", "local", wtDir, old)
	writeFile(t, filepath.Join(wtDir, ".fleet", "runs", strconv.FormatInt(jobID, 10), "agent.log"), []byte("x"), old)

	rep, err := RunSweep(context.Background(), SweepOptions{
		Config:   cfg,
		Store:    st,
		StateDir: stateDir,
		Mode:     config.ArtifactModeEnforce,
		Now:      func() time.Time { return now },
	})
	if err != nil {
		t.Fatal(err)
	}
	if rep.Result.SkippedJobs != 1 || rep.Jobs[0].Reason != "worktree_busy" {
		t.Fatalf("expected worktree_busy skip, got %+v", rep.Jobs)
	}
}

func TestResolveJobTargetsNoFallbackOnBadBindingAndDenyPathsAndSymlink(t *testing.T) {
	_, stateDir, root, wd, cfg, st := newTestFixture(t)
	now := time.Date(2026, 12, 25, 12, 0, 0, 0, time.UTC)

	// Bad binding must NOT fall back to ResolveWorkdir(j.Workdir).
	jBad := store.ArtifactRetentionJob{
		ID:      1,
		Status:  "done",
		Host:    "local",
		Workdir: wd,
		Bindings: []store.ArtifactRetentionBinding{
			{BindingJSON: "{not-json", EndpointFP: "abc"},
		},
	}
	if targets, reason := ResolveJobTargets(cfg, jBad); len(targets) != 0 || reason != "binding_invalid" {
		t.Fatalf("bad binding = (%v, %q), want binding_invalid", targets, reason)
	}

	// Endpoint changed binding must NOT fall back.
	bJSON, _ := json.Marshal(map[string]string{
		"transport": "ssh",
		"ssh":       "user@other",
		"os":        "linux",
		"workdir":   "/srv/other",
	})
	jChanged := store.ArtifactRetentionJob{
		ID:      2,
		Status:  "done",
		Host:    "local",
		Workdir: wd,
		Bindings: []store.ArtifactRetentionBinding{
			{BindingJSON: string(bJSON)},
		},
	}
	if targets, reason := ResolveJobTargets(cfg, jChanged); len(targets) != 0 || reason != "endpoint_changed" {
		t.Fatalf("endpoint changed = (%v, %q), want endpoint_changed", targets, reason)
	}

	// deny_paths skip.
	cfgDeny := *cfg
	cfgDeny.Hosts = map[string]config.HostConfig{
		"local": {Transport: "local", OS: "linux", WorkdirRoot: root, DenyPaths: []string{wd}},
	}
	jDeny := store.ArtifactRetentionJob{ID: 3, Status: "done", Host: "local", Workdir: wd}
	if targets, reason := ResolveJobTargets(&cfgDeny, jDeny); len(targets) != 0 || reason != "deny_paths" {
		t.Fatalf("deny_paths = (%v, %q), want deny_paths", targets, reason)
	}

	// Symlink job dir must be skipped and target preserved.
	dbPath := filepath.Join(stateDir, "fleet.db")
	symJobID := insertJobSQL(t, dbPath, "symjob", "done", "local", wd, now.Add(-20*24*time.Hour))
	realTarget := filepath.Join(t.TempDir(), "precious")
	writeFile(t, filepath.Join(realTarget, "agent.log"), []byte("precious"), now)
	runsDir := filepath.Join(wd, ".fleet", "runs")
	if err := os.MkdirAll(runsDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(realTarget, filepath.Join(runsDir, strconv.FormatInt(symJobID, 10))); err != nil {
		t.Fatal(err)
	}
	rep, err := RunSweep(context.Background(), SweepOptions{
		Config:   cfg,
		Store:    st,
		StateDir: stateDir,
		Mode:     config.ArtifactModeEnforce,
		Now:      func() time.Time { return now },
	})
	if err != nil {
		t.Fatal(err)
	}
	if rep.Result.SkippedJobs != 1 || rep.Jobs[0].Reason != "symlink" {
		t.Fatalf("expected symlink skip, got %+v", rep.Jobs)
	}
	if _, err := os.Stat(filepath.Join(realTarget, "agent.log")); err != nil {
		t.Fatalf("symlink target should be untouched: %v", err)
	}
}

func TestRemoteActionScriptAndTildeHandling(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	tildeWD := "~/my-repo"
	if got := adapter.ExpandLocalTilde(tildeWD); got != filepath.Join(home, "my-repo") {
		t.Fatalf("ExpandLocalTilde = %q", got)
	}

	target := JobTarget{
		HostName:             "remote",
		Host:                 config.HostConfig{Transport: "ssh", SSH: "user@box", OS: "linux", WorkdirRoot: "~/work"},
		BaseDir:              "~/work/repo",
		Local:                false,
		RequiresWorktreeLock: true,
	}
	script := buildRemoteActionScript(target, 42, ActionCompress, true, []string{"n1"}, []string{"n2"})
	// Unescape the nested POSIX sh -c single-quoted layers so we can inspect the inner script cleanly.
	unescaped := strings.ReplaceAll(script, `'\''`, `'`)
	unescaped = strings.ReplaceAll(unescaped, `'\''`, `'`)
	for _, want := range []string{
		`"$HOME"/'work/repo'`,
		"flock -n 9",
		"worktree-prepare.lock",
		"mktemp",
		`trap 'rm -f -- "$tmp"' EXIT`,
		"qf_stt()",
		`gzip -c < "$f" > "$tmp" || exit 1`,
		`touch -r "$f" "$tmp" 2>/dev/null || true`,
	} {
		if !strings.Contains(unescaped, want) {
			t.Errorf("remote script missing %q", want)
		}
	}

	// Verify FakeTransport integration for compress + skip + inventory.
	fake := adapter.NewFakeTransport()
	fake.SetDefault(adapter.CommandResult{Stdout: "RESULT=ok\nCOMPRESSED=2\nRECLAIMED=1024\n"}, nil)
	out := applyRemoteJobTarget(context.Background(), fake, target, 42, ActionCompress, true, []string{"n1"}, nil)
	if out.Err != nil || out.Skipped || out.CompressedFiles != 2 || out.ReclaimedBytes != 1024 {
		t.Fatalf("unexpected remote outcome: %+v", out)
	}

	fake.SetDefault(adapter.CommandResult{Stdout: "SKIP:worktree_busy\n"}, nil)
	out = applyRemoteJobTarget(context.Background(), fake, target, 42, ActionDelete, true, nil, nil)
	if !out.Skipped || out.SkipReason != "worktree_busy" {
		t.Fatalf("expected skip worktree_busy, got %+v", out)
	}

	fake.SetDefault(adapter.CommandResult{Stdout: "BYTES=4096\nFILES=3\nJOBS=1\nGZ=1\n"}, nil)
	inv, err := scanRemoteInventory(context.Background(), fake, target.Host, nil)
	if err != nil || inv.TotalBytes != 4096 || inv.FileCount != 3 || inv.JobDirCount != 1 || inv.CompressedFileCount != 1 {
		t.Fatalf("unexpected remote inventory: %+v err=%v", inv, err)
	}
	if strings.Contains(unescaped, "%!s(MISSING)") {
		t.Fatalf("remote script contains format verb error")
	}
	for _, want := range []string{
		`[ -e "$pd/agent.pid" ] || [ -L "$pd/agent.pid" ] || return 0`,
		`elif [ -d "/proc/$p" ] || [ ! -r /proc/self/stat ]; then`,
		`2>/dev/null < "/proc/$p/environ"`,
		`2>/dev/null < "$p/environ"`,
		`agent.retry-?*.log`,
	} {
		if !strings.Contains(unescaped, want) {
			t.Errorf("remote script missing %q", want)
		}
	}
}

func TestScanRemoteInventoryRealShellNoDoubleCountAndEmptyRoot(t *testing.T) {
	tmp := t.TempDir()
	root := filepath.Join(tmp, "workdirs")
	repo := filepath.Join(root, "repo")
	outside := filepath.Join(tmp, "outside")
	now := time.Date(2026, 12, 25, 12, 0, 0, 0, time.UTC)

	// 12 bytes regular file + 10 bytes valid retry gz + 8 bytes invalid empty-suffix retry gz.
	writeFile(t, filepath.Join(repo, ".fleet", "runs", "1", "agent.log"), []byte("hello world\n"), now)
	writeFile(t, filepath.Join(repo, ".fleet", "runs", "1", "agent.retry-1.log.gz"), []byte("0123456789"), now)
	writeFile(t, filepath.Join(repo, ".fleet", "runs", "1", "agent.retry-.log.gz"), []byte("01234567"), now)
	writeFile(t, filepath.Join(outside, ".fleet", "runs", "2", "agent.log.gz"), []byte("12345"), now)

	tr := adapter.NewLocalTransport(adapter.LocalTransportOptions{})
	host := config.HostConfig{Transport: "ssh", SSH: "u@h", OS: "linux", WorkdirRoot: root}

	// Pass repo (already inside workdir_root) twice in extraWorkdirs plus trailing slash.
	inv, err := scanRemoteInventory(context.Background(), tr, host, []string{repo, repo + "/", outside})
	if err != nil {
		t.Fatalf("scanRemoteInventory: %v", err)
	}
	// Expected: repo (12+10+8 = 30 bytes, 3 files, 1 job, 1 valid gz) + outside (5 bytes, 1 file, 1 job, 1 valid gz)
	if inv.TotalBytes != 35 || inv.FileCount != 4 || inv.JobDirCount != 2 || inv.CompressedFileCount != 2 || inv.HostsScanned != 1 || inv.HostsSkipped != 0 {
		t.Fatalf("scanRemoteInventory with overlap = %+v, want bytes=35 files=4 jobs=2 gz=2 scanned=1 skipped=0", inv)
	}

	// Empty workdir_root with explicit extraWorkdirs must still scan extraWorkdirs.
	hostNoRoot := config.HostConfig{Transport: "ssh", SSH: "u@h", OS: "linux", WorkdirRoot: ""}
	inv2, err := scanRemoteInventory(context.Background(), tr, hostNoRoot, []string{outside})
	if err != nil {
		t.Fatalf("scanRemoteInventory empty root: %v", err)
	}
	if inv2.TotalBytes != 5 || inv2.FileCount != 1 || inv2.JobDirCount != 1 || inv2.CompressedFileCount != 1 || inv2.HostsScanned != 1 || inv2.HostsSkipped != 0 {
		t.Fatalf("scanRemoteInventory empty root = %+v, want bytes=5 files=1 jobs=1 gz=1 scanned=1 skipped=0", inv2)
	}
}

func TestCompressSymlinkMixedNoPartialMutationLocalAndRemote(t *testing.T) {
	dbPath, stateDir, _, wd, cfg, st := newTestFixture(t)
	now := time.Date(2026, 12, 25, 12, 0, 0, 0, time.UTC)
	old := now.Add(-10 * 24 * time.Hour)

	// Local: regular agent.log + symlink prompt.txt in same job dir -> must skip with zero mutations.
	jobID := insertJobSQL(t, dbPath, "mixed-sym-local", "done", "local", wd, old)
	attDir := filepath.Join(wd, ".fleet", "runs", strconv.FormatInt(jobID, 10), "attempts", "n-mix")
	origLog := []byte("must remain uncompressed\n")
	writeFile(t, filepath.Join(attDir, "agent.log"), origLog, old)
	outsideFile := filepath.Join(t.TempDir(), "secret.txt")
	writeFile(t, outsideFile, []byte("secret"), old)
	if err := os.Symlink(outsideFile, filepath.Join(attDir, "prompt.txt")); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("revoked", filepath.Join(attDir, "owner")); err != nil {
		t.Fatal(err)
	}

	rep, err := RunSweep(context.Background(), SweepOptions{
		Config:   cfg,
		Store:    st,
		StateDir: stateDir,
		Mode:     config.ArtifactModeEnforce,
		Now:      func() time.Time { return now },
	})
	if err != nil {
		t.Fatal(err)
	}
	if rep.Result.SkippedJobs != 1 || rep.Result.CompressedFiles != 0 || rep.Jobs[0].Reason != "symlink" {
		t.Fatalf("local mixed symlink rep = %+v jobs=%+v", rep.Result, rep.Jobs)
	}
	gotLog, err := os.ReadFile(filepath.Join(attDir, "agent.log"))
	if err != nil || !bytes.Equal(gotLog, origLog) {
		t.Fatalf("agent.log was mutated despite symlink skip: err=%v", err)
	}
	if _, err := os.Stat(filepath.Join(attDir, "agent.log.gz")); !os.IsNotExist(err) {
		t.Fatalf("agent.log.gz must not be created when symlink present")
	}

	// Remote (real /bin/sh via LocalTransport): regular agent.log + symlink prompt.txt -> SKIP:symlink, agent.log untouched.
	remBase := t.TempDir()
	remAtt := filepath.Join(remBase, ".fleet", "runs", "77", "attempts", "n-rem")
	writeFile(t, filepath.Join(remAtt, "agent.log"), origLog, old)
	if err := os.Symlink(outsideFile, filepath.Join(remAtt, "prompt.txt")); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("revoked", filepath.Join(remAtt, "owner")); err != nil {
		t.Fatal(err)
	}
	tr := adapter.NewLocalTransport(adapter.LocalTransportOptions{})
	remTarget := JobTarget{
		HostName: "remote",
		Host:     config.HostConfig{Transport: "ssh", SSH: "u@h", OS: "linux"},
		BaseDir:  remBase,
	}
	out := applyRemoteJobTarget(context.Background(), tr, remTarget, 77, ActionCompress, true, nil, nil)
	if !out.Skipped || out.SkipReason != "symlink" || out.CompressedFiles != 0 {
		t.Fatalf("remote mixed symlink outcome = %+v", out)
	}
	gotRemLog, err := os.ReadFile(filepath.Join(remAtt, "agent.log"))
	if err != nil || !bytes.Equal(gotRemLog, origLog) {
		t.Fatalf("remote agent.log was mutated despite symlink skip: err=%v", err)
	}
	if _, err := os.Stat(filepath.Join(remAtt, "agent.log.gz")); !os.IsNotExist(err) {
		t.Fatalf("remote agent.log.gz must not be created when symlink present")
	}
}

func TestRemoteRealShellDanglingPIDAndDeferredOwnerRevoke(t *testing.T) {
	tr := adapter.NewLocalTransport(adapter.LocalTransportOptions{})
	now := time.Date(2026, 12, 25, 12, 0, 0, 0, time.UTC)

	// 1. Dangling agent.pid symlink must fail closed with SKIP:process_check_failed.
	base1 := t.TempDir()
	jobDir1 := filepath.Join(base1, ".fleet", "runs", "101")
	writeFile(t, filepath.Join(jobDir1, "agent.log"), []byte("data\n"), now)
	if err := os.Symlink("/nonexistent/pid/target", filepath.Join(jobDir1, "agent.pid")); err != nil {
		t.Fatal(err)
	}
	target1 := JobTarget{HostName: "remote", Host: config.HostConfig{Transport: "ssh", SSH: "u@h", OS: "linux"}, BaseDir: base1}
	out1 := applyRemoteJobTarget(context.Background(), tr, target1, 101, ActionDelete, true, nil, nil)
	if !out1.Skipped || out1.SkipReason != "process_check_failed" {
		t.Fatalf("dangling agent.pid symlink outcome = %+v, want process_check_failed", out1)
	}
	if _, err := os.Stat(filepath.Join(jobDir1, "agent.log")); err != nil {
		t.Fatalf("jobDir1 should remain untouched on dangling agent.pid symlink")
	}

	// 2. Ownerless attempt + unconfirmed sibling attempt -> skips with attempt_unconfirmed and creates NO owner symlink.
	base2 := t.TempDir()
	attA := filepath.Join(base2, ".fleet", "runs", "102", "attempts", "a-ownerless")
	attB := filepath.Join(base2, ".fleet", "runs", "102", "attempts", "b-running")
	writeFile(t, filepath.Join(attA, "agent.log"), []byte("a\n"), now)
	writeFile(t, filepath.Join(attB, "agent.log"), []byte("b\n"), now)
	if err := os.Symlink("run", filepath.Join(attB, "owner")); err != nil {
		t.Fatal(err)
	}
	target2 := JobTarget{HostName: "remote", Host: config.HostConfig{Transport: "ssh", SSH: "u@h", OS: "linux"}, BaseDir: base2}
	out2 := applyRemoteJobTarget(context.Background(), tr, target2, 102, ActionCompress, true, nil, nil)
	if !out2.Skipped || out2.SkipReason != "attempt_unconfirmed" {
		t.Fatalf("remote deferred owner revoke outcome = %+v, want attempt_unconfirmed", out2)
	}
	if _, err := os.Lstat(filepath.Join(attA, "owner")); !os.IsNotExist(err) {
		t.Fatalf("owner symlink must NOT be created on skipped job")
	}

	// 3. Same deferred owner revoke guarantee on local path.
	dbPath, stateDir, _, wd, cfg, st := newTestFixture(t)
	old := now.Add(-10 * 24 * time.Hour)
	jobID := insertJobSQL(t, dbPath, "local-deferred-owner", "done", "local", wd, old)
	locAttA := filepath.Join(wd, ".fleet", "runs", strconv.FormatInt(jobID, 10), "attempts", "a-ownerless")
	locAttB := filepath.Join(wd, ".fleet", "runs", strconv.FormatInt(jobID, 10), "attempts", "b-running")
	writeFile(t, filepath.Join(locAttA, "agent.log"), []byte("a\n"), old)
	writeFile(t, filepath.Join(locAttB, "agent.log"), []byte("b\n"), old)
	if err := os.Symlink("run", filepath.Join(locAttB, "owner")); err != nil {
		t.Fatal(err)
	}
	rep, err := RunSweep(context.Background(), SweepOptions{
		Config:   cfg,
		Store:    st,
		StateDir: stateDir,
		Mode:     config.ArtifactModeEnforce,
		Now:      func() time.Time { return now },
	})
	if err != nil {
		t.Fatal(err)
	}
	if rep.Result.SkippedJobs != 1 || rep.Jobs[0].Reason != "attempt_unconfirmed" {
		t.Fatalf("local deferred owner revoke rep = %+v jobs=%+v", rep.Result, rep.Jobs)
	}
	if _, err := os.Lstat(filepath.Join(locAttA, "owner")); !os.IsNotExist(err) {
		t.Fatalf("local owner symlink must NOT be created on skipped job")
	}

	// 4. Real /bin/sh remote compress and delete end-to-end.
	base3 := t.TempDir()
	att3 := filepath.Join(base3, ".fleet", "runs", "103", "attempts", "n-ok")
	writeFile(t, filepath.Join(att3, "agent.log"), bytes.Repeat([]byte("remote compress line\n"), 50), now)
	if err := os.Symlink("revoked", filepath.Join(att3, "owner")); err != nil {
		t.Fatal(err)
	}
	target3 := JobTarget{HostName: "remote", Host: config.HostConfig{Transport: "ssh", SSH: "u@h", OS: "linux"}, BaseDir: base3}
	outC := applyRemoteJobTarget(context.Background(), tr, target3, 103, ActionCompress, true, nil, nil)
	if outC.Err != nil || outC.Skipped || outC.CompressedFiles != 1 || outC.ReclaimedBytes <= 0 {
		t.Fatalf("remote real compress outcome = %+v", outC)
	}
	if _, err := os.Stat(filepath.Join(att3, "agent.log.gz")); err != nil {
		t.Fatalf("remote real compress missing agent.log.gz: %v", err)
	}
	outD := applyRemoteJobTarget(context.Background(), tr, target3, 103, ActionDelete, true, nil, nil)
	if outD.Err != nil || outD.Skipped || !outD.Deleted || outD.ReclaimedBytes <= 0 {
		t.Fatalf("remote real delete outcome = %+v", outD)
	}
	if _, err := os.Stat(filepath.Join(base3, ".fleet", "runs", "103")); !os.IsNotExist(err) {
		t.Fatalf("remote real delete did not remove job dir")
	}
}

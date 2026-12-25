package runtime

import (
	"context"
	"database/sql"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/ypsilonmeister/quota-fleet/internal/adapter"
	"github.com/ypsilonmeister/quota-fleet/internal/artifacts"
	"github.com/ypsilonmeister/quota-fleet/internal/config"
	"github.com/ypsilonmeister/quota-fleet/internal/store"
)

func TestArtifactJanitorModes(t *testing.T) {
	tmp := t.TempDir()
	stateDir := filepath.Join(tmp, "state")
	root := filepath.Join(tmp, "workdirs")
	wd := filepath.Join(root, "repo")
	dbPath := filepath.Join(stateDir, "fleet.db")
	if err := os.MkdirAll(stateDir, 0o700); err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	st, err := store.Open(ctx, dbPath, store.Options{InstanceID: "janitor-test"})
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()

	now := time.Date(2026, 12, 25, 10, 0, 0, 0, time.UTC)
	old := now.Add(-10 * 24 * time.Hour)
	job, _, err := st.CreateJob(ctx, store.CreateJobParams{
		RequestID: "j1",
		Title:     "old done",
		Agent:     "claude",
		Host:      "local",
		Workdir:   wd,
	})
	if err != nil {
		t.Fatal(err)
	}
	claimed, ok, err := st.Claim(ctx, 1)
	if err != nil || !ok {
		t.Fatalf("claim ok=%v err=%v", ok, err)
	}
	if _, err := st.Complete(ctx, job.ID, claimed.ClaimedBy, "ok"); err != nil {
		t.Fatal(err)
	}
	// Backdate completed_at & updated_at directly for deterministic test.
	rawDB, err := sql.Open("sqlite", dbPath)
	if err != nil {
		t.Fatal(err)
	}
	oldTS := old.Format(time.RFC3339)
	if _, err := rawDB.Exec(`UPDATE jobs SET updated_at = ?, completed_at = ? WHERE id = ?`, oldTS, oldTS, job.ID); err != nil {
		rawDB.Close()
		t.Fatalf("backdate: %v", err)
	}
	rawDB.Close()

	logDir := filepath.Join(wd, ".fleet", "runs", "1")
	if err := os.MkdirAll(logDir, 0o755); err != nil {
		t.Fatal(err)
	}
	logPath := filepath.Join(logDir, "agent.log")
	if err := os.WriteFile(logPath, []byte("hello world\nhello world\nhello world\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	cfg := &config.Config{
		InstanceID: "janitor-test",
		StateDir:   stateDir,
		Hosts: map[string]config.HostConfig{
			"local": {Transport: "local", OS: "linux", WorkdirRoot: root},
		},
		Artifacts: config.ArtifactsConfig{
			Mode:          config.ArtifactModeOff,
			CompressAfter: "168h",
			KeepCompleted: "336h",
			KeepFailed:    "720h",
		},
	}

	tr := adapter.NewLocalTransport(adapter.LocalTransportOptions{})
	jOff := NewArtifactJanitor(st, tr, cfg, stateDir, func() time.Time { return now }, nil)
	if jOff.Enabled() {
		t.Fatal("mode=off should be disabled")
	}

	cfg.Artifacts.Mode = config.ArtifactModeReportOnly
	jRep := NewArtifactJanitor(st, tr, cfg, stateDir, func() time.Time { return now }, nil)
	if !jRep.Enabled() {
		t.Fatal("mode=report-only should be enabled")
	}
	rep, err := jRep.Sweep(ctx)
	if err != nil {
		t.Fatalf("report-only sweep: %v", err)
	}
	if rep.Result.CompressedFiles != 1 {
		t.Fatalf("report-only compressed_files = %d, want 1", rep.Result.CompressedFiles)
	}
	if _, err := os.Stat(logPath); err != nil {
		t.Fatalf("report-only must not remove agent.log: %v", err)
	}
	stData, err := artifacts.ReadState(stateDir, "janitor-test")
	if err != nil {
		t.Fatalf("read state after report-only: %v", err)
	}
	if stData.LastCleanupAt != nil {
		t.Fatalf("report-only must not set LastCleanupAt, got %v", stData.LastCleanupAt)
	}

	cfg.Artifacts.Mode = config.ArtifactModeEnforce
	jEnf := NewArtifactJanitor(st, tr, cfg, stateDir, func() time.Time { return now }, nil)
	if _, err := jEnf.Sweep(ctx); err != nil {
		t.Fatalf("enforce sweep: %v", err)
	}
	if _, err := os.Stat(logPath + ".gz"); err != nil {
		t.Fatalf("enforce should create agent.log.gz: %v", err)
	}
	stData, err = artifacts.ReadState(stateDir, "janitor-test")
	if err != nil {
		t.Fatalf("read state after enforce: %v", err)
	}
	if stData.LastCleanupAt == nil || !stData.LastCleanupAt.Equal(now) {
		t.Fatalf("enforce LastCleanupAt = %v, want %v", stData.LastCleanupAt, now)
	}
}

package store

import (
	"context"
	"database/sql"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"testing"
	"time"

	"github.com/ypsilonmeister/quota-fleet/internal/config"
	"github.com/ypsilonmeister/quota-fleet/internal/quota"
)

func TestSimulateReaderReadOnlyDirAndInstanceMismatch(t *testing.T) {
	ctx := context.Background()
	dir := filepath.Join(t.TempDir(), "ro-dir")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	dbPath := filepath.Join(dir, "fleet.db")
	st, err := Open(ctx, dbPath, Options{InstanceID: "inst-sim"})
	if err != nil {
		t.Fatal(err)
	}
	if err := st.InitInstanceID(ctx, "inst-sim"); err != nil {
		t.Fatal(err)
	}
	t0 := time.Date(2026, 12, 28, 10, 0, 0, 0, time.UTC)
	if _, err := st.InsertUsageObservation(ctx, UsageObservation{
		At:           t0,
		PollSeconds:  60,
		Format:       quota.FormatV1,
		Status:       UsageHistoryOK,
		ContentHash:  "h1",
		SnapshotJSON: `{"format":"v1","schema_version":1,"generated_at":"2026-12-28T10:00:00Z","measured_at":"2026-12-28T10:00:00Z","pools":{}}`,
	}); err != nil {
		t.Fatal(err)
	}
	if err := st.Close(); err != nil {
		t.Fatal(err)
	}
	// Switch closed DB to rollback journal so SQLite can open it read-only inside a 0555 dir
	// without needing to create a -shm file.
	rawDB, err := sql.Open("sqlite", dbPath)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := rawDB.ExecContext(ctx, `PRAGMA journal_mode=DELETE`); err != nil {
		rawDB.Close()
		t.Fatal(err)
	}
	if err := rawDB.Close(); err != nil {
		t.Fatal(err)
	}

	infoBefore, err := os.Stat(dbPath)
	if err != nil {
		t.Fatal(err)
	}

	// Make directory and DB file strictly read-only.
	if err := os.Chmod(dbPath, 0o444); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(dir, 0o555); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_ = os.Chmod(dir, 0o755)
		_ = os.Chmod(dbPath, 0o644)
	})

	reader, err := NewSimulateReader(dbPath)
	if err != nil {
		t.Fatalf("NewSimulateReader: %v", err)
	}
	defer reader.Close()

	// Wrong instance_id must fail cleanly.
	if _, err := reader.Read(ctx, SimReadOptions{
		InstanceID: "wrong-inst",
		From:       t0,
		To:         t0.Add(time.Hour),
	}); !errors.Is(err, ErrInstanceMismatch) {
		t.Fatalf("expected ErrInstanceMismatch, got %v", err)
	}

	// Matching instance_id succeeds inside read-only directory.
	ds, err := reader.Read(ctx, SimReadOptions{
		InstanceID: "inst-sim",
		From:       t0,
		To:         t0.Add(time.Hour),
	})
	if err != nil {
		t.Fatalf("Read in 0555 dir failed: %v", err)
	}
	if len(ds.Snapshots) != 1 {
		t.Fatalf("expected 1 snapshot, got %d", len(ds.Snapshots))
	}

	infoAfter, err := os.Stat(dbPath)
	if err != nil {
		t.Fatal(err)
	}
	if !infoAfter.ModTime().Equal(infoBefore.ModTime()) || infoAfter.Size() != infoBefore.Size() {
		t.Fatalf("db file changed during read-only simulate: before=(%v,%d) after=(%v,%d)",
			infoBefore.ModTime(), infoBefore.Size(), infoAfter.ModTime(), infoAfter.Size())
	}
}

func TestSimulateReaderOlderDBDegradesCleanly(t *testing.T) {
	ctx := context.Background()
	dbPath := filepath.Join(t.TempDir(), "old.db")
	db, err := sql.Open("sqlite", dbPath)
	if err != nil {
		t.Fatal(err)
	}
	_, err = db.ExecContext(ctx, `
		CREATE TABLE meta (key TEXT PRIMARY KEY, value TEXT NOT NULL, updated_at TEXT NOT NULL);
		INSERT INTO meta (key, value, updated_at) VALUES ('instance_id', 'old-inst', '2026-12-01T00:00:00Z');
		CREATE TABLE jobs (
			id INTEGER PRIMARY KEY AUTOINCREMENT,
			request_id TEXT NOT NULL,
			title TEXT NOT NULL,
			status TEXT NOT NULL,
			agent TEXT NOT NULL,
			created_at TEXT NOT NULL,
			updated_at TEXT NOT NULL
		);
		INSERT INTO jobs (request_id, title, status, agent, created_at, updated_at)
		VALUES ('r1', 'secret title', 'done', 'codex', '2026-12-10T10:05:00Z', '2026-12-10T10:10:00Z');
	`)
	if err != nil {
		t.Fatal(err)
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}

	reader, err := NewSimulateReader(dbPath)
	if err != nil {
		t.Fatal(err)
	}
	defer reader.Close()

	from := time.Date(2026, 12, 10, 10, 0, 0, 0, time.UTC)
	ds, err := reader.Read(ctx, SimReadOptions{
		InstanceID: "old-inst",
		From:       from,
		To:         from.Add(time.Hour),
	})
	if err != nil {
		t.Fatalf("older DB read failed: %v", err)
	}
	if len(ds.Registrations) != 1 || ds.Registrations[0].AdmissionRequest != nil {
		t.Fatalf("unexpected registrations: %+v", ds.Registrations)
	}
	for _, want := range []string{"usage_snapshot_history", "cooldown_events", "jobs.admission_request", "usage_intervals"} {
		if !slices.Contains(ds.Unsupported, want) {
			t.Errorf("expected %q in Unsupported, got %v", want, ds.Unsupported)
		}
	}
}

func TestSimulateReaderCanonicalReconstructionAndWarmup(t *testing.T) {
	ctx := context.Background()
	dbPath := filepath.Join(t.TempDir(), "fleet.db")
	yes := true
	cfg := &config.Config{
		InstanceID: "inst-1",
		Quota:      config.QuotaConfig{GateMode: config.GateModeEnforce, Cooldown: config.CooldownConfig{Enabled: &yes}},
		Pools:      map[string]config.PoolConfig{"codex": {AppliesTo: []config.PoolTarget{{Agent: "codex"}}}},
	}
	st, err := Open(ctx, dbPath, Options{InstanceID: "inst-1", Config: cfg})
	if err != nil {
		t.Fatal(err)
	}
	if err := st.InitInstanceID(ctx, "inst-1"); err != nil {
		t.Fatal(err)
	}

	from := time.Date(2026, 12, 28, 12, 0, 0, 0, time.UTC)
	to := from.Add(2 * time.Hour)

	// 1. Pre-window done job terminated before from -> excluded from InitialActiveJobs.
	jOldDone, _, err := st.CreateJob(ctx, CreateJobParams{RequestID: "old-done", Title: "old done", Agent: "codex", Pool: "codex"})
	if err != nil {
		t.Fatal(err)
	}
	_, err = st.writeDB.ExecContext(ctx, `UPDATE jobs SET status='done', created_at=?, claimed_at=?, completed_at=?, updated_at=? WHERE id=?`,
		formatTime(from.Add(-2*time.Hour)), formatTime(from.Add(-90*time.Minute)), formatTime(from.Add(-30*time.Minute)), formatTime(from.Add(-30*time.Minute)), jOldDone.ID)
	if err != nil {
		t.Fatal(err)
	}

	// 2. Pre-window failed job whose updated_at >= from -> included in InitialActiveJobs.
	jActiveFail, _, err := st.CreateJob(ctx, CreateJobParams{RequestID: "active-fail", Title: "active fail", Agent: "codex", Pool: "codex"})
	if err != nil {
		t.Fatal(err)
	}
	_, err = st.writeDB.ExecContext(ctx, `UPDATE jobs SET status='failed', created_at=?, claimed_at=?, updated_at=? WHERE id=?`,
		formatTime(from.Add(-20*time.Minute)), formatTime(from.Add(-15*time.Minute)), formatTime(from.Add(10*time.Minute)), jActiveFail.ID)
	if err != nil {
		t.Fatal(err)
	}

	// 3. Pre-window held job released inside [from, to) -> InitialHeldBacklog only, NOT a new registration, NOT InitialActiveJobs.
	hPre, _, err := st.HoldJob(ctx, HoldJobParams{
		RequestID: "pre-held",
		Pool:      "codex",
		Payload: CreateJobParams{
			RequestID:        "pre-held",
			Title:            "pre held",
			Agent:            "codex",
			Pool:             "codex",
			AdmissionRequest: &AdmissionRequest{Agent: "codex", Pool: "codex"},
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	relPre, err := st.ReleaseHeld(ctx, ReleaseHeldParams{HeldID: hPre.ID, ExpectedVersion: hPre.Version, SelectedPool: "codex"})
	if err != nil {
		t.Fatal(err)
	}
	_, err = st.writeDB.ExecContext(ctx, `UPDATE held_jobs SET created_at=?, released_at=?, updated_at=? WHERE id=?`,
		formatTime(from.Add(-10*time.Minute)), formatTime(from.Add(5*time.Minute)), formatTime(from.Add(5*time.Minute)), hPre.ID)
	if err != nil {
		t.Fatal(err)
	}
	_, err = st.writeDB.ExecContext(ctx, `UPDATE jobs SET created_at=?, updated_at=? WHERE id=?`,
		formatTime(from.Add(5*time.Minute)), formatTime(from.Add(5*time.Minute)), relPre.Job.ID)
	if err != nil {
		t.Fatal(err)
	}

	// 4. In-window held job released inside [from, to) with manual release -> appears ONCE as held:<id> with manual note.
	hWin, _, err := st.HoldJob(ctx, HoldJobParams{
		RequestID: "win-held",
		Pool:      "codex",
		Payload: CreateJobParams{
			RequestID:        "win-held",
			Title:            "win held",
			Agent:            "codex",
			Pool:             "codex",
			AdmissionRequest: &AdmissionRequest{Role: "implement", Weight: "standard"},
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	relWin, err := st.ReleaseHeld(ctx, ReleaseHeldParams{
		HeldID:          hWin.ID,
		ExpectedVersion: hWin.Version,
		SelectedPool:    "codex",
		Gate: &GateDecision{
			Mode:          config.GateModeEnforce,
			RequestedPool: "codex",
			Decision:      "would_pass",
			SelectedPool:  "codex",
			Reason:        GateManualReleasePrefix + " manual",
			DecidedAt:     from.Add(25 * time.Minute),
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	_, err = st.writeDB.ExecContext(ctx, `UPDATE held_jobs SET created_at=?, released_at=?, updated_at=? WHERE id=?`,
		formatTime(from.Add(15*time.Minute)), formatTime(from.Add(25*time.Minute)), formatTime(from.Add(25*time.Minute)), hWin.ID)
	if err != nil {
		t.Fatal(err)
	}
	_, err = st.writeDB.ExecContext(ctx, `UPDATE jobs SET created_at=?, updated_at=? WHERE id=?`,
		formatTime(from.Add(25*time.Minute)), formatTime(from.Add(25*time.Minute)), relWin.Job.ID)
	if err != nil {
		t.Fatal(err)
	}

	// 5. In-window direct job -> appears once as job:<id>.
	jDirect, _, err := st.CreateJob(ctx, CreateJobParams{
		RequestID:        "win-direct",
		Title:            "win direct",
		Agent:            "codex",
		Pool:             "codex",
		AdmissionRequest: &AdmissionRequest{Agent: "codex", Pool: "codex"},
	})
	if err != nil {
		t.Fatal(err)
	}
	_, err = st.writeDB.ExecContext(ctx, `UPDATE jobs SET created_at=?, updated_at=? WHERE id=?`,
		formatTime(from.Add(30*time.Minute)), formatTime(from.Add(30*time.Minute)), jDirect.ID)
	if err != nil {
		t.Fatal(err)
	}

	// 6. Cooldown events before and inside window.
	_, err = st.writeDB.ExecContext(ctx, `
		INSERT INTO cooldown_events (pool, event, at, active_until, triggered_at, consecutive_hits, job_id, reason_code)
		VALUES
			('codex', 'triggered', ?, ?, ?, 1, NULL, ''),
			('codex', 'cleared', ?, ?, ?, 0, NULL, 'manual')
	`,
		formatTime(from.Add(-5*time.Minute)), formatTime(from.Add(10*time.Minute)), formatTime(from.Add(-5*time.Minute)),
		formatTime(from.Add(8*time.Minute)), formatTime(from.Add(10*time.Minute)), formatTime(from.Add(-5*time.Minute)),
	)
	if err != nil {
		t.Fatal(err)
	}

	if err := st.Close(); err != nil {
		t.Fatal(err)
	}

	reader, err := NewSimulateReader(dbPath)
	if err != nil {
		t.Fatal(err)
	}
	defer reader.Close()

	ds, err := reader.Read(ctx, SimReadOptions{InstanceID: "inst-1", From: from, To: to})
	if err != nil {
		t.Fatalf("Read: %v", err)
	}

	if len(ds.InitialActiveJobs) != 1 || ds.InitialActiveJobs[0].ID != jActiveFail.ID {
		t.Fatalf("InitialActiveJobs = %+v, want only job %d", ds.InitialActiveJobs, jActiveFail.ID)
	}
	if len(ds.InitialHeldBacklog) != 1 || ds.InitialHeldBacklog[0].HeldID != hPre.ID {
		t.Fatalf("InitialHeldBacklog = %+v, want only held %s", ds.InitialHeldBacklog, hPre.ID)
	}
	if len(ds.Registrations) != 2 {
		t.Fatalf("Registrations count = %d, want 2: %+v", len(ds.Registrations), ds.Registrations)
	}
	if ds.Registrations[0].HeldID != hWin.ID || !slices.Contains(ds.Registrations[0].ManualNotes, "gate_manual_release") {
		t.Fatalf("first registration = %+v, want held %s with gate_manual_release", ds.Registrations[0], hWin.ID)
	}
	if ds.Registrations[1].JobID != jDirect.ID || ds.Registrations[1].RecordedHeld {
		t.Fatalf("second registration = %+v, want direct job %d", ds.Registrations[1], jDirect.ID)
	}
	if cd, ok := ds.InitialCooldowns["codex"]; !ok || cd.ConsecutiveHits != 1 {
		t.Fatalf("InitialCooldowns = %+v, want active codex cooldown", ds.InitialCooldowns)
	}
	if len(ds.CooldownEvents) != 1 || ds.CooldownEvents[0].Event != "cleared" {
		t.Fatalf("CooldownEvents = %+v, want 1 cleared event", ds.CooldownEvents)
	}
}

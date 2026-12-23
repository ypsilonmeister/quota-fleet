package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"path/filepath"
	"slices"
	"testing"
	"time"

	"github.com/ypsilonmeister/quota-fleet/internal/config"
	"github.com/ypsilonmeister/quota-fleet/internal/quota"
)

func historyStore(t *testing.T, path string, enabled bool) *Store {
	t.Helper()
	yes := true
	cfg := &config.Config{
		Quota: config.QuotaConfig{GateMode: config.GateModeEnforce, Cooldown: config.CooldownConfig{Enabled: &yes},
			History: config.HistoryConfig{Enabled: &enabled}},
		Pools: map[string]config.PoolConfig{"p": {}},
	}
	st, err := Open(context.Background(), path, Options{Config: cfg})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })
	return st
}

func historyStrings(t *testing.T, st *Store, q string) []string {
	t.Helper()
	rows, err := st.writeDB.Query(q)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	var out []string
	for rows.Next() {
		var s string
		if err := rows.Scan(&s); err != nil {
			t.Fatal(err)
		}
		out = append(out, s)
	}
	return out
}

const cooldownEventSummary = `SELECT event || '/' || reason_code || '/' || consecutive_hits FROM cooldown_events ORDER BY id`

func hitCooldown(t *testing.T, st *Store, id string, retryAfter *time.Time) *Job {
	t.Helper()
	ctx := context.Background()
	if _, _, err := st.CreateJob(ctx, CreateJobParams{RequestID: id, Title: id, Pool: "p"}); err != nil {
		t.Fatal(err)
	}
	job, ok, err := st.Claim(ctx, 10)
	if err != nil || !ok {
		t.Fatalf("claim: %v %v", ok, err)
	}
	record := func() error {
		return st.withImmediateTx(ctx, func(conn *sql.Conn) error {
			_, _, err := st.recordCooldown(ctx, conn, job, "quota", time.Now(), retryAfter)
			return err
		})
	}
	if err := record(); err != nil {
		t.Fatal(err)
	}
	return job
}

func TestCooldownEvents(t *testing.T) {
	ctx := context.Background()
	st := historyStore(t, filepath.Join(t.TempDir(), "fleet.db"), true)

	job := hitCooldown(t, st, "first", nil)
	// Only last_job_id / last_pattern change: no event.
	record := func(retryAfter *time.Time, fail error) {
		t.Helper()
		err := st.withImmediateTx(ctx, func(conn *sql.Conn) error {
			job.ClaimedAt = nil
			if _, _, err := st.recordCooldown(ctx, conn, job, "again", time.Now(), retryAfter); err != nil {
				return err
			}
			return fail
		})
		if !errors.Is(err, fail) {
			t.Fatal(err)
		}
	}
	record(nil, nil)
	later := time.Now().Add(24 * time.Hour)
	boom := errors.New("boom")
	record(&later, boom) // rolled back: neither the state nor the event
	record(&later, nil)
	if ok, err := st.ClearCooldown(ctx, "p"); err != nil || !ok {
		t.Fatalf("manual clear: %v %v", ok, err)
	}

	success := hitCooldown(t, st, "second", nil)
	if _, err := st.writeDB.Exec(`UPDATE pool_cooldowns SET triggered_at=? WHERE pool='p'`,
		formatTime(success.ClaimedAt.Add(-time.Second))); err != nil {
		t.Fatal(err)
	}
	if _, err := st.Complete(ctx, success.ID, success.ClaimedBy, "ok"); err != nil {
		t.Fatal(err)
	}

	hitCooldown(t, st, "third", nil)
	now := time.Now().Add(time.Minute)
	short := 50
	snap := &quota.Snapshot{MeasuredAt: now, Pools: map[string]quota.PoolSnapshot{
		"p": {WeeklyRemainingPercent: 80, ShortRemainingPercent: &short, MeasuredAt: now},
	}}
	opts := quota.EvalOptions{Now: now, StaleAfter: time.Hour, Pools: st.config.Pools}
	if err := st.LoadCooldowns(ctx, snap, &opts); err != nil {
		t.Fatal(err)
	}

	want := []string{"triggered//1", "extended//1", "cleared/manual/0",
		"triggered//1", "cleared/success/0", "triggered//1", "cleared/snapshot_recovered/0"}
	if got := historyStrings(t, st, cooldownEventSummary); !slices.Equal(got, want) {
		t.Fatalf("events = %v, want %v", got, want)
	}
}

func TestCooldownEventsDisabledThenReconciled(t *testing.T) {
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "fleet.db")
	off := historyStore(t, path, false)
	hitCooldown(t, off, "first", nil)
	if err := off.ReconcileCooldownEvents(ctx, time.Now()); err != nil {
		t.Fatal(err)
	}
	if got := historyStrings(t, off, cooldownEventSummary); len(got) != 0 {
		t.Fatalf("disabled history wrote %v", got)
	}

	on := historyStore(t, path, true)
	for range 2 {
		if err := on.ReconcileCooldownEvents(ctx, time.Now()); err != nil {
			t.Fatal(err)
		}
	}
	if got, want := historyStrings(t, on, cooldownEventSummary), []string{"observed//1"}; !slices.Equal(got, want) {
		t.Fatalf("events = %v, want %v", got, want)
	}
	if _, err := off.ClearCooldown(ctx, "p"); err != nil {
		t.Fatal(err)
	}
	for range 2 {
		if err := on.ReconcileCooldownEvents(ctx, time.Now()); err != nil {
			t.Fatal(err)
		}
	}
	if got, want := historyStrings(t, on, cooldownEventSummary), []string{"observed//1", "observed/manual/0"}; !slices.Equal(got, want) {
		t.Fatalf("events = %v, want %v", got, want)
	}
}

// Within one second the stored text does not sort by time: ".15Z" < ".1Z" < "Z".
func TestPruneHistoryBoundaries(t *testing.T) {
	ctx := context.Background()
	st := historyStore(t, filepath.Join(t.TempDir(), "fleet.db"), true)
	base := time.Date(2026, 9, 1, 0, 0, 0, 0, time.UTC)
	ms := func(n int) time.Time { return base.Add(time.Duration(n) * time.Millisecond) }
	cutoff := ms(120)

	for _, span := range [][2]time.Time{
		{ms(0), ms(0)},                // no fraction, older: removed
		{ms(100), ms(100)},            // .1, older: removed
		{ms(100), ms(150)},            // spans the cutoff: kept
		{ms(150), ms(150)},            // newer: kept
		{ms(-7200_000), ms(3600_000)}, // long row spanning the cutoff: kept
	} {
		id, err := st.InsertUsageObservation(ctx, UsageObservation{At: span[0], PollSeconds: 60, Format: "v1", Status: UsageHistoryOK})
		if err != nil {
			t.Fatal(err)
		}
		if ok, err := st.ExtendUsageObservation(ctx, id, span[1]); err != nil || !ok {
			t.Fatalf("extend: %v %v", ok, err)
		}
	}

	event := func(pool, kind string, at time.Time, hits int) {
		t.Helper()
		if _, err := st.writeDB.Exec(`INSERT INTO cooldown_events (pool, event, at, active_until, triggered_at, consecutive_hits)
			VALUES (?,?,?,?,?,?)`, pool, kind, formatTime(at), formatTime(base), formatTime(base), hits); err != nil {
			t.Fatal(err)
		}
	}
	// Expired but never cleared: the latest one before the cutoff stays. .1 is older than .11.
	event("open", "triggered", ms(110), 2)
	event("open", "triggered", ms(100), 1)
	event("closed", "triggered", ms(0), 1)
	event("closed", "cleared", ms(100), 0)
	event("seen-closed", "observed", ms(0), 0)
	event("new", "triggered", ms(150), 1)

	if err := st.PruneHistory(ctx, cutoff); err != nil {
		t.Fatal(err)
	}
	if got, want := historyStrings(t, st, `SELECT CAST(id AS TEXT) FROM usage_snapshot_history ORDER BY id`), []string{"3", "4", "5"}; !slices.Equal(got, want) {
		t.Errorf("snapshot rows = %v, want %v", got, want)
	}
	got := historyStrings(t, st, `SELECT pool || '/' || consecutive_hits FROM cooldown_events ORDER BY id`)
	if want := []string{"open/2", "new/1"}; !slices.Equal(got, want) {
		t.Errorf("cooldown events = %v, want %v", got, want)
	}

	// Reconcile has to pick the latest event of one second by time, not by text or id.
	for i, at := range []time.Time{ms(150), ms(100), ms(0)} {
		event("p", "observed", at, []int{3, 1, 2}[i])
	}
	err := st.withImmediateTx(ctx, func(conn *sql.Conn) error {
		e, err := latestCooldownEvent(ctx, conn, "p")
		if err == nil && e.hits != 3 {
			err = fmt.Errorf("latest = %+v", e)
		}
		return err
	})
	if err != nil {
		t.Error(err)
	}
}

func TestOpenMigratesAdmissionRequest(t *testing.T) {
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "fleet.db")
	st := historyStore(t, path, true)
	old, _, err := st.CreateJob(ctx, CreateJobParams{RequestID: "old", Title: "old"})
	if err != nil {
		t.Fatal(err)
	}
	for _, q := range []string{`ALTER TABLE jobs DROP COLUMN admission_request`, `DROP TABLE usage_snapshot_history`, `DROP TABLE cooldown_events`} {
		if _, err := st.writeDB.Exec(q); err != nil {
			t.Fatal(err)
		}
	}
	_ = st.Close()

	st = historyStore(t, path, true)
	job, err := st.GetJob(ctx, old.ID)
	if err != nil || job.AdmissionRequest != nil {
		t.Fatalf("migrated job = %+v, %v", job, err)
	}
	want := &AdmissionRequest{Role: "fix", AltPools: []string{"q"}, HasSession: true}
	job, _, err = st.CreateJob(ctx, CreateJobParams{RequestID: "new", Title: "new", AdmissionRequest: want})
	if err != nil || job.AdmissionRequest == nil || job.AdmissionRequest.Role != "fix" || !job.AdmissionRequest.HasSession {
		t.Fatalf("new job = %+v, %v", job, err)
	}
}

package runtime

import (
	"context"
	"database/sql"
	"io"
	"log"
	"os"
	"path/filepath"
	"slices"
	"testing"
	"time"

	"github.com/ypsilonmeister/quota-fleet/internal/store"
)

func historyRows(t *testing.T, dbPath string) []string {
	t.Helper()
	db, err := sql.Open("sqlite", dbPath)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	rows, err := db.Query(`SELECT status || '/' || error_code || '/' || (content_hash <> '') || '/' || poll_seconds
		FROM usage_snapshot_history ORDER BY id`)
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

func TestSnapshotRecorder(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	dbPath, usage := filepath.Join(dir, "fleet.db"), filepath.Join(dir, "usage.json")
	st, err := store.Open(ctx, dbPath, store.Options{})
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	write := func(s string) {
		t.Helper()
		if err := os.WriteFile(usage, []byte(s), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	legacy := func(pct string) string {
		return `{"updatedAt":"2026-11-26T20:30:00Z","services":{"claude":{"remainingPercent":` + pct + `}}}`
	}
	now := time.Date(2026, 11, 26, 20, 30, 0, 0, time.UTC)
	logger := log.New(io.Discard, "", 0)
	newRecorder := func(file string) *snapshotRecorder {
		return newSnapshotRecorder(Options{Store: st, QuotaUsageFile: file, GateCheckInterval: time.Minute,
			Now: func() time.Time { return now }}, logger)
	}
	r := newRecorder(usage)
	tick := func(after time.Duration) {
		now = now.Add(after)
		r.tick(ctx)
	}

	write(legacy("50"))
	tick(0)
	tick(time.Minute) // same content: extended
	write(legacy("0"))
	tick(time.Minute) // changed: new row
	tick(time.Hour)   // not observed for an hour: the gap stays visible
	r = newRecorder(usage)
	tick(time.Second) // restart: new row
	write(`{broken`)
	tick(time.Minute)
	write(`[still broken`)
	tick(time.Minute) // same error code: one row
	if err := os.Remove(usage); err != nil {
		t.Fatal(err)
	}
	tick(time.Minute)

	ok := "ok//1/60"
	want := []string{ok, ok, ok, ok, "error/invalid_json/0/60", "error/read_error/0/60"}
	if got := historyRows(t, dbPath); !slices.Equal(got, want) {
		t.Fatalf("rows = %v, want %v", got, want)
	}

	r = newRecorder("")
	tick(time.Minute)
	if got := historyRows(t, dbPath); !slices.Equal(got, want) {
		t.Fatalf("empty usage_file wrote rows: %v", got)
	}

	// A failing store is only logged.
	_ = st.Close()
	r = newRecorder(usage)
	tick(time.Minute)
}

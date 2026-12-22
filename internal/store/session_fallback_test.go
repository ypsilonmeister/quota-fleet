package store

import (
	"context"
	"path/filepath"
	"testing"
)

// Issue #207: a database from before jobs.session_fallback gets the column.
func TestSessionFallbackColumnMigration(t *testing.T) {
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "fleet.db")
	st, err := Open(ctx, path, Options{})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := st.writeDB.ExecContext(ctx, `ALTER TABLE jobs DROP COLUMN session_fallback`); err != nil {
		t.Fatal(err)
	}
	if err := st.Close(); err != nil {
		t.Fatal(err)
	}
	st, err = Open(ctx, path, Options{})
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	job, _, err := st.CreateJob(ctx, CreateJobParams{RequestID: "r", Title: "r", Agent: "codex", SessionFallback: "no_session"})
	if err != nil || job.SessionFallback != "no_session" {
		t.Fatalf("job: %+v %v", job, err)
	}
}

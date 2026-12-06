package backup

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/ypsilonmeister/quota-fleet/internal/store"
)

func TestCreateFailuresPreservePublishedSnapshots(t *testing.T) {
	ctx := context.Background()
	source := filepath.Join(t.TempDir(), "fleet.db")
	st, err := store.Open(ctx, source, store.Options{})
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	if err := st.InitInstanceID(ctx, "backup-test"); err != nil {
		t.Fatal(err)
	}
	first, err := Create(ctx, source, "backup-test", 1)
	if err != nil {
		t.Fatal(err)
	}
	dir := filepath.Dir(first.Path)
	root, err := openDirectory(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer root.Close()
	lock, err := lockDirectory(root)
	if err != nil {
		t.Fatal(err)
	}
	_, lockErr := Create(ctx, source, "backup-test", 1)
	lock.Close()
	if lockErr == nil || !strings.Contains(lockErr.Error(), "retry") {
		t.Fatalf("expected retryable lock contention, got %v", lockErr)
	}

	injected := errors.New("injected failure")
	failed, err := create(ctx, source, "backup-test", 1,
		func(_ context.Context, _, stage, _ string) error {
			if err := os.WriteFile(stage, []byte("partial snapshot"), 0o600); err != nil {
				t.Fatal(err)
			}
			return injected
		}, (*os.Root).Remove)
	if failed.Path != "" || !errors.Is(err, injected) {
		t.Fatalf("copy failure: %+v, %v", failed, err)
	}

	corrupt, err := create(ctx, source, "backup-test", 1,
		func(_ context.Context, _, stage, _ string) error {
			return os.WriteFile(stage, []byte("corrupt snapshot"), 0o600)
		}, (*os.Root).Remove)
	if corrupt.Path != "" || err == nil || !strings.Contains(err.Error(), "validate snapshot") {
		t.Fatalf("validation failure: %+v, %v", corrupt, err)
	}
	entries, err := os.ReadDir(dir)
	if err != nil || len(entries) != 2 {
		t.Fatalf("expected just the first snapshot and the lock: %v, %v", entries, err)
	}
	if err := validateSnapshot(ctx, first.Path); err != nil {
		t.Fatal(err)
	}

	next, err := create(ctx, source, "backup-test", 1, vacuumSnapshot, func(_ *os.Root, name string) error {
		if name != filepath.Base(first.Path) {
			t.Fatalf("attempted to prune %q instead of %q", name, filepath.Base(first.Path))
		}
		return injected
	})
	if next.Path == "" || !errors.Is(err, injected) || !strings.Contains(err.Error(), next.Path) {
		t.Fatalf("pruning failure: %+v, %v", next, err)
	}
	for _, snapshot := range []Snapshot{first, next} {
		if err := validateSnapshot(ctx, snapshot.Path); err != nil {
			t.Fatal(err)
		}
	}
}

func TestCreateRejectsInvalidSourcesAndInventory(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	source := filepath.Join(dir, "fleet.db")
	if _, err := Create(ctx, source, "id", 1); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("missing source: %v", err)
	}
	if err := os.WriteFile(source, []byte("not SQLite"), 0o600); err != nil {
		t.Fatal(err)
	}
	if snapshot, err := Create(ctx, source, "id", 1); err == nil || snapshot.Path != "" {
		t.Fatalf("corrupt source: %+v, %v", snapshot, err)
	}
	link := filepath.Join(dir, "link.db")
	if err := os.Symlink(source, link); err != nil {
		t.Fatal(err)
	}
	if _, err := Create(ctx, link, "id", 1); err == nil || !strings.Contains(err.Error(), "resolved target") {
		t.Fatalf("symlink source: %v", err)
	}
	dest := source + ".quota-fleet-backups"
	if err := os.Chmod(dest, 0o755); err != nil {
		t.Fatal(err)
	}
	if _, err := Create(ctx, source, "id", 1); err == nil || !strings.Contains(err.Error(), "unsafe backup directory") {
		t.Fatalf("unsafe directory: %v", err)
	}
	if _, err := Latest(source); err == nil {
		t.Fatal("inspected unsafe directory")
	}
	if err := os.RemoveAll(dest); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(t.TempDir(), dest); err != nil {
		t.Fatal(err)
	}
	if _, err := Create(ctx, source, "id", 1); err == nil || !strings.Contains(err.Error(), "unsafe backup directory") {
		t.Fatalf("symlink backup directory: %v", err)
	}
}

package backup

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"syscall"
	"time"

	"golang.org/x/sys/unix"
	_ "modernc.org/sqlite"
)

func privateDirectory(info os.FileInfo) bool {
	return info.Mode().Perm()&0o077 == 0 && info.Sys().(*syscall.Stat_t).Uid == uint32(os.Geteuid())
}

func lockDirectory(root *os.Root) (*os.File, error) {
	file, err := root.OpenFile(".lock", os.O_CREATE|os.O_RDONLY|unix.O_NOFOLLOW|unix.O_NONBLOCK, 0o600)
	if err != nil {
		return nil, err
	}
	info, err := file.Stat()
	if err == nil && !info.Mode().IsRegular() {
		err = errors.New("backup lock must be a regular file")
	}
	if err == nil {
		err = unix.Flock(int(file.Fd()), unix.LOCK_EX|unix.LOCK_NB)
		if errors.Is(err, unix.EWOULDBLOCK) {
			err = errors.New("another backup is running for this database; retry after it finishes")
		}
	}
	if err != nil {
		file.Close()
		return nil, err
	}
	return file, nil
}

// Create returns the published snapshot even if a subsequent sync or pruning step fails.
func Create(ctx context.Context, dbPath, instanceID string, keep int) (Snapshot, error) {
	return create(ctx, dbPath, instanceID, keep, vacuumSnapshot, (*os.Root).Remove)
}

func create(ctx context.Context, dbPath, instanceID string, keep int,
	copySnapshot func(context.Context, string, string, string) error, remove func(*os.Root, string) error,
) (Snapshot, error) {
	if keep < 1 {
		return Snapshot{}, errors.New("backup retention must be positive")
	}
	source, dir, err := paths(dbPath)
	if err != nil {
		return Snapshot{}, fmt.Errorf("resolve database path: %w", err)
	}
	info, err := os.Lstat(source)
	if err != nil {
		return Snapshot{}, fmt.Errorf("inspect source database: %w", err)
	}
	if info.Mode()&os.ModeSymlink != 0 {
		return Snapshot{}, errors.New("source database is a symlink; pass its resolved target with --db")
	}
	if !info.Mode().IsRegular() {
		return Snapshot{}, errors.New("source database must be a regular file")
	}

	if err := os.Mkdir(dir, 0o700); err != nil && !errors.Is(err, os.ErrExist) {
		return Snapshot{}, fmt.Errorf("create backup directory: %w", err)
	}
	root, err := openDirectory(dir)
	if err != nil {
		return Snapshot{}, fmt.Errorf("open backup directory: %w", err)
	}
	defer root.Close()
	lock, err := lockDirectory(root)
	if err != nil {
		return Snapshot{}, fmt.Errorf("lock backup directory: %w", err)
	}
	defer lock.Close()

	snapshots, err := inventory(root)
	if err != nil {
		return Snapshot{}, fmt.Errorf("read backup inventory: %w", err)
	}
	generation, err := nextGeneration(snapshots)
	if err != nil {
		return Snapshot{}, err
	}
	staging, err := os.CreateTemp(dir, ".staging-*")
	if err != nil {
		return Snapshot{}, fmt.Errorf("reserve staging file: %w", err)
	}
	stagingBase := filepath.Base(staging.Name())
	defer root.Remove(stagingBase)
	if err := staging.Close(); err != nil {
		return Snapshot{}, fmt.Errorf("close staging file: %w", err)
	}
	if err := copySnapshot(ctx, source, staging.Name(), instanceID); err != nil {
		return Snapshot{}, err
	}
	if err := validateSnapshot(ctx, staging.Name()); err != nil {
		return Snapshot{}, fmt.Errorf("validate snapshot: %w", err)
	}
	if err := syncEntry(root, stagingBase); err != nil {
		return Snapshot{}, fmt.Errorf("sync snapshot: %w", err)
	}
	if err := ctx.Err(); err != nil {
		return Snapshot{}, err
	}
	completed := time.Now().UTC()
	name := generation + "-" + completed.Format(timestampLayout) + ".sqlite3"
	path := filepath.Join(dir, name)
	if err := root.Rename(stagingBase, name); err != nil {
		return Snapshot{}, fmt.Errorf("publish snapshot: %w", err)
	}

	result := Snapshot{path, completed}
	if err := syncEntry(root, "."); err != nil {
		return result, fmt.Errorf("published %q but could not sync its directory; durability is uncertain: %w", path, err)
	}
	pruneCount := len(snapshots) + 1 - keep
	if pruneCount <= 0 {
		return result, nil
	}
	var pruneErr error
	for _, old := range snapshots[:pruneCount] {
		if err := remove(root, filepath.Base(old.Path)); err != nil {
			pruneErr = fmt.Errorf("remove %q: %w", old.Path, err)
			break
		}
	}
	if err := errors.Join(pruneErr, syncEntry(root, ".")); err != nil {
		return result, fmt.Errorf("published %q but could not complete backup retention: %w", path, err)
	}
	return result, nil
}

func openReadOnly(path string) (*sql.DB, error) {
	uri := url.URL{Scheme: "file", Path: path, RawQuery: "mode=ro&_pragma=busy_timeout(5000)"}
	db, err := sql.Open("sqlite", uri.String())
	if err != nil {
		return nil, err
	}
	db.SetMaxOpenConns(1)
	return db, nil
}

func vacuumSnapshot(ctx context.Context, source, staging, instanceID string) error {
	db, err := openReadOnly(source)
	if err != nil {
		return err
	}
	defer db.Close()
	var recorded string
	err = db.QueryRowContext(ctx, `
		SELECT value FROM meta WHERE key = 'instance_id'
		AND (SELECT count(*) FROM sqlite_schema WHERE type = 'table'
		     AND name IN ('jobs', 'chain_runs', 'gate_decisions')) = 3
	`).Scan(&recorded)
	if err != nil {
		return fmt.Errorf("read initialized quota-fleet schema and instance_id: %w", err)
	}
	if recorded == "" || recorded != instanceID {
		return errors.New("source database instance_id does not match the configuration")
	}
	if _, err := db.ExecContext(ctx, "VACUUM INTO ?", staging); err != nil {
		return fmt.Errorf("create SQLite snapshot: %w", err)
	}
	return nil
}

func validateSnapshot(ctx context.Context, path string) (err error) {
	db, err := openReadOnly(path)
	if err != nil {
		return err
	}
	defer func() { err = errors.Join(err, db.Close()) }()
	var result string
	if err := db.QueryRowContext(ctx, "PRAGMA quick_check").Scan(&result); err != nil {
		return err
	}
	if result != "ok" {
		return fmt.Errorf("SQLite quick_check returned %q", result)
	}
	return nil
}

func syncEntry(root *os.Root, name string) error {
	file, err := root.Open(name)
	if err != nil {
		return err
	}
	return errors.Join(file.Sync(), file.Close())
}

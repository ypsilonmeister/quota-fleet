// Package backup creates and inventories quota-fleet SQLite snapshots.
package backup

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"time"
)

const timestampLayout = "20060102T150405.000000000Z"

var snapshotName = regexp.MustCompile(`^([0-9]{20})-([0-9]{8}T[0-9]{6}\.[0-9]{9}Z)\.sqlite3$`)

type Snapshot struct {
	Path        string
	CompletedAt time.Time
}

func paths(dbPath string) (source, dir string, err error) {
	absolute, err := filepath.Abs(dbPath)
	if err != nil {
		return "", "", err
	}
	parent, err := filepath.EvalSymlinks(filepath.Dir(absolute))
	if err != nil {
		return "", "", err
	}
	base := filepath.Base(absolute)
	return filepath.Join(parent, base), filepath.Join(parent, base+".quota-fleet-backups"), nil
}

func openDirectory(dir string) (*os.Root, error) {
	info, err := os.Lstat(dir)
	if err != nil {
		return nil, err
	}
	if !info.IsDir() || !privateDirectory(info) {
		return nil, fmt.Errorf("unsafe backup directory %q: expected a real, owner-only directory", dir)
	}
	root, err := os.OpenRoot(dir)
	if err != nil {
		return nil, err
	}
	opened, err := root.Stat(".")
	if err != nil {
		root.Close()
		return nil, err
	}
	if !os.SameFile(info, opened) || !privateDirectory(opened) {
		root.Close()
		return nil, fmt.Errorf("backup directory %q changed while opening it", dir)
	}
	return root, nil
}

// Latest inspects only directory entries and metadata. A missing inventory
// returns a zero Snapshot.
func Latest(dbPath string) (Snapshot, error) {
	_, dir, err := paths(dbPath)
	if errors.Is(err, os.ErrNotExist) {
		return Snapshot{}, nil
	}
	if err != nil {
		return Snapshot{}, err
	}
	root, err := openDirectory(dir)
	if errors.Is(err, os.ErrNotExist) {
		return Snapshot{}, nil
	}
	if err != nil {
		return Snapshot{}, err
	}
	defer root.Close()
	snapshots, err := inventory(root)
	if err != nil || len(snapshots) == 0 {
		return Snapshot{}, err
	}
	return snapshots[len(snapshots)-1], nil
}

func inventory(root *os.Root) ([]Snapshot, error) {
	entries, err := fs.ReadDir(root.FS(), ".")
	if err != nil {
		return nil, err
	}
	var snapshots []Snapshot
	for _, entry := range entries {
		match := snapshotName.FindStringSubmatch(entry.Name())
		if match == nil || match[1] == "00000000000000000000" {
			continue
		}
		completed, err := time.Parse(timestampLayout, match[2])
		if err != nil {
			continue
		}
		info, err := root.Lstat(entry.Name())
		if errors.Is(err, os.ErrNotExist) {
			// A concurrent backup may have pruned this entry.
			continue
		}
		if err != nil {
			return nil, err
		}
		if info.Mode().IsRegular() {
			snapshots = append(snapshots, Snapshot{filepath.Join(root.Name(), entry.Name()), completed})
		}
	}
	return snapshots, nil
}

func nextGeneration(snapshots []Snapshot) (string, error) {
	if len(snapshots) == 0 {
		return "00000000000000000001", nil
	}
	digits := []byte(filepath.Base(snapshots[len(snapshots)-1].Path)[:20])
	for i := len(digits) - 1; i >= 0; i-- {
		if digits[i] < '9' {
			digits[i]++
			return string(digits), nil
		}
		digits[i] = '0'
	}
	return "", errors.New("backup generation numbers exhausted")
}

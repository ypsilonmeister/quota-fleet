package artifacts

import (
	"compress/gzip"
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"strconv"
	"strings"

	"github.com/ypsilonmeister/quota-fleet/internal/adapter"
	"github.com/ypsilonmeister/quota-fleet/internal/config"
)

var (
	procAvailableFn   = procAvailable
	pidAliveFn        = pidAlive
	anyNonceRunningFn = anyNonceRunningInProc
)

type targetOutcome struct {
	Skipped         bool
	SkipReason      string
	CompressedFiles int
	Deleted         bool
	ReclaimedBytes  int64
	Err             error
}

// recheckFunc re-reads the job row from DB after acquiring worker locks and returns
// (stillValid, skipReason).
type recheckFunc func(ctx context.Context) (Action, bool, string, error)

func applyLocalJobTarget(
	ctx context.Context,
	target JobTarget,
	jobID int64,
	action Action,
	enforce bool,
	dbNonces []string,
	operatorStopped []string,
	recheck recheckFunc,
) targetOutcome {
	if err := ctx.Err(); err != nil {
		return targetOutcome{Err: err}
	}
	if target.RequiresWorktreeLock {
		unlock, err := acquireWorktreeLock()
		if err != nil {
			if errors.Is(err, ErrWorktreeBusy) {
				return targetOutcome{Skipped: true, SkipReason: "worktree_busy"}
			}
			return targetOutcome{Err: err}
		}
		defer unlock()
	}

	if recheck != nil {
		newAction, ok, reason, err := recheck(ctx)
		if err != nil {
			return targetOutcome{Err: err}
		}
		if !ok || newAction != action {
			if reason == "" {
				reason = "db_state_changed"
			}
			return targetOutcome{Skipped: true, SkipReason: reason}
		}
	}

	if err := procAvailableFn(); err != nil {
		return targetOutcome{Skipped: true, SkipReason: "process_check_failed"}
	}

	expandedBase := adapter.ExpandLocalTilde(target.BaseDir)
	runsDir := filepath.Join(expandedBase, ".fleet", "runs")
	var runsInfo os.FileInfo
	for _, dir := range []string{
		expandedBase,
		filepath.Join(expandedBase, ".fleet"),
		runsDir,
	} {
		info, err := os.Lstat(dir)
		if err != nil {
			if errors.Is(err, os.ErrNotExist) {
				return targetOutcome{}
			}
			return targetOutcome{Err: fmt.Errorf("lstat %q: %w", dir, err)}
		}
		if info.Mode()&os.ModeSymlink != 0 || !info.IsDir() {
			return targetOutcome{Skipped: true, SkipReason: "symlink"}
		}
		if dir == runsDir {
			runsInfo = info
		}
	}

	runsRoot, err := os.OpenRoot(runsDir)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return targetOutcome{}
		}
		return targetOutcome{Err: fmt.Errorf("open runs root: %w", err)}
	}
	defer runsRoot.Close()

	openedRuns, err := runsRoot.Stat(".")
	if err != nil {
		return targetOutcome{Err: fmt.Errorf("stat opened runs root: %w", err)}
	}
	if !os.SameFile(runsInfo, openedRuns) {
		return targetOutcome{Err: fmt.Errorf("runs dir %q changed while opening", runsDir)}
	}

	jobIDStr := strconv.FormatInt(jobID, 10)
	jobInfo, err := runsRoot.Lstat(jobIDStr)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return targetOutcome{}
		}
		return targetOutcome{Err: fmt.Errorf("lstat job dir %s: %w", jobIDStr, err)}
	}
	if jobInfo.Mode()&os.ModeSymlink != 0 || !jobInfo.IsDir() {
		return targetOutcome{Skipped: true, SkipReason: "symlink"}
	}

	opSet := make(map[string]struct{}, len(operatorStopped))
	for _, n := range operatorStopped {
		if n != "" {
			opSet[n] = struct{}{}
		}
	}
	nonceSet := make(map[string]struct{}, len(dbNonces))
	for _, n := range dbNonces {
		if n != "" {
			nonceSet[n] = struct{}{}
		}
	}

	// Collect sub-directories to inspect and verify none are symlinks.
	artifactDirs := []string{jobIDStr}
	var attemptRelDirs []string

	jobEntries, err := fs.ReadDir(runsRoot.FS(), jobIDStr)
	if err != nil {
		return targetOutcome{Err: fmt.Errorf("readdir job dir %s: %w", jobIDStr, err)}
	}
	for _, e := range jobEntries {
		name := e.Name()
		rel := filepath.Join(jobIDStr, name)
		if name == "attempts" {
			info, err := runsRoot.Lstat(rel)
			if err != nil {
				return targetOutcome{Err: fmt.Errorf("lstat %s: %w", rel, err)}
			}
			if info.Mode()&os.ModeSymlink != 0 || !info.IsDir() {
				return targetOutcome{Skipped: true, SkipReason: "symlink"}
			}
			attEntries, err := fs.ReadDir(runsRoot.FS(), rel)
			if err != nil {
				return targetOutcome{Err: fmt.Errorf("readdir %s: %w", rel, err)}
			}
			for _, ae := range attEntries {
				attRel := filepath.Join(rel, ae.Name())
				ainfo, err := runsRoot.Lstat(attRel)
				if err != nil {
					return targetOutcome{Err: fmt.Errorf("lstat %s: %w", attRel, err)}
				}
				if ainfo.Mode()&os.ModeSymlink != 0 {
					return targetOutcome{Skipped: true, SkipReason: "symlink"}
				}
				if !ainfo.IsDir() {
					continue
				}
				attemptRelDirs = append(attemptRelDirs, attRel)
				artifactDirs = append(artifactDirs, attRel)
				nonceSet[ae.Name()] = struct{}{}
			}
		} else if strings.HasPrefix(name, "attempt-") {
			info, err := runsRoot.Lstat(rel)
			if err != nil {
				return targetOutcome{Err: fmt.Errorf("lstat %s: %w", rel, err)}
			}
			if info.Mode()&os.ModeSymlink != 0 {
				return targetOutcome{Skipped: true, SkipReason: "symlink"}
			}
			if !info.IsDir() {
				continue
			}
			artifactDirs = append(artifactDirs, rel)
			if n := strings.TrimPrefix(name, "attempt-"); n != "" {
				nonceSet[n] = struct{}{}
			}
		}
	}

	// Pass 1 fencing check on every attempts/<nonce>/: verify existing owners without mutating yet.
	var ownerlessAttempts []string
	for _, attRel := range attemptRelDirs {
		nonce := filepath.Base(attRel)
		ownerRel := filepath.Join(attRel, "owner")
		state, skipReason := inspectOwner(runsRoot, ownerRel, attRel, nonce, opSet)
		switch state {
		case ownerCheckOK:
		case ownerCheckMissing:
			ownerlessAttempts = append(ownerlessAttempts, attRel)
		default:
			return targetOutcome{Skipped: true, SkipReason: skipReason}
		}
	}

	// PID file liveness check across job root, attempts/<nonce>/, and attempt-<nonce>/.
	for _, relDir := range artifactDirs {
		pidRel := filepath.Join(relDir, "agent.pid")
		if _, err := runsRoot.Lstat(pidRel); err != nil {
			if errors.Is(err, os.ErrNotExist) {
				continue
			}
			return targetOutcome{Err: fmt.Errorf("lstat %s: %w", pidRel, err)}
		}
		exitRel := filepath.Join(relDir, "agent.exit")
		hasExit := false
		if _, err := runsRoot.Lstat(exitRel); err == nil {
			hasExit = true
		}
		rawPID, err := readRootFileSmall(runsRoot, pidRel, 128)
		if err != nil {
			return targetOutcome{Skipped: true, SkipReason: "process_check_failed"}
		}
		pid, startTime, ok := parseAgentPID(rawPID)
		if !ok {
			if hasExit {
				continue
			}
			return targetOutcome{Skipped: true, SkipReason: "process_check_failed"}
		}
		// For legacy <pid>-only format, agent.exit implies termination (matches linuxFencedStageScript rule 5).
		if startTime == "" && hasExit {
			continue
		}
		nonce := ""
		if strings.HasPrefix(filepath.Base(filepath.Dir(relDir)), "attempts") {
			nonce = filepath.Base(relDir)
		}
		alive, reason := pidAliveFn(pid, startTime, nonce)
		if alive {
			if reason == "" {
				reason = "process_running"
			}
			return targetOutcome{Skipped: true, SkipReason: reason}
		}
	}

	// /proc environ scan for all known nonces.
	if running, reason := anyNonceRunningFn(nonceSet); running {
		if reason == "" {
			reason = "process_running"
		}
		return targetOutcome{Skipped: true, SkipReason: reason}
	}

	// For compression, validate all allowlist files and existing .gz files before any mutation.
	var candidates []compressCandidate
	if action == ActionCompress {
		var skipReason string
		var err error
		candidates, skipReason, err = collectCompressCandidates(runsRoot, artifactDirs)
		if err != nil {
			return targetOutcome{Err: err}
		}
		if skipReason != "" {
			return targetOutcome{Skipped: true, SkipReason: skipReason}
		}
	}

	// Revoke ownerless attempts only after all read-only safety checks and pre-validation passed.
	if enforce && len(ownerlessAttempts) > 0 {
		for _, attRel := range ownerlessAttempts {
			nonce := filepath.Base(attRel)
			ownerRel := filepath.Join(attRel, "owner")
			ok, skipReason := revokeOwnerlessAttempt(runsRoot, ownerRel, attRel, nonce, opSet, action == ActionCompress)
			if !ok {
				return targetOutcome{Skipped: true, SkipReason: skipReason}
			}
		}
	}

	switch action {
	case ActionCompress:
		return compressLocalCandidates(runsRoot, candidates, enforce)
	case ActionDelete:
		bytesCount, err := dirSizeLstat(runsRoot, jobIDStr)
		if err != nil {
			return targetOutcome{Err: fmt.Errorf("measure job dir %s: %w", jobIDStr, err)}
		}
		if enforce {
			if err := runsRoot.RemoveAll(jobIDStr); err != nil {
				return targetOutcome{Err: fmt.Errorf("remove job dir %s: %w", jobIDStr, err)}
			}
		}
		return targetOutcome{Deleted: true, ReclaimedBytes: bytesCount}
	default:
		return targetOutcome{}
	}
}

type ownerCheckState int

const (
	ownerCheckOK ownerCheckState = iota
	ownerCheckMissing
	ownerCheckSkip
)

func checkOwnerTarget(runsRoot *os.Root, attRel, nonce, target string, opStopped map[string]struct{}) (bool, string) {
	switch target {
	case "revoked":
		return true, ""
	case "run":
		for _, marker := range []string{"done", "stopped", "agent.exit"} {
			if _, err := runsRoot.Lstat(filepath.Join(attRel, marker)); err == nil {
				return true, ""
			}
		}
		if _, ok := opStopped[nonce]; ok {
			return true, ""
		}
		return false, "attempt_unconfirmed"
	default:
		return false, "unreadable_owner"
	}
}

func inspectOwner(
	runsRoot *os.Root,
	ownerRel string,
	attRel string,
	nonce string,
	opStopped map[string]struct{},
) (ownerCheckState, string) {
	info, err := runsRoot.Lstat(ownerRel)
	if errors.Is(err, os.ErrNotExist) {
		return ownerCheckMissing, ""
	}
	if err != nil {
		return ownerCheckSkip, "unreadable_owner"
	}
	if info.Mode()&os.ModeSymlink == 0 {
		return ownerCheckSkip, "unreadable_owner"
	}
	target, err := runsRoot.Readlink(ownerRel)
	if err != nil {
		return ownerCheckSkip, "unreadable_owner"
	}
	ok, reason := checkOwnerTarget(runsRoot, attRel, nonce, target, opStopped)
	if !ok {
		return ownerCheckSkip, reason
	}
	return ownerCheckOK, ""
}

func revokeOwnerlessAttempt(
	runsRoot *os.Root,
	ownerRel string,
	attRel string,
	nonce string,
	opStopped map[string]struct{},
	writeStoppedOnRevoke bool,
) (bool, string) {
	err := runsRoot.Symlink("revoked", ownerRel)
	if err == nil {
		if writeStoppedOnRevoke {
			if f, ferr := openRootFileNoFollow(runsRoot, filepath.Join(attRel, "stopped"), os.O_CREATE|os.O_WRONLY, 0o600); ferr == nil {
				_ = f.Close()
			}
		}
		return true, ""
	}
	if !errors.Is(err, os.ErrExist) {
		return false, "attempt_unconfirmed"
	}
	// Concurrent creator raced with us: re-inspect through runsRoot.
	state, reason := inspectOwner(runsRoot, ownerRel, attRel, nonce, opStopped)
	if state == ownerCheckOK {
		return true, ""
	}
	if reason == "" {
		reason = "attempt_unconfirmed"
	}
	return false, reason
}

type compressCandidate struct {
	srcRel     string
	gzRel      string
	srcInfo    os.FileInfo
	prevGZSize int64
}

func collectCompressCandidates(runsRoot *os.Root, relDirs []string) ([]compressCandidate, string, error) {
	var candidates []compressCandidate
	for _, relDir := range relDirs {
		entries, err := fs.ReadDir(runsRoot.FS(), relDir)
		if err != nil {
			return nil, "", fmt.Errorf("readdir %s: %w", relDir, err)
		}
		names := make(map[string]struct{}, len(entries))
		for _, e := range entries {
			names[e.Name()] = struct{}{}
		}
		for _, e := range entries {
			name := e.Name()
			if !IsCompressibleFile(name) {
				continue
			}
			srcRel := filepath.Join(relDir, name)
			gzRel := srcRel + ".gz"

			srcInfo, err := runsRoot.Lstat(srcRel)
			if err != nil {
				if errors.Is(err, os.ErrNotExist) {
					continue
				}
				return nil, "", fmt.Errorf("lstat %s: %w", srcRel, err)
			}
			if !srcInfo.Mode().IsRegular() {
				return nil, "symlink", nil
			}
			var prevGZSize int64
			if _, hasGZ := names[name+".gz"]; hasGZ {
				gzInfo, err := runsRoot.Lstat(gzRel)
				if err != nil && !errors.Is(err, os.ErrNotExist) {
					return nil, "", fmt.Errorf("lstat %s: %w", gzRel, err)
				}
				if err == nil {
					if !gzInfo.Mode().IsRegular() {
						return nil, "symlink", nil
					}
					prevGZSize = gzInfo.Size()
				}
			}
			candidates = append(candidates, compressCandidate{
				srcRel:     srcRel,
				gzRel:      gzRel,
				srcInfo:    srcInfo,
				prevGZSize: prevGZSize,
			})
		}
	}
	return candidates, "", nil
}

func compressLocalCandidates(runsRoot *os.Root, candidates []compressCandidate, enforce bool) targetOutcome {
	var out targetOutcome
	if !enforce {
		out.CompressedFiles = len(candidates)
		return out
	}
	for _, c := range candidates {
		gzSize, err := compressLocalFileAtomic(runsRoot, c.srcRel, c.gzRel, c.srcInfo)
		if err != nil {
			out.Err = err
			return out
		}
		out.CompressedFiles++
		if saved := c.srcInfo.Size() + c.prevGZSize - gzSize; saved > 0 {
			out.ReclaimedBytes += saved
		}
	}
	return out
}

func createRootTempFile(runsRoot *os.Root, dirRel string) (*os.File, string, error) {
	var buf [8]byte
	for i := 0; i < 64; i++ {
		if _, err := rand.Read(buf[:]); err != nil {
			return nil, "", fmt.Errorf("generate temp suffix: %w", err)
		}
		name := ".qf-compress-" + hex.EncodeToString(buf[:]) + ".tmp"
		rel := filepath.Join(dirRel, name)
		f, err := openRootFileNoFollow(runsRoot, rel, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600)
		if errors.Is(err, os.ErrExist) {
			continue
		}
		if err != nil {
			return nil, "", err
		}
		return f, rel, nil
	}
	return nil, "", errors.New("exhausted temp filename retries")
}

func compressLocalFileAtomic(runsRoot *os.Root, srcRel, gzRel string, expected os.FileInfo) (int64, error) {
	srcFile, err := openRootFileNoFollow(runsRoot, srcRel, os.O_RDONLY, 0)
	if err != nil {
		return 0, fmt.Errorf("open %s: %w", srcRel, err)
	}
	defer srcFile.Close()

	openedInfo, err := srcFile.Stat()
	if err != nil {
		return 0, fmt.Errorf("fstat %s: %w", srcRel, err)
	}
	if !openedInfo.Mode().IsRegular() || !os.SameFile(expected, openedInfo) {
		return 0, fmt.Errorf("file %s changed while opening", srcRel)
	}

	tmp, tmpRel, err := createRootTempFile(runsRoot, filepath.Dir(srcRel))
	if err != nil {
		return 0, fmt.Errorf("create temp file in %s: %w", filepath.Dir(srcRel), err)
	}
	keepTmp := false
	defer func() {
		if !keepTmp {
			_ = runsRoot.Remove(tmpRel)
		}
	}()
	if err := tmp.Chmod(0o600); err != nil {
		_ = tmp.Close()
		return 0, fmt.Errorf("chmod temp file: %w", err)
	}

	gw := gzip.NewWriter(tmp)
	if _, err := io.Copy(gw, srcFile); err != nil {
		_ = gw.Close()
		_ = tmp.Close()
		return 0, fmt.Errorf("gzip %s: %w", srcRel, err)
	}
	if err := gw.Close(); err != nil {
		_ = tmp.Close()
		return 0, fmt.Errorf("close gzip %s: %w", srcRel, err)
	}
	if err := tmp.Sync(); err != nil {
		_ = tmp.Close()
		return 0, fmt.Errorf("sync temp file: %w", err)
	}
	tmpInfo, err := tmp.Stat()
	if err != nil {
		_ = tmp.Close()
		return 0, fmt.Errorf("stat temp file: %w", err)
	}
	if err := tmp.Close(); err != nil {
		return 0, fmt.Errorf("close temp file: %w", err)
	}
	modTime := openedInfo.ModTime()
	_ = runsRoot.Chtimes(tmpRel, modTime, modTime)

	if err := runsRoot.Rename(tmpRel, gzRel); err != nil {
		return 0, fmt.Errorf("rename %s -> %s: %w", tmpRel, gzRel, err)
	}
	keepTmp = true

	if err := runsRoot.Remove(srcRel); err != nil {
		return tmpInfo.Size(), fmt.Errorf("remove source %s: %w", srcRel, err)
	}
	return tmpInfo.Size(), nil
}

func readRootFileSmall(root *os.Root, rel string, maxBytes int64) (string, error) {
	f, err := openRootFileNoFollow(root, rel, os.O_RDONLY, 0)
	if err != nil {
		return "", err
	}
	defer f.Close()
	info, err := f.Stat()
	if err != nil || !info.Mode().IsRegular() {
		return "", errors.New("not a regular file")
	}
	data, err := io.ReadAll(io.LimitReader(f, maxBytes))
	if err != nil {
		return "", err
	}
	return string(data), nil
}

func parseAgentPID(raw string) (pid int, startTime string, ok bool) {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return 0, "", false
	}
	fields := strings.Fields(trimmed)
	if len(fields) < 1 || len(fields) > 2 {
		return 0, "", false
	}
	p, err := strconv.Atoi(fields[0])
	if err != nil || p <= 0 {
		return 0, "", false
	}
	st := ""
	if len(fields) == 2 {
		if !allDigits(fields[1]) {
			return 0, "", false
		}
		st = fields[1]
	}
	return p, st, true
}

func allDigits(s string) bool {
	if s == "" {
		return false
	}
	for i := 0; i < len(s); i++ {
		if s[i] < '0' || s[i] > '9' {
			return false
		}
	}
	return true
}

func dirSizeLstat(root *os.Root, rel string) (int64, error) {
	var total int64
	err := fs.WalkDir(root.FS(), rel, func(p string, d fs.DirEntry, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}
		info, err := root.Lstat(p)
		if err != nil {
			return err
		}
		if info.Mode().IsRegular() {
			total += info.Size()
		}
		return nil
	})
	return total, err
}

// ScanLocalInventory scans .fleet/runs/ directories under all configured local Linux hosts'
// workdir_root and any extraWorkdirs. It is read-only and never follows symlinks.
func ScanLocalInventory(cfg *config.Config, extraWorkdirs []string) (InventoryStats, bool, error) {
	var stats InventoryStats
	if cfg == nil {
		return stats, false, nil
	}

	seenRuns := make(map[string]struct{})
	hasAnyLocalHost := false
	hasAccessibleRoot := false

	scanBase := func(host config.HostConfig, base string) {
		base = strings.TrimSpace(base)
		if base == "" {
			return
		}
		expanded := adapter.ExpandLocalTilde(base)
		if config.PathDenied(base, host.DenyPaths) || config.PathDenied(expanded, host.DenyPaths) {
			return
		}
		runsDir := filepath.Join(expanded, ".fleet", "runs")
		if config.PathDenied(runsDir, host.DenyPaths) {
			return
		}
		for _, check := range []string{expanded, filepath.Join(expanded, ".fleet"), runsDir} {
			info, err := os.Lstat(check)
			if err != nil || info.Mode()&os.ModeSymlink != 0 || !info.IsDir() {
				return
			}
		}
		cleanKey := filepath.Clean(runsDir)
		if _, dup := seenRuns[cleanKey]; dup {
			return
		}
		seenRuns[cleanKey] = struct{}{}
		s, err := scanSingleRunsDir(runsDir)
		if err != nil {
			return
		}
		stats.TotalBytes += s.TotalBytes
		stats.FileCount += s.FileCount
		stats.JobDirCount += s.JobDirCount
		stats.CompressedFileCount += s.CompressedFileCount
	}

	for _, host := range cfg.Hosts {
		if strings.EqualFold(strings.TrimSpace(host.OS), "windows") || !IsLocalHost(host) {
			continue
		}
		hasAnyLocalHost = true
		root := strings.TrimSpace(host.WorkdirRoot)
		if root == "" {
			stats.HostsSkipped++
			continue
		}
		expandedRoot := adapter.ExpandLocalTilde(root)
		if config.PathDenied(root, host.DenyPaths) || config.PathDenied(expandedRoot, host.DenyPaths) {
			stats.HostsSkipped++
			continue
		}
		info, err := os.Lstat(expandedRoot)
		if err != nil || info.Mode()&os.ModeSymlink != 0 || !info.IsDir() {
			stats.HostsSkipped++
			continue
		}
		hasAccessibleRoot = true
		stats.HostsScanned++

		entries, err := os.ReadDir(expandedRoot)
		if err != nil {
			continue
		}
		for _, e := range entries {
			name := e.Name()
			child := filepath.Join(expandedRoot, name)
			cinfo, err := os.Lstat(child)
			if err != nil || cinfo.Mode()&os.ModeSymlink != 0 || !cinfo.IsDir() {
				continue
			}
			if name == config.ManagedWorktreeDir || name == config.ManagedArchiveDir {
				subEntries, err := os.ReadDir(child)
				if err != nil {
					continue
				}
				for _, se := range subEntries {
					subPath := filepath.Join(child, se.Name())
					sinfo, err := os.Lstat(subPath)
					if err != nil || sinfo.Mode()&os.ModeSymlink != 0 || !sinfo.IsDir() {
						continue
					}
					scanBase(host, subPath)
				}
				continue
			}
			scanBase(host, child)
		}
	}

	for _, wd := range extraWorkdirs {
		// extraWorkdirs are matched against all local hosts' deny_paths (conservative).
		denied := false
		for _, host := range cfg.Hosts {
			if !IsLocalHost(host) || strings.EqualFold(strings.TrimSpace(host.OS), "windows") {
				continue
			}
			expanded := adapter.ExpandLocalTilde(wd)
			if config.PathDenied(wd, host.DenyPaths) || config.PathDenied(expanded, host.DenyPaths) {
				denied = true
				break
			}
		}
		if denied {
			continue
		}
		scanBase(config.HostConfig{}, wd)
	}

	return stats, hasAnyLocalHost && hasAccessibleRoot, nil
}

func scanSingleRunsDir(runsDir string) (InventoryStats, error) {
	var stats InventoryStats
	root, err := os.OpenRoot(runsDir)
	if err != nil {
		return stats, err
	}
	defer root.Close()

	topEntries, err := fs.ReadDir(root.FS(), ".")
	if err != nil {
		return stats, err
	}
	for _, te := range topEntries {
		name := te.Name()
		tinfo, err := root.Lstat(name)
		if err != nil || tinfo.Mode()&os.ModeSymlink != 0 || !tinfo.IsDir() {
			continue
		}
		stats.JobDirCount++
		_ = fs.WalkDir(root.FS(), name, func(p string, d fs.DirEntry, walkErr error) error {
			if walkErr != nil {
				return nil
			}
			info, err := root.Lstat(p)
			if err != nil {
				return nil
			}
			if info.Mode()&os.ModeSymlink != 0 {
				if d.IsDir() {
					return fs.SkipDir
				}
				return nil
			}
			if info.Mode().IsRegular() {
				stats.FileCount++
				stats.TotalBytes += info.Size()
				if IsCompressedArtifactFile(filepath.Base(p)) {
					stats.CompressedFileCount++
				}
			}
			return nil
		})
	}
	return stats, nil
}

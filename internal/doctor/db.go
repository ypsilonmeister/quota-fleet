package doctor

import (
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"strings"

	"github.com/ypsilonmeister/quota-fleet/internal/config"
)

var sqliteHeaderMagic = []byte("SQLite format 3\x00")

var requiredDBTables = []string{
	"meta",
	"jobs",
	"held_jobs",
	"host_gate",
	"agent_versions",
	"chain_runs",
}

type dbFileState struct {
	Exists       bool
	IsRegular    bool
	PermOK       bool
	HeaderOK     bool
	PageSize     int
	WALPresent   bool
	WALBytes     int64
	SHMPresent   bool
	SHMBytes     int64
	Checks       []Check
}

func checkDatabase(ctx context.Context, dbPath string, cfg *config.Config, isLinux bool, opts Options) dbFileState {
	st := dbFileState{}

	if dbPath == "" {
		st.Checks = append(st.Checks, Check{
			ID:         "db.file",
			Category:   "db",
			Target:     "fleet.db",
			Status:     StatusWarn,
			ReasonCode: ReasonDBNotInitialized,
			Message:    "database file path is not initialized",
			Hint:       "Start quota-fleet serve once to initialize the SQLite database, then re-run doctor",
		})
		appendDBContentChecks(ctx, &st, cfg, opts)
		return st
	}

	linfo, err := os.Lstat(dbPath)
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			st.Checks = append(st.Checks, Check{
				ID:         "db.file",
				Category:   "db",
				Target:     dbPath,
				Status:     StatusWarn,
				ReasonCode: ReasonDBNotInitialized,
				Message:    "SQLite database file does not exist yet",
				Hint:       "This is normal before the first quota-fleet serve startup; re-run doctor after starting serve",
			})
			appendDBContentChecks(ctx, &st, cfg, opts)
			return st
		}
		st.Checks = append(st.Checks, Check{
			ID:         "db.file",
			Category:   "db",
			Target:     dbPath,
			Status:     StatusFail,
			ReasonCode: ReasonDBPermissionDenied,
			Message:    "unable to inspect SQLite database file",
			Hint:       "Verify directory and file permissions for the database path",
		})
		appendDBContentChecks(ctx, &st, cfg, opts)
		return st
	}

	info, err := os.Stat(dbPath)
	if err != nil {
		st.Checks = append(st.Checks, Check{
			ID:         "db.file",
			Category:   "db",
			Target:     dbPath,
			Status:     StatusFail,
			ReasonCode: ReasonDBNotRegularFile,
			Message:    "database path target cannot be resolved as a regular file",
			Hint:       "Verify that the database path points to a valid regular SQLite file",
		})
		appendDBContentChecks(ctx, &st, cfg, opts)
		return st
	}

	st.Exists = true
	if !info.Mode().IsRegular() || linfo.IsDir() {
		st.Checks = append(st.Checks, Check{
			ID:         "db.file",
			Category:   "db",
			Target:     dbPath,
			Status:     StatusFail,
			ReasonCode: ReasonDBNotRegularFile,
			Message:    "database path is not a regular file",
			Hint:       "Ensure the database path is a regular file and not a directory or special file",
		})
		appendDBContentChecks(ctx, &st, cfg, opts)
		return st
	}
	st.IsRegular = true

	// Observe -wal and -shm sidecars without creating or opening them.
	walPath := dbPath + "-wal"
	shmPath := dbPath + "-shm"
	if wInfo, wErr := os.Stat(walPath); wErr == nil && wInfo.Mode().IsRegular() {
		st.WALPresent = true
		st.WALBytes = wInfo.Size()
	}
	if sInfo, sErr := os.Stat(shmPath); sErr == nil && sInfo.Mode().IsRegular() {
		st.SHMPresent = true
		st.SHMBytes = sInfo.Size()
	}

	fileDetail := map[string]any{
		"mode":        fmt.Sprintf("%04o", info.Mode().Perm()),
		"size_bytes":  info.Size(),
		"wal_present": st.WALPresent,
		"wal_bytes":   st.WALBytes,
		"shm_present": st.SHMPresent,
		"shm_bytes":   st.SHMBytes,
	}

	// Check POSIX R_OK|W_OK on dbPath and existing -wal/-shm sidecars.
	if !isLinux {
		st.Checks = append(st.Checks, Check{
			ID:         "db.file",
			Category:   "db",
			Target:     dbPath,
			Status:     StatusSkip,
			ReasonCode: ReasonUnsupportedServerOS,
			Message:    "POSIX database permission check is supported on Linux only",
			Detail:     fileDetail,
		})
	} else {
		okMain, errMain := checkAccess(dbPath, true, true, false)
		okWAL := true
		if st.WALPresent {
			var errWAL error
			okWAL, errWAL = checkAccess(walPath, true, true, false)
			if errWAL != nil && !errors.Is(errWAL, ErrFSUnsupported) {
				okWAL = false
			}
		}
		okSHM := true
		if st.SHMPresent {
			var errSHM error
			okSHM, errSHM = checkAccess(shmPath, true, true, false)
			if errSHM != nil && !errors.Is(errSHM, ErrFSUnsupported) {
				okSHM = false
			}
		}
		if errors.Is(errMain, ErrFSUnsupported) {
			st.Checks = append(st.Checks, Check{
				ID:         "db.file",
				Category:   "db",
				Target:     dbPath,
				Status:     StatusSkip,
				ReasonCode: ReasonUnsupportedServerOS,
				Message:    "database permission check unsupported on this platform",
				Detail:     fileDetail,
			})
		} else if errMain != nil || !okMain || !okWAL || !okSHM {
			st.Checks = append(st.Checks, Check{
				ID:         "db.file",
				Category:   "db",
				Target:     dbPath,
				Status:     StatusFail,
				ReasonCode: ReasonDBPermissionDenied,
				Message:    "SQLite database or WAL/SHM sidecar is not readable and writable by current user",
				Hint:       "Ensure the quota-fleet runtime user owns and has read/write access to fleet.db, fleet.db-wal, and fleet.db-shm",
				Detail:     fileDetail,
			})
		} else {
			st.PermOK = true
			st.Checks = append(st.Checks, Check{
				ID:         "db.file",
				Category:   "db",
				Target:     dbPath,
				Status:     StatusPass,
				ReasonCode: ReasonOK,
				Message:    "SQLite database file is accessible",
				Detail:     fileDetail,
			})
		}
	}

	// Pure POSIX 100-byte SQLite header check (never opens SQLite driver or touches locks/-shm).
	hdrCheck, hdrOK, pageSize := checkSQLiteHeader(dbPath, st.WALPresent, st.WALBytes, st.SHMPresent, st.SHMBytes)
	st.HeaderOK = hdrOK
	st.PageSize = pageSize
	st.Checks = append(st.Checks, hdrCheck)

	appendDBContentChecks(ctx, &st, cfg, opts)
	return st
}

func checkSQLiteHeader(dbPath string, walPresent bool, walBytes int64, shmPresent bool, shmBytes int64) (Check, bool, int) {
	detail := map[string]any{
		"wal_present": walPresent,
		"wal_bytes":   walBytes,
		"shm_present": shmPresent,
		"shm_bytes":   shmBytes,
	}
	f, err := os.Open(dbPath)
	if err != nil {
		if errors.Is(err, fs.ErrPermission) {
			return Check{
				ID:         "db.header",
				Category:   "db",
				Target:     dbPath,
				Status:     StatusFail,
				ReasonCode: ReasonDBPermissionDenied,
				Message:    "unable to open SQLite database file for header inspection",
				Hint:       "Verify read permissions on the database file",
				Detail:     detail,
			}, false, 0
		}
		return Check{
			ID:         "db.header",
			Category:   "db",
			Target:     dbPath,
			Status:     StatusFail,
			ReasonCode: ReasonDBCorruptHeader,
			Message:    "unable to read SQLite database header",
			Hint:       "Verify the database file is intact and readable",
			Detail:     detail,
		}, false, 0
	}
	defer f.Close()

	var hdr [100]byte
	if _, err := io.ReadFull(f, hdr[:]); err != nil {
		return Check{
			ID:         "db.header",
			Category:   "db",
			Target:     dbPath,
			Status:     StatusFail,
			ReasonCode: ReasonDBCorruptHeader,
			Message:    "SQLite database file is truncated (fewer than 100 header bytes)",
			Hint:       "Verify the database file is a valid SQLite 3 database",
			Detail:     detail,
		}, false, 0
	}
	if !bytes.Equal(hdr[:16], sqliteHeaderMagic) {
		return Check{
			ID:         "db.header",
			Category:   "db",
			Target:     dbPath,
			Status:     StatusFail,
			ReasonCode: ReasonDBCorruptHeader,
			Message:    "SQLite database header magic is invalid",
			Hint:       "Verify the database path points to a valid SQLite 3 database",
			Detail:     detail,
		}, false, 0
	}

	rawPageSize := binary.BigEndian.Uint16(hdr[16:18])
	pageSize := int(rawPageSize)
	if rawPageSize == 1 {
		pageSize = 65536
	}
	if !isValidSQLitePageSize(pageSize) {
		return Check{
			ID:         "db.header",
			Category:   "db",
			Target:     dbPath,
			Status:     StatusFail,
			ReasonCode: ReasonDBCorruptHeader,
			Message:    "SQLite database header page size is invalid",
			Hint:       "Verify the database file is not corrupted",
			Detail:     detail,
		}, false, 0
	}

	detail["page_size"] = pageSize
	return Check{
		ID:         "db.header",
		Category:   "db",
		Target:     dbPath,
		Status:     StatusPass,
		ReasonCode: ReasonOK,
		Message:    "SQLite 3 database header is valid",
		Detail:     detail,
	}, true, pageSize
}

func isValidSQLitePageSize(n int) bool {
	if n < 512 || n > 65536 {
		return false
	}
	return n&(n-1) == 0
}

func appendDBContentChecks(ctx context.Context, st *dbFileState, cfg *config.Config, opts Options) {
	if opts.DBReader == nil {
		reason := ReasonDBContentCheckSkipped
		msg := "direct SQLite read skipped in read-only mode"
		hint := "Pass --probe-api to inspect live serve state without opening SQLite directly"
		if !st.Exists {
			reason = ReasonDBNotInitialized
			msg = "database not initialized; content checks skipped"
			hint = ""
		}
		st.Checks = append(st.Checks,
			Check{
				ID:         "db.integrity",
				Category:   "db",
				Status:     StatusSkip,
				ReasonCode: reason,
				Message:    msg,
				Hint:       hint,
			},
			Check{
				ID:         "db.instance_id",
				Category:   "db",
				Status:     StatusSkip,
				ReasonCode: reason,
				Message:    msg,
				Hint:       hint,
			},
		)
		return
	}

	// Immutable DBReader injected (test/verified read-only input).
	tables, err := opts.DBReader.TableNames(ctx)
	if err != nil {
		st.Checks = append(st.Checks, Check{
			ID:         "db.integrity",
			Category:   "db",
			Status:     StatusFail,
			ReasonCode: ReasonDBUnreadableOrCorrupt,
			Message:    "failed to read database schema from immutable snapshot",
			Hint:       "Inspect database integrity using offline SQLite tooling",
		})
	} else {
		present := make(map[string]struct{}, len(tables))
		for _, t := range tables {
			present[t] = struct{}{}
		}
		var missing []string
		for _, req := range requiredDBTables {
			if _, ok := present[req]; !ok {
				missing = append(missing, req)
			}
		}
		if len(missing) > 0 {
			st.Checks = append(st.Checks, Check{
				ID:         "db.integrity",
				Category:   "db",
				Status:     StatusFail,
				ReasonCode: ReasonDBSchemaMissingTables,
				Message:    "required database tables are missing",
				Hint:       "Ensure the database was initialized by quota-fleet serve",
				Detail: map[string]any{
					"missing_tables": missing,
				},
			})
		} else {
			st.Checks = append(st.Checks, Check{
				ID:         "db.integrity",
				Category:   "db",
				Status:     StatusPass,
				ReasonCode: ReasonOK,
				Message:    "required database tables are present",
				Detail: map[string]any{
					"table_count": len(tables),
				},
			})
		}
	}

	instID, found, err := opts.DBReader.InstanceID(ctx)
	if err != nil {
		st.Checks = append(st.Checks, Check{
			ID:         "db.instance_id",
			Category:   "db",
			Status:     StatusFail,
			ReasonCode: ReasonDBUnreadableOrCorrupt,
			Message:    "failed to read instance_id from database metadata",
			Hint:       "Inspect database integrity using offline SQLite tooling",
		})
		return
	}
	instID = strings.TrimSpace(instID)
	if !found || instID == "" {
		st.Checks = append(st.Checks, Check{
			ID:         "db.instance_id",
			Category:   "db",
			Status:     StatusWarn,
			ReasonCode: ReasonDBInstanceIDUnset,
			Message:    "database metadata does not have instance_id recorded yet",
			Hint:       "Start quota-fleet serve to initialize database metadata",
		})
		return
	}
	if cfg != nil && strings.TrimSpace(cfg.InstanceID) != "" && instID != strings.TrimSpace(cfg.InstanceID) {
		st.Checks = append(st.Checks, Check{
			ID:         "db.instance_id",
			Category:   "db",
			Status:     StatusFail,
			ReasonCode: ReasonDBInstanceIDMismatch,
			Message:    "database instance_id does not match configured instance_id",
			Hint:       "Verify that fleet.yaml points to the intended state_dir and fleet.db",
		})
		return
	}
	st.Checks = append(st.Checks, Check{
		ID:         "db.instance_id",
		Category:   "db",
		Status:     StatusPass,
		ReasonCode: ReasonOK,
		Message:    "database instance_id matches configuration",
	})
}

package doctor

import (
	"time"

	"github.com/ypsilonmeister/quota-fleet/internal/backup"
)

const (
	ReasonBackupNotFound            = "backup_not_found"
	ReasonBackupInventoryUnreadable = "backup_inventory_unreadable"
)

func checkBackup(dbPath string) Check {
	check := Check{ID: "db.backup", Category: "db", Status: StatusSkip, ReasonCode: ReasonBackupNotFound}
	if dbPath == "" {
		check.Message = "database path is unavailable; backup inventory skipped"
		return check
	}
	snapshot, err := backup.Latest(dbPath)
	switch {
	case err != nil:
		check.Status = StatusWarn
		check.ReasonCode = ReasonBackupInventoryUnreadable
		check.Message = "unable to safely inspect the backup directory"
	case snapshot.Path == "":
		check.Message = "no quota-fleet backups found"
	default:
		timestamp := snapshot.CompletedAt.Format(time.RFC3339Nano)
		check.Status = StatusPass
		check.ReasonCode = ReasonOK
		check.Message = "last backup completed at " + timestamp
		check.Detail = map[string]any{"last_backup_at": timestamp}
	}
	return check
}

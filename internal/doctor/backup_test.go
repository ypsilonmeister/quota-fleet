package doctor

import (
	"os"
	"path/filepath"
	"testing"
)

func TestBackupCheckStrictSummary(t *testing.T) {
	path := filepath.Join(t.TempDir(), "fleet.db")
	for _, db := range []string{"", path} {
		check := checkBackup(db)
		if check.Status != StatusSkip || check.ReasonCode != ReasonBackupNotFound ||
			computeSummary([]Check{check}, true).ExitCode != 0 {
			t.Fatalf("missing backup should skip without affecting strict exit: %+v", check)
		}
	}
	if err := os.WriteFile(path+".quota-fleet-backups", nil, 0o600); err != nil {
		t.Fatal(err)
	}
	check := checkBackup(path)
	if check.Status != StatusWarn || check.ReasonCode != ReasonBackupInventoryUnreadable ||
		computeSummary([]Check{check}, false).ExitCode != 0 ||
		computeSummary([]Check{check}, true).ExitCode != 2 {
		t.Fatalf("unsafe inventory should warn and affect strict exit: %+v", check)
	}
}

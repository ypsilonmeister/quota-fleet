//go:build unix

package doctor

import (
	"context"
	"fmt"
	"path/filepath"
	"syscall"
	"testing"
	"time"
)

func TestQuotaSnapshotRejectsFIFOWithoutBlocking(t *testing.T) {
	dir := t.TempDir()
	fifoPath := filepath.Join(dir, "usage.fifo")
	if err := syscall.Mkfifo(fifoPath, 0o600); err != nil {
		t.Fatalf("mkfifo: %v", err)
	}
	cfgPath := filepath.Join(dir, "fleet-fifo.yaml")
	yamlText := fmt.Sprintf(`instance_id: "test-fifo-snap"
state_dir: %q
evaluator:
  mode: typed-only
quota:
  gate_mode: enforce
  usage_file: %q
`, filepath.Join(dir, "state"), fifoPath)
	writeFileMode(t, cfgPath, []byte(yamlText), 0o600)

	done := make(chan Report, 1)
	go func() {
		done <- Run(context.Background(), Options{
			ConfigPath: cfgPath,
			Timeout:    100 * time.Millisecond,
			Statfs:     healthyStatfs,
			Getenv:     func(string) string { return "" },
		})
	}()

	select {
	case rep := <-done:
		if rep.Summary.ExitCode != 1 {
			t.Fatalf("expected exit 1 for FIFO snapshot path, got %d", rep.Summary.ExitCode)
		}
		if c, ok := findCheck(rep, "quota.snapshot"); !ok || c.Status != StatusFail || c.ReasonCode != ReasonQuotaSnapshotNotRegularFile {
			t.Fatalf("expected quota.snapshot FAIL quota_snapshot_not_regular_file, got %+v", c)
		}
	case <-time.After(2 * time.Second):
		t.Fatalf("doctor.Run blocked on FIFO snapshot path instead of rejecting it before reading")
	}
}

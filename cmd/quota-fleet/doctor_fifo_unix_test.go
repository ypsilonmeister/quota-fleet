//go:build unix

package main

import (
	"bytes"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/ypsilonmeister/quota-fleet/internal/doctor"
)

func TestRunDoctorCLIRejectsFIFOSnapshotWithoutBlocking(t *testing.T) {
	dir := t.TempDir()
	fifoPath := filepath.Join(dir, "usage.fifo")
	if err := syscall.Mkfifo(fifoPath, 0o600); err != nil {
		t.Fatalf("mkfifo: %v", err)
	}
	cfgPath := filepath.Join(dir, "fleet.yaml")
	yamlText := `instance_id: "cli-fifo-test"
state_dir: "` + filepath.Join(dir, "state") + `"
evaluator:
  mode: typed-only
quota:
  gate_mode: enforce
  usage_file: "` + fifoPath + `"
`
	if err := os.WriteFile(cfgPath, []byte(yamlText), 0o600); err != nil {
		t.Fatal(err)
	}

	type res struct {
		code int
		out  string
		err  string
	}
	done := make(chan res, 1)
	go func() {
		var out, errBuf bytes.Buffer
		code := run([]string{"doctor", "--config", cfgPath, "--json", "--timeout", "100ms"}, &out, &errBuf)
		done <- res{code: code, out: out.String(), err: errBuf.String()}
	}()

	select {
	case r := <-done:
		if r.code != 1 {
			t.Fatalf("expected exit 1 for FIFO snapshot, got %d stderr=%s", r.code, r.err)
		}
		var rep doctor.Report
		if err := json.Unmarshal([]byte(r.out), &rep); err != nil {
			t.Fatalf("invalid JSON output: %v\n%s", err, r.out)
		}
		found := false
		for _, c := range rep.Checks {
			if c.ID == "quota.snapshot" && c.Status == doctor.StatusFail && c.ReasonCode == doctor.ReasonQuotaSnapshotNotRegularFile {
				found = true
				break
			}
		}
		if !found {
			t.Fatalf("expected quota.snapshot FAIL quota_snapshot_not_regular_file, got %+v", rep.Checks)
		}
		var humanOut, humanErr bytes.Buffer
		hCode := run([]string{"doctor", "--config", cfgPath, "--timeout", "100ms"}, &humanOut, &humanErr)
		if hCode != 1 || !strings.Contains(humanOut.String(), doctor.ReasonQuotaSnapshotNotRegularFile) {
			t.Fatalf("expected human output with exit 1 and %s, got exit=%d out=%s", doctor.ReasonQuotaSnapshotNotRegularFile, hCode, humanOut.String())
		}
	case <-time.After(2 * time.Second):
		t.Fatalf("CLI doctor blocked on FIFO snapshot path")
	}
}

package doctor

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/ypsilonmeister/quota-fleet/internal/artifacts"
	"github.com/ypsilonmeister/quota-fleet/internal/config"
)

func TestCheckArtifactsStatesAndCombinedInventory(t *testing.T) {
	tmp := t.TempDir()
	stateDir := filepath.Join(tmp, "state")
	root := filepath.Join(tmp, "workdirs")
	runDir := filepath.Join(root, "repo", ".fleet", "runs", "1")
	if err := os.MkdirAll(stateDir, 0o700); err != nil {
		t.Fatal(err)
	}

	// Nil config -> SKIP.
	chk := checkArtifacts(nil, "", true)
	if chk.Status != StatusSkip || chk.ReasonCode != ReasonArtifactInventorySkipped {
		t.Fatalf("nil cfg = %+v", chk)
	}

	// No state and no scannable local workdir_root -> SKIP (exit 0 even with --strict).
	emptyCfg := &config.Config{
		InstanceID: "inst",
		StateDir:   stateDir,
		Hosts:      map[string]config.HostConfig{"r": {Transport: "ssh", SSH: "u@h", OS: "linux", WorkdirRoot: "/srv/w"}},
	}
	chk = checkArtifacts(emptyCfg, filepath.Join(stateDir, "fleet.db"), true)
	if chk.Status != StatusSkip || chk.ReasonCode != ReasonArtifactInventoryUnavail {
		t.Fatalf("unavailable = %+v", chk)
	}

	// Local workdir_root before any cleanup -> live_local with "last cleanup: never".
	if err := os.MkdirAll(runDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(runDir, "agent.log"), []byte("1234567890"), 0o644); err != nil {
		t.Fatal(err)
	}
	localCfg := &config.Config{
		InstanceID: "inst",
		StateDir:   stateDir,
		Hosts:      map[string]config.HostConfig{"l": {Transport: "local", OS: "linux", WorkdirRoot: root}},
	}
	chk = checkArtifacts(localCfg, filepath.Join(stateDir, "fleet.db"), true)
	if chk.Status != StatusPass || chk.Detail["source"] != "live_local" || chk.Detail["total_bytes"] != int64(10) {
		t.Fatalf("live_local = %+v", chk)
	}
	if !strings.Contains(chk.Message, "10 bytes") || !strings.Contains(chk.Message, "last cleanup: never") {
		t.Fatalf("unexpected message: %q", chk.Message)
	}

	// Mixed local + remote with state -> source="combined", live_local + state.inventory.remote (no double counting).
	cleanedAt := time.Date(2026, 12, 25, 9, 0, 0, 0, time.UTC)
	st := &artifacts.State{
		SchemaVersion: artifacts.StateSchemaVersion,
		InstanceID:    "inst",
		LastCleanupAt: &cleanedAt,
		Inventory: artifacts.InventoryBreakdown{
			Local:  artifacts.InventoryStats{TotalBytes: 999, FileCount: 5, JobDirCount: 1},
			Remote: artifacts.InventoryStats{TotalBytes: 200, FileCount: 2, JobDirCount: 1},
			Total:  artifacts.InventoryStats{TotalBytes: 1199, FileCount: 7, JobDirCount: 2},
		},
	}
	if err := artifacts.WriteState(stateDir, st); err != nil {
		t.Fatal(err)
	}
	mixedCfg := &config.Config{
		InstanceID: "inst",
		StateDir:   stateDir,
		Hosts: map[string]config.HostConfig{
			"l": {Transport: "local", OS: "linux", WorkdirRoot: root},
			"r": {Transport: "ssh", SSH: "u@h", OS: "linux", WorkdirRoot: "/srv/w"},
		},
	}
	chk = checkArtifacts(mixedCfg, filepath.Join(stateDir, "fleet.db"), true)
	if chk.Status != StatusPass || chk.Detail["source"] != "combined" {
		t.Fatalf("combined = %+v", chk)
	}
	if chk.Detail["total_bytes"] != int64(210) || chk.Detail["local_bytes"] != int64(10) || chk.Detail["remote_bytes"] != int64(200) {
		t.Fatalf("combined bytes wrong: %+v", chk.Detail)
	}
	if !strings.Contains(chk.Message, "2026-12-25T09:00:00Z") {
		t.Fatalf("expected cleanup timestamp in message: %q", chk.Message)
	}

	// Instance mismatch -> WARN (artifact_state_unreadable).
	mismatchCfg := *localCfg
	mismatchCfg.InstanceID = "other"
	chk = checkArtifacts(&mismatchCfg, filepath.Join(stateDir, "fleet.db"), true)
	if chk.Status != StatusWarn || chk.ReasonCode != ReasonArtifactStateUnreadable {
		t.Fatalf("mismatch = %+v", chk)
	}

	// Corrupt JSON -> WARN.
	if err := os.WriteFile(filepath.Join(stateDir, artifacts.StateFileName), []byte("{corrupt"), 0o600); err != nil {
		t.Fatal(err)
	}
	chk = checkArtifacts(localCfg, filepath.Join(stateDir, "fleet.db"), true)
	if chk.Status != StatusWarn || chk.ReasonCode != ReasonArtifactStateUnreadable {
		t.Fatalf("corrupt = %+v", chk)
	}

	// Symlink state file -> WARN.
	_ = os.Remove(filepath.Join(stateDir, artifacts.StateFileName))
	realFile := filepath.Join(tmp, "real.json")
	_ = os.WriteFile(realFile, []byte(`{"schema_version":1,"instance_id":"inst"}`), 0o600)
	if err := os.Symlink(realFile, filepath.Join(stateDir, artifacts.StateFileName)); err != nil {
		t.Fatal(err)
	}
	chk = checkArtifacts(localCfg, filepath.Join(stateDir, "fleet.db"), true)
	if chk.Status != StatusWarn || chk.ReasonCode != ReasonArtifactStateUnreadable {
		t.Fatalf("symlink = %+v", chk)
	}

	// Unknown schema_version -> WARN.
	_ = os.Remove(filepath.Join(stateDir, artifacts.StateFileName))
	_ = os.WriteFile(filepath.Join(stateDir, artifacts.StateFileName), []byte(`{"schema_version":99,"instance_id":"inst"}`), 0o600)
	chk = checkArtifacts(localCfg, filepath.Join(stateDir, "fleet.db"), true)
	if chk.Status != StatusWarn || chk.ReasonCode != ReasonArtifactStateUnreadable {
		t.Fatalf("bad schema_version = %+v", chk)
	}
	rep := Report{Checks: []Check{chk}}
	if sum := computeSummary(rep.Checks, true); sum.ExitCode != 2 {
		t.Fatalf("strict exit code = %d, want 2", sum.ExitCode)
	}
}

package main

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/ypsilonmeister/quota-fleet/internal/store"
)

func TestArtifactsPruneCLIAndDoctorIntegration(t *testing.T) {
	tmp := t.TempDir()
	stateDir := filepath.Join(tmp, "state")
	overrideDir := filepath.Join(tmp, "override")
	root := filepath.Join(tmp, "workdirs")
	wd := filepath.Join(root, "repo")
	for _, d := range []string{stateDir, overrideDir, wd} {
		if err := os.MkdirAll(d, 0o700); err != nil {
			t.Fatal(err)
		}
	}

	overrideDB := filepath.Join(overrideDir, "custom.db")
	st, err := store.Open(context.Background(), overrideDB, store.Options{InstanceID: "cli-test"})
	if err != nil {
		t.Fatal(err)
	}
	job, _, err := st.CreateJob(context.Background(), store.CreateJobParams{
		RequestID: "j1",
		Title:     "cli old job",
		Agent:     "claude",
		Host:      "local",
		Workdir:   wd,
	})
	if err != nil {
		t.Fatal(err)
	}
	claimed, ok, err := st.Claim(context.Background(), 1)
	if err != nil || !ok {
		t.Fatalf("claim ok=%v err=%v", ok, err)
	}
	if _, err := st.Complete(context.Background(), job.ID, claimed.ClaimedBy, "ok"); err != nil {
		t.Fatal(err)
	}
	if err := st.InitInstanceID(context.Background(), "cli-test"); err != nil {
		t.Fatal(err)
	}
	st.Close()

	oldTS := time.Now().UTC().Add(-10 * 24 * time.Hour).Format(time.RFC3339)
	rawDB, err := sql.Open("sqlite", overrideDB)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := rawDB.Exec(`UPDATE jobs SET updated_at = ?, completed_at = ? WHERE id = ?`, oldTS, oldTS, job.ID); err != nil {
		t.Fatal(err)
	}
	rawDB.Close()

	logDir := filepath.Join(wd, ".fleet", "runs", "1")
	if err := os.MkdirAll(logDir, 0o755); err != nil {
		t.Fatal(err)
	}
	logPath := filepath.Join(logDir, "agent.log")
	if err := os.WriteFile(logPath, bytes.Repeat([]byte("cli retention line\n"), 50), 0o644); err != nil {
		t.Fatal(err)
	}

	cfgPath := filepath.Join(tmp, "fleet.yaml")
	cfgYAML := "instance_id: cli-test\n" +
		"state_dir: " + stateDir + "\n" +
		"hosts:\n" +
		"  local:\n" +
		"    transport: local\n" +
		"    os: linux\n" +
		"    workdir_root: " + root + "\n"
	if err := os.WriteFile(cfgPath, []byte(cfgYAML), 0o600); err != nil {
		t.Fatal(err)
	}

	// 1. --dry-run must not modify files or write state.
	var out, errBuf bytes.Buffer
	code := run([]string{"artifacts", "prune", "--config", cfgPath, "--db", overrideDB, "--dry-run"}, &out, &errBuf)
	if code != 0 {
		t.Fatalf("dry-run exit=%d stderr=%s", code, errBuf.String())
	}
	if _, err := os.Stat(logPath); err != nil {
		t.Fatalf("dry-run removed agent.log: %v", err)
	}
	if _, err := os.Stat(filepath.Join(overrideDir, "artifact-retention.json")); !os.IsNotExist(err) {
		t.Fatalf("dry-run must not create artifact-retention.json")
	}

	// 2. Real prune with --db override writes artifact-retention.json alongside overrideDB.
	out.Reset()
	errBuf.Reset()
	code = run([]string{"artifacts", "prune", "--config", cfgPath, "--db", overrideDB, "--json"}, &out, &errBuf)
	if code != 0 {
		t.Fatalf("prune exit=%d stderr=%s", code, errBuf.String())
	}
	if _, err := os.Stat(logPath + ".gz"); err != nil {
		t.Fatalf("expected agent.log.gz after prune: %v", err)
	}
	if _, err := os.Stat(filepath.Join(overrideDir, "artifact-retention.json")); err != nil {
		t.Fatalf("expected artifact-retention.json next to override DB: %v", err)
	}

	// 3. doctor with --db reads the same artifact-retention.json.
	out.Reset()
	errBuf.Reset()
	_ = run([]string{"doctor", "--config", cfgPath, "--db", overrideDB, "--json"}, &out, &errBuf)
	var rep struct {
		Checks []struct {
			ID      string         `json:"id"`
			Status  string         `json:"status"`
			Message string         `json:"message"`
			Detail  map[string]any `json:"detail"`
		} `json:"checks"`
	}
	if err := json.Unmarshal(out.Bytes(), &rep); err != nil {
		t.Fatalf("doctor json decode: %v\nstdout=%s\nstderr=%s", err, out.String(), errBuf.String())
	}
	found := false
	for _, c := range rep.Checks {
		if c.ID == "storage.artifacts" {
			found = true
			if c.Status != "PASS" {
				t.Fatalf("storage.artifacts status = %q (%s)", c.Status, c.Message)
			}
			if !strings.Contains(c.Message, "last cleanup at ") {
				t.Fatalf("expected last cleanup timestamp in message: %q", c.Message)
			}
			if c.Detail["last_cleanup_at"] == nil {
				t.Fatalf("expected detail.last_cleanup_at: %+v", c.Detail)
			}
		}
	}
	if !found {
		t.Fatalf("storage.artifacts check missing from doctor output")
	}

	// 4. instance_id mismatch must fail closed.
	badCfgPath := filepath.Join(tmp, "bad.yaml")
	if err := os.WriteFile(badCfgPath, []byte(strings.Replace(cfgYAML, "cli-test", "wrong-id", 1)), 0o600); err != nil {
		t.Fatal(err)
	}
	out.Reset()
	errBuf.Reset()
	code = run([]string{"artifacts", "prune", "--config", badCfgPath, "--db", overrideDB}, &out, &errBuf)
	if code == 0 {
		t.Fatalf("expected non-zero exit on instance_id mismatch")
	}
}

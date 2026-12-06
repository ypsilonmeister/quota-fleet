package main

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/ypsilonmeister/quota-fleet/internal/api"
	"github.com/ypsilonmeister/quota-fleet/internal/backup"
	"github.com/ypsilonmeister/quota-fleet/internal/doctor"
	"github.com/ypsilonmeister/quota-fleet/internal/store"
)

func writeBackupConfig(t *testing.T, dir string) string {
	t.Helper()
	cfg := filepath.Join(dir, "fleet.yaml")
	data := fmt.Sprintf("instance_id: backup-test\nstate_dir: %q\nagents_check_interval: '0'\n", dir)
	if err := os.WriteFile(cfg, []byte(data), 0o600); err != nil {
		t.Fatal(err)
	}
	return cfg
}

func TestBackupCLI(t *testing.T) {
	dir := t.TempDir()
	cfg := writeBackupConfig(t, dir)
	t.Setenv("QUOTA_FLEET_CONFIG", cfg)
	for _, args := range [][]string{{"--keep", "0"}, {"--keep", "-1"}, {"--keep", "foo"}, {"extra"}} {
		if code := run(append([]string{"backup", "--config", "missing-config"}, args...), io.Discard, io.Discard); code == 0 {
			t.Fatalf("accepted invalid args %v", args)
		}
	}
	state := filepath.Join(dir, "state #?%")
	if err := os.Mkdir(state, 0o700); err != nil {
		t.Fatal(err)
	}
	source := filepath.Join(state, "other #?%.db")
	st, err := store.Open(context.Background(), source, store.Options{})
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	if err := st.InitInstanceID(context.Background(), "backup-test"); err != nil {
		t.Fatal(err)
	}
	alias := filepath.Join(dir, "alias")
	if err := os.Symlink(state, alias); err != nil {
		t.Fatal(err)
	}
	override := filepath.Join(alias, filepath.Base(source))
	dest := source + ".quota-fleet-backups"
	wrongConfig := filepath.Join(dir, "wrong.yaml")
	if err := os.WriteFile(wrongConfig, []byte("instance_id: wrong\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	var out, stderr bytes.Buffer
	if code := run([]string{"backup", "-c", wrongConfig, "--db", override}, &out, &stderr); code != 1 || !strings.Contains(stderr.String(), "instance_id") {
		t.Fatalf("wrong instance result %d: %s", code, &stderr)
	}

	for _, name := range []string{".staging-abandoned", "external.sqlite3", "99999999999999999999-20260230T000000.000000000Z.sqlite3"} {
		if err := os.WriteFile(filepath.Join(dest, name), nil, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.Symlink(source, filepath.Join(dest, "99999999999999999999-20400201T000000.000000000Z.sqlite3")); err != nil {
		t.Fatal(err)
	}
	var names []string
	for i := range 8 {
		out.Reset()
		stderr.Reset()
		if code := run([]string{"backup", "--db", override}, &out, &stderr); code != 0 {
			t.Fatalf("backup %d exited %d: %s", i+1, code, &stderr)
		}
		snapshot, err := backup.Latest(source)
		expected := fmt.Sprintf("%020d-", i+1)
		if err != nil || !strings.HasPrefix(filepath.Base(snapshot.Path), expected) ||
			!strings.Contains(out.String(), snapshot.Path+" completed at "+snapshot.CompletedAt.Format(time.RFC3339Nano)) {
			t.Fatalf("latest = %+v, %v; output %s", snapshot, err, &out)
		}
		info, err := os.Stat(snapshot.Path)
		if err != nil || info.Mode().Perm() != 0o600 {
			t.Fatalf("snapshot permissions: %v, %v", info, err)
		}
		names = append(names, snapshot.Path)
	}
	if _, err := os.Stat(names[0]); !os.IsNotExist(err) {
		t.Fatalf("oldest backup should have been pruned: %v", err)
	}
	for _, name := range names[1:] {
		if _, err := os.Stat(name); err != nil {
			t.Fatal(err)
		}
	}
	for i := range 3 {
		stderr.Reset()
		if code := run([]string{"backup", "--db", override, "--keep", "2"}, io.Discard, &stderr); code != 0 {
			t.Fatalf("rotate %d: %s", i, &stderr)
		}
	}
	entries, err := os.ReadDir(dest)
	if err != nil || len(entries) != 7 {
		t.Fatalf("want two snapshots, lock, and four ignored entries: %v, %v", entries, err)
	}
	for _, prefix := range []string{"00000000000000000010-", "00000000000000000011-"} {
		if !slices.ContainsFunc(entries, func(entry os.DirEntry) bool {
			return strings.HasPrefix(entry.Name(), prefix) && entry.Type().IsRegular()
		}) {
			t.Fatalf("missing retained generation %q", prefix)
		}
	}
	for _, name := range names[1:] {
		if _, err := os.Stat(name); !os.IsNotExist(err) {
			t.Fatalf("did not prune %q: %v", name, err)
		}
	}
}

func TestDoctorBackupInventoryCLI(t *testing.T) {
	dir := t.TempDir()
	cfg := writeBackupConfig(t, dir)
	for _, override := range []string{"", "override.db "} {
		db := filepath.Join(dir, "fleet.db")
		args := []string{"doctor", "-c", cfg}
		if override != "" {
			db = filepath.Join(dir, override)
			args = append(args, "--db", db)
		}
		dest := db + ".quota-fleet-backups"
		assertCheck := func(status doctor.Status, reason, timestamp string) {
			t.Helper()
			var out, stderr bytes.Buffer
			if code := run(append(slices.Clone(args), "--json"), &out, &stderr); code != 0 {
				t.Fatalf("doctor exit %d: %s", code, &stderr)
			}
			var report doctor.Report
			if err := json.Unmarshal(out.Bytes(), &report); err != nil {
				t.Fatal(err)
			}
			idx := slices.IndexFunc(report.Checks, func(check doctor.Check) bool { return check.ID == "db.backup" })
			if idx == -1 || report.SchemaVersion != 1 {
				t.Fatalf("invalid doctor report: %+v", report)
			}
			check := report.Checks[idx]
			got, _ := check.Detail["last_backup_at"].(string)
			if check.Status != status || check.ReasonCode != reason || got != timestamp {
				t.Fatalf("db.backup: %+v", check)
			}
			out.Reset()
			if code := run(args, &out, &stderr); code != 0 ||
				!strings.Contains(out.String(), "db.backup") || !strings.Contains(out.String(), reason) ||
				!strings.Contains(out.String(), timestamp) {
				t.Fatalf("unexpected human doctor output: %s %s", &out, &stderr)
			}
		}
		assertCheck(doctor.StatusSkip, "backup_not_found", "")
		if _, err := os.Stat(dest); !os.IsNotExist(err) {
			t.Fatalf("doctor touched backup directory: %v", err)
		}
		if err := os.Mkdir(dest, 0o700); err != nil {
			t.Fatal(err)
		}
		for _, name := range []string{
			"00000000000000000001-20400101T000000.000000000Z.sqlite3",
			"00000000000000000002-20300101T000000.123456789Z.sqlite3",
			".staging-00000000000000000003-20500101T000000.000000000Z.sqlite3",
			"timer-20500101T000000.000000000Z.sqlite3",
		} {
			if err := os.WriteFile(filepath.Join(dest, name), nil, 0o600); err != nil {
				t.Fatal(err)
			}
		}
		assertCheck(doctor.StatusPass, "ok", "2030-01-01T00:00:00.123456789Z")
		for _, path := range []string{db, db + "-wal", db + "-shm"} {
			if _, err := os.Stat(path); !os.IsNotExist(err) {
				t.Fatalf("doctor touched %q: %v", path, err)
			}
		}
		if err := os.Chmod(dest, 0o755); err != nil {
			t.Fatal(err)
		}
		assertCheck(doctor.StatusWarn, "backup_inventory_unreadable", "")
	}
}

func TestBackupOnlineRestore(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	startServe := func(cfg string) string {
		t.Helper()
		listener, err := net.Listen("tcp", "127.0.0.1:0")
		if err != nil {
			t.Fatal(err)
		}
		addr := listener.Addr().String()
		listener.Close()
		serveCtx, stop := context.WithCancel(ctx)
		done := make(chan int, 1)
		var logs bytes.Buffer
		go func() {
			done <- runServeContext(serveCtx, []string{"-c", cfg, "--listen", addr}, io.Discard, &logs)
		}()
		t.Cleanup(func() {
			stop()
			select {
			case code := <-done:
				if code != 0 {
					t.Errorf("serve exit %d: %s", code, &logs)
				}
			case <-time.After(10 * time.Second):
				t.Error("serve did not shut down")
			}
		})
		base := "http://" + addr
		for ctx.Err() == nil {
			if res, err := http.Get(base + "/gate/decisions"); err == nil {
				res.Body.Close()
				if res.StatusCode == http.StatusOK {
					return base
				}
			}
			time.Sleep(15 * time.Millisecond)
		}
		t.Fatal("serve did not become ready")
		return ""
	}

	dir := t.TempDir()
	cfg := writeBackupConfig(t, dir)
	live := startServe(cfg)
	source := filepath.Join(dir, "fleet.db")
	db, err := sql.Open("sqlite", source)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	var journalMode string
	if err := db.QueryRowContext(ctx, "PRAGMA journal_mode").Scan(&journalMode); err != nil || journalMode != "wal" {
		t.Fatalf("journal mode = %q, %v", journalMode, err)
	}
	pin, err := db.BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer pin.Rollback()
	var unread int
	if err := pin.QueryRowContext(ctx, "SELECT count(*) FROM jobs").Scan(&unread); err != nil || unread != 0 {
		t.Fatalf("initial jobs = %d, %v", unread, err)
	}
	if _, err := db.ExecContext(ctx, `
		INSERT INTO chain_runs (id, request_id, owner, title, definition_json,
			definition_hash, definition_version, status, current_seq, revision,
			round, max_rounds, max_steps, created_at, updated_at)
		VALUES ('backup-chain', 'chain-request', 'test', 'Restore chain', '{}',
			'hash', 1, 'completed', 1, 1, 1, 1, 1, '2026-01-01T00:00:00Z', '2026-01-01T00:00:00Z');
		INSERT INTO jobs (id, request_id, title, status, result_text, created_at, updated_at, delivered_at, chain_run_id)
		VALUES (42, 'restore-request', 'Restore job', 'done', 'saved result',
			'2026-01-01T00:00:00Z', '2026-01-01T00:00:00Z', '2026-01-01T00:00:00Z', 'backup-chain');
		INSERT INTO gate_decisions (id, job_id, decision, reason, decided_at)
		VALUES (73, 42, 'would_pass', 'saved decision', '2026-01-01T00:00:00Z');
	`); err != nil {
		t.Fatal(err)
	}

	get := func(base, path string, dst any) {
		t.Helper()
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, base+path, nil)
		if err != nil {
			t.Fatal(err)
		}
		res, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer res.Body.Close()
		if res.StatusCode != http.StatusOK {
			body, _ := io.ReadAll(res.Body)
			t.Fatalf("GET %s: %s %s", path, res.Status, body)
		}
		if err := json.NewDecoder(res.Body).Decode(dst); err != nil {
			t.Fatal(err)
		}
	}
	checkAPI := func(base string) {
		t.Helper()
		var job api.JobDTO
		get(base, "/jobs/42", &job)
		if job.ID != 42 || job.RequestID != "restore-request" || job.Status != "done" || job.ResultText != "saved result" {
			t.Fatalf("unexpected job: %+v", job)
		}
		var chain api.ChainDetailResponse
		get(base, "/chains/backup-chain", &chain)
		if chain.Run == nil || chain.Run.ID != "backup-chain" || chain.Run.Status != "completed" || chain.Run.Title != "Restore chain" {
			t.Fatalf("unexpected chain: %+v", chain.Run)
		}
		var decisions api.ListGateDecisionsResponse
		get(base, "/gate/decisions?job_id=42", &decisions)
		if len(decisions.Decisions) != 1 || decisions.Decisions[0].ID != 73 || decisions.Decisions[0].JobID != 42 ||
			decisions.Decisions[0].Decision != "would_pass" || decisions.Decisions[0].Reason != "saved decision" {
			t.Fatalf("unexpected decisions: %+v", decisions.Decisions)
		}
	}
	checkAPI(live)
	if err := pin.QueryRowContext(ctx, "SELECT count(*) FROM jobs").Scan(&unread); err != nil || unread != 0 {
		t.Fatalf("pinned reader unexpectedly saw seeded jobs: %d, %v", unread, err)
	}

	if binary := os.Getenv("QUOTA_FLEET_BACKUP_TEST_BINARY"); binary != "" {
		if output, err := exec.CommandContext(ctx, binary, "backup", "-c", cfg).CombinedOutput(); err != nil {
			t.Fatalf("backup executable: %v\n%s", err, output)
		}
	} else {
		var stderr bytes.Buffer
		if code := run([]string{"backup", "-c", cfg}, io.Discard, &stderr); code != 0 {
			t.Fatalf("backup exit %d: %s", code, &stderr)
		}
	}
	snapshot, err := backup.Latest(source)
	if err != nil || snapshot.Path == "" {
		t.Fatalf("snapshot = %+v, %v", snapshot, err)
	}
	uri := url.URL{Scheme: "file", Path: snapshot.Path, RawQuery: "mode=ro"}
	saved, err := sql.Open("sqlite", uri.String())
	if err != nil {
		t.Fatal(err)
	}
	var integrity string
	err = saved.QueryRowContext(ctx, "PRAGMA integrity_check").Scan(&integrity)
	if closeErr := saved.Close(); closeErr != nil {
		t.Fatal(closeErr)
	}
	if err != nil || integrity != "ok" {
		t.Fatalf("snapshot integrity = %q, %v", integrity, err)
	}
	data, err := os.ReadFile(snapshot.Path)
	if err != nil {
		t.Fatal(err)
	}
	restoreDir := t.TempDir()
	if err := os.WriteFile(filepath.Join(restoreDir, "fleet.db"), data, 0o600); err != nil {
		t.Fatal(err)
	}
	restored := startServe(writeBackupConfig(t, restoreDir))
	checkAPI(restored)
	checkAPI(live)
}

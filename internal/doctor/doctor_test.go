package doctor

import (
	"context"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha256"
	"crypto/x509"
	"encoding/hex"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"io/fs"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/ypsilonmeister/quota-fleet/internal/adapter"
	"github.com/ypsilonmeister/quota-fleet/internal/agentver"
	"github.com/ypsilonmeister/quota-fleet/internal/api"
	"github.com/ypsilonmeister/quota-fleet/internal/config"
	"github.com/ypsilonmeister/quota-fleet/internal/push"
	"github.com/ypsilonmeister/quota-fleet/internal/quota"
	"github.com/ypsilonmeister/quota-fleet/internal/store"
)

type fakeDBReader struct {
	tables      []string
	tablesErr   error
	instanceID  string
	instanceOK  bool
	instanceErr error
	hostGates   []store.HostGateState
	lastSweep   int64
	hgErr       error
	agentVers   []*store.AgentVersion
	avErr       error
	cooldowns   []CooldownRecord
	cdErr       error
	maxTS       time.Time
	hasMaxTS    bool
	maxTSErr    error
}

func (f *fakeDBReader) TableNames(context.Context) ([]string, error) {
	return f.tables, f.tablesErr
}
func (f *fakeDBReader) InstanceID(context.Context) (string, bool, error) {
	return f.instanceID, f.instanceOK, f.instanceErr
}
func (f *fakeDBReader) HostGateStates(context.Context) ([]store.HostGateState, int64, error) {
	return f.hostGates, f.lastSweep, f.hgErr
}
func (f *fakeDBReader) AgentVersions(context.Context) ([]*store.AgentVersion, error) {
	return f.agentVers, f.avErr
}
func (f *fakeDBReader) ActiveCooldowns(context.Context, time.Time) ([]CooldownRecord, error) {
	return f.cooldowns, f.cdErr
}
func (f *fakeDBReader) MaxTimestamp(context.Context) (time.Time, bool, error) {
	return f.maxTS, f.hasMaxTS, f.maxTSErr
}

type fakeHostTransport struct {
	fn func(ctx context.Context, host config.HostConfig, cmd string) (adapter.CommandResult, error)
}

func (f *fakeHostTransport) Run(ctx context.Context, host config.HostConfig, cmd string) (adapter.CommandResult, error) {
	return f.fn(ctx, host, cmd)
}

func findCheck(rep Report, id string) (Check, bool) {
	for _, c := range rep.Checks {
		if c.ID == id {
			return c, true
		}
	}
	return Check{}, false
}

func findCheckByReason(rep Report, reason string) (Check, bool) {
	for _, c := range rep.Checks {
		if c.ReasonCode == reason {
			return c, true
		}
	}
	return Check{}, false
}

func mustReportJSON(t *testing.T, rep Report) string {
	t.Helper()
	b, err := json.Marshal(rep)
	if err != nil {
		t.Fatalf("marshal report: %v", err)
	}
	return string(b)
}

func writeFileMode(t *testing.T, path string, data []byte, mode fs.FileMode) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		t.Fatalf("mkdir %s: %v", path, err)
	}
	if err := os.WriteFile(path, data, mode); err != nil {
		t.Fatalf("write %s: %v", path, err)
	}
	if err := os.Chmod(path, mode); err != nil {
		t.Fatalf("chmod %s: %v", path, err)
	}
}

func createRealSQLiteDB(t *testing.T, dbPath string, cfg *config.Config) *store.Store {
	t.Helper()
	st, err := store.Open(context.Background(), dbPath, store.Options{Config: cfg, InstanceID: cfg.InstanceID})
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	return st
}

func minimalSteadyDockerConfig(t *testing.T, dir string, listen string) (cfgPath, stateDir, dbPath, keyPath, knownHostsPath string) {
	t.Helper()
	stateDir = filepath.Join(dir, "state")
	deliveriesDir := filepath.Join(stateDir, "deliveries")
	if err := os.MkdirAll(deliveriesDir, 0o700); err != nil {
		t.Fatal(err)
	}
	dbPath = filepath.Join(stateDir, "fleet.db")
	keyPath = filepath.Join(dir, "ssh", "id_ed25519")
	knownHostsPath = filepath.Join(dir, "ssh", "known_hosts")
	writeFileMode(t, keyPath, []byte("dummy-ssh-key"), 0o600)
	writeFileMode(t, knownHostsPath, []byte("worker ssh-ed25519 AAAAC3NzaC1lZDI1NTE5AAAA\n"), 0o600)

	if listen == "" {
		listen = "127.0.0.1:8737"
	}
	yamlText := fmt.Sprintf(`instance_id: "fleet-docker-test-01"
state_dir: %q
api:
  listen: %q
  tokens:
    - name: coordinator
      token: "0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef"
      scopes: [read, register, operate, worker, agents]
    - name: watch
      token: "fedcba9876543210fedcba9876543210fedcba9876543210fedcba9876543210"
      scopes: [read]
  require_auth: true
runtime:
  adapter: "ssh"
evaluator:
  mode: typed-only
limits:
  max_claimed: 3
  attempts_cap: 3
host_gate:
  mode: report-only
  prepare_retry: false
hosts:
  worker:
    transport: ssh
    ssh: "fleet@worker"
    os: linux
    key_file: %q
    known_hosts_file: %q
    strict_host_key_checking: "accept-new"
    workdir_root: "/workspace"
agents:
  codex:
    preflight: "codex --version"
    launch: "codex exec --model {model}"
pools:
  codex:
    unmeasured: true
    applies_to:
      - agent: codex
quota:
  gate_mode: enforce
  cooldown:
    enabled: true
`, stateDir, listen, keyPath, knownHostsPath)

	cfgPath = filepath.Join(dir, "fleet.yaml")
	writeFileMode(t, cfgPath, []byte(yamlText), 0o600)

	cfg, err := config.Load(cfgPath)
	if err != nil {
		t.Fatalf("config.Load: %v", err)
	}
	st := createRealSQLiteDB(t, dbPath, cfg)
	_ = st.Close()
	return cfgPath, stateDir, dbPath, keyPath, knownHostsPath
}

func healthyStatfs(string) (DiskUsage, error) {
	return DiskUsage{
		TotalBytes:     100 << 30,
		AvailableBytes: 50 << 30,
		FilesTotal:     1_000_000,
		FilesFree:      500_000,
	}, nil
}

func TestSteadyDockerMinimalConfigAndStrictExit0(t *testing.T) {
	dir := t.TempDir()
	cfgPath, _, _, _, _ := minimalSteadyDockerConfig(t, dir, "")

	rep := Run(context.Background(), Options{
		ConfigPath: cfgPath,
		Strict:     true,
		Now:        func() time.Time { return time.Date(2026, 12, 6, 0, 0, 0, 0, time.UTC) },
		Statfs:     healthyStatfs,
		Getenv:     func(string) string { return "" },
	})

	if rep.Summary.Fail != 0 || rep.Summary.Warn != 0 || rep.Summary.ExitCode != 0 {
		t.Fatalf("expected FAIL=0 WARN=0 exit=0, got %+v\nchecks=%+v", rep.Summary, rep.Checks)
	}
	if rep.Summary.Skip == 0 {
		t.Fatalf("expected disabled optional features and unrequested probes to be SKIP, got skip=0")
	}
	if c, ok := findCheck(rep, "db.integrity"); !ok || c.Status != StatusSkip || c.ReasonCode != ReasonDBContentCheckSkipped {
		t.Fatalf("expected db.integrity SKIP db_content_check_skipped, got %+v", c)
	}
	if c, ok := findCheck(rep, "optional.web_push"); !ok || c.Status != StatusSkip || c.ReasonCode != ReasonFeatureDisabled {
		t.Fatalf("expected optional.web_push SKIP feature_disabled, got %+v", c)
	}
}

func TestExampleInstanceIDTriggersStrictExit2(t *testing.T) {
	dir := t.TempDir()
	cfgPath, _, _, _, _ := minimalSteadyDockerConfig(t, dir, "")
	raw, _ := os.ReadFile(cfgPath)
	raw = []byte(strings.ReplaceAll(string(raw), "fleet-docker-test-01", "fleet-docker-example"))
	writeFileMode(t, cfgPath, raw, 0o600)

	repDefault := Run(context.Background(), Options{
		ConfigPath: cfgPath,
		Strict:     false,
		Now:        func() time.Time { return time.Date(2026, 12, 6, 0, 0, 0, 0, time.UTC) },
		Statfs:     healthyStatfs,
		Getenv:     func(string) string { return "" },
	})
	if repDefault.Summary.ExitCode != 0 || repDefault.Summary.Warn == 0 {
		t.Fatalf("expected default exit=0 with WARN, got %+v", repDefault.Summary)
	}

	repStrict := Run(context.Background(), Options{
		ConfigPath: cfgPath,
		Strict:     true,
		Now:        func() time.Time { return time.Date(2026, 12, 6, 0, 0, 0, 0, time.UTC) },
		Statfs:     healthyStatfs,
		Getenv:     func(string) string { return "" },
	})
	if repStrict.Summary.ExitCode != 2 {
		t.Fatalf("expected --strict exit=2 for WARN, got %+v", repStrict.Summary)
	}
	if c, ok := findCheck(repStrict, "config.placeholders"); !ok || c.ReasonCode != ReasonConfigExampleInstanceID {
		t.Fatalf("expected config_example_instance_id, got %+v", c)
	}
}

func TestLiveWALDBConcurrentWritesAndLiveAPIServer(t *testing.T) {
	dir := t.TempDir()
	cfgPath, _, dbPath, _, _ := minimalSteadyDockerConfig(t, dir, "")
	cfg, err := config.Load(cfgPath)
	if err != nil {
		t.Fatal(err)
	}

	st, err := store.Open(context.Background(), dbPath, store.Options{Config: cfg, InstanceID: cfg.InstanceID})
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()

	// Seed observed agent_version and host_gate rows so steady --strict passes.
	now := time.Now().UTC()
	_, _, err = st.ApplyAgentVersionSnapshot(context.Background(), []store.AgentVersion{
		{Host: "worker", Agent: "codex", Version: "1.2.3", Status: store.AgentVersionStatusOK, CheckedAt: now},
	}, nil)
	if err != nil {
		t.Fatalf("seed agent_versions: %v", err)
	}
	if err := st.ObserveHost(context.Background(), "worker", 0, now, true, ""); err != nil {
		t.Fatalf("seed host_gate: %v", err)
	}

	// Start concurrent writer goroutine writing to WAL while doctor runs.
	done := make(chan struct{})
	go func() {
		defer close(done)
		for i := 0; i < 20; i++ {
			_ = st.ObserveHost(context.Background(), "worker", 0, time.Now().UTC(), true, "")
			time.Sleep(2 * time.Millisecond)
		}
	}()

	rep := Run(context.Background(), Options{
		ConfigPath: cfgPath,
		Strict:     true,
		Statfs:     healthyStatfs,
		Getenv:     func(string) string { return "" },
	})
	<-done

	if rep.Summary.Fail != 0 || rep.Summary.Warn != 0 || rep.Summary.ExitCode != 0 {
		t.Fatalf("expected FAIL=0 WARN=0 exit=0 under active WAL writes, got %+v\nchecks=%+v", rep.Summary, rep.Checks)
	}
	if c, ok := findCheck(rep, "db.header"); !ok || c.Status != StatusPass {
		t.Fatalf("expected db.header PASS, got %+v", c)
	}
	if c, ok := findCheck(rep, "db.integrity"); !ok || c.Status != StatusSkip || c.ReasonCode != ReasonDBContentCheckSkipped {
		t.Fatalf("expected db.integrity SKIP db_content_check_skipped, got %+v", c)
	}

	// Now test against a real api.Server with --probe-api --strict.
	srv := api.NewServer(st, api.Options{
		Config:        cfg,
		Tokens:        cfg.API.Tokens,
		RequireAuth:   cfg.API.RequireAuth,
		Hosts:         []string{"worker"},
		Agents:        cfg.AllAgents(),
		Pools:         cfg.Pools,
		GateMode:      cfg.Quota.EffectiveGateMode(),
		SelectorMode:  cfg.Selector.EffectiveMode(),
		EvaluatorMode: cfg.Evaluator.EffectiveMode(),
	})
	ts := httptest.NewServer(srv)
	defer ts.Close()

	// Update config api.listen to match ts.URL so implicit watch token is bound to origin.
	u, _ := url.Parse(ts.URL)
	raw, _ := os.ReadFile(cfgPath)
	raw = []byte(strings.ReplaceAll(string(raw), "127.0.0.1:8737", u.Host))
	writeFileMode(t, cfgPath, raw, 0o600)

	repAPI := Run(context.Background(), Options{
		ConfigPath: cfgPath,
		ProbeAPI:   true,
		Strict:     true,
		Statfs:     healthyStatfs,
		Getenv:     func(string) string { return "" },
	})
	if repAPI.Summary.Fail != 0 || repAPI.Summary.Warn != 0 || repAPI.Summary.ExitCode != 0 {
		t.Fatalf("expected --probe-api --strict exit=0, got %+v\nchecks=%+v", repAPI.Summary, repAPI.Checks)
	}
	// DB content checks must remain SKIP even when --probe-api succeeds (§4.3 / §4.10).
	for _, id := range []string{"db.integrity", "db.instance_id", "clock.db_timestamps"} {
		if c, ok := findCheck(repAPI, id); !ok || c.Status != StatusSkip {
			t.Fatalf("expected %s to remain SKIP with --probe-api, got %+v", id, c)
		}
	}
}

func TestReadOnlyImmutabilityZeroSideEffects(t *testing.T) {
	dir := t.TempDir()
	cfgPath, stateDir, dbPath, _, _ := minimalSteadyDockerConfig(t, dir, "")

	// Make fleet.yaml and vapid.json 0644 to verify doctor NEVER chmods them.
	if err := os.Chmod(cfgPath, 0o644); err != nil {
		t.Fatal(err)
	}
	vapidPath := filepath.Join(stateDir, push.KeyFileName)
	writeFileMode(t, vapidPath, []byte(`{"public_key":"bad","private_key":"bad"}`), 0o644)

	// Remove -wal and -shm if present and snapshot directory state.
	_ = os.Remove(dbPath + "-wal")
	_ = os.Remove(dbPath + "-shm")

	type fileSnap struct {
		mode fs.FileMode
		sha  string
	}
	snapDir := func() map[string]fileSnap {
		out := map[string]fileSnap{}
		_ = filepath.WalkDir(dir, func(p string, d fs.DirEntry, err error) error {
			if err != nil || d.IsDir() {
				return nil
			}
			info, err := d.Info()
			if err != nil {
				return err
			}
			b, err := os.ReadFile(p)
			if err != nil {
				return err
			}
			sum := sha256.Sum256(b)
			out[p] = fileSnap{mode: info.Mode(), sha: hex.EncodeToString(sum[:])}
			return nil
		})
		return out
	}

	before := snapDir()
	_ = Run(context.Background(), Options{
		ConfigPath: cfgPath,
		Statfs:     healthyStatfs,
		Getenv:     func(string) string { return "" },
	})
	after := snapDir()

	if len(before) != len(after) {
		t.Fatalf("file count changed: before=%d after=%d", len(before), len(after))
	}
	for p, b := range before {
		a, ok := after[p]
		if !ok {
			t.Fatalf("file removed: %s", p)
		}
		if a != b {
			t.Fatalf("file modified: %s before=%+v after=%+v", p, b, a)
		}
	}
	if _, err := os.Stat(dbPath + "-shm"); !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("expected -shm to remain absent, got err=%v", err)
	}
}

func TestLocalHostProbeNeverRunsLocalTransportWrappers(t *testing.T) {
	dir := t.TempDir()
	stateDir := filepath.Join(dir, "state")
	workdir := filepath.Join(dir, "work")
	if err := os.MkdirAll(filepath.Join(stateDir, "deliveries"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(workdir, 0o700); err != nil {
		t.Fatal(err)
	}

	// Put fake sh, uname, df, date wrappers first in PATH that create marker files if invoked.
	fakeBin := filepath.Join(dir, "fakebin")
	markerDir := filepath.Join(dir, "markers")
	if err := os.MkdirAll(fakeBin, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(markerDir, 0o755); err != nil {
		t.Fatal(err)
	}
	for _, cmd := range []string{"sh", "uname", "df", "date"} {
		script := fmt.Sprintf("#!/bin/sh\ntouch %q\nexit 0\n", filepath.Join(markerDir, cmd))
		writeFileMode(t, filepath.Join(fakeBin, cmd), []byte(script), 0o755)
	}
	t.Setenv("PATH", fakeBin+":"+os.Getenv("PATH"))

	cfgPath := filepath.Join(dir, "fleet.yaml")
	yamlText := fmt.Sprintf(`instance_id: "fleet-local-test"
state_dir: %q
runtime:
  adapter: "ssh"
evaluator:
  mode: typed-only
hosts:
  local1:
    transport: local
    os: linux
    workdir_root: %q
`, stateDir, workdir)
	writeFileMode(t, cfgPath, []byte(yamlText), 0o600)

	rep := Run(context.Background(), Options{
		ConfigPath:  cfgPath,
		ProbeHosts:  true,
		ProbeAgents: true,
		Statfs:      healthyStatfs,
		Getenv:      func(string) string { return "" },
	})

	entries, _ := os.ReadDir(markerDir)
	if len(entries) != 0 {
		t.Fatalf("expected 0 wrapper invocations, found markers: %v", entries)
	}
	if c, ok := findCheck(rep, "clock.host_skew.local1"); !ok || c.Status != StatusSkip || c.ReasonCode != ReasonHostClockSameHost {
		t.Fatalf("expected host_clock_same_host SKIP, got %+v", c)
	}
}

func TestSSHHostProbeSkippedBeforeSpawningSSH(t *testing.T) {
	dir := t.TempDir()
	cfgPath, _, _, _, knownHosts := minimalSteadyDockerConfig(t, dir, "")

	// Fake ssh binary in PATH that records invocations.
	fakeBin := filepath.Join(dir, "fakebin")
	marker := filepath.Join(dir, "ssh_called")
	if err := os.MkdirAll(fakeBin, 0o755); err != nil {
		t.Fatal(err)
	}
	writeFileMode(t, filepath.Join(fakeBin, "ssh"), []byte(fmt.Sprintf("#!/bin/sh\ntouch %q\nexit 0\n", marker)), 0o755)
	t.Setenv("PATH", fakeBin+":"+os.Getenv("PATH"))

	khBefore, _ := os.ReadFile(knownHosts)

	rep := Run(context.Background(), Options{
		ConfigPath:  cfgPath,
		ProbeHosts:  true,
		ProbeAgents: true,
		Statfs:      healthyStatfs,
		Getenv:      func(string) string { return "" },
	})

	if _, err := os.Stat(marker); !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("fake ssh binary was unexpectedly invoked!")
	}
	khAfter, _ := os.ReadFile(knownHosts)
	if string(khBefore) != string(khAfter) {
		t.Fatalf("known_hosts was modified!")
	}
	if c, ok := findCheck(rep, "hosts.worker.probe"); !ok || c.Status != StatusSkip || c.ReasonCode != ReasonSSHProbeSkippedServerSideUnverif {
		t.Fatalf("expected ssh_probe_skipped_server_side_unverified, got %+v", c)
	}
	if c, ok := findCheck(rep, "agents.worker.codex"); !ok || c.Status != StatusSkip || c.ReasonCode != ReasonAgentProbeSkippedSSHUnverified {
		t.Fatalf("expected agent_probe_skipped_ssh_unverified, got %+v", c)
	}
}

func TestReadOnlySSHTransportBuildArgs(t *testing.T) {
	proxy := "nc -X connect proxy:3128 %h %p"
	tr := adapter.NewReadOnlySSHTransport(adapter.SSHTransportOptions{ConnectTimeout: 5 * time.Second})
	args, err := tr.BuildArgs(config.HostConfig{
		SSH:                   "fleet@worker",
		ProxyCommand:          &proxy,
		StrictHostKeyChecking: "accept-new",
		KnownHostsFile:        "/tmp/kh",
		KeyFile:               "/tmp/key",
	}, "uname -s")
	if err != nil {
		t.Fatalf("BuildArgs: %v", err)
	}
	joined := strings.Join(args, " ")
	for _, must := range []string{
		"-F /dev/null",
		"BatchMode=yes",
		"StrictHostKeyChecking=yes",
		"UpdateHostKeys=no",
		"ProxyCommand=none",
		"PermitLocalCommand=no",
		"ControlMaster=no",
		"ControlPath=none",
		"ClearAllForwardings=yes",
	} {
		if !strings.Contains(joined, must) {
			t.Fatalf("expected %q in args: %s", must, joined)
		}
	}
	if strings.Contains(joined, "accept-new") || strings.Contains(joined, "proxy:3128") {
		t.Fatalf("unsafe ssh options leaked into read-only args: %s", joined)
	}
}

func TestAgentProbeSafetyGatesAndUnverifiedELFProvenance(t *testing.T) {
	dir := t.TempDir()
	stateDir := filepath.Join(dir, "state")
	workdir := filepath.Join(dir, "work")
	trustedBin := filepath.Join(dir, "trustedbin")
	if err := os.MkdirAll(filepath.Join(stateDir, "deliveries"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(workdir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(trustedBin, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(trustedBin, 0o755); err != nil {
		t.Fatal(err)
	}

	// Build a real ELF binary named "claude" that creates a marker file if executed.
	marker := filepath.Join(dir, "elf_executed")
	srcDir := filepath.Join(dir, "src")
	if err := os.MkdirAll(srcDir, 0o755); err != nil {
		t.Fatal(err)
	}
	goSrc := fmt.Sprintf(`package main
import (
	"fmt"
	"os"
)
func main() {
	_ = os.WriteFile(%q, []byte("ran"), 0o600)
	fmt.Println("claude 2.1.0")
}
`, marker)
	writeFileMode(t, filepath.Join(srcDir, "main.go"), []byte(goSrc), 0o644)
	elfPath := filepath.Join(trustedBin, "claude")
	buildCmd := exec.Command("go", "build", "-o", elfPath, filepath.Join(srcDir, "main.go"))
	if out, err := buildCmd.CombinedOutput(); err != nil {
		t.Fatalf("go build fake ELF: %v: %s", err, string(out))
	}
	if err := os.Chmod(elfPath, 0o755); err != nil {
		t.Fatal(err)
	}

	t.Setenv("PATH", trustedBin+":"+os.Getenv("PATH"))
	uid := os.Getuid()

	cfgPath := filepath.Join(dir, "fleet.yaml")
	yamlText := fmt.Sprintf(`instance_id: "fleet-agent-gate"
state_dir: %q
runtime:
  adapter: "ssh"
evaluator:
  mode: typed-only
hosts:
  local1:
    transport: local
    os: linux
    workdir_root: %q
agents:
  claude:
    preflight: "claude --version"
    launch: "claude -p"
`, stateDir, workdir)
	writeFileMode(t, cfgPath, []byte(yamlText), 0o600)

	// 1. Default v1 (AgentBinaryVerifier == nil): even trusted ELF must NOT execute -> SKIP unverified provenance.
	rep := Run(context.Background(), Options{
		ConfigPath:            cfgPath,
		ProbeAgents:           true,
		ExtraTrustedAgentDirs: []string{trustedBin},
		ExpectedAgentOwnerUID: &uid,
		Statfs:                healthyStatfs,
		Getenv:                func(string) string { return "" },
	})
	if _, err := os.Stat(marker); !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("unverified ELF binary was executed!")
	}
	if c, ok := findCheck(rep, "agents.local1.claude"); !ok || c.Status != StatusSkip || c.ReasonCode != ReasonAgentProbeSkippedUnverifProvenance {
		t.Fatalf("expected agent_probe_skipped_unverified_provenance, got %+v", c)
	}

	// 2. Dangerous env (LD_PRELOAD): SKIP untrusted env, 0 executions.
	repEnv := Run(context.Background(), Options{
		ConfigPath:            cfgPath,
		ProbeAgents:           true,
		ExtraTrustedAgentDirs: []string{trustedBin},
		ExpectedAgentOwnerUID: &uid,
		AgentBinaryVerifier:   func(context.Context, string, string) (bool, error) { return true, nil },
		Environ:               func() []string { return append(os.Environ(), "LD_PRELOAD=/tmp/evil.so") },
		Statfs:                healthyStatfs,
		Getenv:                func(string) string { return "" },
	})
	if _, err := os.Stat(marker); !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("ELF binary executed despite LD_PRELOAD!")
	}
	if c, ok := findCheck(repEnv, "agents.local1.claude"); !ok || c.Status != StatusSkip || c.ReasonCode != ReasonAgentProbeSkippedUntrustedEnv {
		t.Fatalf("expected agent_probe_skipped_untrusted_env, got %+v", c)
	}

	// 3. Verified provenance: direct exec succeeds without shell.
	repVerified := Run(context.Background(), Options{
		ConfigPath:            cfgPath,
		ProbeAgents:           true,
		ExtraTrustedAgentDirs: []string{trustedBin},
		ExpectedAgentOwnerUID: &uid,
		AgentBinaryVerifier:   func(context.Context, string, string) (bool, error) { return true, nil },
		Statfs:                healthyStatfs,
		Getenv:                func(string) string { return "" },
	})
	if c, ok := findCheck(repVerified, "agents.local1.claude"); !ok || c.Status != StatusPass || c.Detail["version"] != "2.1.0" {
		t.Fatalf("expected verified direct probe PASS version 2.1.0, got %+v", c)
	}
}

func TestAPIProbeOriginBindingProxyBypassAndPartialFailure(t *testing.T) {
	dir := t.TempDir()

	// 1. Overridden HTTPS origin without QUOTA_FLEET_TOKEN -> 0 YAML tokens sent.
	var yamlTokenHits atomic.Int32
	tlsSrv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "" {
			yamlTokenHits.Add(1)
		}
		switch r.URL.Path {
		case "/ui/":
			w.WriteHeader(http.StatusOK)
		case "/meta/readonly":
			_ = json.NewEncoder(w).Encode(api.MetaResponse{GateMode: "enforce", SelectorMode: "off", EvaluatorMode: "typed-only", CooldownEnabled: true, Hosts: []string{"worker"}, Agents: []string{"codex"}, Pools: []string{"codex"}})
		case "/host-gate":
			_ = json.NewEncoder(w).Encode(map[string]any{"mode": "report-only", "hosts": []store.HostGateState{{Host: "worker", Probed: true, Responded: true, ObservedAt: time.Now().Unix()}}})
		case "/agents":
			_ = json.NewEncoder(w).Encode(api.AgentsResponse{Matrix: agentver.Matrix{Entries: []agentver.Cell{{Host: "worker", Agent: "codex", Status: store.AgentVersionStatusOK, Version: "1.0.0"}}}})
		default:
			http.NotFound(w, r)
		}
	}))
	defer tlsSrv.Close()

	cfgPath, _, _, _, _ := minimalSteadyDockerConfig(t, dir, "127.0.0.1:8737")

	repUntrusted := Run(context.Background(), Options{
		ConfigPath: cfgPath,
		ProbeAPI:   true,
		APIURL:     tlsSrv.URL,
		HTTPClient: tlsSrv.Client(),
		Statfs:     healthyStatfs,
		Getenv:     func(string) string { return "" },
	})
	if yamlTokenHits.Load() != 0 {
		t.Fatalf("YAML token was sent to overridden HTTPS origin! hits=%d", yamlTokenHits.Load())
	}
	if c, ok := findCheck(repUntrusted, "api.auth"); !ok || c.Status != StatusSkip || c.ReasonCode != ReasonAPIProbeAuthSkippedUntrustedOrig {
		t.Fatalf("expected api_probe_auth_skipped_untrusted_origin, got %+v", c)
	}

	// 2. Intended HTTPS origin WITH explicit QUOTA_FLEET_TOKEN -> succeeds.
	repExplicit := Run(context.Background(), Options{
		ConfigPath: cfgPath,
		ProbeAPI:   true,
		APIURL:     tlsSrv.URL,
		HTTPClient: tlsSrv.Client(),
		Statfs:     healthyStatfs,
		Getenv: func(k string) string {
			if k == "QUOTA_FLEET_TOKEN" {
				return "dummy-explicit-https-token-123456"
			}
			return ""
		},
	})
	if c, ok := findCheck(repExplicit, "api.meta_readonly"); !ok || c.Status != StatusPass {
		t.Fatalf("expected explicit HTTPS auth to succeed, got %+v", c)
	}

	// 3. Mixed-case http://LOCALHOST:<port> with HTTP_PROXY set -> 0 proxy hits, reaches loopback directly.
	var proxyHits atomic.Int32
	proxySrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		proxyHits.Add(1)
		w.WriteHeader(http.StatusForbidden)
	}))
	defer proxySrv.Close()

	loopbackSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/ui/":
			w.WriteHeader(http.StatusOK)
		case "/meta/readonly":
			if r.Header.Get("Authorization") != "Bearer dummy-explicit-localhost-token" {
				w.WriteHeader(http.StatusUnauthorized)
				return
			}
			_ = json.NewEncoder(w).Encode(api.MetaResponse{GateMode: "enforce", SelectorMode: "off", EvaluatorMode: "typed-only", CooldownEnabled: true, Hosts: []string{"worker"}, Agents: []string{"codex"}, Pools: []string{"codex"}})
		case "/host-gate":
			_ = json.NewEncoder(w).Encode(map[string]any{"mode": "report-only", "hosts": []store.HostGateState{{Host: "worker", Probed: true, Responded: true, ObservedAt: time.Now().Unix()}}})
		case "/agents":
			_ = json.NewEncoder(w).Encode(api.AgentsResponse{Matrix: agentver.Matrix{Entries: []agentver.Cell{{Host: "worker", Agent: "codex", Status: store.AgentVersionStatusOK, Version: "1.0.0"}}}})
		default:
			http.NotFound(w, r)
		}
	}))
	defer loopbackSrv.Close()

	t.Setenv("HTTP_PROXY", proxySrv.URL)
	t.Setenv("http_proxy", proxySrv.URL)
	t.Setenv("ALL_PROXY", proxySrv.URL)

	lu, _ := url.Parse(loopbackSrv.URL)
	mixedURL := "http://LOCALHOST:" + lu.Port()
	repLocalhost := Run(context.Background(), Options{
		ConfigPath: cfgPath,
		ProbeAPI:   true,
		APIURL:     mixedURL,
		Statfs:     healthyStatfs,
		Getenv: func(k string) string {
			if k == "QUOTA_FLEET_TOKEN" {
				return "dummy-explicit-localhost-token"
			}
			return ""
		},
	})
	if proxyHits.Load() != 0 {
		t.Fatalf("dummy proxy received %d requests for http://LOCALHOST!", proxyHits.Load())
	}
	if c, ok := findCheck(repLocalhost, "api.meta_readonly"); !ok || c.Status != StatusPass {
		t.Fatalf("expected mixed-case LOCALHOST probe to succeed directly, got %+v", c)
	}

	// 4. Unverified custom RoundTripper on plain HTTP -> SKIP api_probe_auth_skipped_unverified_transport.
	var customAuthHits atomic.Int32
	customRT := roundTripperFunc(func(r *http.Request) (*http.Response, error) {
		if r.Header.Get("Authorization") != "" {
			customAuthHits.Add(1)
		}
		return http.DefaultTransport.RoundTrip(r)
	})
	repUnverif := Run(context.Background(), Options{
		ConfigPath: cfgPath,
		ProbeAPI:   true,
		APIURL:     loopbackSrv.URL,
		HTTPClient: &http.Client{Transport: customRT},
		Statfs:     healthyStatfs,
		Getenv: func(k string) string {
			if k == "QUOTA_FLEET_TOKEN" {
				return "dummy-explicit-localhost-token"
			}
			return ""
		},
	})
	if customAuthHits.Load() != 0 {
		t.Fatalf("authenticated GET was issued through unverified plain HTTP transport!")
	}
	if c, ok := findCheck(repUnverif, "api.auth"); !ok || c.Status != StatusSkip || c.ReasonCode != ReasonAPIProbeAuthSkippedUnverifTrans {
		t.Fatalf("expected api_probe_auth_skipped_unverified_transport, got %+v", c)
	}

	// 5. Partial failure: /meta/readonly 404 (old server) -> /host-gate and /agents still attempted!
	oldSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/ui/":
			w.WriteHeader(http.StatusOK)
		case "/meta/readonly":
			http.NotFound(w, r)
		case "/host-gate":
			_ = json.NewEncoder(w).Encode(map[string]any{"mode": "report-only", "hosts": []store.HostGateState{{Host: "worker", Probed: true, Responded: true, ObservedAt: time.Now().Unix()}}})
		case "/agents":
			_ = json.NewEncoder(w).Encode(api.AgentsResponse{Matrix: agentver.Matrix{Entries: []agentver.Cell{{Host: "worker", Agent: "codex", Status: store.AgentVersionStatusOK, Version: "1.0.0"}}}})
		default:
			http.NotFound(w, r)
		}
	}))
	defer oldSrv.Close()

	repOld := Run(context.Background(), Options{
		ConfigPath: cfgPath,
		ProbeAPI:   true,
		APIURL:     oldSrv.URL,
		Statfs:     healthyStatfs,
		Getenv: func(k string) string {
			if k == "QUOTA_FLEET_TOKEN" {
				return "dummy-explicit-token-old"
			}
			return ""
		},
	})
	if c, ok := findCheck(repOld, "quota.cooldowns"); !ok || c.Status != StatusSkip || c.ReasonCode != ReasonQuotaCooldownsAPIUnavailable {
		t.Fatalf("expected quota.cooldowns SKIP quota_cooldowns_api_unavailable, got %+v", c)
	}
	if c, ok := findCheck(repOld, "host_gate.worker"); !ok || c.Status != StatusPass {
		t.Fatalf("expected host_gate.worker PASS despite /meta/readonly 404, got %+v", c)
	}
	if c, ok := findCheck(repOld, "agents.worker.codex"); !ok || c.Status != StatusPass {
		t.Fatalf("expected agents.worker.codex PASS despite /meta/readonly 404, got %+v", c)
	}

	// 6. Redirect rejection (302) -> FAIL api_probe_redirect_rejected, 0 requests to target.
	var redirectTargetHits atomic.Int32
	targetSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		redirectTargetHits.Add(1)
		w.WriteHeader(http.StatusOK)
	}))
	defer targetSrv.Close()

	redirSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, targetSrv.URL+r.URL.Path, http.StatusFound)
	}))
	defer redirSrv.Close()

	repRedir := Run(context.Background(), Options{
		ConfigPath: cfgPath,
		ProbeAPI:   true,
		APIURL:     redirSrv.URL,
		Statfs:     healthyStatfs,
		Getenv:     func(string) string { return "" },
	})
	if redirectTargetHits.Load() != 0 {
		t.Fatalf("redirect target was unexpectedly contacted!")
	}
	if c, ok := findCheck(repRedir, "api.ui"); !ok || c.Status != StatusFail || c.ReasonCode != ReasonAPIProbeRedirectRejected {
		t.Fatalf("expected api_probe_redirect_rejected, got %+v", c)
	}
}

type roundTripperFunc func(*http.Request) (*http.Response, error)

func (f roundTripperFunc) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func TestNoFreeTextLeakageAcrossAllFailureAndResponsePaths(t *testing.T) {
	dir := t.TempDir()

	// 1. Type-mismatched YAML parse error must never leak dummy scalar value or prefix.
	badYAML := filepath.Join(dir, "bad.yaml")
	writeFileMode(t, badYAML, []byte("api:\n  tokens: \"dummy-arbitrary-secret-prefix-99999\"\n"), 0o600)
	repParse := Run(context.Background(), Options{ConfigPath: badYAML, Statfs: healthyStatfs, Getenv: func(string) string { return "" }})
	outParse := mustReportJSON(t, repParse)
	if repParse.Summary.ExitCode != 1 {
		t.Fatalf("expected exit 1 on parse error, got %d", repParse.Summary.ExitCode)
	}
	if strings.Contains(outParse, "dummy-arbitrary-secret") {
		t.Fatalf("YAML parse error leaked input fragment: %s", outParse)
	}

	// 2. Valid-type YAML with control character in notifier.webhook_url -> config_validation_error, zero leakage.
	badValYAML := filepath.Join(dir, "badval.yaml")
	writeFileMode(t, badValYAML, []byte("instance_id: \"test-1\"\nnotifier:\n  webhook_url: \"https://hooks.example.com/dummy-secret-webhook-99999\\nline2\"\n"), 0o600)
	repVal := Run(context.Background(), Options{ConfigPath: badValYAML, Statfs: healthyStatfs, Getenv: func(string) string { return "" }})
	outVal := mustReportJSON(t, repVal)
	if repVal.Summary.ExitCode != 1 {
		t.Fatalf("expected exit 1 on validation error, got %d", repVal.Summary.ExitCode)
	}
	if _, ok := findCheckByReason(repVal, ReasonConfigValidationError); !ok {
		t.Fatalf("expected config_validation_error, got %+v", repVal.Checks)
	}
	if strings.Contains(outVal, "dummy-secret-webhook-99999") || strings.Contains(outVal, "line2") {
		t.Fatalf("config validation error leaked webhook fragment: %s", outVal)
	}

	// 3. Host Gate free-text diagnostic & agentver error_detail/version_raw & MetaResponse Reason/LastPattern.
	cfgPath, _, _, _, _ := minimalSteadyDockerConfig(t, dir, "")
	freeTextSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/ui/":
			w.WriteHeader(http.StatusOK)
		case "/meta/readonly":
			_ = json.NewEncoder(w).Encode(api.MetaResponse{
				GateMode: "enforce", SelectorMode: "off", EvaluatorMode: "typed-only", CooldownEnabled: true,
				Hosts: []string{"worker"}, Agents: []string{"codex"}, Pools: []string{"codex"},
				PoolSummaries: []api.PoolSummaryDTO{{
					Pool: "codex", Status: "cooling", Reason: "dummy-meta-reason-99999",
					Cooldown: &api.CooldownDTO{
						CooldownSummaryDTO: api.CooldownSummaryDTO{Pool: "codex", Until: time.Now().Add(5 * time.Minute)},
						Active:             true,
						LastPattern:        "dummy-cooldown-pattern-99999",
					},
				}},
			})
		case "/host-gate":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"mode": "report-only",
				"hosts": []store.HostGateState{{
					Host:       "worker",
					Probed:     true,
					Responded:  false,
					ObservedAt: time.Now().Unix(),
					Diagnostic: "dummy-arbitrary-hostgate-diag-99999",
				}},
			})
		case "/agents":
			_ = json.NewEncoder(w).Encode(api.AgentsResponse{
				Matrix: agentver.Matrix{
					Entries: []agentver.Cell{{
						Host:        "worker",
						Agent:       "codex",
						Status:      store.AgentVersionStatusError,
						ErrorDetail: "dummy-agent-err-detail-99999",
						VersionRaw:  "dummy-agent-ver-raw-99999",
					}},
				},
			})
		}
	}))
	defer freeTextSrv.Close()

	repFT := Run(context.Background(), Options{
		ConfigPath: cfgPath,
		ProbeAPI:   true,
		APIURL:     freeTextSrv.URL,
		Statfs:     healthyStatfs,
		Getenv: func(k string) string {
			if k == "QUOTA_FLEET_TOKEN" {
				return "dummy-token-ft-123456"
			}
			return ""
		},
	})
	outFT := mustReportJSON(t, repFT)
	if c, ok := findCheck(repFT, "host_gate.worker"); !ok || c.ReasonCode != ReasonHostGateUnresponsive {
		t.Fatalf("expected host_gate_unresponsive judgment preserved, got %+v", c)
	}
	for _, forbidden := range []string{
		"dummy-arbitrary-hostgate-diag-99999",
		"dummy-agent-err-detail-99999",
		"dummy-agent-ver-raw-99999",
		"dummy-meta-reason-99999",
		"dummy-cooldown-pattern-99999",
	} {
		if strings.Contains(outFT, forbidden) {
			t.Fatalf("free-text %q leaked into doctor output: %s", forbidden, outFT)
		}
	}

	// 4. Invalid v1 snapshot (arbitrary schema_version, duplicate key, unconfigured pool key).
	snapPath := filepath.Join(dir, "usage.json")
	writeFileMode(t, snapPath, []byte(`{"schema_version":"dummy-arbitrary-snapshot-value-99999","dummy-arbitrary-dup-key-99999":1,"dummy-arbitrary-dup-key-99999":2,"pools":{"dummy-arbitrary-pool-key-99999":{}}}`), 0o600)
	snapCfgPath := filepath.Join(dir, "snap.yaml")
	writeFileMode(t, snapCfgPath, []byte(fmt.Sprintf(`instance_id: "fleet-snap-test"
state_dir: %q
evaluator:
  mode: typed-only
quota:
  usage_file: %q
  usage_format: v1
  gate_mode: enforce
pools:
  claude:
    applies_to: [{agent: claude}]
`, filepath.Join(dir, "state"), snapPath)), 0o600)

	repSnap := Run(context.Background(), Options{ConfigPath: snapCfgPath, Statfs: healthyStatfs, Getenv: func(string) string { return "" }})
	outSnap := mustReportJSON(t, repSnap)
	if repSnap.Summary.ExitCode != 1 {
		t.Fatalf("expected exit 1 for invalid v1 snapshot, got %d", repSnap.Summary.ExitCode)
	}
	for _, forbidden := range []string{
		"dummy-arbitrary-snapshot-value-99999",
		"dummy-arbitrary-dup-key-99999",
		"dummy-arbitrary-pool-key-99999",
	} {
		if strings.Contains(outSnap, forbidden) {
			t.Fatalf("snapshot raw input %q leaked into doctor output: %s", forbidden, outSnap)
		}
	}
}

func TestGitHubAppProbeGETOnlyAndBoundaries(t *testing.T) {
	dir := t.TempDir()
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	pemBytes := pem.EncodeToMemory(&pem.Block{Type: "RSA PRIVATE KEY", Bytes: x509.MarshalPKCS1PrivateKey(key)})
	keyPath := filepath.Join(dir, "app.pem")
	writeFileMode(t, keyPath, pemBytes, 0o600)

	var postHits atomic.Int32
	ghSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet {
			postHits.Add(1)
			w.WriteHeader(http.StatusMethodNotAllowed)
			return
		}
		switch r.URL.Path {
		case "/app":
			_ = json.NewEncoder(w).Encode(map[string]any{"id": 12345})
		case "/app/installations/67890":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"id":                   67890,
				"repository_selection": "all",
				"permissions": map[string]string{
					"pull_requests": "write",
					"contents":      "read",
					"metadata":      "read",
				},
			})
		default:
			http.NotFound(w, r)
		}
	}))
	defer ghSrv.Close()

	cfgPath := filepath.Join(dir, "gh.yaml")
	writeFileMode(t, cfgPath, []byte(fmt.Sprintf(`instance_id: "fleet-gh-test"
state_dir: %q
api:
  tokens:
    - name: reg-tok
      token: "0123456789abcdef0123456789abcdef"
      scopes: [register, read]
evaluator:
  mode: typed-only
state_checks:
  enabled: true
  app_id: 12345
  installation_id: 67890
  private_key_file: %q
  repositories:
    owner/repo:
      node_id: "R_kgDO1234"
      register_tokens: [reg-tok]
      evidence_tokens: [reg-tok]
`, filepath.Join(dir, "state"), keyPath)), 0o600)

	rep := Run(context.Background(), Options{
		ConfigPath:       cfgPath,
		ProbeGitHub:      true,
		GitHubAPIBaseURL: ghSrv.URL,
		GitHubHTTPClient: ghSrv.Client(),
		Statfs:           healthyStatfs,
		Getenv:           func(string) string { return "" },
	})

	if postHits.Load() != 0 {
		t.Fatalf("GitHub probe issued %d non-GET requests!", postHits.Load())
	}
	if c, ok := findCheck(rep, "github.state_checks.repo_selection"); !ok || c.Status != StatusWarn || c.ReasonCode != ReasonGitHubAppBroadRepoSelection {
		t.Fatalf("expected broad repo selection WARN, got %+v", c)
	}
	if c, ok := findCheck(rep, "github.state_checks.installation"); !ok || c.Status != StatusWarn || c.ReasonCode != ReasonGitHubAppOverprivileged {
		t.Fatalf("expected overprivileged state_checks WARN, got %+v", c)
	}
	if c, ok := findCheck(rep, "github.state_checks.repo_membership"); !ok || c.Status != StatusSkip || c.ReasonCode != ReasonGitHubRepoMembershipUnconfirmed {
		t.Fatalf("expected repo_membership SKIP, got %+v", c)
	}
}

func TestDiskSpaceAndClockAndDBReaderChecks(t *testing.T) {
	dir := t.TempDir()
	cfgPath, _, _, _, _ := minimalSteadyDockerConfig(t, dir, "")

	now := time.Date(2026, 12, 6, 12, 0, 0, 0, time.UTC)

	// Low disk space + DB future timestamp + invalid TZ + instance_id mismatch.
	rep := Run(context.Background(), Options{
		ConfigPath: cfgPath,
		Now:        func() time.Time { return now },
		MinClock:   now.Add(-time.Hour),
		Statfs: func(string) (DiskUsage, error) {
			return DiskUsage{TotalBytes: 10 << 30, AvailableBytes: 32 << 20, FilesTotal: 10000, FilesFree: 5000}, nil
		},
		Getenv: func(k string) string {
			if k == "TZ" {
				return "Invalid/Timezone_Does_Not_Exist"
			}
			return ""
		},
		DBReader: &fakeDBReader{
			tables:     requiredDBTables,
			instanceID: "wrong-instance-id",
			instanceOK: true,
			maxTS:      now.Add(10 * time.Minute),
			hasMaxTS:   true,
			hostGates: []store.HostGateState{{
				Host:       "worker",
				Probed:     true,
				Responded:  true,
				ObservedAt: now.Unix(),
				Diagnostic: "dummy-dbreader-diag-99999",
			}},
		},
	})

	if c, ok := findCheck(rep, "storage.state_dir_disk"); !ok || c.Status != StatusFail || c.ReasonCode != ReasonDiskSpaceExhausted {
		t.Fatalf("expected disk_space_exhausted FAIL, got %+v", c)
	}
	if c, ok := findCheck(rep, "db.instance_id"); !ok || c.Status != StatusFail || c.ReasonCode != ReasonDBInstanceIDMismatch {
		t.Fatalf("expected db_instance_id_mismatch FAIL, got %+v", c)
	}
	if c, ok := findCheck(rep, "clock.db_timestamps"); !ok || c.Status != StatusFail || c.ReasonCode != ReasonClockDBTimestampsInFuture {
		t.Fatalf("expected clock_db_timestamps_in_future FAIL, got %+v", c)
	}
	if c, ok := findCheck(rep, "clock.timezone"); !ok || c.Status != StatusWarn || c.ReasonCode != ReasonTimezoneInvalidOrMissingTZData {
		t.Fatalf("expected timezone_invalid_or_missing_tzdata WARN, got %+v", c)
	}
	if strings.Contains(mustReportJSON(t, rep), "dummy-dbreader-diag-99999") {
		t.Fatalf("DBReader host_gate diagnostic leaked!")
	}
}

func TestVerifiedHostTransportRemoteProbeAndClockSkew(t *testing.T) {
	dir := t.TempDir()
	cfgPath, _, _, _, _ := minimalSteadyDockerConfig(t, dir, "")
	now := time.Date(2026, 12, 6, 12, 0, 0, 0, time.UTC)

	tr := &fakeHostTransport{fn: func(_ context.Context, _ config.HostConfig, cmd string) (adapter.CommandResult, error) {
		switch {
		case cmd == "uname -s":
			return adapter.CommandResult{Stdout: "Linux\n"}, nil
		case strings.HasPrefix(cmd, "command -v"):
			return adapter.CommandResult{Stdout: "/usr/bin/git\n"}, nil
		case strings.HasPrefix(cmd, "test -d"):
			return adapter.CommandResult{ExitCode: 0}, nil
		case strings.HasPrefix(cmd, "df -Pk"):
			return adapter.CommandResult{Stdout: "Filesystem 1024-blocks Used Available Capacity Mounted on\n/dev/sda1 104857600 10485760 94371840 10% /workspace\n"}, nil
		case cmd == "date -u +%s":
			return adapter.CommandResult{Stdout: fmt.Sprintf("%d\n", now.Add(6*time.Minute).Unix())}, nil
		default:
			return adapter.CommandResult{ExitCode: 1}, nil
		}
	}}

	rep := Run(context.Background(), Options{
		ConfigPath:                    cfgPath,
		ProbeHosts:                    true,
		HostTransport:                 tr,
		HostTransportReadOnlyVerified: true,
		Now:                           func() time.Time { return now },
		Statfs:                        healthyStatfs,
		Getenv:                        func(string) string { return "" },
	})

	if c, ok := findCheck(rep, "hosts.worker.probe"); !ok || c.Status != StatusPass {
		t.Fatalf("expected verified remote host probe PASS, got %+v", c)
	}
	if c, ok := findCheck(rep, "clock.host_skew.worker"); !ok || c.Status != StatusFail || c.ReasonCode != ReasonHostClockSkewMajor {
		t.Fatalf("expected host_clock_skew_major FAIL, got %+v", c)
	}
}

func TestQuotaDegradedEnforceVsDryRunAndUnknownSeverity(t *testing.T) {
	cfg := &config.Config{
		Pools: map[string]config.PoolConfig{"claude": {}},
	}
	res := quota.ValidationResult{
		File:   "usage.json",
		Format: quota.FormatV1,
		Diagnostics: []quota.Diagnostic{
			{Severity: quota.SeverityDegraded, Code: "snapshot_stale", Message: "raw-msg-never-copied"},
			{Severity: quota.DiagnosticSeverity("custom_future_sev"), Code: "weird_code", Message: "raw-unknown-never-copied"},
		},
	}

	enforceChecks := mapQuotaValidationResult(cfg, res, config.GateModeEnforce)
	if enforceChecks[0].Status != StatusFail || enforceChecks[0].ReasonCode != "quota_snapshot_stale" {
		t.Fatalf("expected enforce degraded -> FAIL, got %+v", enforceChecks[0])
	}
	if enforceChecks[1].Status != StatusWarn || enforceChecks[1].ReasonCode != ReasonQuotaUnknownDiagnosticSeverity {
		t.Fatalf("expected unknown severity -> WARN, got %+v", enforceChecks[1])
	}

	dryChecks := mapQuotaValidationResult(cfg, res, config.GateModeDryRun)
	if dryChecks[0].Status != StatusWarn || dryChecks[0].ReasonCode != "quota_snapshot_stale" {
		t.Fatalf("expected dry-run degraded -> WARN, got %+v", dryChecks[0])
	}
}

func TestProbeAgentsPlusProbeAPIFillsSkippedCellsAndPreservesPartialAPIResults(t *testing.T) {
	dir := t.TempDir()
	cfgPath, _, _, _, _ := minimalSteadyDockerConfig(t, dir, "")

	// 1. --probe-agents + --probe-api combined: SSH agent direct probe is SKIP,
	//    while GET /agents populates agents.live.worker.codex.
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/ui/":
			w.WriteHeader(http.StatusOK)
		case "/meta/readonly":
			_ = json.NewEncoder(w).Encode(api.MetaResponse{
				GateMode: "enforce", SelectorMode: "off", EvaluatorMode: "typed-only", CooldownEnabled: true,
				Hosts: []string{"worker"}, Agents: []string{"codex"}, Pools: []string{"codex"},
			})
		case "/host-gate":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"mode":  "report-only",
				"hosts": map[string]store.HostGateState{"worker": {Host: "worker", Probed: true, Responded: true, ObservedAt: time.Now().Unix()}},
			})
		case "/agents":
			_ = json.NewEncoder(w).Encode(api.AgentsResponse{
				Matrix: agentver.Matrix{
					Entries: []agentver.Cell{{Host: "worker", Agent: "codex", Status: store.AgentVersionStatusOK, Version: "0.42.0"}},
				},
			})
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	rep := Run(context.Background(), Options{
		ConfigPath:  cfgPath,
		ProbeHosts:  true,
		ProbeAgents: true,
		ProbeAPI:    true,
		APIURL:      srv.URL,
		Statfs:      healthyStatfs,
		Getenv: func(k string) string {
			if k == "QUOTA_FLEET_TOKEN" {
				return "dummy-combined-probe-token"
			}
			return ""
		},
	})
	if c, ok := findCheck(rep, "agents.worker.codex"); !ok || c.Status != StatusSkip || c.ReasonCode != ReasonAgentProbeSkippedSSHUnverified {
		t.Fatalf("expected direct probe SKIP agent_probe_skipped_ssh_unverified, got %+v", c)
	}
	if c, ok := findCheck(rep, "agents.live.worker.codex"); !ok || c.Status != StatusPass || c.Detail["version"] != "0.42.0" {
		t.Fatalf("expected live GET /agents complement PASS version 0.42.0, got %+v", c)
	}

	// 2. Partial failure: /meta/readonly 200 OK followed by /host-gate 403 ->
	//    quota.cooldowns result is preserved, while host_gate and unattempted agents are SKIP.
	var agentsHits atomic.Int32
	partialSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/ui/":
			w.WriteHeader(http.StatusOK)
		case "/meta/readonly":
			_ = json.NewEncoder(w).Encode(api.MetaResponse{
				GateMode: "enforce", SelectorMode: "off", EvaluatorMode: "typed-only", CooldownEnabled: true,
				Hosts: []string{"worker"}, Agents: []string{"codex"}, Pools: []string{"codex"},
			})
		case "/host-gate":
			w.WriteHeader(http.StatusForbidden)
			_ = json.NewEncoder(w).Encode(api.ForbiddenResponse{Error: "forbidden", RequiredScope: "read"})
		case "/agents":
			agentsHits.Add(1)
			w.WriteHeader(http.StatusOK)
		}
	}))
	defer partialSrv.Close()

	repPartial := Run(context.Background(), Options{
		ConfigPath: cfgPath,
		ProbeAPI:   true,
		APIURL:     partialSrv.URL,
		Statfs:     healthyStatfs,
		Getenv: func(k string) string {
			if k == "QUOTA_FLEET_TOKEN" {
				return "dummy-partial-probe-token"
			}
			return ""
		},
	})
	if agentsHits.Load() != 0 {
		t.Fatalf("expected /agents not to be called after /host-gate 403, hits=%d", agentsHits.Load())
	}
	if c, ok := findCheck(repPartial, "quota.cooldowns"); !ok || c.Status != StatusPass {
		t.Fatalf("expected quota.cooldowns PASS preserved from /meta/readonly, got %+v", c)
	}
	if c, ok := findCheck(repPartial, "host_gate"); !ok || c.Status != StatusSkip || c.ReasonCode != ReasonHostGateAPIUnavailable {
		t.Fatalf("expected host_gate SKIP host_gate_api_unavailable, got %+v", c)
	}
	if c, ok := findCheck(repPartial, "agents.matrix"); !ok || c.Status != StatusSkip || c.ReasonCode != ReasonAgentsAPIUnavailable {
		t.Fatalf("expected agents.matrix SKIP agents_api_unavailable, got %+v", c)
	}
}

func TestNonLoopbackPlainHTTPAuthSkipped(t *testing.T) {
	dir := t.TempDir()
	cfgPath, _, _, _, _ := minimalSteadyDockerConfig(t, dir, "")

	var authSent atomic.Int32
	fakeRT := roundTripperFunc(func(r *http.Request) (*http.Response, error) {
		if r.Header.Get("Authorization") != "" {
			authSent.Add(1)
		}
		return &http.Response{
			StatusCode: http.StatusOK,
			Body:       http.NoBody,
			Header:     make(http.Header),
		}, nil
	})

	rep := Run(context.Background(), Options{
		ConfigPath: cfgPath,
		ProbeAPI:   true,
		APIURL:     "http://192.0.2.10:8737",
		HTTPClient: &http.Client{Transport: fakeRT},
		Statfs:     healthyStatfs,
		Getenv: func(k string) string {
			if k == "QUOTA_FLEET_TOKEN" {
				return "dummy-token-must-not-be-sent"
			}
			return ""
		},
	})
	if authSent.Load() != 0 {
		t.Fatalf("Authorization header was sent over non-loopback plaintext HTTP!")
	}
	if c, ok := findCheck(rep, "api.auth"); !ok || c.Status != StatusSkip || c.ReasonCode != ReasonAPIProbeAuthSkippedInsecureURL {
		t.Fatalf("expected api_probe_auth_skipped_insecure_url, got %+v", c)
	}
}

func TestInvalidEnumModesAndInvalidTZDoNotLeakUnvalidatedValues(t *testing.T) {
	dir := t.TempDir()
	cfgPath := filepath.Join(dir, "invalid-modes.yaml")
	const (
		synthEvalMode     = "dummy-invalid-eval-mode-99999"
		synthEvalKeyEnv   = "DUMMY_INVALID_KEY_ENV_99999"
		synthSelectorMode = "dummy-invalid-selector-mode-99999"
		synthAdapter      = "dummy-invalid-adapter-99999"
		synthGateMode     = "dummy-invalid-gate-mode-99999"
		synthTZ           = "Invalid/Synthetic-TZ-99999"
	)
	yamlText := fmt.Sprintf(`instance_id: "test-invalid-modes"
state_dir: %q
runtime:
  adapter: %q
quota:
  gate_mode: %q
evaluator:
  mode: %q
  api_key_env: %q
selector:
  mode: %q
`, filepath.Join(dir, "state"), synthAdapter, synthGateMode, synthEvalMode, synthEvalKeyEnv, synthSelectorMode)
	writeFileMode(t, cfgPath, []byte(yamlText), 0o600)

	rep := Run(context.Background(), Options{
		ConfigPath: cfgPath,
		Statfs:     healthyStatfs,
		Getenv: func(k string) string {
			if k == "TZ" {
				return synthTZ
			}
			return ""
		},
	})
	if rep.Summary.ExitCode != 1 {
		t.Fatalf("expected exit 1, got %d", rep.Summary.ExitCode)
	}

	// Verify fixed reason codes on all invalid enum checks and invalid TZ.
	if c, ok := findCheck(rep, "config.validate"); !ok || c.Status != StatusFail || c.ReasonCode != ReasonConfigValidationError {
		t.Fatalf("expected config.validate FAIL config_validation_error, got %+v", c)
	}
	if c, ok := findCheck(rep, "optional.evaluator"); !ok || c.Status != StatusFail || c.ReasonCode != ReasonConfigValidationError {
		t.Fatalf("expected optional.evaluator FAIL config_validation_error, got %+v", c)
	} else if c.Detail != nil {
		t.Fatalf("expected optional.evaluator detail to be empty on invalid mode, got %+v", c.Detail)
	}
	if c, ok := findCheck(rep, "optional.selector"); !ok || c.Status != StatusFail || c.ReasonCode != ReasonConfigValidationError {
		t.Fatalf("expected optional.selector FAIL config_validation_error, got %+v", c)
	}
	if c, ok := findCheck(rep, "hosts.adapter"); !ok || c.Status != StatusFail || c.ReasonCode != ReasonConfigValidationError {
		t.Fatalf("expected hosts.adapter FAIL config_validation_error, got %+v", c)
	}
	if c, ok := findCheck(rep, "quota.gate"); !ok || c.Status != StatusFail || c.ReasonCode != ReasonConfigValidationError {
		t.Fatalf("expected quota.gate FAIL config_validation_error, got %+v", c)
	}
	if c, ok := findCheck(rep, "clock.timezone"); !ok || c.Status != StatusWarn || c.ReasonCode != ReasonTimezoneInvalidOrMissingTZData {
		t.Fatalf("expected clock.timezone WARN timezone_invalid_or_missing_tzdata, got %+v", c)
	} else if _, hasTZEnv := c.Detail["tz_env"]; hasTZEnv {
		t.Fatalf("expected invalid TZ to be excluded from detail.tz_env, got %+v", c.Detail)
	}

	rawJSON := mustReportJSON(t, rep)
	for _, needle := range []string{synthEvalMode, synthEvalKeyEnv, synthSelectorMode, synthAdapter, synthGateMode, synthTZ} {
		if strings.Contains(rawJSON, needle) {
			t.Fatalf("unvalidated value %q leaked into JSON report: %s", needle, rawJSON)
		}
	}

	// Valid TZ matching active runtime location is recorded in detail.tz_env.
	repValidTZ := Run(context.Background(), Options{
		ConfigPath: cfgPath,
		Statfs:     healthyStatfs,
		Now:        func() time.Time { return time.Date(2026, 12, 6, 12, 0, 0, 0, time.UTC) },
		Getenv: func(k string) string {
			if k == "TZ" {
				return "UTC"
			}
			return ""
		},
	})
	if c, ok := findCheck(repValidTZ, "clock.timezone"); !ok || c.Status != StatusPass || c.Detail["tz_env"] != "UTC" {
		t.Fatalf("expected valid TZ=UTC to pass with detail.tz_env=UTC, got %+v", c)
	}
}

func TestQuotaSnapshotRejectsDirectoryBeforeValidation(t *testing.T) {
	dir := t.TempDir()
	snapDir := filepath.Join(dir, "usage-dir")
	if err := os.MkdirAll(snapDir, 0o700); err != nil {
		t.Fatal(err)
	}
	cfgPath := filepath.Join(dir, "fleet-dir-snap.yaml")
	yamlText := fmt.Sprintf(`instance_id: "test-dir-snap"
state_dir: %q
evaluator:
  mode: typed-only
quota:
  gate_mode: enforce
  usage_file: %q
`, filepath.Join(dir, "state"), snapDir)
	writeFileMode(t, cfgPath, []byte(yamlText), 0o600)

	rep := Run(context.Background(), Options{
		ConfigPath: cfgPath,
		Statfs:     healthyStatfs,
		Getenv:     func(string) string { return "" },
	})
	if rep.Summary.ExitCode != 1 {
		t.Fatalf("expected exit 1 for directory snapshot path, got %d", rep.Summary.ExitCode)
	}
	if c, ok := findCheck(rep, "quota.snapshot"); !ok || c.Status != StatusFail || c.ReasonCode != ReasonQuotaSnapshotNotRegularFile {
		t.Fatalf("expected quota.snapshot FAIL quota_snapshot_not_regular_file, got %+v", c)
	}
}

func TestClockTimezoneRejectsUnvalidatedLocationAndZoneinfoSyntheticTZ(t *testing.T) {
	dir := t.TempDir()
	cfgPath := filepath.Join(dir, "fleet-tz.yaml")
	yamlText := fmt.Sprintf(`instance_id: "test-tz-validation"
state_dir: %q
evaluator:
  mode: typed-only
`, filepath.Join(dir, "state"))
	writeFileMode(t, cfgPath, []byte(yamlText), 0o600)

	// 1. Absolute path in TZ that Go initLocal() adopted as nowLocal.Location().
	const synthAbsPath = "/tmp/synthetic-tz-abs-99999"
	synthLoc := time.FixedZone(synthAbsPath, 0)
	repAbs := Run(context.Background(), Options{
		ConfigPath: cfgPath,
		Statfs:     healthyStatfs,
		Now:        func() time.Time { return time.Date(2026, 12, 6, 12, 0, 0, 0, synthLoc) },
		Getenv: func(k string) string {
			if k == "TZ" {
				return synthAbsPath
			}
			return ""
		},
	})
	if c, ok := findCheck(repAbs, "clock.timezone"); !ok || c.Status != StatusWarn || c.ReasonCode != ReasonTimezoneInvalidOrMissingTZData {
		t.Fatalf("expected clock.timezone WARN timezone_invalid_or_missing_tzdata, got %+v", c)
	} else {
		if _, hasLoc := c.Detail["location"]; hasLoc {
			t.Fatalf("expected unvalidated location to be excluded from detail.location, got %+v", c.Detail)
		}
		if _, hasTZEnv := c.Detail["tz_env"]; hasTZEnv {
			t.Fatalf("expected unvalidated TZ to be excluded from detail.tz_env, got %+v", c.Detail)
		}
	}
	if raw := mustReportJSON(t, repAbs); strings.Contains(raw, synthAbsPath) {
		t.Fatalf("synthetic TZ absolute path leaked into JSON report: %s", raw)
	}

	// 2. Synthetic TZ name loadable via ZONEINFO must still be rejected as non-IANA.
	utcBytes, err := os.ReadFile("/usr/share/zoneinfo/UTC")
	if err != nil {
		utcBytes, err = os.ReadFile("/usr/share/zoneinfo/Etc/UTC")
	}
	if err == nil {
		const synthZoneName = "SyntheticTZ99999"
		zoneDir := filepath.Join(dir, "zoneinfo-custom")
		if mkErr := os.MkdirAll(zoneDir, 0o700); mkErr != nil {
			t.Fatal(mkErr)
		}
		if wrErr := os.WriteFile(filepath.Join(zoneDir, synthZoneName), utcBytes, 0o600); wrErr != nil {
			t.Fatal(wrErr)
		}
		t.Setenv("ZONEINFO", zoneDir)
		loadedLoc, loadErr := time.LoadLocation(synthZoneName)
		if loadErr != nil {
			t.Fatalf("expected time.LoadLocation(%q) to succeed via ZONEINFO, got %v", synthZoneName, loadErr)
		}
		repZoneinfo := Run(context.Background(), Options{
			ConfigPath: cfgPath,
			Statfs:     healthyStatfs,
			Now:        func() time.Time { return time.Date(2026, 12, 6, 12, 0, 0, 0, loadedLoc) },
			Getenv: func(k string) string {
				if k == "TZ" {
					return synthZoneName
				}
				return ""
			},
		})
		if c, ok := findCheck(repZoneinfo, "clock.timezone"); !ok || c.Status != StatusWarn || c.ReasonCode != ReasonTimezoneInvalidOrMissingTZData {
			t.Fatalf("expected ZONEINFO synthetic TZ to WARN timezone_invalid_or_missing_tzdata, got %+v", c)
		} else {
			if _, hasLoc := c.Detail["location"]; hasLoc {
				t.Fatalf("expected synthetic ZONEINFO location to be excluded from detail.location, got %+v", c.Detail)
			}
			if _, hasTZEnv := c.Detail["tz_env"]; hasTZEnv {
				t.Fatalf("expected synthetic ZONEINFO TZ to be excluded from detail.tz_env, got %+v", c.Detail)
			}
		}
		if raw := mustReportJSON(t, repZoneinfo); strings.Contains(raw, synthZoneName) || strings.Contains(raw, "zoneinfo-custom") {
			t.Fatalf("synthetic ZONEINFO TZ leaked into JSON report: %s", raw)
		}
	}

	// 3. Valid IANA timezone (Asia/Tokyo) passes and records both location and tz_env.
	tokyoLoc, err := time.LoadLocation("Asia/Tokyo")
	if err != nil {
		t.Fatalf("LoadLocation(Asia/Tokyo): %v", err)
	}
	repTokyo := Run(context.Background(), Options{
		ConfigPath: cfgPath,
		Statfs:     healthyStatfs,
		Now:        func() time.Time { return time.Date(2026, 12, 6, 12, 0, 0, 0, tokyoLoc) },
		Getenv: func(k string) string {
			if k == "TZ" {
				return "Asia/Tokyo"
			}
			return ""
		},
	})
	if c, ok := findCheck(repTokyo, "clock.timezone"); !ok || c.Status != StatusPass || c.ReasonCode != ReasonOK {
		t.Fatalf("expected valid TZ=Asia/Tokyo to PASS ok, got %+v", c)
	} else {
		if c.Detail["location"] != "Asia/Tokyo" || c.Detail["tz_env"] != "Asia/Tokyo" {
			t.Fatalf("expected location and tz_env to be Asia/Tokyo, got %+v", c.Detail)
		}
	}

	// 4. Whitespace-padded or whitespace-only TZ must WARN without trimming or leaking raw TZ.
	for _, rawTZ := range []string{" Asia/Tokyo ", "   "} {
		repPadded := Run(context.Background(), Options{
			ConfigPath: cfgPath,
			Statfs:     healthyStatfs,
			Now:        func() time.Time { return time.Date(2026, 12, 6, 12, 0, 0, 0, time.UTC) },
			Getenv: func(k string) string {
				if k == "TZ" {
					return rawTZ
				}
				return ""
			},
		})
		if c, ok := findCheck(repPadded, "clock.timezone"); !ok || c.Status != StatusWarn || c.ReasonCode != ReasonTimezoneInvalidOrMissingTZData {
			t.Fatalf("TZ=%q: expected clock.timezone WARN %s, got %+v", rawTZ, ReasonTimezoneInvalidOrMissingTZData, c)
		} else {
			if c.Detail["location"] != "UTC" {
				t.Fatalf("TZ=%q: expected detail.location=UTC, got %+v", rawTZ, c.Detail)
			}
			if _, hasTZEnv := c.Detail["tz_env"]; hasTZEnv {
				t.Fatalf("TZ=%q: expected detail.tz_env omitted, got %+v", rawTZ, c.Detail)
			}
		}
		if raw := mustReportJSON(t, repPadded); strings.Contains(raw, rawTZ) || strings.Contains(raw, "Asia/Tokyo") {
			t.Fatalf("TZ=%q: raw/trimmed TZ leaked into JSON report: %s", rawTZ, raw)
		}
	}

	// 5. Valid TZ that was not applied to runtime local time must WARN with timezone_runtime_mismatch.
	repMismatch := Run(context.Background(), Options{
		ConfigPath: cfgPath,
		Statfs:     healthyStatfs,
		Now:        func() time.Time { return time.Date(2026, 12, 6, 12, 0, 0, 0, time.UTC) },
		Getenv: func(k string) string {
			if k == "TZ" {
				return "Asia/Tokyo"
			}
			return ""
		},
	})
	if c, ok := findCheck(repMismatch, "clock.timezone"); !ok || c.Status != StatusWarn || c.ReasonCode != ReasonTimezoneRuntimeMismatch {
		t.Fatalf("expected runtime TZ mismatch to WARN %s, got %+v", ReasonTimezoneRuntimeMismatch, c)
	} else {
		if c.Detail["location"] != "UTC" || c.Detail["tz_env"] != "Asia/Tokyo" {
			t.Fatalf("expected location=UTC and tz_env=Asia/Tokyo on mismatch, got %+v", c.Detail)
		}
	}
}

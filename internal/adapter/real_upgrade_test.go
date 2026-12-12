package adapter

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

// TestOldRunScriptStillCollected is V-UPG2: the run.sh of the previous release (three-field
// agent.launch, no sampler) finishes under this binary and is read without a comparison.
// QF_OLD_DUMP names a directory of the previous release's tree (its dump_old_test.go writes the script).
func TestOldRunScriptStillCollected(t *testing.T) {
	tree := os.Getenv("QF_OLD_TREE")
	if tree == "" {
		t.Skip("set QF_OLD_TREE to a checkout of the previous release containing dump_old_test.go")
	}
	r := newSessionRun(t, "codex", `echo "session id: `+testSessionID+`" >&2`+"\n", nil)
	job := resumeJob("codex")
	dir := r.runDir(job)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	out := filepath.Join(t.TempDir(), "run.sh")
	cmd := exec.Command("go", "test", "./internal/adapter", "-run", "TestDumpOld", "-count=1")
	cmd.Dir = tree
	cmd.Env = append(os.Environ(), "QF_WD="+filepath.Join(r.home, "agent-work", "job-700"), "QF_RD="+dir, "QF_CLAIM="+claimDigest(job), "QF_OUT="+out, "GOFLAGS=-modcacherw")
	if b, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("dump: %v\n%s", err, b)
	}
	// The old script runs the fake CLI through a command line of its own.
	b, _ := os.ReadFile(out)
	script := string(b)
	t.Logf("old agent.launch writer present: %v", len(script) > 0)
	fake := r.cfg.Hosts["w"].Agents["codex"].Command
	script = strings.ReplaceAll(script, "codex exec", fake+" exec")
	if err := os.WriteFile(out, []byte(script), 0o700); err != nil {
		t.Fatal(err)
	}
	if res, err := NewLocalTransport(LocalTransportOptions{}).Run(context.Background(), r.cfg.Hosts["w"], "sh "+shellQuote(out)); err != nil || res.ExitCode != 0 {
		t.Fatalf("old run.sh: %+v %v", res, err)
	}
	raw, _ := os.ReadFile(filepath.Join(dir, "agent.launch"))
	ev, err := r.a.CollectEvidence(context.Background(), job)
	if err != nil {
		t.Fatal(err)
	}
	t.Logf("agent.launch = %q; evidence: record=%s mode=%s session=%s acct=%q", raw, ev.LaunchRecord, ev.LaunchMode, ev.SessionID, ev.AccountFP)
	if ev.LaunchRecord != LaunchRecordOK || ev.SessionID != testSessionID || ev.AccountFP != "" {
		t.Fatalf("evidence: %+v", ev)
	}
}

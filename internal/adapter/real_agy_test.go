package adapter

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// TestRealAgyKillAndResume is V-agy-5 against the real agy CLI. It spends model quota, so it
// runs only with QF_REAL_AGY=1.
func TestRealAgyKillAndResume(t *testing.T) {
	if os.Getenv("QF_REAL_AGY") != "1" {
		t.Skip("set QF_REAL_AGY=1 to run against the real agy")
	}
	realHome := os.Getenv("HOME")
	agy := filepath.Join(realHome, ".local/bin/agy")
	r := newSessionRun(t, "agy", `exec `+agy+` "$@"`+"\n", map[string]string{"HOME": realHome})
	ctx := context.Background()
	job := resumeJob("agy")
	job.Model, job.SessionID, job.SessionSource = "gemini-4-hydrogen-low", "", ""
	job.Instructions = "Remember the passphrase PINEAPPLE-77. Then run `sleep 60` in bash and wait for it."
	if os.Getenv("QF_AGY_SUBAGENT") == "1" { // V-agy-5s
		job.Instructions = "Remember the passphrase PINEAPPLE-77. Then delegate to a subagent the task of running `sleep 60` in bash, and wait for it."
	}
	if _, err := r.a.Launch(ctx, job, nil); err != nil {
		t.Fatal(err)
	}
	dir := r.runDir(job)
	t.Cleanup(func() { killGroups(procsWith(dir + "/run.sh")) })
	cand := filepath.Join(dir, sessionCandFileName)
	start := time.Now()
	waitFor(t, "candidate", 90*time.Second, func() bool { return readTrim(cand) != "" })
	t.Logf("candidate after %v: %s", time.Since(start), readTrim(cand))
	time.Sleep(3 * time.Second)
	killGroups(procsWith(dir + "/run.sh"))
	time.Sleep(2 * time.Second)
	ev, err := r.a.CollectEvidence(ctx, job)
	if err != nil || ev.SessionID == "" || !ev.SessionFromCandidate {
		t.Fatalf("evidence %+v err %v", ev, err)
	}
	t.Logf("recovered %s", ev.SessionID)

	// What the reconciler does for an interrupted attempt before the next one is staged.
	if err := r.a.MarkStopped(ctx, job, claimDigest(job)); err != nil {
		t.Fatal(err)
	}
	next := *job
	next.ClaimedBy, next.SessionID, next.SessionSource = "claim-2", ev.SessionID, "captured"
	next.Instructions = "What was the passphrase I asked you to remember? Answer with only the passphrase."
	if _, err := r.a.Launch(ctx, &next, nil); err != nil {
		t.Fatal(err)
	}
	waitForStatus(t, ctx, r.a, &next, StateExited, 120*time.Second)
	ev2, _ := r.a.CollectEvidence(ctx, &next)
	t.Logf("resume mode=%s session=%s final=%q", ev2.LaunchMode, ev2.SessionID, ev2.FinalReport)
	if ev2.LaunchMode != LaunchModeResume || !strings.Contains(ev2.FinalReport, "PINEAPPLE-77") {
		t.Fatalf("resume did not recall: %+v", ev2)
	}
}

// TestRealCodexKillAndResume is V10-cand for codex (QF_REAL_CODEX=1, spends quota; QF_CODEX_MODEL
// names the model).
func TestRealCodexKillAndResume(t *testing.T) {
	model := os.Getenv("QF_CODEX_MODEL")
	if os.Getenv("QF_REAL_CODEX") != "1" || model == "" {
		t.Skip("set QF_REAL_CODEX=1 and QF_CODEX_MODEL")
	}
	realHome := os.Getenv("HOME")
	r := newSessionRun(t, "codex", `exec /usr/local/bin/codex "$@"`+"\n", map[string]string{"HOME": realHome})
	ctx := context.Background()
	job := resumeJob("codex")
	job.Model, job.SessionID, job.SessionSource = model, "", ""
	job.Instructions = "Remember the passphrase PINEAPPLE-77. Then run `sleep 60` in the shell and wait for it."
	if _, err := r.a.Launch(ctx, job, nil); err != nil {
		t.Fatal(err)
	}
	dir := r.runDir(job)
	t.Cleanup(func() { killGroups(procsWith(dir + "/run.sh")) })
	cand := filepath.Join(dir, sessionCandFileName)
	waitFor(t, "candidate", 60*time.Second, func() bool { return readTrim(cand) != "" })
	t.Logf("candidate: %s", readTrim(cand))
	time.Sleep(3 * time.Second)
	killGroups(procsWith(dir + "/run.sh"))
	time.Sleep(2 * time.Second)
	ev, err := r.a.CollectEvidence(ctx, job)
	if err != nil || ev.SessionID == "" || !ev.SessionFromCandidate {
		t.Fatalf("evidence %+v err %v", ev, err)
	}
	if err := r.a.MarkStopped(ctx, job, claimDigest(job)); err != nil {
		t.Fatal(err)
	}
	next := *job
	next.ClaimedBy, next.SessionID, next.SessionSource = "claim-2", ev.SessionID, "captured"
	next.Instructions = "What was the passphrase I asked you to remember? Answer with only the passphrase."
	if _, err := r.a.Launch(ctx, &next, nil); err != nil {
		t.Fatal(err)
	}
	waitForStatus(t, ctx, r.a, &next, StateExited, 120*time.Second)
	ev2, _ := r.a.CollectEvidence(ctx, &next)
	t.Logf("resume mode=%s final=%q", ev2.LaunchMode, ev2.FinalReport)
	if ev2.LaunchMode != LaunchModeResume || !strings.Contains(ev2.FinalReport, "PINEAPPLE-77") {
		t.Fatalf("resume did not recall: %+v", ev2)
	}
}

// TestRealAgyAccountMismatch is V-B2c: a session recorded under one HOME is not resumed
// under another (QF_REAL_AGY=1). The second HOME reaches the same login through a symlink.
func TestRealAgyAccountMismatch(t *testing.T) {
	if os.Getenv("QF_REAL_AGY") != "1" {
		t.Skip("set QF_REAL_AGY=1")
	}
	realHome := os.Getenv("HOME")
	agy := filepath.Join(realHome, ".local/bin/agy")
	script := `exec ` + agy + ` "$@"` + "\n"
	first := newSessionRun(t, "agy", script, map[string]string{"HOME": realHome})
	job := resumeJob("agy")
	job.Model, job.SessionID, job.SessionSource = "gemini-4-hydrogen-low", "", ""
	job.Instructions = "Remember the passphrase PINEAPPLE-77 and reply OK."
	ev1 := first.run(job)
	if ev1.SessionID == "" || ev1.AccountFP == "" {
		t.Fatalf("first run: %+v", ev1)
	}

	other := t.TempDir()
	if err := os.Symlink(filepath.Join(realHome, ".gemini"), filepath.Join(other, ".gemini")); err != nil {
		t.Fatal(err)
	}
	second := newSessionRun(t, "agy", script, map[string]string{"HOME": other})
	next := resumeJob("agy")
	next.Model, next.SessionID, next.SessionSource, next.SessionAccount = job.Model, ev1.SessionID, "captured", ev1.AccountFP
	next.Instructions = "Reply OK."
	ev2 := second.run(next)
	rec := readTrim(filepath.Join(second.runDir(next), "agent.launch"))
	t.Logf("agent.launch: %s", rec)
	t.Logf("first acct %s, second acct %s, mode %s, rejected log %v, new session %s (was %s)",
		ev1.AccountFP, ev2.AccountFP, ev2.LaunchMode, ev2.RejectedLog, ev2.SessionID, ev1.SessionID)
	if ev2.LaunchMode != LaunchModeFallback || ev2.RejectedLog || ev2.AccountFP == "" || ev2.AccountFP == ev1.AccountFP ||
		ev2.SessionID == "" || ev2.SessionID == ev1.SessionID {
		t.Fatalf("evidence: %+v", ev2)
	}
}
